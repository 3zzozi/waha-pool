#!/usr/bin/env bash
# Full secret scan: the working tree (including untracked, non-ignored files)
# and the entire git history. Run before declaring any phase done.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CONFIG="$ROOT/.gitleaks.toml"

echo "== gitleaks: git history =="
gitleaks git --redact --no-banner --config "$CONFIG" "$ROOT"

echo "== gitleaks: working tree (tracked + untracked, ignored files skipped) =="
# Scan only files git would consider, so local secrets outside the repo's
# tracked set (correctly gitignored) are not reported as leaks.
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
(cd "$ROOT" && git ls-files -z --cached --others --exclude-standard) |
  while IFS= read -r -d '' f; do
    [ -f "$ROOT/$f" ] || continue
    mkdir -p "$tmp/$(dirname "$f")"
    cp "$ROOT/$f" "$tmp/$f"
  done
gitleaks dir --redact --no-banner --config "$CONFIG" "$tmp"

echo "Secret scan clean."
