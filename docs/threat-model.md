# Threat model

> Skeleton (Phase 0). Refined as features land and finalized in Phase 7.

## Assets

1. The contents and names of the user's files.
2. The master key, the passphrase and the recovery key.
3. Provider credentials and OAuth tokens.
4. Availability of the data: the ability to read it back.

## Adversaries and what we defend against

| Adversary | Can | Defense |
|---|---|---|
| A storage provider (or anyone who breaches it) | Read, modify, delete or withhold anything stored there | Client-side authenticated encryption. Opaque shard names. Keyed chunk IDs, so known-content can't be confirmed. Checksums on every read. Erasure coding across providers. |
| Several providers at once (up to m) | Delete or corrupt data | Reed-Solomon parity with distinct failure domains, plus scrub and self-healing |
| Network attacker | Observe or tamper with traffic | TLS to official endpoints. Content is encrypted anyway. |
| A malicious web page in the user's browser | Talk to `127.0.0.1` | Dashboard binds to localhost only, validates the `Host` header (DNS rebinding), requires a per-start session token and CSRF tokens, and sets a strict CSP. Same rules for OAuth loopback (PKCE + `state`). |
| Other local users on a shared machine | Read files in the user's home | Keyring storage, `0600` fallback files, nothing secret in the repo or in logs |
| Leaked logs or bug reports | Expose secrets | Redaction of secrets in all logs and errors |
| Accidental commit by a contributor | Publish secrets | `.gitignore`, gitleaks pre-commit hook, CI secret scan over full history |

## Out of scope

- Malware or an attacker with control of the user's unlocked machine. They can read files before encryption and capture the passphrase.
- Provider-side account suspension. This is mitigated by redundancy, not prevented.
- Traffic analysis: providers can see shard sizes and access times.
- Loss of both the passphrase and the recovery key. The data is then unrecoverable by design.

## Key rotation (*planned*)

Rotating the passphrase or recovery key rewraps the master key, which is cheap. Rotating the master key re-encrypts all chunks in the background.
