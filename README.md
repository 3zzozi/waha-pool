# Waha Pool

**Multi-cloud storage pooling with redundancy and encryption.**

Waha Pool (واحة, "oasis") combines the storage of several cloud accounts you already have into one storage space. Every file is split into chunks, compressed, encrypted on your machine and erasure-coded across providers, so losing a whole provider loses no data. After a one-time setup, a small background daemon checks provider health, repairs missing pieces and alerts you when something needs your attention.

> **Status: pre-alpha (Phase 6 of 7).** The data pipeline, metadata, repair and recovery work. Adapters exist for Google Drive, Backblaze B2, Koofr, OneDrive, Dropbox, pCloud, Box and MEGA (via MEGAcmd), plus experimental Filen. They are tested against fakes of each API, but not yet against live accounts. The CLI, setup wizard, maintenance daemon, WebDAV and the web dashboard work. Don't store data you care about in it yet. See [Roadmap](#roadmap).

## What it is and isn't

- It **is** a client-side tool. Your data is encrypted before it leaves your computer, and providers only see opaque, encrypted pieces.
- It uses **your own accounts and your own app credentials** with each provider's **official API**. There is no hosted service and no shared API keys.
- It is **not** a way around provider limits. It respects each provider's terms, rate limits, quotas and file-size limits. One account per provider is the documented setup.
- It does **not** promise a capacity number. Real capacity depends on the providers you connect, their current free tiers (which change) and the redundancy you choose. `waha status` reports what the math actually supports.

## How capacity works (raw vs usable)

Redundancy is not free. Waha Pool stores extra **parity** pieces so files can be rebuilt after a provider disappears. Because providers have very different sizes, usable space is computed by the placement optimizer. It is *not* simply "raw × fraction".

Illustrative numbers if all nine supported free tiers are connected (~92 GB raw), **before compression**:

| Profile | Survives losing any… | Approx. usable |
|---|---|---|
| `max-capacity` | 1 provider | ~72 GB |
| `balanced` (default) | 2 providers | ~57 GB |
| `safe` | 3 providers | ~45 GB |

These are examples, not promises. Free tiers vary per account and change over time, and Waha Pool reads each provider's real quota at runtime. Compression and deduplication can raise the effective capacity for compressible data. `waha status` shows the savings measured on your data.

## Providers

Supported, through official APIs and tools only: Google Drive, Backblaze B2, Koofr, OneDrive, Dropbox, pCloud, Box, and MEGA (via MEGA's official MEGAcmd tool). Filen is experimental and off by default because of a conflict in its terms. See [docs/providers.md](docs/providers.md) for setup steps, limits and activity policies, and [docs/compliance.md](docs/compliance.md) for terms.

## Quick start

Prefer a browser? `waha ui` opens the built-in dashboard (English or Arabic) with the same setup wizard, your files, provider health and settings. It runs on 127.0.0.1 only.

```bash
waha init                      # one-time setup wizard (or: waha ui)
waha put ~/Documents --to /docs
waha status                    # honest raw vs usable capacity, health, alerts
waha get /docs ~/Restore/
waha serve webdav              # mount the pool as a drive (127.0.0.1 only)
```

Other commands: `ls`, `rm`, `mv`, `mkdir`, `scrub`, `repair`, `doctor`, `add`, `rm-provider`, `provider confirm-login`, `key passphrase|recovery`, `recover`, `unlock`, `daemon`, `ui`, `service install|uninstall`. Add `--json` for scripts.

## Building

Only the Go toolchain is needed (see `go.mod` for the version). No CGO, Node or npm.

```bash
go build ./cmd/waha
```

Contributors: please run `scripts/install-hooks.sh` once to enable the secret-scanning pre-commit hook. See [CONTRIBUTING.md](CONTRIBUTING.md).

## Roadmap

0. Repo hygiene, secret scanning, CI ✓
1. Core pipeline: chunking, compression, encryption, erasure coding ✓
2. Metadata, placement, repair, recovery, chaos tests ✓
3. First real adapters: Google Drive, Backblaze B2, Koofr ✓
4. Remaining adapters ✓
5. Health checks, scrub, keepalive, alerts, daemon ✓
6. CLI, setup wizard, WebDAV, built-in web dashboard (English and Arabic) ✓
7. Docs, compliance write-up, hardening, release ← *next*

## Limitations

- Provider free tiers, terms and APIs change. Waha Pool can't guarantee any provider keeps your account or data.
- Keepalive activity is best effort. Some providers may only count interactive logins as activity, and Waha Pool tells you when to log in manually.
- If you lose both your passphrase and your recovery key, your data can't be recovered. Nobody can recover it for you.

## Security

See [SECURITY.md](SECURITY.md) to report a vulnerability, and [docs/threat-model.md](docs/threat-model.md) for what Waha Pool does and doesn't protect against.

## License

[Apache-2.0](LICENSE). Not affiliated with or endorsed by any storage provider. Provider names are trademarks of their owners.
