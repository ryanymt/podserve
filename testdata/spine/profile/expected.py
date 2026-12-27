"""Reference implementation of docs/design/profile.md, written independently of pkg/profile (Go).

Usage: python3 -I testdata/spine/profile/expected.py --fixtures testdata/hf \
           --catalog catalog/gpus.yaml --out DIR

Reads testdata/profile/plan-cases.json, loads each case's fixture the way pkg/hf would (the tables in
pkg/hf/types.go), applies the case's "model" changes, and writes into DIR:
  detect-expected.json   what profile.Detect returns or refuses, per case (P07 T5)
  plan-expected.json     what profile.Plan returns or refuses, per case (P07 T6)
  lora-expected.json     the same for lora-cases.json, whose requests turn LoRA on (P08 T6)
  adapter-expected.json  what profile.CheckAdapter returns or refuses, per case of adapter-cases.json (P08 T5)
tests/profile-expected.test.sh regenerates them and fails on any difference, so the document, this script and
pkg/profile's tests can't drift apart. Spine file (P01 T2; rewritten for v0.5's kinds by P07 T2, which left
v0.4's rules in expected_v04.py until T6 lands); needs PyYAML (test only).
"""
import argparse
import json
import math
import os
import re

import yaml

# Constants: copies of pkg/profile/types.go.
DEFAULT_GPU_MEMORY_PERCENT = 90
MIN_CONTEXT_TOKENS = 4096
CONTEXT_STEP_TOKENS = 1024
KV_BYTES_PER_ELEMENT = 2
GPU_COUNTS = [1, 2, 4, 8]
MIB = 1024 * 1024
GIB = 1024 * MIB
VLLM_VERSION = "v0.32.0"

ALIASES = {
    "hiddenSize": ["hidden_size", "n_embd", "d_model"],
    "numHiddenLayers": ["num_hidden_layers", "n_layer", "num_layers"],
    "numAttentionHeads": ["num_attention_heads", "n_head"],
    "numKeyValueHeads": ["num_key_value_heads"],
    "headDim": ["head_dim"],
    "maxPositionEmbeddings": ["max_position_embeddings", "n_positions", "max_sequence_length", "seq_length"],
    "dtype": ["dtype", "torch_dtype"],
    "kvLoraRank": ["kv_lora_rank"],
    "qkRopeHeadDim": ["qk_rope_head_dim"],
    "intermediateSize": ["intermediate_size"],
}

# Pipeline tags of what podserve doesn't serve, whatever the architecture.
UNSERVED_TAGS = set("""
audio-classification audio-text-to-text audio-to-audio automatic-speech-recognition text-to-audio text-to-speech
voice-activity-detection
image-text-to-video image-to-video text-to-video video-classification video-text-to-text video-to-video
image-text-to-image image-to-3d image-to-image text-to-3d text-to-image unconditional-image-generation
depth-estimation image-classification image-feature-extraction image-segmentation keypoint-detection
mask-generation object-detection zero-shot-image-classification zero-shot-object-detection
graph-ml reinforcement-learning robotics tabular-classification tabular-regression time-series-forecasting
""".split())
EMBED_TAGS = {"feature-extraction", "sentence-similarity"}
RERANK_TAGS = {"text-ranking"}

POOLING_TYPES = {"sentence_transformers.models.Pooling", "sentence_transformers.sentence_transformer.modules.pooling.Pooling"}
NORMALIZE_TYPES = {"sentence_transformers.models.Normalize", "sentence_transformers.base.modules.normalize.Normalize",
                   "sentence_transformers.sentence_transformer.modules.normalize.Normalize"}
SERVED_POOLING = {"cls", "cls_token", "last", "lasttoken", "mean", "mean_tokens"}

QWEN = {"Qwen2ForCausalLM", "Qwen2MoeForCausalLM", "Qwen3ForCausalLM", "Qwen3MoeForCausalLM", "Qwen3NextForCausalLM",
        "Qwen2VLForConditionalGeneration", "Qwen2_5_VLForConditionalGeneration", "Qwen3VLForConditionalGeneration",
        "Qwen3VLMoeForConditionalGeneration", "Qwen3_5ForConditionalGeneration", "Qwen3_5MoeForConditionalGeneration"}

SERVES = "podserve serves text, vision, embedding and reranker models only"


class Refusal(Exception):
    def __init__(self, code, message):
        super().__init__(code)
        self.code, self.message = code, message


# ---- reading a revision ----------------------------------------------------------------------------------

def lookup(top, keys):
    for scope in (top, top.get("text_config") or {}):
        for k in keys:
            if scope.get(k) is not None:
                return scope[k]
    return None


def parse_quant(q):
    out = {"bits": int(q.get("bits") or 0), "type": "", "format": q.get("format") or "", "activationBits": 0,
           "mixed": False, "sparse": (q.get("sparsity_config") or {}).get("format") not in (None, "", "dense")}
    groups = [g for _, g in sorted((q.get("config_groups") or {}).items())]
    if groups:
        weights = [(int((g.get("weights") or {}).get("num_bits") or 0), (g.get("weights") or {}).get("type") or "") for g in groups]
        out["bits"], out["type"] = weights[0]
        out["mixed"] = len(set(weights)) > 1
        acts = [int((g.get("input_activations") or {}).get("num_bits") or 0) for g in groups]
        out["activationBits"] = min([a for a in acts if a > 0], default=0)
    return out


def parse_config(raw):
    cfg = {}
    for field, keys in ALIASES.items():
        v = lookup(raw, keys)
        cfg[field] = (v or "") if field == "dtype" else int(v or 0)
    cfg["architectures"] = list(raw.get("architectures") or [])
    q = lookup(raw, ["quantization_config", "compression_config"]) or {}
    cfg["quantMethod"] = q.get("quant_method") or ""
    cfg["quant"] = parse_quant(q)
    cfg["numLabels"] = int(lookup(raw, ["num_labels"]) or len(lookup(raw, ["id2label"]) or {}))
    return cfg


def load_model(fixtures, repo, has_token):
    d = os.path.join(fixtures, repo.replace("/", "__"))

    def read(name):
        p = os.path.join(d, name)
        return json.load(open(p)) if os.path.exists(p) else None

    info = read("info.json")
    gated = info.get("gated") in ("auto", "manual")
    model = {
        "pipelineTag": info.get("pipeline_tag") or "", "gated": gated,
        "files": [{"name": s["rfilename"], "size": s.get("size") or 0} for s in info["siblings"]],
        "indexWeightFiles": None, "config": None,
        "chatTemplate": "", "tokenizerMaxLength": 0, "modules": None, "poolingModes": None, "maxSeqLength": 0,
    }
    index = read("index.json")
    if index is not None:
        model["indexWeightFiles"] = sorted(set(index["weight_map"].values()))
    if gated and not has_token:
        return model
    raw = read("config.json")
    if raw is not None:
        model["config"] = parse_config(raw)
    tok = read("tokenizer_config.json") or {}
    n = tok.get("model_max_length")
    if isinstance(n, (int, float)) and 1 <= n <= 2**31 - 1:
        model["tokenizerMaxLength"] = int(n)
    t = tok.get("chat_template")
    if isinstance(t, list):
        named = {e["name"]: e["template"] for e in t}
        t = named.get("tool_use") or named.get("default")
    jinja = os.path.join(d, "chat_template.jinja")
    model["chatTemplate"] = open(jinja).read() if os.path.exists(jinja) else (t or "")
    model["modules"] = [{"type": m["type"], "path": m["path"]} for m in read("modules.json") or []] or None
    model["maxSeqLength"] = int((read("sentence_bert_config.json") or {}).get("max_seq_length") or 0)
    for m in model["modules"] or []:
        if m["type"] in POOLING_TYPES:
            pooling = read(m["path"] + "/config.json") or {}
            modes = [k[len("pooling_mode_"):] for k, v in pooling.items() if k.startswith("pooling_mode_") and v is True]
            named = pooling.get("pooling_mode")
            modes += [named] if isinstance(named, str) else list(named or [])
            model["poolingModes"] = sorted(modes) or None
            break
    return model


def merge(model, changes):
    """A case's changes onto a model, as Go's json.Unmarshal onto the struct does: objects merge, the rest replaces."""
    for k, v in changes.items():
        if isinstance(v, dict) and isinstance(model.get(k), dict):
            merge(model[k], v)
        else:
            model[k] = v
    return model


# ---- the rules -------------------------------------------------------------------------------------------

def load_archs(root):
    archs = {}
    for l in open(os.path.join(root, "catalog", f"vllm-{VLLM_VERSION}-architectures.txt")):
        if l.strip() and not l.startswith("#"):
            archs[l.strip()] = ("text", False)
    kinds = yaml.safe_load(open(os.path.join(root, "catalog", "kinds.yaml")))
    for key, role in (("vision", ("vision", False)), ("embedEncoders", ("embed", True)), ("embedDecoders", ("embed", False)),
                      ("rerankEncoders", ("rerank", True))):
        for a in kinds[key]:
            assert a not in archs, a
            archs[a] = role
    return archs


def tool_parser(arch, template):
    if arch == "GptOssForCausalLM":
        return "openai" if template else ""
    if arch in QWEN and "<tool_call>" in template and "<function=" in template:
        return "qwen3_xml"
    if (arch in QWEN or arch in ("LlamaForCausalLM", "MistralForCausalLM")) and "<tool_call>" in template and '"name"' in template:
        return "hermes"
    if arch == "LlamaForCausalLM" and '"parameters"' in template and ("<|python_tag|>" in template or "ipython" in template):
        return "llama3_json"
    return ""


def quantization(cfg, arch):
    method, q = cfg["quantMethod"], cfg["quant"]
    if not method:
        return ""
    bits = f" {q['bits']}-bit" if q["bits"] else ""
    if method == "awq" and q["bits"] == 4 or method == "gptq" and q["bits"] in (4, 8):
        return method + bits
    if method == "fp8" or method == "mxfp4" and arch == "GptOssForCausalLM":
        return method
    what = method
    if method in ("awq", "gptq"):
        what += bits
    elif method == "mxfp4":
        what += f" on {arch}"
    elif method == "compressed-tensors":
        scheme = (q["format"], q["bits"], q["type"])
        if (scheme in (("pack-quantized", 4, "int"), ("int-quantized", 8, "int"), ("float-quantized", 8, "float"))
                and q["activationBits"] in (0, 8) and not q["mixed"] and not q["sparse"]):
            return f"compressed-tensors {q['bits']}-bit {q['type']}"
        what += (f" {q['format']}" if q["format"] else "") + (f"{bits} {q['type']}".rstrip() if q["bits"] else "")
        if q["activationBits"] not in (0, 8):
            what += f" with {q['activationBits']}-bit activations"
        if q["mixed"]:
            what += " in mixed groups"
        if q["sparse"]:
            what += " with sparsity"
    raise Refusal("UNSUPPORTED_QUANTIZATION", f"its weights are quantised as {what}; podserve serves awq (4-bit), gptq (4- and 8-bit), fp8, "
                                              "compressed-tensors (4- and 8-bit int, 8-bit float) and gpt-oss's mxfp4 only")


def check_pooling(model, arch, warnings):
    pooling = None
    for m in model["modules"] or []:
        if m["type"] in POOLING_TYPES:
            pooling = pooling or m
        elif m["type"] not in NORMALIZE_TYPES and m["type"].rsplit(".", 1)[-1] != "Transformer":
            raise Refusal("UNSUPPORTED_POOLING", f"modules.json has a {m['type']} module; podserve serves embedding models made of "
                                                 "Transformer, Pooling and Normalize modules only")
    if pooling is None:
        warnings.append(f"the repository has no pooling settings; vLLM uses its default for {arch}")
        return
    if not re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9._-]*", pooling["path"]):
        raise Refusal("UNSUPPORTED_POOLING", f"modules.json has its Pooling module in {json.dumps(pooling['path'])}; podserve reads a plain folder name only")
    name = pooling["path"] + "/config.json"
    if name not in [f["name"] for f in model["files"]]:
        raise Refusal("UNSUPPORTED_POOLING", f"modules.json needs {name}, which is not in the repository")
    modes = model["poolingModes"] or []
    if len(modes) != 1 or modes[0] not in SERVED_POOLING:
        raise Refusal("UNSUPPORTED_POOLING", f"its pooling mode is {' + '.join(modes) or 'not stated'}; podserve serves one of cls, lasttoken and mean")


def detect(model, req, archs):
    task = req.get("task") or "auto"
    tag = model["pipelineTag"]
    names = {f["name"] for f in model["files"]}
    if "adapter_config.json" in names and "config.json" not in names:
        raise Refusal("LORA_ADAPTER", "the repository is a LoRA adapter, not a whole model; deploy it beside its base model with --base NAME (an Adapter object)")
    if "model_index.json" in names:
        raise Refusal("UNSUPPORTED_KIND", f"it is a diffusion pipeline (model_index.json); {SERVES}")
    wrong_tag = Refusal("UNSUPPORTED_KIND", f"its Hub pipeline tag is {tag}; {SERVES} (if the tag is wrong, set spec.model.task, or --task)")
    if task == "auto" and tag in UNSERVED_TAGS:
        raise wrong_tag
    if model["gated"] and not req.get("hasToken"):
        raise Refusal("GATED_NO_TOKEN", "the model is gated; set HF_TOKEN to a token whose owner has accepted its licence")
    cfg = model["config"]
    if cfg is None:
        raise Refusal("INVALID_CONFIG", "config.json is unreadable or incomplete: config.json could not be read")
    if not cfg["architectures"]:
        raise Refusal("INVALID_CONFIG", "config.json is unreadable or incomplete: no architectures")
    arch = cfg["architectures"][0]
    if arch not in archs:
        raise Refusal("UNSUPPORTED_ARCHITECTURE", f"architecture {arch} is not one podserve serves on vLLM {VLLM_VERSION}")
    role, encoder = archs[arch]
    warnings, convert = [], ""
    tag_on_arch = Refusal("UNSUPPORTED_KIND", f"its Hub pipeline tag is {tag}, which podserve does not serve on {arch}")
    causal = role == "text" and arch.endswith("ForCausalLM")

    if causal and (task == "rerank" or task == "auto" and tag in RERANK_TAGS):
        served = ", ".join(sorted(a for a, (r, _) in archs.items() if r == "rerank"))
        raise Refusal("UNSUPPORTED_RERANKER", f"it is a reranker on the text-generation architecture {arch}, which needs settings podserve does not have; "
                                              f"podserve serves rerankers on {served}")
    can = {"text": ["generate", "embed"] if causal else ["generate"], "vision": ["generate"], "embed": ["embed"], "rerank": ["rerank"]}[role]
    if task != "auto" and task not in can:
        raise Refusal("TASK_MISMATCH", f"spec.model.task is {task}, but podserve serves {arch} only as {can[0]}")

    kind = role
    if role == "rerank" and cfg["numLabels"] != 1:
        n = f"{cfg['numLabels']} labels" if cfg["numLabels"] else "no stated number of labels (two by default)"
        raise Refusal("NOT_A_RERANKER", f"{arch} with {n} is a classifier, not a reranker; podserve serves only one with one label")
    if role == "vision" and task == "auto" and tag in EMBED_TAGS | RERANK_TAGS:
        raise tag_on_arch
    if role == "text" and (task == "embed" or task == "auto" and tag in EMBED_TAGS):
        if not causal:
            raise tag_on_arch
        kind, convert = "embed", "embed"
    elif role == "text" and task == "auto":
        if tag in RERANK_TAGS:
            raise tag_on_arch
        if tag not in ("", "text-generation"):
            raise wrong_tag
        if not tag:
            warnings.append(f"model has no pipeline_tag; treating it as text-generation because its architecture is {arch}")
        if any(m["type"] in POOLING_TYPES for m in model["modules"] or []):
            warnings.append("modules.json has a Pooling module, so this may be an embedding model; it is served as text generation "
                            "(spec.model.task embed, or --task embed, serves it as an embedding model)")

    if kind == "embed":
        check_pooling(model, arch, warnings)
    quant = quantization(cfg, arch)
    parser = tool_parser(arch, model["chatTemplate"]) if kind in ("text", "vision") and not req.get("noToolParser") else ""
    return {"kind": kind, "convert": convert, "quantization": quant, "toolParser": parser, "noKVCache": encoder, "warnings": warnings}


def reserve_mib(kind, gpus, hidden):
    if kind == "vision":
        return 3200
    if kind in ("embed", "rerank"):
        return 2560
    if gpus == 1:
        return 2816 if hidden > 4096 else 2400
    return 1536 if gpus == 2 else 2400


def gib1(n):
    """GiB to 1 decimal place, as the messages print it (round half away from zero on the 2nd digit)."""
    return f"{math.floor(n / GIB * 10 + 0.5) / 10:.1f}"


def plan(model, req, catalog, archs):
    pct = req.get("gpuMemoryPercent") or DEFAULT_GPU_MEMORY_PERCENT
    found = detect(model, req, archs)
    kind, no_kv, warnings = found["kind"], found["noKVCache"], list(found["warnings"])
    cfg = model["config"]
    for field, name in (("numHiddenLayers", "num_hidden_layers"), ("numAttentionHeads", "num_attention_heads"),
                        ("hiddenSize", "hidden_size"), ("maxPositionEmbeddings", "max_position_embeddings")):
        if cfg[field] <= 0:
            raise Refusal("INVALID_CONFIG", f"config.json is unreadable or incomplete: missing {name}")

    # Weights.
    sizes = {f["name"]: f["size"] for f in model["files"]}
    if model["indexWeightFiles"] is not None:
        names = model["indexWeightFiles"]
        for n in names:
            if n not in sizes:
                raise Refusal("INVALID_CONFIG", f"config.json is unreadable or incomplete: index lists {n}, which is not in the repository")
    else:
        names = [n for n in sizes if "/" not in n and n.endswith(".safetensors")]
    if not names:
        raise Refusal("NO_SAFETENSORS", "the repository has no .safetensors weights; podserve does not load pickle (.bin) weights")
    weights = sum(sizes[n] for n in names)
    if cfg["dtype"] == "float32" and not cfg["quantMethod"]:
        weights //= 2
    if cfg["quantMethod"] in ("awq", "gptq"):
        dtype = "float16"
    elif cfg["dtype"] in ("bfloat16", "float16"):
        dtype = cfg["dtype"]
    else:
        dtype = "float16" if no_kv else "bfloat16"
        if not cfg["dtype"]:
            warnings.append(f"config.json has no dtype; serving in {dtype}")

    gpu_type = req.get("gpuType") or "auto"
    by_type = {g["type"]: g for g in catalog}
    if gpu_type != "auto" and gpu_type not in by_type:
        raise Refusal("UNKNOWN_GPU_TYPE", f"unknown GPU type {gpu_type}; known types: " + ", ".join(g["type"] for g in catalog))

    # The longest input.
    max_pos = cfg["maxPositionEmbeddings"]
    if kind in ("embed", "rerank"):
        if model["maxSeqLength"] > 0:
            max_pos = model["maxSeqLength"]
        elif model["tokenizerMaxLength"] > 0:
            max_pos = min(max_pos, model["tokenizerMaxLength"])
    want_len = req.get("maxModelLen") or 0
    if want_len > max_pos:
        raise Refusal("INVALID_CONFIG", f"config.json is unreadable or incomplete: maxModelLen {want_len} exceeds the model's maximum {max_pos}")

    # KV cache.
    heads = cfg["numAttentionHeads"]
    head_dim = cfg["headDim"] or cfg["hiddenSize"] // heads
    kv_heads = cfg["numKeyValueHeads"] or heads
    mla = cfg["kvLoraRank"] > 0
    if mla:
        kv_per_token = cfg["numHiddenLayers"] * (cfg["kvLoraRank"] + cfg["qkRopeHeadDim"]) * KV_BYTES_PER_ELEMENT
    else:
        kv_per_token = 2 * cfg["numHiddenLayers"] * kv_heads * head_dim * KV_BYTES_PER_ELEMENT

    def per_gpu_per_token(t):
        return kv_per_token if mla else kv_per_token // min(t, kv_heads)

    def valid(t):
        if heads % t:
            return False
        return mla or kv_heads % t == 0 or t % kv_heads == 0

    counts = [req["gpuCount"]] if req.get("gpuCount") else GPU_COUNTS
    last = {}

    def search(types):
        for g in types:
            shapes = {s["gpus"]: s for s in g["shapes"]}
            for t in counts:
                if t not in shapes or not valid(t):
                    continue
                budget = g["usableMiB"] * pct // 100
                reserve = reserve_mib(kind, t, cfg["hiddenSize"])
                last.update(type=g["type"], count=t, room=(budget - reserve) * MIB * t)
                free = (budget - reserve) * MIB - (-(-weights // t))
                if free <= 0:
                    continue
                if no_kv:
                    kv = {"kvBytesPerToken": 0, "kvCacheBytes": 0, "tokenCapacity": 0, "seqsAtMaxLen": 0}
                    max_len = want_len or max_pos
                else:
                    capacity = free // per_gpu_per_token(t)
                    need = want_len or min(max_pos, MIN_CONTEXT_TOKENS)
                    if capacity < need:
                        continue
                    max_len = want_len or max(need, min(max_pos, capacity // CONTEXT_STEP_TOKENS * CONTEXT_STEP_TOKENS))
                    kv = {"kvBytesPerToken": kv_per_token, "kvCacheBytes": free * t, "tokenCapacity": capacity, "seqsAtMaxLen": capacity // max_len}
                s = shapes[t]
                out = {
                    "gpuType": g["type"], "gpuCount": t,
                    "shape": {"gpus": s["gpus"], "machineType": s["machineType"], "cpu": str(s["cpu"]), "memory": str(s["memory"]),
                              **({"snapshotMemory": str(s["snapshotMemory"])} if s.get("snapshotMemory") else {})},
                    "tensorParallelSize": t, "dtype": dtype, "maxModelLen": max_len, "gpuMemoryPercent": pct,
                    "deployable": bool(g["deployable"]), "weightsBytes": weights, **kv, "warnings": warnings,
                    "kind": kind, "modelMaxLen": max_pos,
                }
                for k in ("convert", "quantization", "toolParser", "noKVCache"):
                    if found[k]:
                        out[k] = found[k]
                return out
        return None

    if gpu_type != "auto":
        result = search([by_type[gpu_type]])
    else:
        result = search([g for g in catalog if g["deployable"]])
        if result is None:
            result = search([g for g in catalog if not g["deployable"]])
    if result is None and not last:
        raise Refusal("DOES_NOT_FIT", f"needs about {gib1(weights)} GiB for weights; no catalogued GPU shape suits its {heads} attention heads")
    if result is None:
        raise Refusal("DOES_NOT_FIT", f"needs about {gib1(weights)} GiB for weights; the largest option tried "
                                      f"({last.get('count')}x {last.get('type')}) has room for {gib1(last.get('room', 0))} GiB")
    return result


# ---- LoRA (v0.6) -------------------------------------------------------------------------------------------

ATTENTION, MLP = ("q_proj", "k_proj", "v_proj", "o_proj"), ("gate_proj", "up_proj", "down_proj")


def load_rules(root):
    return yaml.safe_load(open(os.path.join(root, "catalog", f"vllm-{VLLM_VERSION}-lora.yaml")))


def module_dims(cfg):
    """{module: (in, out)} of one layer."""
    hidden, heads = cfg["hiddenSize"], cfg["numAttentionHeads"]
    head_dim = cfg["headDim"] or hidden // heads
    q, kv = heads * head_dim, (cfg["numKeyValueHeads"] or heads) * head_dim
    wide = cfg["intermediateSize"]
    return {"q_proj": (hidden, q), "k_proj": (hidden, kv), "v_proj": (hidden, kv), "o_proj": (q, hidden),
            "gate_proj": (hidden, wide), "up_proj": (hidden, wide), "down_proj": (wide, hidden)}


def lora_memory(cfg, limits):
    slot = sum(i + o for i, o in module_dims(cfg).values()) * cfg["numHiddenLayers"] * limits["maxLoraRank"] * 2
    slots = slot * limits["maxLoras"]
    return {"maxLoras": limits["maxLoras"], "maxLoraRank": limits["maxLoraRank"], "slotBytes": slot,
            "bytes": slots + slots // 4 + 160 * MIB, "adapterMaxBytes": slot * 2 + 4 * MIB}


def check_lora_base(found, cfg, rules):
    names = sorted(rules["architectures"])
    arch = cfg["architectures"][0]
    if found["kind"] != "text":
        raise Refusal("UNSUPPORTED_LORA_BASE", f"podserve serves LoRA adapters on text-generation models only; this one is {found['kind']}")
    if arch not in names:
        raise Refusal("UNSUPPORTED_LORA_BASE", f"podserve serves LoRA adapters on {', '.join(names)}, not on {arch}")
    if found["quantization"] not in ("", "fp8"):
        raise Refusal("UNSUPPORTED_LORA_BASE", f"podserve serves LoRA adapters on unquantised and fp8 models only; this one is {found['quantization']}")


def plan_lora(model, req, catalog, archs, rules):
    """plan() for a request with LoRA: the same search on one GPU, with LoRA's memory taken as if it were weights."""
    limits = req["lora"]
    found = detect(model, req, archs)
    check_lora_base(found, model["config"], rules)
    if req.get("gpuCount", 0) > 1:
        raise Refusal("UNSUPPORTED_LORA_BASE", f"podserve serves LoRA adapters on one GPU only, not {req['gpuCount']}")
    without = {**{k: v for k, v in req.items() if k != "lora"}, "gpuCount": 1}
    cfg = model["config"]
    if cfg["intermediateSize"] <= 0 < min(cfg[k] for k in ("numHiddenLayers", "numAttentionHeads", "hiddenSize", "maxPositionEmbeddings")):
        raise Refusal("INVALID_CONFIG", "config.json is unreadable or incomplete: missing intermediate_size")
    plan(model, without, catalog, archs)  # every refusal it has without LoRA, one GPU
    memory = lora_memory(cfg, limits)
    # The types the bare search would try in its first round, then the rest for "auto".
    asked = req.get("gpuType") or "auto"
    first = [g for g in catalog if (g["type"] == asked if asked != "auto" else g["deployable"])]
    rest = [g for g in catalog if not g["deployable"]] if asked == "auto" else []

    def fit(types, extra):
        for g in types:
            try:
                r = plan(model, {**without, "gpuType": g["type"]}, catalog, archs)
            except Refusal:
                continue
            capacity = (r["kvCacheBytes"] - extra) // r["kvBytesPerToken"] if r["kvCacheBytes"] > extra else 0
            need = req.get("maxModelLen") or min(r["modelMaxLen"], MIN_CONTEXT_TOKENS)
            if extra and capacity < need:
                continue
            return r, capacity, need
        return None

    for types in (first, rest):
        got = fit(types, memory["bytes"])
        if got:
            break
        bare = fit(types, 0)
        if bare:
            r, _, need = bare
            left = max(0, r["kvCacheBytes"] - memory["bytes"]) // r["kvBytesPerToken"]
            raise Refusal("LORA_DOES_NOT_FIT", f"LoRA with {limits['maxLoras']} slots of rank {limits['maxLoraRank']} needs about "
                                               f"{gib1(memory['bytes'])} GiB, which leaves room for {left} tokens of context on 1x {r['gpuType']}; "
                                               f"it needs {need}: lower maxLoras or maxLoraRank")
    r, capacity, need = got
    want = req.get("maxModelLen") or 0
    r["maxModelLen"] = want or max(need, min(r["modelMaxLen"], capacity // CONTEXT_STEP_TOKENS * CONTEXT_STEP_TOKENS))
    r["kvCacheBytes"] -= memory["bytes"]
    r["tokenCapacity"], r["seqsAtMaxLen"], r["lora"] = capacity, capacity // r["maxModelLen"], memory
    return r


def load_adapter(fixtures, repo, has_token):
    d = os.path.join(fixtures, repo.replace("/", "__"))

    def read(name, folder=d):
        p = os.path.join(folder, name)
        return json.load(open(p)) if os.path.exists(p) else None

    def bases(info):
        b = ((info or {}).get("cardData") or {}).get("base_model")
        return [b] if isinstance(b, str) else list(b or [])

    info = read("info.json")
    gated = info.get("gated") in ("auto", "manual")
    a = {"repo": info["id"], "revision": info["sha"], "gated": gated, "license": (info.get("cardData") or {}).get("license") or "",
         "files": [{"name": s["rfilename"], "size": s.get("size") or 0} for s in info["siblings"]], "config": None, "cardBase": bases(info)}
    raw = read("adapter_config.json")
    if raw is None or gated and not has_token:
        return a
    init = raw.get("init_lora_weights")
    targets = [k for k in ("r", "lora_alpha", "target_modules") if raw.get(k) is None]
    a["config"] = {
        "peftType": raw.get("peft_type") or "", "r": raw.get("r") or 0, "loraAlpha": raw.get("lora_alpha") or 0,
        "rankPattern": raw.get("rank_pattern") or {}, "baseModel": raw.get("base_model_name_or_path") or "",
        "bias": raw.get("bias") or "", "modulesToSave": raw.get("modules_to_save") or [],
        "initWeights": init if isinstance(init, str) else "", "missing": targets, "set": sorted(k for k, v in raw.items() if v)}
    named = named_base(a)
    if named:
        a["namedBaseCard"] = bases(read("info.json", os.path.join(fixtures, named.replace("/", "__"))))
    header = read("adapter_header.json")
    if header is not None:
        a["tensors"] = [{"name": k, **header[k]} for k in sorted(header)]
    return a


def named_base(a):
    said = (a["config"] or {}).get("baseModel", "")
    if re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*", said):
        return said
    return (a.get("cardBase") or [""])[0]


def check_adapter(a, base, base_repo, req, archs, rules):
    invalid = "adapter_config.json is unreadable or incomplete: "
    if a["gated"] and not req.get("hasToken"):
        raise Refusal("GATED_NO_TOKEN", "the adapter is gated; set HF_TOKEN to a token whose owner has accepted its licence")
    cfg = a["config"]
    if cfg is None:
        raise Refusal("NOT_AN_ADAPTER", "the repository has no adapter_config.json")
    if not cfg["peftType"]:
        raise Refusal("INVALID_ADAPTER", invalid + "missing peft_type")
    if cfg["peftType"] != "LORA":
        raise Refusal("NOT_LORA", f"its peft_type is {cfg['peftType']}; podserve serves LoRA adapters only")
    if cfg["missing"]:
        raise Refusal("INVALID_ADAPTER", invalid + "missing " + cfg["missing"][0])
    ranks = [cfg["r"], *cfg["rankPattern"].values()]
    if min(ranks) < 1:
        raise Refusal("INVALID_ADAPTER", invalid + f"a rank of {min(ranks)}")
    no = f"which vLLM {VLLM_VERSION} doesn't support"
    for f in rules["refusedFields"]:
        if f in cfg["set"]:
            raise Refusal("UNSUPPORTED_ADAPTER", f"adapter_config.json sets {f}, {no}")
    if cfg["bias"] not in ("", "none"):
        raise Refusal("UNSUPPORTED_ADAPTER", f"adapter_config.json sets bias to {cfg['bias']}, {no}")
    if cfg["modulesToSave"]:
        raise Refusal("UNSUPPORTED_ADAPTER", f"it replaces whole modules of its base (modules_to_save: {', '.join(cfg['modulesToSave'])}), which podserve doesn't serve")
    if cfg["initWeights"] and cfg["initWeights"].lower() not in rules["initWeights"]:
        raise Refusal("UNSUPPORTED_ADAPTER", f"adapter_config.json sets init_lora_weights to {cfg['initWeights']}, {no}")
    size = next((f["size"] for f in a["files"] if f["name"] == "adapter_model.safetensors"), None)
    if size is None:
        raise Refusal("NO_SAFETENSORS", "the adapter has no adapter_model.safetensors; podserve does not load pickle (.bin) weights")
    if not a.get("tensors"):
        raise Refusal("INVALID_ADAPTER", "adapter_model.safetensors has no tensors")

    if base["gated"] and base["config"] is None:
        raise Refusal("GATED_NO_TOKEN", f"its base {base_repo} is gated; set HF_TOKEN to a token whose owner has accepted its licence")
    try:
        bcfg = base["config"]
        check_lora_base(detect(base, {"hasToken": req.get("hasToken")}, archs), bcfg or {}, rules)
        for field, name in (("numHiddenLayers", "num_hidden_layers"), ("numAttentionHeads", "num_attention_heads"), ("hiddenSize", "hidden_size"),
                            ("maxPositionEmbeddings", "max_position_embeddings"), ("intermediateSize", "intermediate_size")):
            if bcfg[field] <= 0:
                raise Refusal("INVALID_CONFIG", f"config.json is unreadable or incomplete: missing {name}")
    except Refusal as r:
        raise Refusal(r.code, f"its base {base_repo}: {r.message}")

    arch = bcfg["architectures"][0]
    allowed = rules["architectures"][arch]
    seen = []  # (tensor, layer, module, "A" or "B")
    for t in a["tensors"]:
        name = t["name"]
        if name.endswith((".embed_tokens.base_layer.weight", ".lm_head.base_layer.weight")):
            continue
        stranger = Refusal("UNSUPPORTED_ADAPTER_TARGET", f"its tensor {name} is not a LoRA weight vLLM {VLLM_VERSION} reads")
        m = re.fullmatch(r"(.+)\.(?:lora_([AB])\.weight|lora_embedding_([AB]))", name.removeprefix("base_model.model."))
        if not m:
            raise stranger
        module = m[1].split(".")[-1]
        if m[3] or module not in allowed:
            raise Refusal("UNSUPPORTED_ADAPTER_TARGET", f"it changes {module}, which podserve doesn't serve on {arch}; an adapter may change {', '.join(allowed)}")
        at = re.fullmatch(r"model\.layers\.([0-9]+)\.(self_attn|mlp)\.[a-z_]+", m[1])
        if not at or module not in (ATTENTION if at[2] == "self_attn" else MLP):
            raise stranger
        seen.append((t, int(at[1]), module, m[2]))
    rank, limit = max(ranks), req.get("maxLoraRank") or 32
    if rank > limit:
        raise Refusal("ADAPTER_RANK_TOO_HIGH", f"its rank is {rank}, above the base's limit of {limit} (maxLoraRank)")
    most = lora_memory(bcfg, {"maxLoras": 1, "maxLoraRank": limit})["adapterMaxBytes"]
    if size > most:
        raise Refusal("ADAPTER_TOO_LARGE", f"its weights are {gib1(size)} GiB, above the limit of {gib1(most)} GiB for rank {limit}")

    warnings, named = [], named_base(a)
    names = {n.lower() for n in [cfg["baseModel"], *a["cardBase"], *(a.get("namedBaseCard") or [])]}
    if base_repo.lower() not in names:
        if not req.get("allowBaseMismatch"):
            allow = "allowBaseMismatch (--allow-base-mismatch) serves it"
            raise Refusal("BASE_MISMATCH", f"it was made on {named}, not on {base_repo}; {allow} if its shapes fit" if named else
                          f"it doesn't say which model it was made on; {allow} on {base_repo} if its shapes fit")
        warnings.append(f"made on {named}, served on {base_repo}: its answers may be wrong" if named else
                        "it doesn't say which model it was made on: its answers may be wrong")

    dims, pairs = module_dims(bcfg), {(n, m, ab) for _, n, m, ab in seen}
    for t, layer, module, ab in seen:
        if layer >= bcfg["numHiddenLayers"]:
            raise Refusal("ADAPTER_SHAPE_MISMATCH", f"it changes layer {layer}, and {base_repo} has {bcfg['numHiddenLayers']} layers, from 0")
        fan_in, fan_out = dims[module]
        shape = t["shape"]
        good = len(shape) == 2 and (shape[1] == fan_in and 1 <= shape[0] <= rank if ab == "A" else shape[0] == fan_out and 1 <= shape[1] <= rank)
        if not good:
            want = f"[r, {fan_in}]" if ab == "A" else f"[{fan_out}, r]"
            raise Refusal("ADAPTER_SHAPE_MISMATCH", f"its tensor {t['name']} is [{', '.join(map(str, shape))}], and {base_repo} needs {want}")
        other = "B" if ab == "A" else "A"
        if (layer, module, other) not in pairs:
            raise Refusal("ADAPTER_SHAPE_MISMATCH", f"its tensor {t['name']} has no lora_{other}")
    return {"repo": a["repo"], "revision": a["revision"], "license": a["license"], "rank": rank, "targetModules": sorted({m for _, _, m, _ in seen}),
            "layers": len({n for _, n, _, _ in seen}), "sizeBytes": size, "base": base_repo, "namedBase": named, "warnings": warnings}


def lora_and_adapters(fixtures, out, root, catalog, archs):
    rules = load_rules(root)

    def cases(name):
        return json.load(open(os.path.join(root, "testdata", "profile", name)))["cases"]

    def write(name, key, rows):
        got = []
        for case, rule in rows:
            try:
                got.append({"name": case, key: rule()})
            except Refusal as r:
                got.append({"name": case, "refusal": {"code": r.code, "message": r.message}})
        with open(os.path.join(out, name), "w") as f:
            json.dump({"cases": got}, f, indent=1, sort_keys=True)
            f.write("\n")

    def changed(model, changes):
        return merge(model, json.loads(json.dumps(changes or {})))

    def lora_case(c):
        return lambda: plan_lora(changed(load_model(fixtures, c["repo"], bool(c["request"].get("hasToken"))), c.get("model")), c["request"], catalog, archs, rules)

    def adapter_case(c):
        token = bool(c["request"].get("hasToken"))
        base = changed(load_model(fixtures, c["base"], token), c.get("baseModel"))
        return lambda: check_adapter(changed(load_adapter(fixtures, c["adapter"], token), c.get("change")), base, c.get("baseRepo") or c["base"], c["request"], archs, rules)

    write("lora-expected.json", "result", [(c["name"], lora_case(c)) for c in cases("lora-cases.json")])
    write("adapter-expected.json", "result", [(c["name"], adapter_case(c)) for c in cases("adapter-cases.json")])


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--fixtures", required=True)
    ap.add_argument("--catalog", required=True)
    ap.add_argument("--out", required=True)
    a = ap.parse_args()
    root = os.path.dirname(os.path.dirname(os.path.abspath(a.fixtures)))
    catalog = yaml.safe_load(open(a.catalog))["gpus"]
    archs = load_archs(root)
    cases = json.load(open(os.path.join(root, "testdata", "profile", "plan-cases.json")))["cases"]
    lora_and_adapters(a.fixtures, a.out, root, catalog, archs)
    detected, planned = [], []
    for c in cases:
        for out, key, rules in ((detected, "detection", lambda m, r: detect(m, r, archs)), (planned, "result", lambda m, r: plan(m, r, catalog, archs))):
            model = merge(load_model(a.fixtures, c["repo"], bool(c["request"].get("hasToken"))), json.loads(json.dumps(c.get("model") or {})))
            try:
                out.append({"name": c["name"], key: rules(model, c["request"])})
            except Refusal as r:
                out.append({"name": c["name"], "refusal": {"code": r.code, "message": r.message}})
    for name, out in (("detect-expected.json", detected), ("plan-expected.json", planned)):
        with open(os.path.join(a.out, name), "w") as f:
            json.dump({"cases": out}, f, indent=1, sort_keys=True)
            f.write("\n")


if __name__ == "__main__":
    main()
