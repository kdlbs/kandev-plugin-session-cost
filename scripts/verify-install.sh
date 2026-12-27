#!/bin/sh
set -eu

# Exercise the minimum host's installer against the exact release archive.
# An overlay keeps the pinned checkout clean and the plugin module independent.
backend=$1
archive=$2
overlay=$(mktemp)
trap 'rm -f "$overlay"' EXIT
python3 - "$backend" "$archive" > "$overlay" <<'PY'
import json
from pathlib import Path
import sys

backend, archive = map(Path, sys.argv[1:])
if archive.stat().st_size > 100 * 1024 * 1024:
    sys.exit("Plugin archive exceeds Kandev's 100 MiB URL download limit")
test = backend / "internal/plugins/pkgtar/session_cost_install_test.go"
print(json.dumps({"Replace": {str(test.resolve()): str(Path("scripts/testdata/install_test.go").resolve())}}))
PY
SESSION_COST_ARCHIVE="$archive" go -C "$backend" test -overlay="$overlay" -count=1 \
    -run '^TestSessionCostReleaseInstall$' ./internal/plugins/pkgtar
