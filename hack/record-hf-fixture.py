"""Record Hugging Face Hub responses as test fixtures (spine tool, P01 T2).

Usage: python3 -I hack/record-hf-fixture.py OUTDIR ORG/MODEL [ORG/MODEL ...]

For each repo, resolves `main` to a commit SHA and writes OUTDIR/ORG__MODEL/:
  info.json    GET /api/models/{repo}/revision/{sha}?blobs=true, trimmed to the fields podserve reads
               (id, sha, gated, pipeline_tag, cardData.license, siblings[].rfilename/.size)
  config.json  GET /{repo}/resolve/{sha}/config.json        (absent when the Hub refused it)
  index.json   GET /{repo}/resolve/{sha}/model.safetensors.index.json (if listed), reduced to its
               weight_map with one tensor per file: podserve reads only the set of files, and
               big models list tens of thousands of tensors
  tokenizer_config.json, chat_template.jinja, modules.json, sentence_bert_config.json, and the
               config.json of each Pooling module modules.json names (v0.5, P07 T2): each only when
               listed and answered 200. tokenizer_config.json is reduced to chat_template and
               model_max_length, the two keys podserve reads
  adapter_config.json, and adapter_header.json: the header of adapter_model.safetensors without its
               metadata and offsets (v0.6, P08 T2), only for a LoRA adapter's repo; info.json then has
               cardData.base_model too, as it does for any repo whose card has one
  meta.json    {"repo", "sha", "recorded", "configStatus", "indexStatus"}: HTTP status codes seen
Anonymous requests only: a gated model's config is recorded as refused (configStatus 401/403).
Uses only the standard library.
"""
import datetime
import json
import os
import sys
import urllib.error
import urllib.request

HUB = "https://huggingface.co"


def get(url, byte_range=None):
    headers = {"User-Agent": "podserve-fixture-recorder"}
    if byte_range:
        headers["Range"] = "bytes=%d-%d" % byte_range
    req = urllib.request.Request(url, headers=headers)
    try:
        with urllib.request.urlopen(req, timeout=60) as r:
            return r.status, r.read()
    except urllib.error.HTTPError as e:
        return e.code, b""


def record_extras(d, repo, sha, listed):
    """The files v0.5 reads besides config.json and the index; returns the names it wrote."""
    wrote = []

    def save(name, body):
        path = os.path.join(d, *name.split("/"))
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "wb") as f:
            f.write(body)
        wrote.append(name)

    def fetch(name):
        if name not in listed:
            return None
        status, body = get(f"{HUB}/{repo}/resolve/{sha}/{name}")
        return body if status == 200 else None

    body = fetch("tokenizer_config.json")
    if body is not None:
        full = json.loads(body)
        kept = {k: full[k] for k in ("chat_template", "model_max_length") if k in full}
        save("tokenizer_config.json", (json.dumps(kept, indent=1, sort_keys=True) + "\n").encode())
    for name in ("chat_template.jinja", "sentence_bert_config.json", "modules.json"):
        body = fetch(name)
        if body is None:
            continue
        save(name, body)
        if name != "modules.json":
            continue
        for module in json.loads(body):
            path = module.get("path") or ""
            if module.get("type", "").endswith(".Pooling") and "/" not in path and path not in ("", ".", ".."):
                pooling = fetch(path + "/config.json")
                if pooling is not None:
                    save(path + "/config.json", pooling)
    return wrote


def record_adapter(d, repo, sha, listed):
    """adapter_config.json as it is, and the safetensors header by two range requests."""
    wrote = []
    if "adapter_config.json" in listed:
        status, body = get(f"{HUB}/{repo}/resolve/{sha}/adapter_config.json")
        if status == 200:
            with open(os.path.join(d, "adapter_config.json"), "w") as f:
                json.dump(json.loads(body), f, indent=1, sort_keys=True)
                f.write("\n")
            wrote.append("adapter_config.json")
    if "adapter_model.safetensors" in listed:
        url = f"{HUB}/{repo}/resolve/{sha}/adapter_model.safetensors"
        status, body = get(url, (0, 7))
        size = int.from_bytes(body, "little")
        if status != 206 or len(body) != 8 or size > 4 << 20:
            raise SystemExit(f"{repo}: header length: status {status}, {len(body)} bytes, size {size}")
        status, body = get(url, (8, 7 + size))
        if status != 206 or len(body) != size:
            raise SystemExit(f"{repo}: header: status {status}, {len(body)} of {size} bytes")
        header = json.loads(body)
        header.pop("__metadata__", None)
        with open(os.path.join(d, "adapter_header.json"), "w") as f:  # a line per tensor
            f.write("{\n" + ",\n".join(
                f"{json.dumps(k)}: {json.dumps({'dtype': v['dtype'], 'shape': v['shape']})}" for k, v in sorted(header.items())) + "\n}\n")
        wrote.append("adapter_header.json")
    return wrote


def record(outdir, repo):
    status, body = get(f"{HUB}/api/models/{repo}/revision/main?blobs=true")
    if status != 200:
        raise SystemExit(f"{repo}: model info returned {status}")
    sha = json.loads(body)["sha"]
    status, body = get(f"{HUB}/api/models/{repo}/revision/{sha}?blobs=true")
    if status != 200:
        raise SystemExit(f"{repo}@{sha}: model info returned {status}")
    info = json.loads(body)
    trimmed = {
        "id": info.get("id"),
        "sha": info.get("sha"),
        "gated": info.get("gated", False),
        "pipeline_tag": info.get("pipeline_tag"),
        "cardData": {"license": (info.get("cardData") or {}).get("license")},
        "siblings": [{"rfilename": s["rfilename"], "size": s.get("size")} for s in info.get("siblings", [])],
    }
    base = (info.get("cardData") or {}).get("base_model")
    if base:
        trimmed["cardData"]["base_model"] = base
    d = os.path.join(outdir, repo.replace("/", "__"))
    os.makedirs(d, exist_ok=True)
    with open(os.path.join(d, "info.json"), "w") as f:
        json.dump(trimmed, f, indent=1, sort_keys=True)
        f.write("\n")

    cstatus, cbody = get(f"{HUB}/{repo}/resolve/{sha}/config.json")
    if cstatus == 200:
        with open(os.path.join(d, "config.json"), "w") as f:
            json.dump(json.loads(cbody), f, indent=1, sort_keys=True)
            f.write("\n")

    istatus = None
    if any(s["rfilename"] == "model.safetensors.index.json" for s in trimmed["siblings"]):
        istatus, ibody = get(f"{HUB}/{repo}/resolve/{sha}/model.safetensors.index.json")
        if istatus == 200:
            full = json.loads(ibody).get("weight_map", {})
            weight_map, seen = {}, set()
            for k in sorted(full):
                if full[k] not in seen:
                    seen.add(full[k])
                    weight_map[k] = full[k]
            with open(os.path.join(d, "index.json"), "w") as f:
                json.dump({"weight_map": weight_map}, f, indent=1, sort_keys=True)
                f.write("\n")

    listed = {s["rfilename"] for s in trimmed["siblings"]}
    extras = record_adapter(d, repo, sha, listed) if "adapter_config.json" in listed else record_extras(d, repo, sha, listed)

    meta = {"repo": repo, "sha": sha, "configStatus": cstatus, "indexStatus": istatus,
            "recorded": datetime.date.today().isoformat()}
    with open(os.path.join(d, "meta.json"), "w") as f:
        json.dump(meta, f, indent=1, sort_keys=True)
        f.write("\n")
    print(f"{repo:45} {sha[:12]} config={cstatus} index={istatus} files={len(trimmed['siblings'])} {' '.join(extras)}")


if __name__ == "__main__":
    if len(sys.argv) < 3:
        raise SystemExit(__doc__)
    for r in sys.argv[2:]:
        record(sys.argv[1], r)
