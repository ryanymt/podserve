#!/usr/bin/env bash
# docs/support-matrix.md is what hack/supportmatrix prints (P07 AC6, D9), its record of live runs is held to the rules
# of `podserve plan`, and each run names its evidence.
#
# The evidence paths aren't published, so that last check runs only where their file is.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
go build -o "$tmp/supportmatrix" ./hack/supportmatrix

# 1. The page is fresh.
"$tmp/supportmatrix" > "$tmp/page.md"
if ! diff -u docs/support-matrix.md "$tmp/page.md"; then
  echo "support-matrix: docs/support-matrix.md is stale; run: go run ./hack/supportmatrix > docs/support-matrix.md" >&2
  exit 1
fi

# 2. An entry that the rules disagree with is an error, not a row.
sha=b968826d9c46dd6066d109eabc6255188de91218
good="model: Qwen/Qwen3-8B, commit: $sha, gpu: 1x nvidia-l4, release: v0.5.0, date: \"2026-12-25\""
run() { printf '%s\n' "$@" > "$tmp/runs.yaml"; "$tmp/supportmatrix" -proven "$tmp/runs.yaml" > "$tmp/out.md" 2> "$tmp/err"; }
if ! run "- {$good, toolCalls: true}" || ! grep -qF "| 1x nvidia-l4 | v0.5.0 | 2026-12-25 |" "$tmp/out.md" ||
  ! grep -qF '`hermes`, proven' "$tmp/out.md"; then
  echo "support-matrix: a good entry isn't on the page as given: $(cat "$tmp/err")" >&2
  exit 1
fi
# Its tool calls are proven for its own family only, not for another one with the same parser.
if [[ "$(grep -F '| `hermes` | Qwen/Qwen3-8B |' "$tmp/out.md" | cut -d'|' -f2)" != " Qwen2, Qwen2.5 and Qwen3, vision models included " ]]; then
  echo "support-matrix: Qwen3-8B's tool calls belong to the Qwen row, and to no other:" >&2
  grep -F '`hermes`' "$tmp/out.md" >&2
  exit 1
fi
# The adapters a live run served (v0.6, P08) are on its base's row.
owl=Sauers/Qwen3-8B-tawny-owl-128-neurons@620d13b2ae1df84992c5074225d38d048fe68a07
hip=YixuanEvenXu/Qwen3-8B-HIP-adapter@$(python3 -I -c 'import json;print(json.load(open("testdata/hf/YixuanEvenXu__Qwen3-8B-HIP-adapter/meta.json"))["sha"])')
sydney=stlussea/sydney-qwen3-8b-lora@$(python3 -I -c 'import json;print(json.load(open("testdata/hf/stlussea__sydney-qwen3-8b-lora/meta.json"))["sha"])')
if ! run "- {$good, adapters: [$owl, $sydney]}" ||
  ! grep -q '^| `Qwen3ForCausalLM` | .* | Qwen/Qwen3-8B: Sauers/Qwen3-8B-tawny-owl-128-neurons, stlussea/sydney-qwen3-8b-lora |$' "$tmp/out.md"; then
  echo "support-matrix: a run's adapters aren't on its base's row: $(cat "$tmp/err")" >&2
  exit 1
fi
refused() { # refused WHAT LINE...
  local what=$1
  shift
  if run "$@"; then
    echo "support-matrix: accepted an entry with $what" >&2
    exit 1
  fi
  [[ -s "$tmp/err" && ! -s "$tmp/out.md" ]] || { echo "support-matrix: $what: want an error on stderr and no page" >&2; exit 1; }
}
refused "another GPU count" "- {${good/1x/2x}}"
refused "a commit that isn't the recorded one" "- {${good/$sha/0000000000000000000000000000000000000000}}"
refused "a short commit" "- {${good/$sha/b968826d9c46}}"
refused "a release that isn't one" "- {${good/v0.5.0/v0.5}}"
refused "a date that isn't one" "- {${good/2026-12-25/25 December}}"
refused "an unknown field" "- {$good, evidence: x}"
refused "adapters out of order" "- {$good, adapters: [$sydney, $owl]}"
refused "an adapter with no recording" "- {$good, adapters: [no/such@$sha]}"
refused "an adapter at another commit" "- {$good, adapters: [${owl%@*}@$sha]}"
refused "an adapter with no commit" "- {$good, adapters: [${owl%@*}]}"
refused "an adapter plan refuses" "- {$good, adapters: [$hip]}"
refused "a model given twice" "- {$good}" "- {$good}"
refused "a model with no recording" "- {${good/Qwen3-8B/Nope}}"
refused "a model plan refuses" "- {model: openai/whisper-large-v3-turbo, commit: $(python3 -I -c 'import json;print(json.load(open("testdata/hf/openai__whisper-large-v3-turbo/meta.json"))["sha"])'), gpu: 1x nvidia-l4, release: v0.5.0, date: \"2026-12-25\"}"
refused "tool calls on a model without a parser" "- {model: BAAI/bge-reranker-v2-m3, commit: $(python3 -I -c 'import json;print(json.load(open("testdata/hf/BAAI__bge-reranker-v2-m3/meta.json"))["sha"])'), gpu: 1x nvidia-l4, release: v0.5.0, date: \"2026-12-25\", toolCalls: true}"

# 3. Every live run has its evidence, and nothing else does (this repository only).
evidence=plans/proven-live-evidence.yaml
if [[ -f $evidence ]]; then
  python3 - "$evidence" <<'PY'
import os
import sys

import yaml

with open("catalog/proven-live.yaml") as f:
    runs = {f"{r['model']} {r['release']}" for r in yaml.safe_load(f)}
with open(sys.argv[1]) as f:
    paths = yaml.safe_load(f)
bad = [f"no evidence for {r}" for r in sorted(runs - paths.keys())]
bad += [f"{r} isn't in catalog/proven-live.yaml" for r in sorted(paths.keys() - runs)]
bad += [f"{r}: {p} doesn't exist" for r, p in sorted(paths.items()) if not os.path.exists(p)]
for b in bad:
    print("support-matrix:", b, file=sys.stderr)
sys.exit(1 if bad else 0)
PY
  # The page is published: a path into the plans must not be on it.
  if grep -n "plans/" docs/support-matrix.md catalog/proven-live.yaml; then
    echo "support-matrix: the lines above are published and name an unpublished path" >&2
    exit 1
  fi
fi
echo "support-matrix: ok"
