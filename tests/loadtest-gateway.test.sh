#!/usr/bin/env bash
# The scripted load test can go through the gateway, and long enough to make requests queue (AC2). It
# runs hack/quickstart-run.sh itself, on a one-line quickstart, with a fake kubectl, and checks the Job
# it applies and how long it waits for it. The contract:
#   LOADTEST_TARGET       service (default): --base-url stays the example's, the model's Service;
#                         gateway: --base-url=http://<the Gateway podserve-gateway's first address>.
#   LOADTEST_CONCURRENCY  --max-concurrency. Default: the example's, or 64 for gateway.
#   LOADTEST_PROMPTS      --num-prompts. Default: the example's, or 4500 for gateway.
#   The wait              kubectl wait … --timeout=<M>m, with M = 15 + LOADTEST_PROMPTS / 60, rounded
#                         down: the client needs about 3 minutes to start, and one full L4 serves
#                         about 2 requests a second (P05 T1), so this allows half that rate.
#   A bad value           stops the script before its first quickstart line, exit 2.
set -euo pipefail
cd "$(dirname "$0")/.."
repo=$PWD
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
fail=0
err() { echo "loadtest-gateway: $*"; fail=1; }

# A source repository whose quickstart is one `./podserve delete`, the line the load test runs before.
src=$T/src; mkdir -p "$src" "$T/bin"
printf '# x\n\n## Quickstart\n```bash\n./podserve delete qwen3-8b\n```\n' > "$src/README.md"
git -C "$src" init -q
git -C "$src" add README.md
git -C "$src" -c user.name=t -c user.email=t commit -qm x

cat > "$T/bin/kubectl" <<'SH'
#!/usr/bin/env bash
echo "$*" >> "$CALLS"
case "$*" in
  *"get configmap podserve-platform"*) printf 'r.example/p/vllm@sha256:1' ;;
  *"get gateway"*) [[ $* == *podserve-gateway* ]] || exit 1; [ -z "${NO_ADDRESS:-}" ] && printf '10.10.0.9' ;;
  *"apply -f -"*) cat > "$APPLIED" ;;
esac
exit 0
SH
printf '#!/usr/bin/env bash\nexit 0\n' > "$T/bin/gcloud"
chmod +x "$T/bin/kubectl" "$T/bin/gcloud"

run() { # run NAME ENV...: runs the script in a fresh WORK; its output, calls and Job are in $T/NAME.*
  local name=$1 w=$T/$1.work; shift
  mkdir -p "$w/work/deploy/examples"
  cp "$repo/deploy/examples/loadtest-job.yaml" "$w/work/deploy/examples/"
  printf '#!/usr/bin/env bash\necho deleted >> "$CALLS"\n' > "$w/work/podserve"; chmod +x "$w/work/podserve"
  : > "$T/$name.calls"; : > "$T/$name.job"
  env "$@" PATH="$T/bin:$PATH" CALLS="$T/$name.calls" APPLIED="$T/$name.job" PROJECT=p WORK="$w" SOURCE="$src" \
    timeout 60 bash hack/quickstart-run.sh > "$T/$name.out" 2>&1
}
wants() { # wants NAME URL CONCURRENCY PROMPTS MINUTES
  local j=$T/$1.job
  grep -qE -- "^ *- --base-url=$2\$" "$j" || err "$1: want --base-url=$2, got: $(grep -- --base-url "$j")"
  grep -qE -- "^ *- --max-concurrency=$3\$" "$j" || err "$1: want --max-concurrency=$3, got: $(grep -- --max-concurrency "$j")"
  grep -qE -- "^ *- --num-prompts=$4\$" "$j" || err "$1: want --num-prompts=$4, got: $(grep -- --num-prompts "$j")"
  grep -qE '^ *image: r\.example/p/vllm@sha256:1$' "$j" || err "$1: the image isn't the platform's"
  grep -qE -- "wait .*--timeout=$5m" "$T/$1.calls" || err "$1: want a wait of $5m, got: $(grep wait "$T/$1.calls")"
  grep -q '^deleted$' "$T/$1.calls" || err "$1: the quickstart's delete didn't run after the load test"
}

run plain || err "plain: the script failed: $(tail -3 "$T/plain.out")"
wants plain 'http://qwen3-8b\.podserve\.svc:8000' 8 200 18
run numbers LOADTEST_CONCURRENCY=16 LOADTEST_PROMPTS=90 || err "numbers: the script failed"
wants numbers 'http://qwen3-8b\.podserve\.svc:8000' 16 90 16
run gateway LOADTEST_TARGET=gateway || err "gateway: the script failed: $(tail -3 "$T/gateway.out")"
wants gateway 'http://10\.10\.0\.9' 64 4500 90
run both LOADTEST_TARGET=gateway LOADTEST_CONCURRENCY=48 LOADTEST_PROMPTS=600 || err "both: the script failed"
wants both 'http://10\.10\.0\.9' 48 600 25

for bad in LOADTEST_TARGET=elsewhere LOADTEST_CONCURRENCY=many LOADTEST_PROMPTS=0 LOADTEST_PROMPTS=-5; do
  rc=0; run bad "$bad" || rc=$?
  [[ $rc == 2 ]] || err "$bad: want exit 2, got $rc"
  [[ ! -s $T/bad.calls ]] || err "$bad: it ran something first: $(head -1 "$T/bad.calls")"
  rm -rf "$T/bad.work"
done

# No address yet: no Job without a target, and the run stops.
rc=0; run noaddr LOADTEST_TARGET=gateway NO_ADDRESS=1 || rc=$?
[[ $rc != 0 ]] || err "a Gateway with no address: want the run to stop"
[[ ! -s $T/noaddr.job ]] || err "a Gateway with no address: it applied a Job"

(( fail == 0 )) && echo "loadtest-gateway: ok"
exit $fail
