#!/usr/bin/env bash
# Points git at the repo's tracked hooks (.githooks/). Safe to run repeatedly.
# Works from paths that contain spaces.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

git config core.hooksPath .githooks
chmod +x "$ROOT/.githooks/"*

if ! command -v gitleaks >/dev/null 2>&1; then
  echo "Hooks installed, but gitleaks is missing: commits will be refused until you install it."
  echo "  macOS:  brew install gitleaks"
  echo "  others: https://github.com/gitleaks/gitleaks#installing"
else
  echo "Hooks installed (gitleaks $(gitleaks version))."
fi
