#!/usr/bin/env bash
# The scripted load test works in any project and region (validation finding F2). v0.1.1 applied
# deploy/examples/loadtest-job.yaml as it is, with the dev project's image in it, so it only ever
# worked there. It checks that:
#   1. hack/quickstart-run.sh reads the image from the platform ConfigMap, with exactly
#        kubectl -n podserve get configmap podserve-platform -o jsonpath='{.data.vllmImage}'
#   2. it never applies the example as it is (kubectl apply -f deploy/examples/loadtest-job.yaml),
#      and applies the Job from stdin (kubectl apply -f -) instead;
#   3. the example has exactly one image: line, and the comment just above it says to replace the
#      project ID and the region.
set -euo pipefail
cd "$(dirname "$0")/.."
script=hack/quickstart-run.sh
job=deploy/examples/loadtest-job.yaml
fail=0
err() { echo "loadtest: $*"; fail=1; }

grep -qF "kubectl -n podserve get configmap podserve-platform -o jsonpath='{.data.vllmImage}'" "$script" ||
  err "$script doesn't read vllmImage from the podserve-platform ConfigMap"
if grep -qE 'kubectl apply -f deploy/examples/loadtest-job\.yaml' "$script"; then
  err "$script still applies $job as it is"
fi
grep -qE 'kubectl apply -f -( |$)' "$script" || err "$script doesn't apply the Job from stdin"

images=$(grep -cE '^[[:space:]]*image:' "$job" || true)
[[ $images == 1 ]] || err "$job has $images image: lines, want 1"
comment=$(awk '/^[[:space:]]*image:/ { print prev; exit } { prev = $0 }' "$job")
[[ $comment =~ ^[[:space:]]*# ]] || err "no comment line just above $job's image:"
[[ $comment == *project* && $comment == *region* ]] ||
  err "the comment above $job's image: must say to replace the project ID and the region: $comment"

(( fail == 0 )) && echo "loadtest: the load test takes its image from the platform"
exit $fail
