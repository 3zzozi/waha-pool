# Security policy

## Reporting a vulnerability

Please **don't open a public issue** for security problems. Report them privately through GitHub's **"Report a vulnerability"** button on the repository's Security tab (private vulnerability reporting). Include:

- what is affected (version or commit, OS),
- steps to reproduce or a proof of concept,
- the impact you expect.

You should get an acknowledgment within 7 days. Fixes for confirmed issues are released as soon as practical, and reporters are credited unless they ask not to be.

**Never include real credentials, tokens, recovery keys or user data in a report.** Redact them.

## Supported versions

Waha Pool is pre-1.0. Only the latest release receives security fixes.

## Scope

In scope: the `waha` binary, its daemon, the local web dashboard and WebDAV server, the on-disk and on-provider data formats, and the release pipeline.

Out of scope: vulnerabilities in the storage providers themselves, and attacks that need full control of the user's unlocked machine (see [docs/threat-model.md](docs/threat-model.md)).

## Project security practices

- No credentials, client IDs, secrets or tokens are shipped in the repository. Users bring their own.
- A gitleaks pre-commit hook and a CI job scan every change and the full git history for secrets.
- Dependencies are pinned in `go.sum`. CI runs `govulncheck`, and Dependabot proposes updates.
- Only well-reviewed cryptography libraries are used (`golang.org/x/crypto`). There is no custom cryptography.
