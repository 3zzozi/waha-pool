# Architecture

> Skeleton (Phase 0). Sections are filled in as each phase lands. Anything marked *planned* is not implemented yet.

## Overview

One Go binary, `waha`, provides the CLI, the background daemon, the WebDAV server and the web dashboard. Every action goes through a single service layer (`internal/service`). The CLI, the daemon's local API and the dashboard are thin front ends over it, so each action has exactly one code path.

## Data pipeline (*planned, Phase 1*)

Write path:

```
file → pack small files → content-defined chunking (≈4–8 MB)
     → keyed hash (dedup) → compress (zstd, adaptive) → encrypt
     → erasure-code (k data + m parity shards) → upload shards to distinct providers
```

The read path is the exact reverse. Any k shards are enough, checksums are verified on every read, and a mismatch falls back to parity.

## Keys (*planned, Phase 1*)

- A random 256-bit **master key**, wrapped twice: once with a key derived from the passphrase (Argon2id) and once with the **recovery key**. The wrapped copies and KDF parameters live in a small **pool manifest** stored on every provider, so recovery needs only the passphrase (or recovery key) and k reachable providers.
- **Chunk ID** = HMAC-SHA256(dedup key, plaintext), so providers can't confirm whether you store a known file.
- **Per-chunk key** = HKDF(master key, chunk ID). Authenticated encryption uses XChaCha20-Poly1305 with random 24-byte nonces.
- **Shard names** are opaque HMACs, stored flat in one app folder per provider.

## Placement and capacity (*planned, Phase 2*)

Each shard of a chunk goes to a different **failure domain**. Two accounts at the same provider count as one domain. Because providers differ in size, the stripe width k+m is usually smaller than the number of providers, and usable capacity is computed by water-filling: the largest per-provider load X such that Σ min(capacityᵢ, X) ≥ (k+m)·X. Profiles fix the parity count m (`max-capacity` m=1, `balanced` m=2, `safe` m=3) and the optimizer picks k.

## Metadata (*planned, Phase 2*)

SQLite in WAL mode via a pure-Go driver, stored in the user's config directory (never in the repo). Writes are atomic: shards are uploaded and verified first, then metadata is committed in one transaction. A garbage collector removes orphaned shards. Encrypted snapshots of the metadata are copied to every provider.

## Static binary and CGO

Releases are built with `CGO_ENABLED=0` for Linux, macOS and Windows (amd64 and arm64). Dependencies must be pure Go. Any exception has to be documented here, with a fallback.

Known risk: MEGA's official SDK is C++. How MEGA is supported without breaking the static binary will be decided in Phase 4 and recorded here.

## Local data locations

| What | Where |
|---|---|
| Config, metadata DB | `os.UserConfigDir()/waha-pool` (macOS: `~/Library/Application Support/waha-pool`) |
| Cache, temp files | `os.UserCacheDir()/waha-pool` |
| Tokens and credentials | OS keyring. Fallback: a file encrypted with the master key, mode `0600` |

Nothing above is stored in the repository.
