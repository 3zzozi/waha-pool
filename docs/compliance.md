# Compliance

> Skeleton (Phase 0). Filled in per provider in Phases 3–4 and completed in Phase 7, from each provider's **current official terms and API policies**, fetched at writing time and dated.

**This is not legal advice.** You are responsible for making sure your use of each provider complies with that provider's terms. Waha Pool's maintainers can't guarantee that any provider permits your particular use.

## Project rules

- Official APIs and SDKs only. No scraping, no unofficial endpoints.
- One account per provider is the default and documented setup. A second account at the same provider needs an explicit, typed acknowledgment that the provider's terms may prohibit it, that accounts can be suspended, and that data on a suspended account may be lost. The acknowledgment is recorded in the config.
- Per-provider rate limits are kept below documented limits, and daily upload limits, transfer quotas and per-file size limits are respected.
- Keepalive is minimal, real activity: a token refresh, a quota read, a folder listing, and a monthly scrub with a tiny heartbeat object. There is no fake traffic and no attempt to imitate a human.

## Per-provider summary (template)

| Provider | Terms / API policy links | Rules that matter to this tool | Date checked |
|---|---|---|---|
| … | … | … | … |

## Dependency licenses

Project license: Apache-2.0. Each dependency and provider SDK is listed here with its license and compatibility.

Modules linked into the `waha` binary:

| Module | Used for | License | Compatible | Checked |
|---|---|---|---|---|
| github.com/spf13/cobra | CLI | Apache-2.0 | yes | 2026-12-03 |
| github.com/spf13/pflag | CLI flags | BSD-3-Clause | yes | 2026-12-03 |
| github.com/klauspost/compress | zstd | BSD-3-Clause (and Apache-2.0/MIT for vendored parts) | yes | 2026-12-03 |
| github.com/klauspost/reedsolomon | erasure coding | MIT | yes | 2026-12-03 |
| github.com/klauspost/cpuid/v2 | CPU feature detection for the above | MIT | yes | 2026-12-03 |
| github.com/restic/chunker | content-defined chunking | BSD-2-Clause | yes | 2026-12-03 |
| golang.org/x/crypto | Argon2id, XChaCha20-Poly1305, ChaCha20 | BSD-3-Clause | yes | 2026-12-03 |
| golang.org/x/sync | errgroup | BSD-3-Clause | yes | 2026-12-03 |
| golang.org/x/sys | free-disk-space syscalls | BSD-3-Clause | yes | 2026-12-03 |
| golang.org/x/text | Unicode NFC for passphrases | BSD-3-Clause | yes | 2026-12-03 |
| golang.org/x/time | token-bucket rate limiter | BSD-3-Clause | yes | 2026-12-03 |
| modernc.org/sqlite | metadata database (pure Go, no CGO) | BSD-3-Clause | yes | 2026-12-03 |
| modernc.org/libc, mathutil, memory | runtime for modernc.org/sqlite | BSD-3-Clause | yes | 2026-12-03 |
| github.com/dustin/go-humanize | dependency of modernc.org/sqlite | MIT | yes | 2026-12-03 |
| github.com/google/uuid | dependency of modernc.org/libc | BSD-3-Clause | yes | 2026-12-03 |
| github.com/mattn/go-isatty | dependency of modernc.org/libc | MIT | yes | 2026-12-03 |
| github.com/ncruces/go-strftime | dependency of modernc.org/libc | MIT | yes | 2026-12-03 |
| github.com/remyoudompheng/bigfft | dependency of modernc.org/mathutil | BSD-3-Clause | yes | 2026-12-03 |

Test-only (not in the binary):

| Module | Used for | License | Notes |
|---|---|---|---|
| pgregory.net/rapid | property-based tests | MPL-2.0 | Only linked into test binaries, never distributed. Compatible with Apache-2.0 for this use. |

List the modules actually linked into a build with `go version -m <binary>`.
