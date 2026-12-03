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

| Module | License | Compatible | Checked |
|---|---|---|---|
| github.com/spf13/cobra | Apache-2.0 | yes | 2026-12-03 |
| github.com/spf13/pflag | BSD-3-Clause | yes | 2026-12-03 |
