#!/usr/bin/env bash
# The KV cache tile (P07 T11) leaves out a model that has no KV cache, whose vllm:kv_cache_usage_perc is always 0
# (docs/design/platform.md, "The KV cache tile"), and stays as it was for every other model, even where
# vllm:cache_config_info isn't collected: "unless", never "and". That metric has no model_name label.
set -euo pipefail
cd "$(dirname "$0")/.."
got=$(jq -r '.mosaicLayout.tiles[] | select(.widget.title == "KV cache usage") | .widget.xyChart.dataSets[].timeSeriesQuery.prometheusQuery' dashboards/model-service.json)
want='avg(vllm:kv_cache_usage_perc{${model_name}} unless on (cluster, location, namespace, pod) vllm:cache_config_info{kv_cache_size_tokens="None"})'
if [[ $got != "$want" ]]; then
  printf 'dashboards-v05: the KV cache tile queries\n  %s\nwant\n  %s\n' "$got" "$want"
  exit 1
fi
echo "dashboards-v05: ok"
