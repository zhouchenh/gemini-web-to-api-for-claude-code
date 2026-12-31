#!/usr/bin/env bash
set -euo pipefail
DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
exec claude --settings "$DIR/../claude-code.settings.json" "$@"
