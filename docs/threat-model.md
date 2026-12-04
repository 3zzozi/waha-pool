# Threat model

> Current as of Phase 7. Report gaps privately (see [SECURITY.md](../SECURITY.md)).

## Assets

1. The contents and names of your files, and the folder structure.
2. The master key, your passphrase and your recovery key.
3. Provider credentials: OAuth tokens, app passwords, API keys.
4. Availability: being able to read your data back.

## Adversaries and defenses

| Adversary | Can | Defense |
|---|---|---|
| A storage provider, or anyone who breaches it | Read, change, delete or withhold anything stored there | Encryption on your machine (XChaCha20-Poly1305) before upload. Random-looking shard names, so file names and folders never leave your machine. Chunk IDs are keyed hashes, so a provider can't test whether you store a known file. Every shard and chunk is checksummed and authenticated on read. Reed-Solomon parity across distinct providers. |
| Several providers at once (up to the profile's parity count) | Delete or corrupt data | Erasure coding with each shard on a different failure domain; monthly scrubs; automatic repair. |
| A provider that rolls back or swaps objects | Serve old or other shards | Shards carry the chunk digest and are authenticated against the chunk key. Metadata snapshots are encrypted, bound to the pool ID, and numbered; recovery uses the newest valid one. |
| Network attacker | Watch or tamper with traffic | TLS to each provider's official endpoint, with Go's default certificate checks. Content is encrypted anyway. |
| A malicious web page in your browser | Send requests to `127.0.0.1` | The API, dashboard and WebDAV listen on loopback only and reject unexpected `Host` headers (DNS rebinding). The dashboard needs a one-time sign-in link, then an `HttpOnly`, `SameSite=Strict` cookie plus a CSRF token on every change. Strict Content-Security-Policy, no inline script, `frame-ancestors 'none'`. Browser sessions can't reach the endpoints that read or write local files. OAuth callbacks use PKCE and a random `state`. |
| Another local user on a shared computer | Read files in your home folder, connect to loopback ports | Secrets live in the OS keyring, or in an encrypted file with mode 0600. The config, database and runtime file are 0600. The API needs a bearer token or a session; WebDAV needs a random per-start password. |
| Logs, bug reports and screenshots | Expose secrets | Secrets never go into errors on purpose. As a safety net, errors are redacted (`internal/redact`) before they reach logs, the database, alerts, the API or the dashboard. Recovery keys print only once, then the terminal is cleared. The SMTP password is write-only in the dashboard. |
| A contributor's mistake | Publish secrets in git | No credentials in the repo by design. `.gitignore`, a gitleaks pre-commit hook, and CI scans of the full history. |
| A compromised dependency or release | Run malicious code | Few dependencies, pinned by `go.sum`; `govulncheck` and Dependabot in CI; GitHub Actions pinned by commit SHA; releases built by CI with `-trimpath` and published as drafts for human review, with checksums. |

## Secrets at rest on your computer

| Secret | Where |
|---|---|
| Master key (for unattended unlock) | OS keyring entry `waha-pool/<pool>/pool/master-key`. Without a keyring, the daemon stays locked until you unlock it, or reads the passphrase from `WAHA_PASSPHRASE_FILE`. |
| Provider tokens and keys | OS keyring, or the encrypted fallback file (XChaCha20-Poly1305, key derived from the master key). |
| Passphrase | Never stored. |
| Recovery key | Never stored. Shown once. |

## Key changes

- **Change the passphrase:** `waha key passphrase`, or Settings → Security in the dashboard. You need the current passphrase or the recovery key.
- **New recovery key:** `waha key recovery`, or the dashboard. The old key stops working.

Both are instant. The master key and the data don't change; only the small key envelope on each provider is rewritten. If a provider is unreachable at that moment, its copy keeps the **old** envelope, so the old secret still unlocks the pool through that provider until it is updated. The change result lists those providers, and the daily light check rewrites stale copies as soon as they're reachable. Recovery tries every distinct envelope copy, so a stale copy never blocks the new secret.

**Not implemented: rotating the master key itself.** That means re-encrypting every chunk. If you think the master key leaked (for example, malware ran on your unlocked computer), create a new pool with a new passphrase and copy your files into it, then remove the old pool's data from the providers.

## Out of scope

- Malware or an attacker controlling your unlocked computer. They can read files before encryption and capture your passphrase.
- Account suspension by a provider. Redundancy lessens its impact; nothing prevents it.
- Traffic analysis: providers can see shard sizes, counts and access times, and so roughly how much you store and when.
- Losing both your passphrase and your recovery key. The data is then unrecoverable by design.
- Bugs in the providers' own services.
