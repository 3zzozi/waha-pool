# Compliance

> Written from each provider's **current official terms and API policies**, read on the dates shown. Terms change: re-read them before relying on this page, and open an issue if something here is out of date.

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

### OneDrive (checked 2026-12-03)

- **[Microsoft Services Agreement](https://www.microsoft.com/en-us/servicesagreement)** (published Jul 30, 2026, effective Sep 30, 2026):
  - You must sign in to OneDrive at least once a year, and to the Microsoft account at least once every 2 years, or they may be closed.
  - Microsoft can't retrieve content after closure.
- **Throttling**: honor 429/503 `Retry-After` ([docs](https://learn.microsoft.com/en-us/graph/throttling)).
- **Least privilege**: `Files.ReadWrite.AppFolder`.

### Dropbox (checked 2026-12-03)

- **[Terms](https://www.dropbox.com/terms)** (effective Jan 7, 2025):
  - Basic accounts not accessed for 12 consecutive months may be terminated.
  - The [2026 terms](https://www.dropbox.com/terms2026), effective Jan 1, 2027, change this to 6 months, raise the minimum age to 18, and may terminate "all associated accounts" sharing an email.
- **[Acceptable Use Policy](https://www.dropbox.com/acceptable_use)** forbids:
  - accessing the services "by any means other than our publicly supported interfaces". Waha Pool uses the public API.
  - using the services "to back up, or as infrastructure for, your own cloud services". Waha Pool keeps **your own** encrypted files in **your own** app folder for your own use. It is not a service offered to others. *Not legal advice: judge this yourself.*
  - circumventing storage space limits.
- **Developer guide**: an app in development status works for its owner without review, for up to 500 linked users.

### pCloud (checked 2026-12-03)

- **[Terms and Conditions](https://www.pcloud.com/terms_and_conditions.html)** (revised Apr 4, 2024):
  - "Registering more than one pCloud account on your behalf will be treated as an abuse." Waha Pool's multi-account warning applies.
  - Automated methods may not send more requests than a human could produce in a browser. Waha Pool limits pCloud to about 2 requests per second.
  - Free accounts inactive for 12 months are permanently deleted.
  - Circumventing storage limits is prohibited.

### Box (checked 2026-12-03)

- **[Terms of Service](https://www.box.com/legal/termsofservice)** (effective Aug 17, 2026):
  - "Each user must have a separate account."
  - Section 10(d) prohibits using "any automated process or service (such as a bot, a spider…)" to access the Services. Box also runs a public developer platform and API for user-authorized apps, which is what Waha Pool uses. *Not legal advice.*
- **Rate limits** ([docs](https://developer.box.com/guides/api-calls/permissions-and-errors/rate-limits/)): 1,000 requests and 240 uploads per minute per user.

### MEGA (unverified, checked 2026-12-03)

- MEGA's site (mega.io) could not be fetched automatically, so its terms, free storage and transfer quota are **not verified**. Read [mega.io/terms](https://mega.io/terms) yourself.
- **MEGAcmd** ([GitHub](https://github.com/meganz/MEGAcmd)) is MEGA's official, BSD-licensed tool. Its interactive shell binaries are GPL. Waha Pool only runs MEGAcmd's commands as separate programs and doesn't link or ship any MEGAcmd code.

### Filen (checked 2026-12-03) — experimental

- **[Terms](https://filen.io/terms)** (last updated Dec 3, 2023):
  - Users must not access the service "through automated or non-human means, whether through a bot, script or otherwise".
  - "any automated use of the system, such as using scripts" is prohibited.
  - Free accounts must log in at least once every 3 months or their data is deleted.
- Filen also offers official SDKs and documents a public API for building apps ([docs](https://docs.filen.io/)). Because of this conflict, Waha Pool's Filen support is opt-in, experimental, off by default and compiled only with `-tags filen`. It shows this warning before it can be enabled.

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
| github.com/inconshreveable/mousetrap | Windows "started from Explorer" check (via cobra) | Apache-2.0 | yes | 2026-12-04 |
| golang.org/x/net | WebDAV server | BSD-3-Clause | yes | 2026-12-04 |
| golang.org/x/term | hidden passphrase input | BSD-3-Clause | yes | 2026-12-04 |
| go.yaml.in/yaml/v3 | config file | MIT and Apache-2.0 (with NOTICE) | yes | 2026-12-04 |
| modernc.org/sqlite | metadata database (pure Go, no CGO) | BSD-3-Clause | yes | 2026-12-03 |
| modernc.org/libc, mathutil, memory | runtime for modernc.org/sqlite | BSD-3-Clause (libc also carries Go, musl and other notices) | yes | 2026-12-03 |
| github.com/dustin/go-humanize | dependency of modernc.org/sqlite | MIT | yes | 2026-12-03 |
| github.com/google/uuid | dependency of modernc.org/libc | BSD-3-Clause | yes | 2026-12-03 |
| github.com/mattn/go-isatty | dependency of modernc.org/libc | MIT | yes | 2026-12-03 |
| github.com/ncruces/go-strftime | dependency of modernc.org/libc | MIT | yes | 2026-12-03 |
| github.com/remyoudompheng/bigfft | dependency of modernc.org/mathutil | BSD-3-Clause | yes | 2026-12-03 |
| Go standard library | runtime | BSD-3-Clause | yes | 2026-12-04 |

Only in the experimental `-tags filen` build (not in release binaries):

| Module | Used for | License | Compatible | Checked |
|---|---|---|---|---|
| github.com/FilenCloudDienste/filen-sdk-go | Filen SDK | MIT | yes | 2026-12-03 |
| github.com/rclone/rclone (pinned ≥ v1.76.0 to fix GO-2026-6463 / GO-2026-4964) | dependency of the Filen SDK | MIT | yes | 2026-12-03 |
| (plus ~30 transitive modules: prometheus, gopsutil, logrus, …) | dependencies of the above | MIT / Apache-2.0 / BSD | yes | 2026-12-03 |

MEGA support runs the separately installed MEGAcmd tool and links none of its code.

Test-only (not in the binary):

| Module | Used for | License | Notes |
|---|---|---|---|
| pgregory.net/rapid | property-based tests | MPL-2.0 | Only linked into test binaries, never distributed. Compatible with Apache-2.0 for this use. |

List the modules actually linked into a build with `go version -m <binary>`.

**Shipping the license texts.** MIT, BSD and Apache-2.0 all require their copyright and license text to travel with binary copies. `scripts/third-party-licenses.sh` writes [THIRD_PARTY_LICENSES.md](../THIRD_PARTY_LICENSES.md) from the modules actually linked into the Linux, macOS and Windows builds, including NOTICE files. Every release archive includes it, and CI fails if it is out of date. The dashboard's HTML, CSS, JavaScript and icon are original to this project; there are no bundled web libraries or fonts.

## Data handling

- Waha Pool runs only on your computer. It has no server, no telemetry, no analytics and no crash reporting. The only network traffic goes to the providers you connect, plus the webhook or SMTP server you configure for alerts.
- Providers receive only encrypted shards with random-looking names, and a few encrypted control objects (key envelope, metadata snapshots, heartbeat).
- Credentials (OAuth tokens, app passwords, API keys) stay in your OS keyring, or in an encrypted file next to the config when no keyring exists. They are never written to logs, the config file, the database or the dashboard.
