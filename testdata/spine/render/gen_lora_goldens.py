"""Generate v0.6's render goldens from the ones before and the contract (spine tool, P08 T2).

Independent of the Go code: written from docs/design/platform.md "A LoRA base's pod" and "The gateway", with the numbers
of testdata/profile/lora-expected.json and gen_goldens.py's hashes.

Usage: python3 -I testdata/spine/render/gen_lora_goldens.py [--out DIR]   (from the repo root)
DIR defaults to testdata/render. It writes gateway/{qwen3-8b,qwen3-14b,install}.golden.yaml (POST only, the blocked paths,
the second picker config) and lora/{deployment,gateway,configmaps}.golden.yaml (Qwen3-8B with spec.lora at its defaults).
Running it again changes nothing.
"""
import argparse
import copy
import json
import math
import os
import sys

ROOT = os.getcwd()
sys.path.insert(0, os.path.join(ROOT, "testdata", "spine", "render"))
from gen_goldens import cache_key, env_hash, read  # noqa: E402

import yaml  # noqa: E402

SHA = "b968826d9c46dd6066d109eabc6255188de91218"
PICKER = """apiVersion: llm-d.ai/v1
kind: EndpointPickerConfig
plugins:
- type: queue-scorer
- type: kv-cache-utilization-scorer
- type: prefix-cache-scorer
- type: lora-affinity-scorer
- type: metrics-data-source
  parameters: {scheme: http, path: /metrics, insecureSkipVerify: true}
- type: core-metrics-extractor
schedulingProfiles:
- name: default
  plugins:
  - {pluginRef: queue-scorer, weight: 2}
  - {pluginRef: kv-cache-utilization-scorer, weight: 2}
  - {pluginRef: prefix-cache-scorer, weight: 3}
  - {pluginRef: lora-affinity-scorer, weight: 4}
"""


def docs(*path):
    return [d for d in yaml.safe_load_all(read(*path)) if d]


def match(header, value):
    return {"method": "POST", "headers": [{"name": header, "type": "Exact", "value": value}], "path": {"type": "PathPrefix", "value": "/"}}


def gateway(name, lora=False):
    out = docs("gateway", name)
    route = next(d for d in out if d["kind"] == "HTTPRoute")
    rule = route["spec"]["rules"][0]
    served = rule["matches"][0]["headers"][0]["value"]
    rule["matches"] = [match("X-Gateway-Model-Name", served)]
    if lora:
        rule["matches"].append(match("X-Gateway-Base-Model-Name", served))
        picker = next(d for d in out if d["kind"] == "Deployment")
        volume = next(v for v in picker["spec"]["template"]["spec"]["volumes"] if "configMap" in v)
        volume["configMap"]["name"] = "podserve-epp-lora"
    return out


def install():
    out = [d for d in docs("gateway", "install.golden.yaml") if d["metadata"]["name"] != "podserve-epp-lora"]
    at = next(i for i, d in enumerate(out) if d["kind"] == "ConfigMap" and d["metadata"]["name"] == "podserve-epp")
    second = copy.deepcopy(out[at])
    second["metadata"]["name"], second["data"] = "podserve-epp-lora", {"plugins.yaml": PICKER}
    out.insert(at + 1, second)
    route = next(d for d in out if d["metadata"]["name"] == "podserve-catch-all")
    last = route["spec"]["rules"][-1]
    blocked = {"backendRefs": copy.deepcopy(last["backendRefs"]), "matches": [
        {"path": {"type": "PathPrefix", "value": p}} for p in ("/v1/load_lora_adapter", "/v1/unload_lora_adapter", "/adapters")]}
    route["spec"]["rules"] = [blocked, last]
    return out


def deployment(lora):
    """Qwen3-8B's, with spec.lora at its defaults; lora is its expected plan."""
    d = docs("qwen3-8b.golden.yaml")[2]
    pod = d["spec"]["template"]["spec"]
    c = pod["containers"][0]
    room = math.ceil(8 * lora["lora"]["adapterMaxBytes"] / 2**30)
    c["env"] += [{"name": "VLLM_ALLOW_RUNTIME_LORA_UPDATING", "value": "1"}, {"name": "PYTHONPATH", "value": "/cache/guard"}]
    c["resources"]["requests"]["ephemeral-storage"] = f"{10 + room}Gi"
    c["volumeMounts"].append({"name": "adapters", "mountPath": "/etc/podserve/adapters", "readOnly": True})
    next(v for v in pod["volumes"] if v["name"] == "cache")["emptyDir"]["sizeLimit"] = f"{4 + room}Gi"
    pod["volumes"].append({"name": "adapters", "configMap": {"name": "qwen3-8b-adapters", "optional": True}})
    args = []
    for a in c["args"]:
        if a == "--":
            args.append(f"--adapter-max-bytes={lora['lora']['adapterMaxBytes']}")
        elif a.startswith("--max-model-len="):
            a = f"--max-model-len={lora['maxModelLen']}"
        elif a.startswith("--env-hash="):
            a = "--env-hash=" + env_hash(c["env"])
        elif a.startswith("--port="):
            args += ["--enable-lora", "--max-loras=4", "--max-lora-rank=32", "--max-cpu-loras=8", "--middleware=podserve_guard.Guard"]
        args.append(a)
    c["args"] = args
    key = cache_key(c, "Qwen/Qwen3-8B", SHA)
    c["args"] = ["--cache-key=" + key if a.startswith("--cache-key=") else a for a in args]
    d["spec"]["template"]["metadata"]["labels"]["podserve.dev/cache-key"] = key
    return d


def configmaps(owner):
    def cm(name, data, labels):
        return {"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": name, "namespace": "podserve", "ownerReferences": owner, "labels": {
            "app.kubernetes.io/managed-by": "podserve", "podserve.dev/model": "qwen3-8b", **labels}}, "data": data}

    def uri(repo, sha):
        return f"gs://my-project-podserve-models/models/hf/{repo}/{sha}/"

    held = [{"name": "owl", "uri": uri("Sauers/Qwen3-8B-tawny-owl-128-neurons", "620d13b2ae1df84992c5074225d38d048fe68a07")},
            {"name": "team/npc", "uri": uri("NicoDeVargas/qwen3-8b-npc-dialogue-lora", "471f79f669d96521e1ad303884cb590c03e073dc")}]
    compact = {"separators": (",", ":")}
    return [cm("qwen3-8b-adapters", {"adapters.json": json.dumps({"adapters": held}, **compact)}, {}),
            cm("qwen3-8b-adapter-routes", {"baseModel": "Qwen/Qwen3-8B", "adapters": json.dumps(["owl", "team/npc"], **compact)},
               {"inference.llm-d.ai/ipp-managed": "true"})]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", default=os.path.join(ROOT, "testdata", "render"))
    outdir = ap.parse_args().out
    with open(os.path.join(ROOT, "testdata", "profile", "lora-expected.json")) as f:
        plan = next(c["result"] for c in json.load(f)["cases"] if c["name"] == "qwen3-8b")
    owner = docs("qwen3-8b.golden.yaml")[2]["metadata"]["ownerReferences"]
    for path, objects in {
        "gateway/qwen3-8b.golden.yaml": gateway("qwen3-8b.golden.yaml"), "gateway/qwen3-14b.golden.yaml": gateway("qwen3-14b.golden.yaml"),
        "gateway/install.golden.yaml": install(), "lora/deployment.golden.yaml": [deployment(plan)],
        "lora/gateway.golden.yaml": gateway("qwen3-8b.golden.yaml", lora=True), "lora/configmaps.golden.yaml": configmaps(owner),
    }.items():
        dest = os.path.join(outdir, path)
        os.makedirs(os.path.dirname(dest), exist_ok=True)
        with open(dest, "w") as f:
            f.write(yaml.safe_dump_all(objects, width=100000))


if __name__ == "__main__":
    main()
