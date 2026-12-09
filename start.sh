#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
chmod +x ./bin/AstrumYouye-linux-amd64 2>/dev/null || true
exec ./bin/AstrumYouye-linux-amd64 "$@"
