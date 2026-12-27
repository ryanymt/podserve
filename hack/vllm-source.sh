#!/usr/bin/env bash
# Download the vLLM source files podserve's data files are extracted from, at a release tag.
# Usage: hack/vllm-source.sh <tag> <outdir>        e.g. hack/vllm-source.sh v0.32.0 /tmp/vllm-src
# Then:
#   python3 -I hack/vllm-archs.py   <outdir>/registry.py > catalog/vllm-<tag>-architectures.txt
#   python3 -I hack/vllm-metrics.py <outdir>/loggers.py  > testdata/vllm-<tag>-metrics.txt
#   python3 -I hack/vllm-lora.py    <outdir>             > catalog/vllm-<tag>-lora.yaml
# The files are parsed, never executed (see the .py scripts).
set -euo pipefail
tag=${1:?usage: vllm-source.sh <tag> <outdir>}
out=${2:?usage: vllm-source.sh <tag> <outdir>}
mkdir -p "$out/lora" "$out/models"
base="https://raw.githubusercontent.com/vllm-project/vllm/$tag"
curl -sfL -o "$out/registry.py" "$base/vllm/model_executor/models/registry.py"
curl -sfL -o "$out/loggers.py" "$base/vllm/v1/metrics/loggers.py"
# LoRA (v0.6): its limits, what vLLM refuses in an adapter, and the bases of vllm-lora.py's BASES
curl -sfL -o "$out/lora_config.py" "$base/vllm/config/lora.py"
curl -sfL -o "$out/lora/peft_helper.py" "$base/vllm/lora/peft_helper.py"
for m in llama mistral qwen2 qwen3; do curl -sfL -o "$out/models/$m.py" "$base/vllm/model_executor/models/$m.py"; done
echo "downloaded vLLM $tag sources to $out"
