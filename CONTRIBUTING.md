# Contributing to Waha Pool

Thanks for helping. Waha Pool stores other people's data, so correctness and security come before features.

## Setup

1. Install Go (version in `go.mod`) and [gitleaks](https://github.com/gitleaks/gitleaks#installing).
2. Clone the repo and run `scripts/install-hooks.sh` once. It enables the secret-scanning pre-commit hook.
3. Optional: install [golangci-lint](https://golangci-lint.run/) v2.

No Node, npm or CGO is needed. The web dashboard is plain HTML, CSS and a little JavaScript embedded with `go:embed`.

## Before you open a pull request

```bash
go vet ./...
go test ./...
golangci-lint run ./...
scripts/secret-scan.sh
scripts/third-party-licenses.sh --check   # after changing dependencies, run it without --check
```

To try the dashboard without touching your keyring or real pool:

```bash
WAHA_UI_PREVIEW_DIR="$(mktemp -d)" go test ./internal/ui -run TestPreview -timeout 0 -v
```

Fuzz targets live next to the parsers they test. `go test` runs their seed corpus. To fuzz for real, run one target at a time:

```bash
go test -run='^$' -fuzz=FuzzParseHeader -fuzztime=60s ./internal/chunk
go test -run='^$' -fuzz=FuzzOpen -fuzztime=60s ./internal/chunk
go test -run='^$' -fuzz=FuzzParseShardHeader -fuzztime=60s ./internal/erasure
go test -run='^$' -fuzz=FuzzParseRecoveryKey -fuzztime=60s ./internal/keys
go test -run='^$' -fuzz=FuzzOpen -fuzztime=60s ./internal/snapshot
```

New provider adapters must pass the conformance suite in `internal/providers/providertest`, against an `httptest` fake of the provider's API in CI.

### Live tests (optional, never in CI)

To check an adapter against your own real account:

1. Copy `.env.example` to `~/Library/Application Support/waha-pool/live-test.env` (macOS) or `~/.config/waha-pool/live-test.env` (Linux). The file must be **outside** the repository. Fill in only the providers you have, then run `chmod 600` on it.
2. Run `scripts/live-test.sh gdrive` (or `b2`, `koofr`, or no argument for all configured providers).

Live tests use throwaway folders or prefixes and delete them afterwards. The Google test opens your browser once and caches the token next to the env file (`WAHA_LIVE_DIR`). Never paste credentials into issues, pull requests or chats.

All scripts quote their paths and work from directories that contain spaces. Please keep it that way.

## Rules

- **Never commit secrets** (client IDs, client secrets, tokens, keys, recovery keys, real config files) in code, tests, fixtures or commit messages. If you commit one by accident, rotate it with the provider immediately. Removing it from git is not enough.
- **CI must never call real provider APIs.** Provider tests use the in-memory, local-directory or fault-injecting fake providers, or `httptest` servers. Live tests go behind the `live` build tag and read credentials from environment variables only (see `.env.example`).
- **Official APIs and SDKs only.** No scraping, no unofficial endpoints, nothing that evades provider limits or detection.
- **No custom cryptography.** Use `golang.org/x/crypto` and the standard library.
- **Pure Go.** New dependencies must build with `CGO_ENABLED=0`. Check the license (Apache-2.0-compatible) and record new provider SDKs in `docs/compliance.md`.
- User-facing strings in the dashboard go in the translation files (English and Arabic).
- Keep docs in sync with code in the same pull request.

## Releasing (maintainers)

1. Make sure `main` is green in CI and `THIRD_PARTY_LICENSES.md` is current.
2. Tag and push: `git tag -s vX.Y.Z -m vX.Y.Z && git push origin vX.Y.Z`.
3. The `release` workflow runs the tests and the secret scan, then GoReleaser builds static binaries for Linux, macOS and Windows (amd64 and arm64) and uploads them, with `checksums.txt`, to a **draft** release.
4. Download one archive, check its checksum, run `waha version`, and read the generated changelog. Then publish the draft by hand.

To rehearse locally without publishing anything: `goreleaser release --snapshot --clean` (output goes to the ignored `dist/` folder).

## Commit messages

Use short imperative subjects, e.g. `pipeline: add zstd sampling for incompressible chunks`.
