# Architecture

> Updated through Phase 1. Anything marked *planned* is not implemented yet.

## Overview

One Go binary, `waha`, provides the CLI, the background daemon, the WebDAV server and the web dashboard. Every action goes through a single service layer (`internal/service`, *planned*). The CLI, the daemon's local API and the dashboard are thin front ends over it, so each action has exactly one code path.

| Package | Role | Status |
|---|---|---|
| `internal/keys` | Master key, Argon2id passphrase wrapping, recovery key, HKDF subkeys | Phase 1 ✓ |
| `internal/compress` | Adaptive per-chunk zstd | Phase 1 ✓ |
| `internal/chunk` | Sealed-chunk format: header + XChaCha20-Poly1305 | Phase 1 ✓ |
| `internal/chunker` | Content-defined chunking (Rabin, secret polynomial) | Phase 1 ✓ |
| `internal/erasure` | Reed-Solomon shards with self-describing headers | Phase 1 ✓ |
| `internal/providers` | Adapter interface, conformance suite, `mem` and `localdir` providers | Phase 1 ✓ |
| `internal/pipeline` | Write and read paths, packing, dedup, placement, verification | Phase 1 ✓ |
| `internal/store`, `placement`, `health`, `service`, `daemon`, `ui`, `webdav` | | *planned* |

## Data pipeline

Write path (`pipeline.Writer`):

```
file ─┬─ < 1 MiB ──▶ pack with other small files (≈4 MiB packs) ─┐
      └─ ≥ 1 MiB ──▶ content-defined chunks (2–8 MiB, mostly 4–8) ┤
                                                                 ▼
   chunk id = HMAC-SHA256(dedup key, plaintext) ── already stored? ─▶ reuse (dedup)
                                                                 ▼
   compress (zstd level 3, adaptive) ─▶ encrypt (XChaCha20-Poly1305, per-chunk key)
                                                                 ▼
   Reed-Solomon k data + m parity shards ─▶ one shard per failure domain
                                                                 ▼
   upload ─▶ verify (Stat size) ─▶ record in the index (only after every shard is safe)
```

Read path (`Pool.ReadChunk`): fetch the k data shards first, plus parity shards only if some are missing or fail their checksum. Then decode, verify the SHA-256 of the rebuilt sealed chunk, decrypt (which authenticates the header and ciphertext), decompress, and verify that the plaintext hashes to its chunk id. Damaged shards are reported so they can be repaired.

### Compression

- Compression happens before encryption, per chunk, with zstd (`klauspost/compress`, pure Go). The default is level 3. "Fast" mode is level 1. Mode can be `adaptive` (default), `always` or `never`.
- **Adaptive** skips known-compressed extensions (images, video, audio, archives, Office/zip formats, …). For chunks over 96 KiB it compresses three 32 KiB samples at the fastest level and skips the chunk unless they shrink below 95%. A chunk is also stored raw if full compression saves less than ~1.6%.
- Raw chunks carry the `incompressible` flag. Decompression is bounded by the declared plaintext size (zip-bomb safe).

### Small files

Files under the pack threshold (1 MiB) are appended to a pack. Packs are flushed at ~4 MiB and at the end of a session, so thousands of tiny files become a handful of API calls. Each small file is one extent `(pack chunk id, offset, length)`. Small files are deduplicated by a separate keyed hash of their content.

### Chunking

restic's Rabin chunker (`restic/chunker`), with boundaries min 2 MiB, max 8 MiB and 22 average bits. Its irreducible polynomial is derived from a secret subkey (a ChaCha20 keystream feeds `DerivePolynomial`), so chunk sizes can't be used to fingerprint known files across pools.

## Keys

```
passphrase ──Argon2id (t=3, 64 MiB, p=4, NFC-normalized)──▶ KEK ─┐
                                                                ├─ XChaCha20-Poly1305 wraps ─▶ master key (random 256-bit)
recovery key (random 256-bit) ──HKDF──────────────────────▶ KEK ─┘
master key ──HKDF-SHA256──▶ dedup · chunk-enc · shard-name · metadata · chunker-seed · small-file
```

- The **key envelope** (`keys.Envelope`, JSON) holds the KDF parameters and both wrapped copies, bound to a random pool id through the AEAD's associated data. It contains no secret in the clear and will be stored on every provider (Phase 2), so recovery needs only the passphrase or recovery key and k providers. KDF parameters are range-checked before use, so a tampered envelope can't force huge allocations.
- **Recovery key** format: `WAHA-RK1-` followed by 14 groups of 4 base32 characters (256-bit key plus a 24-bit checksum that catches typos). Parsing ignores case, spaces and dashes, and reads 0/1/8 as O/I/B.
- **Per-chunk key** = HKDF-Expand(chunk-enc key, chunk id). Nonces are random 24 bytes, so re-sealing the same chunk never reuses a nonce.
- **Shard names** = first 20 bytes of HMAC-SHA256(shard-name key, chunk id ‖ index), in hex. They're opaque, flat and deterministic, so re-uploading or rebuilding a shard is idempotent.
- Key types redact themselves in `fmt` output (`MasterKey[redacted]`).

**Rotation:** `Envelope.ChangePassphrase` and `RotateRecoveryKey` rewrap the master key, which is instant and touches no data. Rotating the master key itself means re-encrypting every chunk (*planned*, as a background job).

## On-provider formats

### Sealed chunk (`internal/chunk`): 86-byte header + ciphertext

| Offset | Size | Field |
|---|---|---|
| 0 | 4 | magic `WAHC` |
| 4 | 1 | version (1) |
| 5 | 1 | flags (bit 0 packed, bit 1 incompressible) |
| 6 | 1 | compression (0 none, 1 zstd) |
| 7 | 1 | cipher (1 XChaCha20-Poly1305) |
| 8 | 2 | reserved (0) |
| 10 | 8 | plaintext size |
| 18 | 8 | stored size (ciphertext + 16-byte tag) |
| 26 | 24 | nonce |
| 50 | 32 | chunk id |
| 82 | 4 | CRC-32C of bytes 0–81 |

The whole header is the AEAD associated data. Unknown versions, flags or algorithms are rejected, so any format change needs a new version number.

### Shard (`internal/erasure`): 84-byte header + payload

| Offset | Size | Field |
|---|---|---|
| 0 | 4 | magic `WAHS` |
| 4 | 1 | version (1) |
| 5 | 1 | k |
| 6 | 1 | m |
| 7 | 1 | shard index |
| 8 | 8 | sealed chunk size |
| 16 | 32 | SHA-256 of the sealed chunk (ties shards of one seal together) |
| 48 | 32 | SHA-256 of this shard's payload |
| 80 | 4 | CRC-32C of bytes 0–79 |

A shard can be verified on its own, without keys (`erasure.VerifyShard`), which is what scrubbing uses. Corrupt shards, shards in the wrong slot and shards from a different seal of the same chunk are all treated as missing.

## Providers

`providers.Provider` has `Put`, ranged `Get`, `Delete` (idempotent), `List` (Go iterator), `Stat`, `Quota`, `HealthCheck` and `Capabilities` (max object size, rate limits, concurrency, transfer caps, whether API calls count as activity, documented inactivity window). Every object name is validated: lowercase `[a-z0-9._-]`, no separators.

`providertest.Run` is the conformance suite that every adapter must pass. `mem` and `localdir` pass it today. `localdir` writes to a temp file, fsyncs it and renames it into place, so crashes never leave partial objects.

## Placement and capacity

**Phase 1 (current):** each chunk's k+m shards go to k+m different failure domains, in an order rotated by the chunk id. The remaining domains are fallbacks if an upload fails (quota full, too large, error). Two accounts at the same provider share one failure domain.

**Phase 2 (*planned*):** capacity-aware placement. Because providers differ in size, usable capacity is computed by water-filling: the largest per-provider load X such that Σ min(capacityᵢ, X) ≥ (k+m)·X. Profiles fix the parity count m (`max-capacity` m=1, `balanced` m=2, `safe` m=3) and the optimizer picks k.

## Metadata (*planned, Phase 2*)

SQLite in WAL mode via a pure-Go driver, stored in the user's config directory (never in the repo). It implements `pipeline.Index`. Shards are uploaded and verified before metadata is committed, and a garbage collector removes orphaned shards. Encrypted snapshots of the metadata go to every provider.

## Performance

`go test -bench BenchmarkWriteRead ./internal/pipeline` measures a full write and read-back with production settings, 4+2, using in-memory providers. On an Apple Silicon laptop: ~270 MB/s for random data and ~340 MB/s for text. Real throughput is bounded by provider APIs, not the pipeline.

## Static binary and CGO

Releases are built with `CGO_ENABLED=0` for Linux, macOS and Windows (amd64 and arm64). Every dependency so far is pure Go. Any exception has to be documented here, with a fallback.

Known risk: MEGA's official SDK is C++. How MEGA is supported without breaking the static binary will be decided in Phase 4 and recorded here.

## Local data locations

| What | Where |
|---|---|
| Config, metadata DB | `os.UserConfigDir()/waha-pool` (macOS: `~/Library/Application Support/waha-pool`) |
| Cache, temp files | `os.UserCacheDir()/waha-pool` |
| Tokens and credentials | OS keyring. Fallback: a file encrypted with the master key, mode `0600` |

Nothing above is stored in the repository.
