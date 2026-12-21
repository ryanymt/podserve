#!/usr/bin/env bash
# Python unit tests for the launcher (P06 T7; docs/design/platform.md "The launcher"). Skipped while none
# are in place: `unittest discover` exits 5 when it finds no tests, which would turn main red before T7
# merges.
set -euo pipefail
cd "$(dirname "$0")/.."
shopt -s nullglob
tests=(pkg/render/launcher/test_*.py)
if (( ${#tests[@]} == 0 )); then
  echo "launcher: no tests in place yet (pkg/render/launcher/test_*.py)"
  exit 0
fi
rc=0
python3 -m unittest discover -s pkg/render/launcher -p 'test_*.py' || rc=$?
find pkg/render/launcher -name __pycache__ -type d -prune -exec rm -rf {} +
exit $rc
