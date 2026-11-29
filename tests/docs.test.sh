#!/usr/bin/env bash
# The design docs' examples and lists must match their sources (P03 T1, AC2). The public v0.1.1
# validation found four docs that had drifted from code they describe; each check below would have
# caught one, and keeps it from drifting again:
#   1. cli.md's `plan` example, and docs/quickstart.md's, are what `plan` prints for Qwen3-8B: the
#      output testdata/spine/cli/gen_plan_goldens.py generates from the profile formula and the
#      recorded fixtures (the 18110-for-18114 slip). The quickstart's quota line names its own
#      project, my-gcp-project.
#   2. Every role deploy/terraform/iam.tf grants appears in platform.md's IAM section, under the same
#      principal: the node service account, Cloud Build's, or the workloads' table (the node roles
#      it left out). One direction only: platform.md may describe a role before Terraform has it.
#   3. platform.md's fetch Job environment table names exactly the variables the rendered fetch Job
#      sets (testdata/render/qwen3-8b.golden.yaml), in the same order (PODSERVE_VERSION, left out).
#   4. platform.md's token table says `deploy` plans with the local HF_TOKEN (it said deploy needs
#      no local token).
#   5. Every name of the dashboard in the README and docs/quickstart.md is its displayName in
#      dashboards/model-service.json (the "podserve: model service" slip).
set -euo pipefail
cd "$(dirname "$0")/.."
python3 -I - <<'PY'
import json
import os
import re
import sys

import yaml

sys.dont_write_bytecode = True  # importing the generator must leave no __pycache__ in testdata/
sys.path.insert(0, os.path.join(os.getcwd(), "testdata", "spine", "cli"))
import gen_plan_goldens as gen  # noqa: E402

fail = []


def section(text, heading):
    """The lines of a markdown section, from its heading to the next heading of the same level."""
    level = len(heading) - len(heading.lstrip("#"))
    out, inside = [], False
    for line in text.splitlines():
        if line.startswith("#" * level + " ") and not line.startswith("#" * (level + 1)):
            if inside:
                break
            inside = line.startswith(heading)
            continue
        if inside:
            out.append(line)
    return out


def blocks(lines):
    """The fenced code blocks among lines, each a list of lines."""
    found, cur = [], None
    for line in lines:
        if line.lstrip().startswith("```"):
            if cur is None:
                cur = []
            else:
                found.append(cur)
                cur = None
        elif cur is not None:
            cur.append(line)
    return found


# 1. plan's example
_, want, _ = gen.text("Qwen/Qwen3-8B", {})
want = want.splitlines()
cli = open("docs/design/cli.md").read()
plan_blocks = [b for b in blocks(section(cli, "## `podserve plan")) if b and b[0].startswith("Model:")]
if not plan_blocks:
    fail.append("cli.md: no plan example (a code block starting with Model:) under ## `podserve plan")
elif plan_blocks[0] != want:
    fail.append("cli.md's plan example differs from plan's output for Qwen3-8B:\n  got:  "
                + "\n        ".join(plan_blocks[0]) + "\n  want: " + "\n        ".join(want))
quick = open("docs/quickstart.md").read()
want_quick = [l.replace("project my-project:", "project my-gcp-project:") for l in want]
quick_blocks = [b for b in blocks(quick.splitlines()) if b and b[0].startswith("Model:        Qwen/Qwen3-8B")]
if not quick_blocks:
    fail.append("docs/quickstart.md: no Qwen3-8B plan example")
elif quick_blocks[0] != want_quick:
    fail.append("docs/quickstart.md's plan example differs from plan's output for Qwen3-8B:\n  got:  "
                + "\n        ".join(quick_blocks[0]) + "\n  want: " + "\n        ".join(want_quick))

# 2. IAM roles, per principal
platform = open("docs/design/platform.md").read()
iam_doc = "\n".join(section(platform, "## IAM"))
node_doc = re.search(r"\*\*The node service account:\*\*(.*?)(?=\n- \*\*|\Z)", iam_doc, re.S)
build_doc = re.search(r"\*\*The Cloud Build service account\*\*(.*?)(?=\n- \*\*|\n\n|\Z)", iam_doc, re.S)
table_doc = "\n".join(l for l in iam_doc.splitlines() if l.startswith("|"))
docs_for = {"node": node_doc.group(1) if node_doc else "", "build": build_doc.group(1) if build_doc else "",
            "workloads": table_doc}
tf = open("deploy/terraform/iam.tf").read()
for kind, label, body in re.findall(r'resource "(\w+)" "(\w+)" \{(.*?)\n\}', tf, re.S):
    principal = "node" if label.startswith("nodes") else "build" if label.startswith("build") else "workloads"
    for role in sorted(set(re.findall(r"roles/[A-Za-z.]+", body))):
        if f"`{role}`" not in docs_for[principal]:
            fail.append(f"platform.md's IAM section doesn't list {role} for the {principal} principal "
                        f"(iam.tf: {kind}.{label})")

# 3. the fetch Job's environment
golden = list(yaml.safe_load_all(open("testdata/render/qwen3-8b.golden.yaml")))
job = next(d for d in golden if d.get("kind") == "Job")
env_job = [e["name"] for e in job["spec"]["template"]["spec"]["containers"][0]["env"]]
fetch_doc = section(platform, "## The fetch Job interface")
env_doc, in_env = [], False
for line in fetch_doc:
    if line.startswith("**Environment variables**"):
        in_env = True
    elif in_env and line.startswith("| `"):
        env_doc.append(line.split("`")[1])
    elif in_env and env_doc and not line.startswith("|"):
        break
if env_doc != env_job:
    fail.append(f"platform.md's fetch Job variables {env_doc} differ from the rendered Job's {env_job}")

# 4. tokens
token_rows = [l for l in section(platform, "## Token sources") if l.startswith("| `podserve deploy`")]
if not token_rows or "HF_TOKEN" not in token_rows[0]:
    fail.append("platform.md's token table must say podserve deploy plans with the local HF_TOKEN")

# 5. the dashboard's name
name = json.load(open("dashboards/model-service.json"))["displayName"]
for path in ("README.md", "docs/quickstart.md"):
    text = open(path).read()
    for m in re.finditer(r"podserve\W{1,3}model service", text):
        if m.group(0) != name:
            fail.append(f"{path} calls the dashboard {m.group(0)!r}; its displayName is {name!r}")
if name not in quick:
    fail.append(f"docs/quickstart.md never names the dashboard {name!r}")

for f in fail:
    print("docs: " + f)
if fail:
    sys.exit(1)
print("docs: plan examples, IAM roles, fetch Job variables, tokens and the dashboard name match their sources")
PY
