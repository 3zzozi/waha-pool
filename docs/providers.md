# Providers

> Skeleton (Phase 0). Each provider's section is written when its adapter is built (Phases 3–4), from the provider's **current official documentation**, read at that time and dated.

Waha Pool never hardcodes free-tier sizes. It reads each provider's real quota from the provider's API at runtime.

| Provider | Approx. free tier* | Scope requested | Adapter status | Live-verified |
|---|---|---|---|---|
| Google Drive | 15 GB (shared with Gmail, Photos) | `drive.file` | planned (Phase 3) | — |
| Backblaze B2 | 10 GB | bucket-restricted application key | planned (Phase 3) | — |
| Koofr | 10 GB | app-specific | planned (Phase 3) | — |
| MEGA | 20 GB | — | planned (Phase 4) | — |
| pCloud | up to 10 GB | — | planned (Phase 4) | — |
| Filen | 10 GB | — | planned (Phase 4) | — |
| Box | 10 GB (small per-file limit) | — | planned (Phase 4) | — |
| OneDrive | 5 GB | app folder | planned (Phase 4) | — |
| Dropbox | 2 GB | app folder | planned (Phase 4) | — |

\* For orientation only. These change, and your account may differ.

Excluded for now (no solid public API): Proton Drive, Sync.com, Icedrive.

## Per-provider sections (template)

For each provider:

- **Create your app credentials:** step by step, with direct links.
- **Scopes:** the least privilege Waha Pool asks for, and why.
- **Limits:** rate limits, daily upload or transfer caps, max file size.
- **Activity policy:** what the provider documents about inactivity deletion, and whether API activity counts. If it may not count, the daemon reminds you to log in manually.
- **Docs checked:** links and date.
