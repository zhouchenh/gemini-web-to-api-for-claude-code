#!/usr/bin/env bash
set -euo pipefail

PROJECT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PROFILE_DIR="${GEMINI_CHROME_PROFILE_DIR:-$PROJECT_DIR/.chrome-profile}"
DEBUG_PORT="${CHROME_DEBUG_PORT:-9222}"

if curl -fsS "http://127.0.0.1:${DEBUG_PORT}/json/version" >/dev/null 2>&1; then
  echo "Debuggable Chrome already listening on 127.0.0.1:${DEBUG_PORT}"
  exit 0
fi

mkdir -p "$PROFILE_DIR"
open -na "Google Chrome" --args \
  --user-data-dir="$PROFILE_DIR" \
  --remote-debugging-port="$DEBUG_PORT" \
  --no-first-run \
  --no-default-browser-check \
  "https://gemini.google.com"

for _ in $(seq 1 30); do
  if curl -fsS "http://127.0.0.1:${DEBUG_PORT}/json/version" >/dev/null 2>&1; then
    echo "Chrome ready on 127.0.0.1:${DEBUG_PORT}. If asked, sign in to Gemini in that window, then run scripts/sync-cookies.mjs"
    exit 0
  fi
  sleep 1
done

echo "Chrome did not expose debugging port ${DEBUG_PORT}" >&2
exit 1
