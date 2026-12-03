# Compliance

> Skeleton (Phase 0). Filled in per provider in Phases 3–4 and completed in Phase 7, from each provider's **current official terms and API policies**, fetched at writing time and dated.

**This is not legal advice.** You are responsible for making sure your use of each provider complies with that provider's terms. Waha Pool's maintainers can't guarantee that any provider permits your particular use.

## Project rules

- Official APIs and SDKs only. No scraping, no unofficial endpoints.
- One account per provider is the default and documented setup. A second account at the same provider needs an explicit, typed acknowledgment that the provider's terms may prohibit it, that accounts can be suspended, and that data on a suspended account may be lost. The acknowledgment is recorded in the config.
- Per-provider rate limits are kept below documented limits, and daily upload limits, transfer quotas and per-file size limits are respected.
- Keepalive is minimal, real activity: a token refresh, a quota read, a folder listing, and a monthly scrub with a tiny heartbeat object. There is no fake traffic and no attempt to imitate a human.

## Per-provider summary

### Google Drive (checked 2026-12-03)

- **[Google APIs Terms of Service](https://developers.google.com/terms)** (last modified Nov 9, 2021):
  - You may not try to circumvent documented API limits. Waha Pool rate-limits itself below them and backs off on 403/429.
  - Developer credentials may not be embedded in open-source projects. Waha Pool ships **no** client ID or secret, and every user creates their own OAuth client.
  - Google may monitor use and suspend access for violations.
  - Section 5(e), on "permanent copies" of content returned from the APIs, is aimed at copies of other people's API content. Waha Pool stores only your own encrypted data in your own Drive. *Not legal advice: review it yourself.*
- **[Google API Services User Data Policy](https://developers.google.com/terms/api-services-user-data-policy)** (updated Feb 15, 2024):
  - Request only the permissions you need. Waha Pool uses `drive.file`, which Google lists as non-sensitive and recommended.
  - Handle data securely. All data is encrypted on your machine before upload.
  - If you publish your OAuth app to production, Google expects a privacy policy URL. For a personal app, a short statement that the app only stores your own encrypted backups in your own Drive is enough.
- **[Google Terms of Service](https://policies.google.com/terms)** (effective Jul 30, 2026): prohibits bypassing Google's systems or protective measures and creating fake accounts. Waha Pool's one-account-per-provider default and its typed-confirmation rule for extra accounts follow from this.
- **[Inactive account policy](https://support.google.com/accounts/answer/12418290):** accounts unused for 2 years may be deleted with their content. Whether third-party API calls count is not documented.
- **[Storage policy](https://support.google.com/googleone/answer/9312312):** over quota, most writes are blocked. After 2 years over quota, content may be removed, with at least 3 months' notice.

### Backblaze B2 (checked 2026-12-03)

- **[Terms of Service](https://www.backblaze.com/company/policy/terms-of-service)** (effective Apr 16, 2026):
  - Use the service only for your own benefit: "anyone other than you" is excluded. Waha Pool is self-hosted, and each person uses their own account.
  - Backblaze may suspend accounts that violate the Terms or the [Acceptable Use Policy](https://www.backblaze.com/company/policy/acceptable-use-policy). Where practicable, it gives notice and an opportunity to cure.
  - Multi-factor authentication is required.
  - No rule on multiple accounts and no inactivity deletion for B2 was found.
- **[Pricing](https://www.backblaze.com/cloud-storage/pricing):** the first 10 GB of storage are free, and egress is free up to 3× stored data. Usage beyond that is billed. **[Caps & Alerts](https://www.backblaze.com/docs/cloud-storage-data-caps-and-alerts)** (updated May 22, 2026) say accounts without caps have unlimited usage. Set caps to stay free.
- **Application keys** ([docs](https://www.backblaze.com/docs/cloud-storage-create-and-manage-app-keys)): restrict the key to one bucket. The key is shown only once.

### Koofr (checked 2026-12-03)

- **[Terms of Service](https://koofr.eu/tos/)** (last updated May 16, 2018):
  - Clause 7(viii) forbids creating "multiple free accounts to circumvent account limits". Waha Pool's default is one account per provider, and extra accounts need a typed acknowledgment of this risk.
  - Clause 7(ix) asks users to stay inside fair-use limits.
  - Section 8: after 2 years without login, Koofr will contact you.
- **[Pricing](https://koofr.eu/pricing/):** the free plan is 10 GB, "free forever".
- **Credentials:** Waha Pool uses an [application-specific password](https://koofr.eu/help/linking-koofr-with-desktops/how-to-generate-an-application-specific-password-in-koofr/), which you can revoke, never your account password.

### MEGA, pCloud, Filen, Box, OneDrive, Dropbox

To be written in Phase 4, with the same checks.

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
| golang.org/x/oauth2 | OAuth 2.0 with PKCE (Google) | BSD-3-Clause | yes | 2026-12-03 |
| github.com/zalando/go-keyring | OS keyring for credentials | MIT | yes | 2026-12-03 |
| github.com/godbus/dbus/v5 | Linux Secret Service (via go-keyring) | BSD-2-Clause | yes | 2026-12-03 |
| github.com/danieljoos/wincred | Windows Credential Manager (via go-keyring) | MIT | yes | 2026-12-03 |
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
