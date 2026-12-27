#!/usr/bin/env bash
# The settings engine's expected values are generated, not hand-written: testdata/spine/profile/expected.py
# implements docs/design/profile.md independently of the Go code and writes testdata/profile/
# {detect,plan}-expected.json from plan-cases.json, and from v0.6 {lora,adapter}-expected.json from their cases, which pkg/profile's tests read. This check regenerates
# them and fails if a committed copy differs, so the formula, the reference script and the tests can't drift.
# expected.json is what v0.4's rules gave (expected_v04.py, its reference script, unchanged): the comparison
# that shows no model shrank in v0.5 reads it (P07 T2).
set -euo pipefail
cd "$(dirname "$0")/.."
got=$(mktemp -d)
trap 'rm -rf "$got"' EXIT
python3 -I testdata/spine/profile/expected.py --fixtures testdata/hf --catalog catalog/gpus.yaml --out "$got"
python3 -I testdata/spine/profile/expected_v04.py --fixtures testdata/hf --catalog catalog/gpus.yaml --out "$got/expected.json"
for f in detect-expected.json plan-expected.json lora-expected.json adapter-expected.json expected.json; do
  diff -u "testdata/profile/$f" "$got/$f"
done
