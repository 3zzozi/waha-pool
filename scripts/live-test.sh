#!/usr/bin/env bash
# Runs the provider conformance suite against REAL provider accounts.
# Never run in CI. Credentials come from a file OUTSIDE the repository:
#   macOS:  ~/Library/Application Support/waha-pool/live-test.env
#   Linux:  ~/.config/waha-pool/live-test.env
# (or set WAHA_LIVE_ENV to another path). See .env.example for the variables.
# Usage: scripts/live-test.sh [gdrive|b2|koofr|onedrive|dropbox|pcloud|box|mega ...]
#        (default: all; providers without credentials are skipped)
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
if [ -n "${WAHA_LIVE_ENV:-}" ]; then
  ENV_FILE="$WAHA_LIVE_ENV"
elif [ "$(uname)" = "Darwin" ]; then
  ENV_FILE="$HOME/Library/Application Support/waha-pool/live-test.env"
else
  ENV_FILE="${XDG_CONFIG_HOME:-$HOME/.config}/waha-pool/live-test.env"
fi

if [ ! -f "$ENV_FILE" ]; then
  echo "No credentials file at: $ENV_FILE"
  echo "Copy .env.example there, fill in your own values, and run: chmod 600 \"$ENV_FILE\""
  exit 1
fi
case "$(cd "$(dirname "$ENV_FILE")" && pwd)/" in
  "$ROOT"/*) echo "Refusing: the credentials file must live outside the repository."; exit 1 ;;
esac
if [ -n "$(find "$ENV_FILE" -perm -044 2>/dev/null)" ]; then
  echo "Warning: $ENV_FILE is readable by others; run: chmod 600 \"$ENV_FILE\""
fi

set -a
# shellcheck disable=SC1090
. "$ENV_FILE"
set +a

pkgs=()
for p in "${@:-gdrive b2 koofr onedrive dropbox pcloud box mega}"; do
  for name in $p; do pkgs+=("./internal/providers/$name/"); done
done
cd "$ROOT"
exec go test -tags live -count=1 -run TestLive -v "${pkgs[@]}"
