"""Generate the `podserve plan` goldens in testdata/cli/ from docs/design/cli.md's output rules
(spine tool, P01 T2). Independent of the Go code: it reads the recorded fixtures and the expected
formula (testdata/spine/profile/expected.py, written from docs/design/profile.md).

Usage: python3 -I testdata/spine/cli/gen_plan_goldens.py [--v04-text] [--out DIR]   (from the repo root)
Run it again whenever the formula changes; review the diff; commit. DIR defaults to testdata/cli.
P07 T2 added v0.5's lines (Kind, Tool calls, the quantisation) and cases. Until T6 and T12 land, testdata/cli
holds v0.4's goldens, and the new ones are parked (testdata/spine/existing-tests/README.md); --v04-text writes
the text as T6 leaves it: v0.5's decisions in v0.4's layout.

P03 T1 added the quota line and JSON object (docs/design/cli.md, plan "Quota"), computed here from
testdata/quota/regions-us-central1.json and the catalogue's metrics, as the CLI test harness's gcloud
fake answers: project my-project, region us-central1, spot. tests/docs.test.sh imports text() to
check cli.md's plan example.
"""
import json
import math
import os
import subprocess
import sys

ROOT = os.getcwd()
sys.path.insert(0, os.path.join(ROOT, "testdata", "spine", "profile"))
import expected as ref  # noqa: E402  (the reference formula, for running plan cases)

import yaml  # noqa: E402

GIB = 1 << 30
VLLM = "v0.32.0"


def gib1(n):
    return f"{math.floor(n / GIB * 10 + 0.5) / 10:.1f}"


def fixture(repo):
    d = os.path.join(ROOT, "testdata", "hf", repo.replace("/", "__"))
    info = json.load(open(os.path.join(d, "info.json")))
    cfg = os.path.join(d, "config.json")
    raw = json.load(open(cfg)) if os.path.exists(cfg) else None
    return info, raw


def plan(repo, request):
    catalog = yaml.safe_load(open(os.path.join(ROOT, "catalog", "gpus.yaml")))["gpus"]
    archs = ref.load_archs(ROOT)
    model = ref.load_model(os.path.join(ROOT, "testdata", "hf"), repo, bool(request.get("hasToken")))
    try:
        if request.get("lora"):
            return ref.plan_lora(model, request, catalog, archs, ref.load_rules(ROOT)), None
        return ref.plan(model, request, catalog, archs), None
    except ref.Refusal as r:
        return None, r


PROJECT, REGION = "my-project", "us-central1"
SERVED_AT = {"text": "/v1/chat/completions", "vision": "/v1/chat/completions (images inside the request)",
             "embed": "/v1/embeddings", "rerank": "/v1/rerank"}


def quota(result, spot=True):
    """The quota check for a profile, as quota.Check's JSON object."""
    catalog = yaml.safe_load(open(os.path.join(ROOT, "catalog", "gpus.yaml")))["gpus"]
    gpu = next(g for g in catalog if g["type"] == result["gpuType"])
    metric = gpu["quota"]["spot" if spot else "onDemand"]
    region = json.load(open(os.path.join(ROOT, "testdata", "quota", "regions-us-central1.json")))
    check = {"verdict": "", "project": PROJECT, "region": REGION, "capacity": "spot" if spot else "on-demand",
             "metric": metric, "need": result["gpuCount"], "limit": 0, "usage": 0, "free": 0, "why": ""}
    entry = next((q for q in region["quotas"] if q["metric"] == metric), None)
    # The spot fallback (D3; P03 T19 finding 5): a spot metric listed with limit 0 means the project
    # has no preemptible quota, and spot runs on the standard one. "_fallbackFrom" is for the text
    # line only; public() drops it from the JSON.
    if spot and entry is not None and math.floor(entry["limit"] + 0.5) == 0 and gpu["quota"].get("onDemand"):
        check.update(metric=gpu["quota"]["onDemand"], _fallbackFrom=metric)
        metric = check["metric"]
        entry = next((q for q in region["quotas"] if q["metric"] == metric), None)
    if entry is None:
        check.update(verdict="not-checked", why=f"{REGION} lists no {metric} quota")
        return check
    limit, usage = math.floor(entry["limit"] + 0.5), math.floor(entry["usage"] + 0.5)
    free = max(0, limit - usage)
    verdict = "zero" if limit == 0 else "short" if free < check["need"] else "enough"
    check.update(verdict=verdict, limit=limit, usage=usage, free=free)
    return check


def public(c):
    """quota.Check's JSON object: without the generator's private keys."""
    return {k: v for k, v in c.items() if not k.startswith("_")}


def quota_text(c):
    if c["verdict"] == "not-checked":
        return f"not checked ({c['why']})"
    metric = c["metric"] + (f" (no {c['_fallbackFrom']} quota)" if c.get("_fallbackFrom") else "")
    t = (f"{c['capacity']} {metric} in {c['region']}, project {c['project']}: "
         f"limit {c['limit']}, in use {c['usage']}, free {c['free']}, need {c['need']}")
    if c["verdict"] == "short":
        t += f" (short by {c['need'] - c['free']})"
    elif c["verdict"] == "zero":
        t += " (no quota)"
    return t


V04_TEXT = False  # --v04-text


def text(repo, request):
    info, raw = fixture(repo)
    result, refusal = plan(repo, request)
    if refusal:
        return 3, "", f"podserve: cannot serve {repo}: {refusal.message} ({refusal.code})\n"
    cfg = ref.parse_config(raw)
    tag = info.get("pipeline_tag")
    lic = (info.get("cardData") or {}).get("license") or "unknown licence"
    head = f"{tag}, {lic}" if tag else f"no pipeline tag, {lic}"
    r = result
    dep = "yes" if r["deployable"] else "no (podserve deploys nvidia-l4 only)"
    lines = [
        f"Model:        {repo} @ {info['sha'][:12]} ({head})",
        f"Architecture: {cfg['architectures'][0]} (supported by vLLM {VLLM})",
        f"Kind:         {r['kind']}, served at {SERVED_AT[r['kind']]}",
        *([f"Tool calls:   {r.get('toolParser') or 'off (podserve knows no tool-call format for this model)'}"]
          if r["kind"] in ("text", "vision") else []),
        f"Weights:      {gib1(r['weightsBytes'])} GiB, " + (r["quantization"] + ", " if r.get("quantization") else "") + f"served as {r['dtype']}",
        f"GPU:          {r['gpuCount']}x {r['gpuType']} on {r['shape']['machineType']} ({r['shape']['cpu']} CPU, {r['shape']['memory']})",
        f"Parallelism:  tensor-parallel {r['tensorParallelSize']}",
        f"Context:      {r['maxModelLen']} tokens (model maximum {r['modelMaxLen']})",
        "KV cache:     none" if r.get("noKVCache") else
        f"KV cache:     {gib1(r['kvCacheBytes'])} GiB, {r['tokenCapacity']} tokens, {r['seqsAtMaxLen']} sequence(s) at full context",
        *([f"LoRA:         {gib1(r['lora']['bytes'])} GiB, {r['lora']['maxLoras']} adapters at once, rank up to {r['lora']['maxLoraRank']}"]
          if r.get("lora") else []),
        f"Deployable:   {dep}",
        f"Quota:        {quota_text(quota(r))}",
    ] + [f"warning: {w}" for w in r["warnings"]]
    if V04_TEXT:
        lines = [l for l in lines if not l.startswith(("Kind:", "Tool calls:"))]
    return 0, "\n".join(lines) + "\n", ""


def as_json(repo, request):
    info, _ = fixture(repo)
    result, refusal = plan(repo, request)
    model = {"repo": repo, "revision": info["sha"], "pipelineTag": info.get("pipeline_tag") or "",
             "license": (info.get("cardData") or {}).get("license") or "",
             "gated": info.get("gated") in ("auto", "manual")}
    if refusal:
        return 3, json.dumps({"model": model, "refusal": {"code": refusal.code, "message": refusal.message}}, indent=2) + "\n", ""
    return 0, json.dumps({"model": model, "profile": result, "quota": public(quota(result))}, indent=2) + "\n", ""


def size(n):
    """A size as `status` writes it: MiB below 1 GiB, else GiB."""
    return f"{gib1(n)} GiB" if n >= GIB else f"{math.floor(n / (1 << 20) * 10 + 0.5) / 10:.1f} MiB"


def adapter(repo, request):
    """(adapter info, result, refusal) of `plan` on an adapter (cli.md, "An adapter"; P08 T2)."""
    fixtures = os.path.join(ROOT, "testdata", "hf")
    info, _ = fixture(repo)
    a = ref.load_adapter(fixtures, repo, False)
    base = request.get("base") or a["config"]["baseModel"]
    try:
        r = ref.check_adapter(a, ref.load_model(fixtures, base, False), base, request, ref.load_archs(ROOT), ref.load_rules(ROOT))
        return info, r, None
    except ref.Refusal as e:
        return info, None, e


def adapter_text(repo, request):
    info, r, refusal = adapter(repo, request)
    if refusal:
        return 3, "", f"podserve: cannot serve {repo}: {refusal.message} ({refusal.code})\n"
    lic = (info.get("cardData") or {}).get("license") or "unknown licence"
    made = "" if r["namedBase"].lower() == r["base"].lower() else f" (made on {r['namedBase']})"
    lines = [f"Adapter:      {repo} @ {info['sha'][:12]} ({lic})", f"Base:         {r['base']}{made}",
             f"Rank:         {r['rank']} (limit {request.get('maxLoraRank', 32)})",
             f"Changes:      {', '.join(r['targetModules'])} on {r['layers']} layers", f"Weights:      {size(r['sizeBytes'])}"]
    return 0, "\n".join(lines + [f"warning: {w}" for w in r["warnings"]]) + "\n", ""


def adapter_json(repo, request):
    info, r, refusal = adapter(repo, request)
    if refusal:
        a = {"repo": repo, "revision": info["sha"], "license": (info.get("cardData") or {}).get("license") or "",
             "gated": info.get("gated") in ("auto", "manual")}
        return 3, json.dumps({"adapter": a, "refusal": {"code": refusal.code, "message": refusal.message}}, indent=2) + "\n", ""
    return 0, json.dumps({"adapter": r}, indent=2) + "\n", ""


def write(outdir, name, args, code, out, err):
    path = os.path.join(outdir, name + ".golden")
    with open(path, "w") as f:
        f.write(f"args: {json.dumps(args)}\nexit: {code}\n--- stdout\n{out}--- stderr\n{err}")


CASES = [
    ("plan-qwen3-8b", ["plan", "hf://Qwen/Qwen3-8B"], "Qwen/Qwen3-8B", {}, text),
    ("plan-qwen3-8b-json", ["plan", "hf://Qwen/Qwen3-8B", "-o", "json"], "Qwen/Qwen3-8B", {}, as_json),
    ("plan-qwen3-8b-two-gpus", ["plan", "hf://Qwen/Qwen3-8B", "--gpu", "nvidia-l4", "--gpus", "2"], "Qwen/Qwen3-8B",
     {"gpuType": "nvidia-l4", "gpuCount": 2}, text),
    ("plan-ministral-no-tag", ["plan", "hf://mistralai/Ministral-8B-Instruct-2410"], "mistralai/Ministral-8B-Instruct-2410", {}, text),
    ("plan-gpt2-legacy", ["plan", "hf://openai-community/gpt2"], "openai-community/gpt2", {}, text),
    ("plan-qwen3-235b-not-deployable", ["plan", "hf://Qwen/Qwen3-235B-A22B"], "Qwen/Qwen3-235B-A22B", {}, text),
    ("plan-whisper-refused", ["plan", "hf://openai/whisper-large-v3-turbo"], "openai/whisper-large-v3-turbo", {}, text),
    ("plan-gated-no-token", ["plan", "hf://meta-llama/Llama-3.1-8B-Instruct"], "meta-llama/Llama-3.1-8B-Instruct", {}, text),
    ("plan-deepseek-v3-does-not-fit", ["plan", "hf://deepseek-ai/DeepSeek-V3"], "deepseek-ai/DeepSeek-V3", {}, text),
    ("plan-lora-refused-json", ["plan", "hf://llamafactory/tiny-random-Llama-3-lora", "-o", "json"], "llamafactory/tiny-random-Llama-3-lora", {}, as_json),
]

# T12's: v0.5's lines and --task, and one run per new refusal (AC5).
CASES_T12 = [
    ("plan-vision", ["plan", "hf://Qwen/Qwen3-VL-4B-Instruct"], "Qwen/Qwen3-VL-4B-Instruct", {}, text),
    ("plan-embedding", ["plan", "hf://Qwen/Qwen3-Embedding-0.6B"], "Qwen/Qwen3-Embedding-0.6B", {}, text),
    ("plan-embedding-encoder", ["plan", "hf://intfloat/e5-small-v2"], "intfloat/e5-small-v2", {}, text),
    ("plan-embedding-encoder-json", ["plan", "hf://intfloat/e5-small-v2", "-o", "json"], "intfloat/e5-small-v2", {}, as_json),
    ("plan-reranker", ["plan", "hf://BAAI/bge-reranker-v2-m3"], "BAAI/bge-reranker-v2-m3", {}, text),
    ("plan-awq", ["plan", "hf://Qwen/Qwen3-14B-AWQ"], "Qwen/Qwen3-14B-AWQ", {}, text),
    ("plan-awq-json", ["plan", "hf://Qwen/Qwen3-14B-AWQ", "-o", "json"], "Qwen/Qwen3-14B-AWQ", {}, as_json),
    ("plan-no-tool-calls", ["plan", "hf://mistralai/Mistral-7B-Instruct-v0.3"], "mistralai/Mistral-7B-Instruct-v0.3", {}, text),
    ("plan-task-embed", ["plan", "hf://Qwen/Qwen3-8B", "--task", "embed"], "Qwen/Qwen3-8B", {"task": "embed"}, text),
    ("plan-task-mismatch", ["plan", "hf://intfloat/e5-small-v2", "--task", "generate"], "intfloat/e5-small-v2", {"task": "generate"}, text),
    ("plan-task-mismatch-json", ["plan", "hf://intfloat/e5-small-v2", "--task=rerank", "-o", "json"], "intfloat/e5-small-v2", {"task": "rerank"}, as_json),
    ("plan-diffusion-refused", ["plan", "hf://stabilityai/stable-diffusion-xl-base-1.0"], "stabilityai/stable-diffusion-xl-base-1.0", {}, text),
    ("plan-video-refused", ["plan", "hf://llava-hf/LLaVA-NeXT-Video-7B-hf"], "llava-hf/LLaVA-NeXT-Video-7B-hf", {}, text),
    ("plan-lora-refused", ["plan", "hf://llamafactory/tiny-random-Llama-3-lora"], "llamafactory/tiny-random-Llama-3-lora", {}, text),
    ("plan-classifier-refused", ["plan", "hf://nlptown/bert-base-multilingual-uncased-sentiment"], "nlptown/bert-base-multilingual-uncased-sentiment", {}, text),
    ("plan-reranker-refused", ["plan", "hf://Qwen/Qwen3-Reranker-0.6B"], "Qwen/Qwen3-Reranker-0.6B", {}, text),
    ("plan-pooling-refused", ["plan", "hf://sentence-transformers/LaBSE"], "sentence-transformers/LaBSE", {}, text),
    ("plan-quantization-refused", ["plan", "hf://unsloth/Qwen3-8B-bnb-4bit"], "unsloth/Qwen3-8B-bnb-4bit", {}, text),
]
# P08 T12's: LoRA on a base, and adapters. The two plan-lora-refused goldens take the place of v0.5's (S26).
OWL, HIP, TINY = "Sauers/Qwen3-8B-tawny-owl-128-neurons", "YixuanEvenXu/Qwen3-8B-HIP-adapter", "llamafactory/tiny-random-Llama-3-lora"
LLAMA = "hensmth/Llama-3.1-8B-Instruct-NullSpace-LoRA-GRPO"
ASK, UNSLOTH = "koiralasmn/askdafa-qwen3-8b-lora", "unsloth/Meta-Llama-3.1-8B-Instruct"
DEFAULTS = {"maxLoras": 4, "maxLoraRank": 32}
CASES_P08 = [
    ("plan-lora-base", ["plan", "hf://Qwen/Qwen3-8B", "--lora"], "Qwen/Qwen3-8B", {"lora": DEFAULTS}, text),
    ("plan-lora-base-json", ["plan", "hf://Qwen/Qwen3-8B", "--lora", "-o", "json"], "Qwen/Qwen3-8B", {"lora": DEFAULTS}, as_json),
    ("plan-lora-base-limits", ["plan", "hf://Qwen/Qwen3-8B", "--max-loras", "2"], "Qwen/Qwen3-8B", {"lora": {"maxLoras": 2, "maxLoraRank": 32}}, text),
    ("plan-lora-base-no-room", ["plan", "hf://Qwen/Qwen3-8B", "--max-loras", "4", "--max-lora-rank", "128"], "Qwen/Qwen3-8B",
     {"lora": {"maxLoras": 4, "maxLoraRank": 128}}, text),
    ("plan-lora-base-vision-refused", ["plan", "hf://Qwen/Qwen3-VL-4B-Instruct", "--lora"], "Qwen/Qwen3-VL-4B-Instruct", {"lora": DEFAULTS}, text),
    ("plan-lora-base-two-gpus-refused", ["plan", "hf://Qwen/Qwen3-8B", "--lora", "--gpus", "2"], "Qwen/Qwen3-8B", {"lora": DEFAULTS, "gpuCount": 2}, text),
    ("plan-adapter", ["plan", "hf://" + OWL], OWL, {}, adapter_text),
    ("plan-adapter-json", ["plan", "hf://" + OWL, "-o", "json"], OWL, {}, adapter_json),
    ("plan-adapter-one-hop", ["plan", "hf://" + LLAMA], LLAMA, {}, adapter_text),
    ("plan-adapter-rank-refused", ["plan", "hf://" + HIP], HIP, {}, adapter_text),
    ("plan-adapter-rank-limit", ["plan", "hf://" + HIP, "--max-lora-rank", "128"], HIP, {"maxLoraRank": 128}, adapter_text),
    ("plan-adapter-mismatch-refused", ["plan", "hf://" + ASK, "--base", "hf://" + UNSLOTH], ASK, {"base": UNSLOTH}, adapter_text),
    ("plan-adapter-shapes-refused", ["plan", "hf://" + ASK, "--base", "hf://" + UNSLOTH, "--allow-base-mismatch"], ASK,
     {"base": UNSLOTH, "allowBaseMismatch": True}, adapter_text),
    ("plan-adapter-gated-base", ["plan", "hf://" + LLAMA, "--base", "hf://meta-llama/Llama-3.1-8B-Instruct"], LLAMA,
     {"base": "meta-llama/Llama-3.1-8B-Instruct"}, adapter_text),
    ("plan-lora-refused", ["plan", "hf://" + TINY, "--base", "hf://Qwen/Qwen3-8B"], TINY, {"base": "Qwen/Qwen3-8B"}, adapter_text),
    ("plan-lora-refused-json", ["plan", "hf://" + TINY, "--base", "hf://Qwen/Qwen3-8B", "-o", "json"], TINY, {"base": "Qwen/Qwen3-8B"}, adapter_json),
]
# Usage errors, before any Hub call.
USAGE_P08 = [
    ("plan-bad-max-loras", ["plan", "hf://Qwen/Qwen3-8B", "--max-loras", "9"], "--max-loras must be between 1 and 8"),
    ("plan-bad-max-lora-rank", ["plan", "hf://Qwen/Qwen3-8B", "--max-lora-rank", "48"], "--max-lora-rank must be one of 8, 16, 32, 64, 128"),
    ("plan-adapter-model-flag", ["plan", "hf://" + OWL, "--gpus", "2", "--task", "embed"], OWL + " is a LoRA adapter; --task is for a model"),
]
# A usage error, before any Hub call (docs/design/cli.md, plan).
BAD_TASK = (2, "", "podserve: unknown task classify; want auto, generate, embed or rerank\n")

if __name__ == "__main__":
    outdir = os.path.join(ROOT, "testdata", "cli")
    args = sys.argv[1:]
    if "--v04-text" in args:
        args.remove("--v04-text")
        V04_TEXT = True
    if args[:1] == ["--out"]:
        outdir = args[1]
    os.makedirs(outdir, exist_ok=True)
    if args[-1:] == ["--p08"]:  # P08 T12's only
        for name, argv, repo, request, fn in CASES_P08:
            write(outdir, name, argv, *fn(repo, request))
        for name, argv, message in USAGE_P08:
            write(outdir, name, argv, 2, "", f"podserve: {message}\n")
        sys.exit(0)
    cases = CASES if V04_TEXT else CASES + CASES_T12
    for name, argv, repo, request, fn in cases:
        write(outdir, name, argv, *fn(repo, request))
    if not V04_TEXT:
        write(outdir, "plan-bad-task", ["plan", "hf://Qwen/Qwen3-8B", "--task", "classify"], *BAD_TASK)
    print(f"wrote the plan goldens to {outdir}")
