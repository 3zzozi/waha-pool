# Providers

Each provider section is written from the provider's **current official documentation**, read when the adapter was built. Dates are noted. Waha Pool never hardcodes free-tier sizes: it reads each provider's real quota from its API at runtime. B2 is the exception, because it has no quota API, so you declare B2's capacity yourself.

| Provider | Approx. free tier* | Access Waha Pool asks for | Adapter | Live-verified |
|---|---|---|---|---|
| Google Drive | 15 GB (shared with Gmail, Photos) | `drive.file` (only files Waha Pool creates) | ✓ Phase 3 | not yet |
| Backblaze B2 | 10 GB | application key restricted to one bucket | ✓ Phase 3 | not yet |
| Koofr | 10 GB | application-specific password | ✓ Phase 3 | not yet |
| OneDrive | 5 GB | `Files.ReadWrite.AppFolder` (app folder only) | ✓ Phase 4 | not yet |
| Dropbox | 2 GB | App folder app | ✓ Phase 4 | not yet |
| pCloud | up to 10 GB | your own app (full access; Waha uses one folder) | ✓ Phase 4 | not yet |
| Box | 10 GB (250 MB per file) | your own app (read/write; Waha uses one folder) | ✓ Phase 4 | not yet |
| MEGA | 20 GB | MEGAcmd session (Waha never sees your password) | ✓ Phase 4, via MEGAcmd | not yet |
| Filen | 10 GB (unverified) | SDK session (password used once) | **experimental**, `-tags filen`, off by default | not yet |

\* For orientation only. These change, and your account may differ.

Excluded for now (no solid public API): Proton Drive, Sync.com, Icedrive.

"Live-verified" means the conformance suite has passed against a real account. Run it yourself with `scripts/live-test.sh` (see [CONTRIBUTING.md](../CONTRIBUTING.md)). Every adapter passes the same suite against a local fake of the provider's API in CI.

**Inactivity:** Waha Pool's daemon makes small, real API calls regularly. These are a light daily check and a monthly verification. For most providers, though, it is **not documented whether API calls count as account activity**. Waha Pool reminds you to sign in on the provider's website before its documented inactivity window ends.

---

## Google Drive

*Docs checked 2026-12-03.*

**Create your own app credentials** (about 5 minutes, free):

1. Open the [Google Cloud console](https://console.cloud.google.com/) and create a project, for example "waha-pool".
2. Enable the Drive API: open the [API Library](https://console.cloud.google.com/apis/library/drive.googleapis.com) and click **Enable**.
3. Configure the OAuth consent screen: choose user type **External**, give the app a name, and add your own Google account as a **test user**.
4. Create a client: go to [Clients](https://console.cloud.google.com/auth/clients), click **Create client**, choose **Desktop app**, and click **Create**. Copy the client ID and client secret into `waha init` or the dashboard. For desktop apps Google treats the "secret" as not confidential, but Waha Pool still keeps it in your OS keyring.
5. Waha Pool opens your browser to sign in. Approve access. Waha Pool listens on `127.0.0.1` on a random port, using PKCE and a random `state`.

**Important about refresh tokens.** While your consent screen is in **Testing** status, Google issues refresh tokens that **expire after 7 days** for Drive scopes. You would then need to reconnect every week. To avoid this, set the app's publishing status to **In production**. With the non-sensitive `drive.file` scope, Google's docs say only basic app verification is needed. For a personal, unlisted app, Google shows an "unverified app" warning that you can click through. Other causes of expired tokens include revoking access, not using the token for 6 months, and creating more than 100 refresh tokens for one client. Waha Pool detects all of these and asks you to reconnect.

**Scope.** `https://www.googleapis.com/auth/drive.file` is the least-privilege scope. Waha Pool can only see and change files it created, so it can't read the rest of your Drive.

**Where data goes.** One folder in My Drive, named `waha-pool` by default, with opaque file names. Deleted shards are removed permanently, not moved to the trash, so they don't keep using quota.

**Limits** (Google's numbers):
- 325,000 quota units per user per minute. A download costs 200 units, a list 100, and a write 50. Waha Pool stays far below this: about 8 requests per second and at most 4 at once.
- Errors: 403 `userRateLimitExceeded`/`rateLimitExceeded` and 429 are treated as rate limits, with backoff. 403 `storageQuotaExceeded` makes the provider read-only.
- 750 GB/day upload for Workspace users, and 5 TB per file.
- Uploads up to 5 MB use one multipart request. Larger ones use a resumable session that continues from where it broke off.

**Quota.** Read from `about.storageQuota`. This 15 GB is **shared with Gmail and Google Photos**, so Waha Pool only uses what is actually free, minus a 2% safety reserve. When an account is over quota, Google blocks new uploads. After 2 years over quota, Google may delete content, but it gives at least 3 months' notice.

**Activity policy.** Google may delete accounts inactive for **2 years**. Its listed activities include "Using Google Drive", but the policy does **not** say whether a third-party app's API calls count. **Sign in to Google at least once a year.** Waha Pool reminds you as the window approaches.

---

## Backblaze B2

*Docs checked 2026-12-03. The adapter uses the B2 Native API v4.*

**Create your own app credentials:**

1. [Sign in to Backblaze](https://secure.backblaze.com/user_signin.htm). Backblaze requires multi-factor authentication.
2. Under **B2 Cloud Storage → Buckets**, create a **private** bucket, for example `yourname-waha-pool`.
3. Under **B2 Cloud Storage → Application Keys**, click **Add a New Application Key**. Restrict it to that one bucket, with access **Read and Write**. Don't give it account-wide or `writeKeys` access.
4. Copy the **keyID** and **applicationKey**. Backblaze shows the application key **only once**.
5. Recommended: under **Caps & Alerts**, set daily caps so usage can never cost money. Without caps, Backblaze says usage is unlimited and charges can accrue.

**Capacity is declared by you.** Backblaze has no API to read your storage cap. You tell Waha Pool how much it may use, for example 10 GB, which matches the free storage. Waha Pool won't place more than that. If you set a storage cap in Backblaze, hitting it returns `storage_cap_exceeded`, which makes the provider read-only.

**Where data goes.** Objects go under the prefix `waha-pool/` in your bucket. B2 keeps file versions, so when a shard is replaced, Waha Pool deletes the old versions. Deleting a shard removes every version, so space is really freed.

**Limits** (Backblaze's numbers):
- First 10 GB of storage free.
- Free egress up to 3× your stored data.
- Class A, B and C transactions are listed as free.
- Daily caps reset at 00:00 GMT. Hitting a download or transaction cap pauses that kind of request until the reset.
- Tokens last at most 24 hours. Waha Pool re-authorizes automatically.

**Activity policy.** No inactivity deletion is documented for B2 Cloud Storage.

---

## Koofr

*Docs checked 2026-12-03. Endpoints match Koofr's official Go client, [koofr/go-koofrclient](https://github.com/koofr/go-koofrclient) (MIT).*

**Create your own app credentials:**

1. Sign in at [app.koofr.net](https://app.koofr.net).
2. Click your profile picture, then go to **Preferences → Password → App passwords**. Type a name, for example "waha-pool", and click **Generate**.
3. Give Waha Pool your Koofr email and that **app password**, never your account password. You can revoke an app password at any time without changing your account password.

**Where data goes.** One folder, `/waha-pool`, in your Koofr storage (the primary mount).

**Quota.** Read from the primary mount's `spaceTotal` and `spaceUsed`. Koofr reports these in whole MiB. Waha Pool interprets them as MiB, the way Koofr's own clients do. This is marked as unverified until a live test confirms it.

**Limits.** Koofr documents no API rate limits. Waha Pool uses about 5 requests per second and at most 3 at once. Koofr's terms ask users to stay "inside fair use limits".

**Activity policy.** Koofr's terms say that if you don't log in for **2 years**, Koofr will contact you. It is not documented whether API access counts as logging in. **Log in to Koofr on the web once a year.**

---

## OneDrive

*Docs checked 2026-12-03.*

**Create your own app registration** (free, about 5 minutes):

1. Sign in to the [Microsoft Entra admin center](https://entra.microsoft.com/) → **App registrations** → **New registration**. Microsoft's docs list an Azure account with a directory as a prerequisite. A personal Microsoft account normally gets a "Default Directory" automatically.
2. Name it "waha-pool" and choose **Personal accounts only**.
3. Under **Authentication → Add a platform → Mobile and desktop applications**, add the redirect URI `http://localhost`. Waha Pool uses a random port on it.
4. Copy the **Application (client) ID**. No secret is needed: desktop apps are public clients and use PKCE.

**Scope:** `Files.ReadWrite.AppFolder` plus `offline_access`. Waha Pool can only access `Apps/waha-pool` in your OneDrive, nothing else.

**Uploads and deletes:**
- Uploads up to 10 MiB are a single request. Larger ones use an upload session (320 KiB-multiple fragments sent to a pre-authenticated URL that never receives your token).
- Downloads follow Microsoft's redirect to a pre-authenticated URL, also without your token.
- Deleting tries `permanentDelete` first. If your account doesn't support it, the item goes to the recycle bin, which may count against your quota until emptied.

**Limits:**
- Microsoft throttles with 429 or 503 plus `Retry-After`, and Waha Pool honors it.
- Waha Pool uses about 8 requests per second and at most 4 at once.

**Activity policy.** Microsoft's [Services Agreement](https://www.microsoft.com/en-us/servicesagreement) says you must **sign in to OneDrive at least once a year**, or it may close your OneDrive. The Microsoft account itself must be used every 2 years. API use is not documented to count, so Waha Pool reminds you to sign in on the web.

---

## Dropbox

*Docs checked 2026-12-03.*

**Create your own app:**

1. Go to the [App Console](https://www.dropbox.com/developers/apps) → **Create app** → **Scoped access** → **App folder**, and name it "waha-pool".
2. **Permissions** tab: tick `files.content.write`, `files.content.read` and `files.metadata.read`, then **Submit**.
3. **Settings** tab → OAuth 2 → **Redirect URIs**: add exactly `http://localhost:53682`. Dropbox requires the exact URI. Make sure **Allow public clients (PKCE)** is enabled.
4. Copy the **App key**. No secret is needed with PKCE.

An app in **development** status can be used by its owner without Dropbox review.

**Where data goes.** `Apps/waha-pool` in your Dropbox. The app can't see anything else.

**Limits:**
- 150 MiB per upload request.
- Dropbox publishes no numeric rate limits, but parallel writes can return `too_many_write_operations`. Waha Pool uses at most 2 concurrent requests and honors `Retry-After`.

**Activity policy.** Under Dropbox's [current terms](https://www.dropbox.com/terms) (effective Jan 7, 2025), a Basic account can be closed after **12 months** without access. The [2026 terms](https://www.dropbox.com/terms2026), effective **Jan 1, 2027**, shorten this to **6 months**. Sign in to Dropbox regularly.

---

## pCloud

*Docs checked 2026-12-03.*

**Create your own app:**
1. Create an app in pCloud's [My Apps](https://docs.pcloud.com/my_apps/) (you need a pCloud account) and add a redirect URI. pCloud's docs don't say whether loopback redirects with any port are accepted, so try `http://127.0.0.1`. This is to be confirmed by a live test.
2. Copy the **client ID** and **client secret**.

**How it signs in:**
- pCloud's OAuth has **no PKCE** and returns an access token that **doesn't expire**, with no refresh token.
- Waha Pool still uses a random `state` and keeps the token in your keyring.
- Your account's region (US `api.pcloud.com` or EU `eapi.pcloud.com`) comes from the sign-in redirect. Waha Pool only accepts those two official hosts.

**Where data goes.** The folder `/waha-pool`.

**Limits.** pCloud's [terms](https://www.pcloud.com/terms_and_conditions.html) forbid automated use that sends more requests than a person could in a browser. Waha Pool keeps pCloud to about 2 requests per second.

**Activity policy.** Free accounts inactive for **12 months are permanently deleted**. Sign in at least once a year.

---

## Box

*Docs checked 2026-12-03.*

**Create your own app:**
1. In the [Box Developer Console](https://app.box.com/developers/console), create a **New App** → **Custom App** → **User Authentication (OAuth 2.0)**.
2. Under **OAuth 2.0 Redirect URI**, add `http://127.0.0.1`. Box allows any port on loopback redirect URIs.
3. Under **Application Scopes**, keep **Write all files and folders stored in Box**. Box has no app-folder scope. Waha Pool only ever uses its own `waha-pool` folder.
4. Copy the **client ID** and **client secret**.

**Tokens.** Access tokens last 60 minutes. **Refresh tokens are single-use, rotate on every refresh and expire after 60 days unused.** Waha Pool saves each new one immediately, and its daily health check keeps the token fresh.

**Uploads and deletes.**
- Direct uploads go up to 50 MB.
- The free plan's per-file limit is 250 MB. Shards are much smaller.
- Deleting moves a file to the trash and then empties it from the trash, so the space is really freed.

**Limits:** 1,000 requests and 240 uploads per minute per user. Waha Pool stays well below both.

**Activity policy.** None found in the terms that were read. Box's [terms](https://www.box.com/legal/termsofservice) say "each user must have a separate account".

---

## MEGA (via MEGAcmd)

*MEGAcmd docs checked 2026-12-03. mega.io itself could not be read automatically, so MEGA's terms, free-tier and transfer-quota facts are **unverified**: please read [mega.io/terms](https://mega.io/terms) yourself.*

MEGA has no public REST API, and its official C++ SDK would break Waha Pool's single static binary. Waha Pool therefore drives MEGA's official command-line tool, **MEGAcmd** (BSD license).

**Setup:**
1. Install MEGAcmd from [mega.io/cmd](https://mega.io/cmd) (or [GitHub](https://github.com/meganz/MEGAcmd)). On macOS, the scripts are in `/Applications/MEGAcmd.app/Contents/MacOS`.
2. In a terminal, log in yourself: `mega-login your@email`. **Waha Pool never sees your MEGA password.**
3. Waha Pool reads the session ID from `mega-session`, stores it in your keyring, and uses `mega-login <session>` to resume later.

**How it works.**
- Uploads use a private temp file (outside the repo, mode 0600) and `mega-put`. Old file versions are removed with `mega-deleteversions`, because versions use space.
- Downloads fetch the whole shard with `mega-get` (no ranged reads).
- One transfer at a time, because MEGAcmd runs a single background server.

**Unverified parts.** MEGAcmd's docs don't specify the exact output of `df` or the `ls -l` rows. Waha Pool parses them tolerantly. If it can't read your storage figures, it asks you to declare a capacity. Run the live test to confirm.

**Transfer quota.** Free MEGA accounts limit how much you can download in a period. Waha Pool treats "transfer quota exceeded" as a temporary limit and reads from other providers meanwhile. For reads, it prefers providers without such caps.

---

## Filen (experimental, off by default)

*Docs checked 2026-12-03.*

Filen publishes an [official Go SDK](https://github.com/FilenCloudDienste/filen-sdk-go) (MIT), which its docs call a "work in progress". However, Filen's [terms](https://filen.io/terms) (updated Dec 3, 2023) say not to access the service "through automated or non-human means" and prohibit "any automated use of the system". Because of this conflict, Filen support is:
- **only compiled with `-tags filen`**. The SDK also pulls in a large dependency tree, including parts of rclone, so it's kept out of the default binary.
- **off until you explicitly accept** a warning quoting those terms. Using it may get your account suspended. This is not legal advice.

**How it signs in.** It uses your email and password (plus a 2FA code if enabled) **once**. After that, only the SDK's serialized session (an API key and derived keys) is stored, in your keyring. The password is not kept.

**Activity policy.** Filen's terms say free accounts must **log in at least once every 3 months**, or their data is deleted.
