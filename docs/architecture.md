# Architecture

> Updated through Phase 7. Anything marked *planned* is not implemented yet.

## Overview

One Go binary, `waha`, provides the CLI, the background daemon, the WebDAV server and the web dashboard. Every action goes through a single service layer (`internal/service`). The CLI, the daemon's local API and the dashboard are thin front ends over it, so each action has exactly one code path.

| Package | Role | Status |
|---|---|---|
| `internal/keys` | Master key, Argon2id passphrase wrapping, recovery key, HKDF subkeys | Phase 1 ✓ |
| `internal/compress` | Adaptive per-chunk zstd | Phase 1 ✓ |
| `internal/chunk` | Sealed-chunk format: header + XChaCha20-Poly1305 | Phase 1 ✓ |
| `internal/chunker` | Content-defined chunking (Rabin, secret polynomial) | Phase 1 ✓ |
| `internal/erasure` | Reed-Solomon shards with self-describing headers | Phase 1 ✓ |
| `internal/providers` | Adapter interface, conformance suite, `mem` and `localdir` providers | Phase 1 ✓ |
| `internal/pipeline` | Write and read paths, packing, dedup, verification, layout upload | Phase 1–2 ✓ |
| `internal/store` | SQLite metadata (WAL), implements `pipeline.Index` | Phase 2 ✓ |
| `internal/placement` | Capacity math (water-filling), profile → k, greedy placement | Phase 2 ✓ |
| `internal/health` | Provider states with hysteresis | Phase 2 ✓ |
| `internal/providers/resilient` | Retries, backoff with jitter, Retry-After, rate limit, concurrency cap | Phase 2 ✓ |
| `internal/providers/faulty` | Fault-injecting provider for chaos tests | Phase 2 ✓ |
| `internal/snapshot` | Encrypted metadata snapshot format, control-object names | Phase 2 ✓ |
| `internal/flock` | One writer process per pool | Phase 2 ✓ |
| `internal/engine` | Runs a pool: files, repair, GC, snapshots, recovery, status | Phase 2 ✓ |
| `internal/providers/{gdrive,b2,koofr}` | Real adapters (REST, no SDKs) | Phase 3 ✓ |
| `internal/providers/{onedrive,dropbox,pcloud,box}` | Real adapters (REST, no SDKs) | Phase 4 ✓ |
| `internal/providers/mega` | MEGA through the user's MEGAcmd install (subprocess) | Phase 4 ✓ |
| `internal/providers/filen` | Experimental, official SDK, only with `-tags filen` | Phase 4 ✓ |
| `internal/providers/httpx` | Shared HTTP client, error mapping, Retry-After, secret redaction | Phase 3 ✓ |
| `internal/oauth`, `internal/browser` | Loopback OAuth with PKCE and state; opening the browser | Phase 3 ✓ |
| `internal/secrets` | OS keyring with an encrypted-file fallback | Phase 3 ✓ |
| `internal/daemon` | Scheduler: light checks, scrubs, repair, GC, snapshots, rebalance, alert rules | Phase 5 ✓ |
| `internal/alert` | Alert dedup and reminders; desktop, webhook and SMTP notifiers | Phase 5 ✓ |
| `internal/svcinstall` | systemd user unit, LaunchAgent and Windows scheduled task | Phase 5 ✓ |
| `internal/config`, `internal/registry` | Config file (YAML, 0600), provider catalog and connect logic | Phase 6 ✓ |
| `internal/service` | The one service layer: setup, recovery, unlock, files, providers, settings, status | Phase 6 ✓ |
| `internal/api` | Local HTTP API (loopback only) for the CLI and the dashboard | Phase 6 ✓ |
| `internal/webdav` | WebDAV server on 127.0.0.1 with a random password | Phase 6 ✓ |
| `internal/i18n` | English and Arabic strings, shared by the CLI and the dashboard | Phase 6 ✓ |
| `internal/ui` | Built-in web dashboard (embedded HTML, CSS and vanilla JS) | Phase 6 ✓ |
| `cmd/waha` | The CLI; talks to the running daemon, or runs the service in-process | Phase 6 ✓ |
| `internal/redact` | Removes credential-like text from errors before logs, the database, alerts and the API | Phase 7 ✓ |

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

**Rotation:** `waha key passphrase` and `waha key recovery` (or Settings → Security in the dashboard) rewrap the master key with `Envelope.ChangePassphrase` / `RotateRecoveryKey`. That is instant and touches no data: `Engine.RewrapKeys` saves the new envelope in the database, then rewrites `waha-envelope.v1` on every provider. Providers that were unreachable are reported and caught up by the next light check; recovery tries every distinct envelope copy. Rotating the master key itself (re-encrypting every chunk) is *not implemented*; see [threat-model.md](threat-model.md#key-changes).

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

## Provider adapters

Each adapter talks to the provider's official REST API with `net/http`. That keeps the binary small and pure Go. The facts each adapter relies on (endpoints, scopes, limits) were taken from official docs and are dated in [providers.md](providers.md). Common behavior:
- **Errors** are mapped to the shared sentinel errors (`ErrNotFound`, `ErrQuotaExceeded`, `ErrUnauthorized`, `RateLimitError` with `Retry-After`, `ErrUnavailable`). The resilient wrapper and the health tracker then treat every provider the same way.
- **Uploads** are buffered (shards are a few MiB), so they can be checksummed and retried. Drive uses a resumable session above 5 MB. B2 sends a SHA-1 that B2 verifies.
- **Idempotency:** Put replaces an existing object. Drive updates the file in place. B2 uploads a new version and deletes the old ones. Koofr uses overwrite=true and autorename=false.
- **Eventual consistency:** Drive allows duplicate names, so the adapter keeps a name→id index, serializes folder creation, and removes stale duplicates (keeping the newest) when it loads the index.
- **Secrets** (OAuth refresh tokens, B2 keys, Koofr app passwords) are stored with `internal/secrets`: the OS keyring, or an XChaCha20-Poly1305-encrypted file (mode 0600) keyed from the master key. Error messages pass through a redactor that removes anything that looks like a token, key or password.

## Placement and capacity

Each chunk's k+m shards go to k+m different **failure domains**. Two accounts at the same provider count as one domain.

**Capacity math** (`internal/placement`). Providers differ in size, so usable capacity is computed by water-filling: X is the largest number of stripes with Σ min(capacityᵢ, X) ≥ (k+m)·X, and the data that fits is k·X. Profiles fix the parity count m: `max-capacity` m=1, `balanced` m=2 (default), `safe` m=3. The engine then picks the k (up to 8) that maximizes usable space for the current providers. With too few providers it lowers m and says so. Each provider keeps a safety reserve (2% of its total, at least 64 MiB, at most 1 GiB), because some quotas are shared with mail or photos. A test pins the README's numbers: with the nine free tiers (92 GB raw), usable space is ~72, ~57 and ~45 GB for the three profiles.

**Placement.** `placement.Greedy` puts each chunk's shards on the domains with the most free space. That is what reaches the water-filling bound. Near-equal domains are spread by a hash of the chunk id. Read-only, dead and draining providers get no new shards. After an upload failure, a provider is skipped for 10 minutes. If a shard upload fails, the next domain is tried. If no spare domain is left, the same provider is retried a few times, which covers eventually consistent services where a fresh object isn't visible yet. If the write still can't be placed, the engine re-plans the layout without the failing providers (k shrinks, m stays) and retries the batch, reusing every chunk that was already stored.

## Metadata

SQLite in WAL mode via the pure-Go `modernc.org/sqlite` driver, at `os.UserConfigDir()/waha-pool/meta.db` (never in the repo). Tables: `files`, `extents`, `chunks` (with layout k, m and generation), `shards`, `small_files`, `providers` (health and quota), `health_events`, `repair_queue`, `pending_deletes` and `meta`. Migrations are versioned and append-only. A lock file stops two processes from writing the same pool.

**Atomic writes.** Shards are uploaded and verified, then the chunk is recorded, and only after the whole batch succeeds are the files committed in one transaction. A crash at any point leaves either the old state or the new one. Files reference chunks through a foreign key without cascade, so a chunk that a file uses can never be deleted.

## Reliability

- **Retries** (`providers/resilient`). Every provider call goes through a token-bucket rate limiter and a concurrency cap, both taken from the adapter's documented limits. Transient errors (503, timeouts, network errors, 429) are retried with exponential backoff and full jitter. A `Retry-After` is honored up to 15 minutes. Permanent errors (not found, quota, auth, too large) are not retried.
- **Health** (`internal/health`). Each provider is `healthy`, `degraded`, `read-only` or `dead`. Two failures in a row make it degraded. Only 72 hours of continuous failure (at least 6 failed calls with no success in between) make it dead, so short outages never trigger a full rebuild. Two successes in a row bring it back. Read-only is set when the provider is full and cleared when a quota reading shows free space again. Every call updates the tracker, and state changes are written to `health_events`.
- **Reads** go to healthy providers first, fetch data shards before parity, and skip dead providers.

## Repair, rebalancing and garbage collection

- **Repair queue.** Missing or corrupt shards found by reads or scrubs are queued automatically. When a provider becomes dead, or is being removed, all of its shards are queued. `Engine.Repair` fetches the chunk and rebuilds each bad shard from the others, in place or on a free failure domain. If no free domain is left (providers were lost for good), the chunk is **re-encoded** with the current layout under a new shard-name generation. The new layout replaces the old one in a single transaction. Failed repairs back off exponentially.
- **Adding a provider.** `AddProvider` connects it, writes the control objects and includes it in placement. `Rebalance` then moves shards, copied as-is and verified, from the providers that are fullest relative to their size to the emptiest. It never puts two shards of one chunk in the same domain and never overshoots.
- **Removing a provider.** `RemoveProvider` marks it draining and queues its shards. `Repair` moves them. `FinishRemoval` deletes Waha's leftover objects from the account and forgets it. This also works for an account that is already gone.
- **Scrub.** `Engine.Scrub` downloads and fully verifies a sample of chunks and queues any damage. The monthly schedule is part of Phase 5.
- **GC.** `Engine.GC` removes chunks that no file references, deletes queued shard objects, and deletes unrecorded shard objects left behind by crashes. Anything newer than the grace period (6 hours) is left alone, so in-progress writes are safe. Control objects are never touched.

## Snapshots and recovery

Every provider holds three small **control objects**: the key envelope (`waha-envelope.v1`, which holds no plaintext secret), the provider's identity in the pool (`waha-identity.v1`), and the newest three **metadata snapshots** (`waha-snapshot-<seq>.v1`). A snapshot is a `VACUUM INTO` copy of the database, compressed with zstd and encrypted with XChaCha20-Poly1305 under the metadata subkey. The pool id and header are bound in as associated data. A snapshot is uploaded after every write batch and delete.

`engine.Recover` works on a fresh machine with only the passphrase (or recovery key) and the provider accounts:
1. Read the envelope from any provider and unlock it.
2. Map each configured account to its pool id through its identity object, even if it was added under a different name.
3. Restore the newest snapshot that decrypts.
4. Open the pool. Providers that the pool knew about but that aren't configured are reported. `RemoveProvider` plus `Repair` rebuild their data elsewhere.

**What recovery guarantees:** every file is readable as long as no more than m of the providers holding its data are missing. Shards are spread over k+m of the providers, which is often fewer than all of them. So the honest statement is "all but any m providers", not "any k providers". Files written after the last snapshot are not in the restored metadata. Their shards are cleaned up by GC. A snapshot is taken after every write, so this window is small.

## Daemon, health checks and keepalive

`waha daemon` (`internal/daemon`) runs these jobs one at a time, with each interval randomly shifted by ±10%:

| Job | Default interval | What it does |
|---|---|---|
| `light-check:<provider>` | daily | Refreshes the token through an authorized call, reads the quota and lists the app folder. This is the **keepalive**: minimal, real activity. |
| `scrub:<provider>` | monthly | Downloads and verifies a random sample of that provider's shards (2%, at least 20) and queues damage for repair. It then writes, reads back and deletes a 32-byte heartbeat object, and runs repair. |
| `repair` | 15 min | Works through the repair queue. |
| `gc` | daily | Garbage collection (respects the 6-hour grace period). |
| `snapshot` | daily | Encrypted metadata snapshot. A snapshot is also taken after every write. |
| `rebalance` | weekly | Evens out load across providers (at most 500 shard moves). |
| `alerts` | 15 min | Evaluates the alert rules. Also runs after every job. |

- **Catch-up.** Each job's next run time is stored in the database. If the machine was off, every overdue job runs **once** at startup, oldest first. New jobs are spread over their first hour instead of all running at once.
- **Shutdown.** SIGINT or SIGTERM cancels the running job, which stays due for the next start.
- **Failures.** A failed job retries within about an hour, never in a tight loop.

**Honesty about keepalive.** The daemon never generates fake traffic and never tries to look like a human. Whether API calls count as account activity is documented for few providers, so the alert rules handle the rest:

**Alert rules** (`daemon.Rules`). Each alert has a stable key, is stored once, is repeated while unresolved (critical daily, warning every 3 days, info weekly), and resolves itself when the condition clears:
- `auth:<id>` (critical): the token expired or was revoked. Reconnect.
- `failing:<id>` (warning): two or more consecutive failures (provider state is degraded).
- `dead:<id>` (critical): the provider has been failing for days, and its data is being rebuilt elsewhere.
- `quota:<id>` (warning): 90% full.
- `login:<id>` (info, then warning in the last 7 days): for providers whose inactivity rules may only count interactive logins (Google, OneDrive, Koofr, pCloud, Dropbox, Filen), sent **30 days before** the documented window ends. The window is counted from the last web login you confirmed (`waha provider confirm-login`) or from when the provider was added.
- `inactive:<id>`: for providers where API activity counts but no call has succeeded for nearly the whole window.
- `data-at-risk` (critical): some chunks currently have fewer than k readable shards.
- `snapshot` (warning): the metadata backup is failing.
- `redundancy` (warning): too few providers for the chosen profile.

**Notifiers** (`internal/alert`):
- **Desktop notifications** use osascript, PowerShell or notify-send. The text goes through environment variables, never into a script.
- **Webhooks** must be https, or http to localhost. They receive JSON with no secrets.
- **SMTP** uses implicit TLS on port 465 or requires STARTTLS. It refuses to send the password in plaintext except to localhost. CR and LF are stripped from headers.

**Running as a service** (`internal/svcinstall`, reference files in `deploy/`): a systemd user unit, a macOS LaunchAgent, or a Windows scheduled task at logon. All need no admin rights and restart on failure.

**Unattended unlock.** The daemon needs the pool key without you typing a passphrase. Setup stores the master key in the OS keyring (macOS Keychain, Windows Credential Manager, Secret Service on Linux), which is protected by your login. On systems without a keyring, set `WAHA_PASSPHRASE_FILE` to a file readable only by you. Otherwise the daemon starts locked, and `waha unlock` or the dashboard unlocks it.

## Local API and dashboard

`waha daemon` (and `waha ui` when no daemon runs) serves one HTTP API on **127.0.0.1 only**; it refuses to listen on any other address. The CLI and the dashboard are both clients of it, so every action has one code path (`internal/service`).

- **Host check.** Requests whose `Host` header isn't `127.0.0.1`, `localhost` or `[::1]` with the right port are refused, which blocks DNS-rebinding attacks.
- **CLI auth.** A random bearer token in the runtime file (`daemon.json`, mode 0600, in the config dir). Only the CLI can use `/api/v1/local/*`, the endpoints that read or write files on your disk.
- **Browser auth.** `waha ui` prints and opens a one-time sign-in link (valid 2 minutes). It sets an `HttpOnly`, `SameSite=Strict` session cookie. Every state-changing request must also carry the session's CSRF token (`X-CSRF-Token`), which the page reads from a `<meta>` tag.
- **Headers.** A strict Content-Security-Policy (`default-src 'none'; script-src 'self'; style-src 'self'`, no inline scripts or styles, `frame-ancestors 'none'`), `nosniff`, `no-referrer`, `X-Frame-Options: DENY`, `no-store`.

The **dashboard** (`internal/ui`) is one HTML shell plus `app.js` and `app.css`, embedded with `go:embed`. There is no Node, no build step, no CDN and no third-party script. The script builds the page with DOM calls and `textContent` only; it never parses HTML from strings (a test enforces this). Views:
- **Setup wizard:** passphrase → recovery key (shown once) → providers (with step-by-step guides) → redundancy choice with live capacity → done. Also *recover an existing pool*.
- **Overview:** raw vs usable capacity, savings, profile, repairs, last backup, alerts with plain-language explanations, provider cards.
- **Providers:** state, quota, bytes stored, last success, next scrub, activity policy; reconnect, confirm web login, remove (drains data elsewhere first).
- **Files:** browse, search, upload (button or drag and drop), download, rename, new folder, delete.
- **Activity:** alerts (including resolved), the schedule, recent health events, run a scrub or repair now.
- **Settings:** redundancy profile, compression, schedule, notifications (the SMTP password is write-only), language.

**Languages.** English and Arabic. Arabic switches the page to right-to-left; the CSS uses logical properties (`margin-inline-start`, etc.), so one stylesheet serves both directions. Sizes are wrapped in Unicode isolates so "2.9 GiB" reads correctly inside Arabic text. A test checks that every string the script uses exists in both languages.

**Manual preview for contributors:** `WAHA_UI_PREVIEW_DIR=/some/empty/dir go test ./internal/ui -run TestPreview -timeout 0 -v` runs the dashboard on a throwaway pool with secrets in memory (nothing touches your keyring) and prints a sign-in link.

## WebDAV

`waha serve webdav` (also started by the daemon) mounts the pool as a network drive at `http://127.0.0.1:<port>/`, user `waha` and a random password printed at start. It listens on loopback only, checks the `Host` header and discards OS junk files (`.DS_Store`, `._*`, `Thumbs.db`, `desktop.ini`). Writes are buffered to a private temp file, then stored through the normal pipeline when the file is closed.

## Status

`Engine.Status` reports:
- **raw capacity**: what the accounts say, including space used by other things;
- **usable total and free**: water-filling with the current k+m, after safety reserves, in data bytes before compression;
- **compression and dedup savings measured on the data actually stored**, and an estimate of free space if future data compresses the same way (labeled as an estimate);
- per-provider state, quota, bytes stored by Waha, last error and last success;
- the repair queue length and the time of the last snapshot.

## Performance

`go test -bench BenchmarkWriteRead ./internal/pipeline` measures a full write and read-back with production settings, 4+2, using in-memory providers. On an Apple Silicon laptop: ~270 MB/s for random data and ~340 MB/s for text. Real throughput is bounded by provider APIs, not the pipeline.

## Static binary and CGO

Releases are built with `CGO_ENABLED=0` for Linux, macOS and Windows (amd64 and arm64). Every dependency so far is pure Go. Any exception has to be documented here, with a fallback.

**Exceptions, decided in Phase 4:**
- **MEGA** has no public REST API, and its SDK is C++. Waha Pool runs the user's installed **MEGAcmd** commands as subprocesses instead. Arguments are passed directly, never through a shell. Data goes through private temp files. The `waha` binary stays static, and MEGA works only where MEGAcmd is installed.
- **Filen**'s official Go SDK is pure Go but large. It pulls in parts of rclone and about 30 other modules. It is compiled only with `-tags filen`, so release binaries don't carry it. CI builds, vets and vulnerability-checks that variant separately.

## Local data locations

| What | Where |
|---|---|
| Config, metadata DB | `os.UserConfigDir()/waha-pool` (macOS: `~/Library/Application Support/waha-pool`) |
| Cache, temp files | `os.UserCacheDir()/waha-pool` |
| Tokens and credentials | OS keyring. Fallback: a file encrypted with the master key, mode `0600` |

Nothing above is stored in the repository.
