# Providers

Each provider section is written from the provider's **current official documentation**, read when the adapter was built. Dates are noted. Waha Pool never hardcodes free-tier sizes: it reads each provider's real quota from its API at runtime. B2 is the exception, because it has no quota API, so you declare B2's capacity yourself.

| Provider | Approx. free tier* | Access Waha Pool asks for | Adapter | Live-verified |
|---|---|---|---|---|
| Google Drive | 15 GB (shared with Gmail, Photos) | `drive.file` (only files Waha Pool creates) | ✓ Phase 3 | not yet |
| Backblaze B2 | 10 GB | application key restricted to one bucket | ✓ Phase 3 | not yet |
| Koofr | 10 GB | application-specific password | ✓ Phase 3 | not yet |
| MEGA | 20 GB | — | planned (Phase 4) | — |
| pCloud | up to 10 GB | — | planned (Phase 4) | — |
| Filen | 10 GB | — | planned (Phase 4) | — |
| Box | 10 GB (small per-file limit) | — | planned (Phase 4) | — |
| OneDrive | 5 GB | app folder | planned (Phase 4) | — |
| Dropbox | 2 GB | app folder | planned (Phase 4) | — |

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

## Per-provider sections still to come (Phase 4)

MEGA, pCloud, Filen, Box, OneDrive and Dropbox get the same structure: credentials, scope, where data goes, limits, quota and activity policy.
