#!/usr/bin/env bash
# Takes the screenshots of the web dashboard in docs/images/dashboard. Starts
# the dashboard with sample data, which needs no backend or GitHub App, and
# drives it with a headless Chromium. Needs Go and Node.js.
#
# Usage: scripts/dashboard-screenshots/run.sh
# Set LISTEN (default 127.0.0.1:18443) to use another address.
set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$DIR/../.." && pwd)"
LISTEN="${LISTEN:-127.0.0.1:18443}"
OUT="$ROOT/docs/images/dashboard"
WORK="$(mktemp -d)"

cleanup() {
  if [[ -n "${SERVER_PID:-}" ]]; then
    kill "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  rm -rf "$WORK"
}
trap cleanup EXIT

(cd "$DIR" && npm ci --silent && npx playwright install chromium)

cd "$ROOT"
go build -o "$WORK/server" ./scripts/dashboard-screenshots
"$WORK/server" "$WORK" "$LISTEN" &
SERVER_PID=$!

for _ in $(seq 50); do
  if curl -fs -o /dev/null "http://$LISTEN/health"; then
    break
  fi
  sleep 0.2
done

mkdir -p "$OUT"
node "$DIR/shots.mjs" "http://$LISTEN" "$WORK/admin-token" "$ROOT/configs/config.example.yaml" "$OUT"
