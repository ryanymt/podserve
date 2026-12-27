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
# Six at a time, a few tests each (P08): they mostly wait, and every test has its own ports and folder. A failure in
# any batch fails the whole; the count at the end shows that every test ran.
list='
import sys, unittest
def ids(suite):
    for t in suite:
        if isinstance(t, unittest.TestSuite): yield from ids(t)
        else: yield t.id()
print(*ids(unittest.defaultTestLoader.discover("pkg/render/launcher", "test_*.py")), sep="\n")'
all=$(python3 -c "$list")
echo "$all" | PYTHONPATH=pkg/render/launcher xargs -n 4 -P 6 python3 -m unittest || rc=$?
echo "launcher: $(wc -l <<<"$all") tests"
find pkg/render/launcher -name __pycache__ -type d -prune -exec rm -rf {} +
exit $rc
