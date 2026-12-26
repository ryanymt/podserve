"""Generate v0.5's render goldens from the ones before and the contract (spine tool, P07 T2).

Independent of the Go code: the pod's shape is qwen3-8b.golden.yaml's, each kind's arguments are written here from
docs/design/platform.md "The arguments of each kind", the numbers come from testdata/spine/profile/expected.py, and the
cache key is hashed here.

Usage: python3 -I testdata/spine/render/gen_goldens.py [--out DIR]   (from the repo root)
DIR defaults to testdata/render. It writes qwen3-8b and qwen3-14b.golden.yaml with their tool parser, kinds/*.golden.yaml
(the Deployment alone, for one model of each kind), autoscaling/no-kv-cache.golden.yaml and gateway/install.golden.yaml
(the router's memory). Running it again changes nothing.
"""
import argparse
import hashlib
import json
import os
import re
import sys

ROOT = os.getcwd()
sys.path.insert(0, os.path.join(ROOT, "testdata", "spine", "profile"))
import expected as ref  # noqa: E402

import yaml  # noqa: E402

RENDER = os.path.join(ROOT, "testdata", "render")
# name -> (repo, the arguments of its kind, the launcher's --kind, the environment it adds)
TOOLS = ["--enable-auto-tool-choice", "--tool-call-parser=hermes"]
KINDS = {
    "text-awq": ("Qwen/Qwen3-14B-AWQ", TOOLS, None, []),
    "vision": ("Qwen/Qwen3-VL-4B-Instruct", ["--allowed-media-domains=none (send the image inside the request)"] + TOOLS, None,
               [{"name": "VLLM_MEDIA_URL_ALLOW_REDIRECTS", "value": "0"}]),
    "embed": ("Qwen/Qwen3-Embedding-0.6B", ["--runner=pooling", "--convert=embed"], "embed", []),
    "embed-encoder": ("intfloat/e5-small-v2", ["--runner=pooling"], "embed", []),
    "rerank": ("BAAI/bge-reranker-v2-m3", ["--runner=pooling"], "rerank", []),
}


def read(*path):
    with open(os.path.join(RENDER, *path)) as f:
        return f.read()


def cache_key(container, repo, revision):
    args = container["args"][container["args"].index("--") + 1:]
    lines = ["podserve-cache-key v1", "image=" + container["image"].split("@", 1)[1], "gpu=nvidia-l4", "runtime=runc",
             f"model={repo}@{revision}"]
    skip = ("--served-model-name=", "--port=", "--shutdown-timeout=")
    lines += ["arg=" + a for a in args[3:] if not a.startswith(skip)]
    return "k" + hashlib.sha256("".join(x + "\n" for x in lines).encode()).hexdigest()[:20]


def env_hash(env):
    return hashlib.sha256("".join(f"{e['name']}={e['value']}\n" for e in env).encode()).hexdigest()[:12]


def with_tools(text, repo, revision):
    """The golden's text with hermes's two arguments after --dtype, and the cache key that follows."""
    for a in TOOLS:
        text = text.replace(f"        - {a}\n", "")
    text = re.sub(r"(        - --dtype=\S+\n)", lambda m: m.group(1) + "".join(f"        - {a}\n" for a in TOOLS), text, count=1)
    container = list(yaml.safe_load_all(text))[2]["spec"]["template"]["spec"]["containers"][0]
    old = re.search(r"podserve\.dev/cache-key: (k\w{20})", text).group(1)
    return text.replace(old, cache_key(container, repo, revision))


def kind_deployment(base, name, repo, args, launcher_kind, env, catalog, archs):
    model = ref.load_model(os.path.join(ROOT, "testdata", "hf"), repo, False)
    p = ref.plan(model, {}, catalog, archs)
    with open(os.path.join(ROOT, "testdata", "hf", repo.replace("/", "__"), "info.json")) as f:
        rev = json.load(f)["sha"]
    dump = json.dumps(base).replace("b968826d9c46dd6066d109eabc6255188de91218", rev).replace("Qwen/Qwen3-8B", repo).replace("qwen3-8b", name)
    d = json.loads(dump)
    c = d["spec"]["template"]["spec"]["containers"][0]
    c["env"] += env
    c["resources"]["requests"].update(cpu=p["shape"]["cpu"], memory=p["shape"]["memory"])
    out = []
    for a in c["args"]:
        if a in TOOLS:
            continue
        flag = a.split("=")[0]
        if flag == "--max-model-len":
            a = f"{flag}={p['maxModelLen']}"
        elif flag == "--env-hash":
            a = f"{flag}={env_hash(c['env'])}"
        elif a == "--" and launcher_kind:
            out.append("--kind=" + launcher_kind)
        elif flag == "--dtype":
            out += [f"{flag}={p['dtype']}"] + args
            continue
        out.append(a)
    c["args"] = out
    assert p["gpuCount"] == 1 and p["kind"] == ("text" if name == "text-awq" else launcher_kind or "vision"), p
    key = cache_key(c, repo, rev)
    c["args"] = ["--cache-key=" + key if a.startswith("--cache-key=") else a for a in c["args"]]
    d["spec"]["template"]["metadata"]["labels"]["podserve.dev/cache-key"] = key
    return d


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", default=RENDER)
    outdir = ap.parse_args().out

    def write(text, *path):
        dest = os.path.join(outdir, *path)
        os.makedirs(os.path.dirname(dest), exist_ok=True)
        with open(dest, "w") as f:
            f.write(text)

    with open(os.path.join(ROOT, "catalog", "gpus.yaml")) as f:
        catalog = yaml.safe_load(f)["gpus"]
    archs = ref.load_archs(ROOT)
    eight = with_tools(read("qwen3-8b.golden.yaml"), "Qwen/Qwen3-8B", "b968826d9c46dd6066d109eabc6255188de91218")
    write(eight, "qwen3-8b.golden.yaml")
    write(with_tools(read("qwen3-14b.golden.yaml"), "Qwen/Qwen3-14B", "40c069824f4251a91eefaf281ebe4c544efd3e18"), "qwen3-14b.golden.yaml")
    base = list(yaml.safe_load_all(eight))[2]
    for name, (repo, args, kind, env) in KINDS.items():
        d = kind_deployment(base, name, repo, args, kind, env, catalog, archs)
        write(yaml.safe_dump(d, sort_keys=False, width=1000), "kinds", name + ".golden.yaml")
    docs = list(yaml.safe_load_all(read("autoscaling", "qwen3-8b.golden.yaml")))
    del docs[0]["spec"]["metrics"][0]["pod"]["containers"][0]["metrics"][1]
    del docs[1]["spec"]["metrics"][1]
    write(yaml.safe_dump_all(docs, width=1000), "autoscaling", "no-kv-cache.golden.yaml")
    install = read("gateway", "install.golden.yaml")
    assert install.count("memory: 512Mi") + install.count("memory: 1Gi") >= 1
    write(install.replace("memory: 512Mi", "memory: 1Gi"), "gateway", "install.golden.yaml")


if __name__ == "__main__":
    main()
