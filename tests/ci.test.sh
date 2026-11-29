#!/usr/bin/env bash
# CI for the eng repo (AC3, D4): .github/workflows/ci.yml runs on every push, on any branch, and
# runs the public workflow's offline checks: Go from go.mod, Python with PyYAML, Terraform 1.14.1
# with the providers mirrored to $HOME/.cache/podserve/tf-mirror, then go build ./...,
# bash tests/run.sh and bash tests/lint.sh.
set -euo pipefail
cd "$(dirname "$0")/.."
wf=.github/workflows/ci.yml
[[ -f $wf ]] || { echo "ci: no $wf"; exit 1; }
python3 -I - "$wf" <<'PY'
import sys

import yaml

doc = yaml.safe_load(open(sys.argv[1]))
on = doc.get("on", doc.get(True))  # YAML 1.1 reads a bare `on` key as true
fail = []
if not isinstance(on, dict) or "push" not in on:
    fail.append("it doesn't run on push")
elif isinstance(on["push"], dict) and ({"branches", "branches-ignore", "paths", "paths-ignore"} & set(on["push"])):
    fail.append("its push trigger is filtered; every push must run it")
steps = [s for job in (doc.get("jobs") or {}).values() for s in job.get("steps", [])]
runs = [str(s.get("run", "")) for s in steps]
for cmd in ("go build ./...", "bash tests/run.sh", "bash tests/lint.sh", "pip install pyyaml"):
    if not any(cmd in r for r in runs):
        fail.append(f"no step runs `{cmd}`")
if not any("providers mirror" in r and "$HOME/.cache/podserve/tf-mirror" in r for r in runs):
    fail.append("no step mirrors the Terraform providers to $HOME/.cache/podserve/tf-mirror")
versions = [str((s.get("with") or {}).get("terraform_version", "")) for s in steps]
if "1.14.1" not in versions:
    fail.append("Terraform isn't pinned to 1.14.1")
if not any((s.get("with") or {}).get("go-version-file") == "go.mod" for s in steps):
    fail.append("Go doesn't come from go.mod")
order = [i for cmd in ("go build ./...", "bash tests/run.sh", "bash tests/lint.sh")
         for i, r in enumerate(runs) if cmd in r][:3]
if len(order) == 3 and order != sorted(order):
    fail.append("the steps must build, then test, then lint")
for f in fail:
    print("ci: " + f)
sys.exit(1 if fail else 0)
PY
echo "ci: every push runs the build, tests/run.sh and tests/lint.sh"
