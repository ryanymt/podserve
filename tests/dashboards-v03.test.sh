#!/usr/bin/env bash
# It checks the two v0.3 dashboards (P05 D11), dashboards/capacity.json and dashboards/cold-start.json:
#   1. they are in the Cloud Monitoring API's normal form, as tests/dashboard.test.sh checks the first;
#   2. each panel below is one tile with that exact title, and its queries read those metrics;
#   3. no query names a metric that isn't in `known`: what a GKE 1.37 cluster exposed in P05 T1, and the
#      operator's own (pkg/platform's Metric constants);
#   4. each kube_* selector names the podserve namespace, and each kubernetes_io: one its monitored
#      resource; the per-Deployment ones leave out podserve's own Deployments and the endpoint pickers;
#   5. cold-start.json has one dashboard filter, on the label `model`, and every query uses it;
#   6. deploy/terraform/monitoring.tf makes a dashboard from each file.
# T1 found: kube_deployment_status_replicas_ready is not in GKE's managed package (available is), and a
# node's startup latency is one point, written once, and a reclaim is a 1 in a single minute, so both
# queries look back over a range.
set -euo pipefail
cd "$(dirname "$0")/.."
fail=0
err() { echo "dashboards-v03: $*"; fail=1; }

known="kube_deployment_spec_replicas kube_deployment_status_replicas_available
kube_horizontalpodautoscaler_status_desired_replicas kube_horizontalpodautoscaler_spec_max_replicas
kube_pod_status_phase kube_pod_status_unschedulable
kubernetes_io:node_latencies_startup kubernetes_io:node_interruption_count
podserve_start_stage_seconds podserve_wakes_total podserve_sleeps_total podserve_responder_answers_total"

queries() { # $1 = file, $2 = jq filter selecting tiles; one query per line
  jq -r "[ $2 | .widget | (.xyChart.dataSets[]?.timeSeriesQuery.prometheusQuery?, .scorecard.timeSeriesQuery.prometheusQuery?,
    .timeSeriesTable.dataSets[]?.timeSeriesQuery.prometheusQuery?) ] | map(select(. != null)) | .[]" "$1"
}

check() { # $1 = name, the rest = panels: title|metrics
  local name=$1 f=dashboards/$1.json bad all q m sel title need n qs
  shift
  if ! jq -e . "$f" >/dev/null 2>&1; then err "$f is missing, or not valid JSON"; return; fi
  jq -e '.displayName | type == "string" and startswith("podserve - ")' "$f" >/dev/null || err "$f: displayName must start with \"podserve - \""
  jq -e '.mosaicLayout.tiles | type == "array" and length > 0' "$f" >/dev/null || { err "$f: no mosaicLayout.tiles"; return; }
  bad=$(jq -r '[.mosaicLayout.tiles[].widget.xyChart? // empty
    | ((.yAxis // {}) | keys[] | select(. != "label" and . != "scale")),
      (.dataSets[]? | keys[] | select(IN("timeSeriesQuery", "plotType", "legendTemplate", "targetAxis", "minAlignmentPeriod", "breakdowns", "dimensions", "measures") | not))]
    | unique | join(" ")' "$f")
  [[ -z $bad ]] || err "$f: fields the Dashboards API rejects: $bad"
  jq -e '[.mosaicLayout.tiles[] | select(.xPos == 0 or .yPos == 0)] | length == 0' "$f" >/dev/null \
    || err "$f: omit xPos/yPos when they are 0 (the API drops them, so terraform sees a perpetual diff)"
  jq -e '[.dashboardFilters[]? | select(.valueType == null)] | length == 0' "$f" >/dev/null \
    || err "$f: set valueType on every dashboardFilters entry (the API adds \"STRING\")"
  jq -e '.mosaicLayout as $l | [.mosaicLayout.tiles[] | select(((.xPos // 0) + .width) > $l.columns)] | length == 0' "$f" >/dev/null \
    || err "$f: a tile is wider than the layout's columns"
  jq -e '[.mosaicLayout.tiles[] | {x: (.xPos // 0), y: (.yPos // 0), w: .width, h: .height}] as $t
    | [range($t | length) as $i | range($i + 1; $t | length) as $j | $t[$i] as $a | $t[$j] as $b
       | select($a.x < $b.x + $b.w and $b.x < $a.x + $a.w and $a.y < $b.y + $b.h and $b.y < $a.y + $a.h)] | length == 0' "$f" >/dev/null \
    || err "$f: two tiles overlap"

  all=$(queries "$f" '.mosaicLayout.tiles[]')
  [[ -n $all ]] || err "$f: no PromQL queries found"
  while IFS= read -r q; do
    [[ -z $q ]] && continue
    while IFS= read -r m; do
      [[ -z $m ]] && continue
      grep -qw -- "$m" <<<"$known" || err "$f: $m is not a metric T1 saw, nor one of the operator's: $q"
    done < <(grep -oE '\b(kube_[a-z_]+|kubernetes_io:[a-z_:]+|podserve_[a-z_]+|vllm:[a-z0-9_:]+)' <<<"$q" | sort -u)
    while IFS= read -r sel; do
      [[ -z $sel ]] && continue
      [[ $sel == *'namespace="podserve"'* ]] || err "$f: no namespace=\"podserve\" in $sel"
      [[ $sel != kube_deployment_* || $sel == *'deployment!~"podserve-.*|.*-epp"'* ]] \
        || err "$f: leave out podserve's own Deployments and the pickers, deployment!~\"podserve-.*|.*-epp\", in $sel"
    done < <(grep -oE '\bkube_[a-z_]+(\{[^}]*\})?' <<<"$q")
    while IFS= read -r sel; do
      [[ -z $sel || $sel == *'monitored_resource="k8s_node"'* ]] || err "$f: no monitored_resource=\"k8s_node\" in $sel"
    done < <(grep -oE '\bkubernetes_io:[a-z_]+(\{[^}]*\})?' <<<"$q")
    if [[ $q == *kubernetes_io:node_latencies_startup* && ! $q =~ (max|last|avg)_over_time ]]; then
      err "$f: a node writes its startup latency once; look back with max_over_time, last_over_time or avg_over_time: $q"
    fi
    if [[ $q == *kubernetes_io:node_interruption_count* && $q != *sum_over_time* ]]; then
      err "$f: a reclaim is a 1 in one minute, then zeros; add them up with sum_over_time: $q"
    fi
    if [[ $q == *kubernetes_io:node_interruption_count* && $q != *'interruption_type="PreemptionEvent"'* ]]; then
      err "$f: the autoscaler removing a node counts as an interruption too; keep interruption_type=\"PreemptionEvent\" only: $q"
    fi
    [[ $name != cold-start || $q == *'${model'* ]] || err "$f: query not filtered by \${model}: $q"
  done <<<"$all"

  for p in "$@"; do
    IFS='|' read -r title need <<<"$p"
    n=$(jq --arg t "$title" '[.mosaicLayout.tiles[] | select(.widget.title == $t)] | length' "$f")
    if [[ $n != 1 ]]; then err "$f: want exactly one tile titled \"$title\", found $n"; continue; fi
    qs=$(queries "$f" ".mosaicLayout.tiles[] | select(.widget.title == \"$title\")")
    for m in $need; do grep -qw -- "$m" <<<"$qs" || err "$f: \"$title\" does not query $m"; done
  done
}

check capacity \
  "Serving pods: asked for and ready|kube_deployment_spec_replicas kube_deployment_status_replicas_available" \
  "Serving pods the HPA wants|kube_horizontalpodautoscaler_status_desired_replicas kube_horizontalpodautoscaler_spec_max_replicas" \
  "Pending pods|kube_pod_status_phase kube_pod_status_unschedulable" \
  "Node startup time|kubernetes_io:node_latencies_startup" \
  "Spot interruptions|kubernetes_io:node_interruption_count" \
  "Wakes and sleeps|podserve_wakes_total podserve_sleeps_total"

check cold-start \
  "Latest start: seconds per stage|podserve_start_stage_seconds" \
  "Latest start: total seconds|podserve_start_stage_seconds"
if [[ -f dashboards/cold-start.json ]]; then
  jq -e '[.dashboardFilters[]? | select(.templateVariable == "model" and .labelKey == "model" and .filterType == "METRIC_LABEL")] | length == 1' dashboards/cold-start.json >/dev/null \
    || err "dashboards/cold-start.json: want one METRIC_LABEL dashboardFilters entry with templateVariable and labelKey model"
  q=$(queries dashboards/cold-start.json '.mosaicLayout.tiles[] | select(.widget.title == "Latest start: seconds per stage")')
  grep -qE 'by \([^)]*\bstage\b[^)]*\)' <<<"$q" || err "dashboards/cold-start.json: \"Latest start: seconds per stage\" must keep the label stage: sum by (…, stage)"
  grep -qE 'by \([^)]*\bkind\b[^)]*\)' <<<"$q" || err "dashboards/cold-start.json: \"Latest start: seconds per stage\" must keep the label kind: sum by (…, kind, …)"
fi

for d in capacity cold-start; do
  grep -qE "dashboard_json *= *file\(.*/dashboards/$d\.json\"\)" deploy/terraform/monitoring.tf || err "deploy/terraform/monitoring.tf makes no dashboard from dashboards/$d.json"
done

(( fail == 0 )) && echo "dashboards-v03: ok"
exit $fail
