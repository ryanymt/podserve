# The settings engine (`pkg/profile`)

`profile.Plan(model, request, catalog, architectures)` decides what kind of
model a revision is, picks the GPU type and count, tensor-parallel size, dtype and context length for it, or
refuses with a code. `profile.Detect(model, request, architectures)` is its first half (v0.5, P07 D2): the
kind, the quantisation and the tool-call parser, or a refusal.
- **Pure:** no network, no cluster, no clock.
- **In Go:** `kind.go` (`Detect`, P07 T5), `profile.go` and `memory.go` (`Plan`, T6), `pooling.go`.
  `testdata/spine/profile/expected.py` implements this document again, independently, to generate
  `testdata/profile/{detect,plan}-expected.json` from `plan-cases.json`. `tests/profile-expected.test.sh`
  keeps them in step.
- **Constants:** in `pkg/profile/types.go`. The reference script copies them.
- **Calibration:** the memory numbers were checked against live cluster runs.

Units: bytes are `int64`; `MiB` = 1,048,576 bytes; every division is integer division (round down)
unless stated.

## Inputs

- **`Model`:** repo, revision, `PipelineTag`, `Gated`, `Files` (name + size), `IndexWeightFiles`, and
  `Config`. `Config` is nil if `config.json` was unreadable. From v0.5 also `ChatTemplate`,
  `TokenizerMaxLength`, `Modules`, `PoolingModes` and `MaxSeqLength`, each empty when its file is absent
  (`pkg/hf/types.go` says how each is read).
- **`Request`:**
  - `GPUType`: `""`/`"auto"` or a catalogue type.
  - `GPUCount`: 0 or one of 1, 2, 4, 8.
  - `MaxModelLen`: 0 = choose.
  - `GPUMemoryPercent`: 0 = 90.
  - `HasToken`.
  - `Task` (v0.5): `""`/`auto`, `generate`, `embed` or `rerank`, from `spec.model.task`.
  - `NoToolParser` (v0.5): the spec's `extraArgs` set tool calling (`v1alpha1.SetsToolCalling`).
- **`Catalog`:** `catalog/gpus.yaml`, in preference order. Each GPU type has `type`, `deployable`,
  `usableMiB`, `shapes` (per GPU count: machine type, CPU and memory requests) and `quota`: the
  regional Compute Engine quota metrics a node of the type counts against, `onDemand` and `spot`
  (P03 D2; e.g. `NVIDIA_L4_GPUS` and `PREEMPTIBLE_NVIDIA_L4_GPUS`). The settings engine ignores
  `quota`; the quota check in `podserve plan` and `deploy` reads it (`pkg/quota`, `cli.md`).
  `testdata/quota/NOTES.md` records how the metric names were settled.
- **`Architectures`:** what podserve can serve each architecture as (`profile.LoadArchitectures`), from
  two files:
  - `catalog/vllm-v0.32.0-architectures.txt`: vLLM's `_TEXT_GENERATION_MODELS` table, extracted by
    `hack/vllm-archs.py` (see `platform.md`). Each is `Text`.
  - `catalog/kinds.yaml` (v0.5), kept by hand, because vLLM's other tables mix images, audio and video, and
    need settings podserve doesn't have: `vision`; `embedEncoders` and `embedDecoders`; `rerankEncoders`. An
    encoder (`Encoder`) has no KV cache. A test fails when a name isn't in vLLM's matching table
    (`testdata/vllm-v0.32.0-tables.txt`).

## Detecting the kind (v0.5, P07 D2)

`Detect` returns a `Detection`, or the first refusal below. Every message is in `cli.md`, "Refusals". *Tag* is
`PipelineTag`, *task* is `Request.Task` (`auto` for `""`), *arch* is `Config.Architectures[0]`.

| # | Check | Refusal |
|---|---|---|
| 1 | `Files` has a top-level `adapter_config.json` and no `config.json` | `LORA_ADAPTER` |
| 2 | `Files` has a top-level `model_index.json`, whatever the task | `UNSUPPORTED_KIND` (diffusion pipeline) |
| 3 | the task is `auto` and the tag is one of the unserved tags (below) | `UNSUPPORTED_KIND` (its tag) |
| 4 | `Gated` and not `HasToken` | `GATED_NO_TOKEN` |
| 5 | `Config` is nil, or has no architectures | `INVALID_CONFIG` |
| 6 | arch has no role in `Architectures` | `UNSUPPORTED_ARCHITECTURE` |
| 7 | the role, the task and the tag don't agree (the next table) | several |
| 8 | the kind is `embed`, and its pooling isn't served ("Pooling") | `UNSUPPORTED_POOLING` |
| 9 | the checkpoint's quantisation isn't served ("Quantised checkpoints") | `UNSUPPORTED_QUANTIZATION` |

**The unserved tags:**
- audio: `audio-classification`, `audio-text-to-text`, `audio-to-audio`, `automatic-speech-recognition`,
  `text-to-audio`, `text-to-speech`, `voice-activity-detection`;
- video: `image-text-to-video`, `image-to-video`, `text-to-video`, `video-classification`,
  `video-text-to-text`, `video-to-video`;
- image and 3D generation: `image-text-to-image`, `image-to-3d`, `image-to-image`, `text-to-3d`,
  `text-to-image`, `unconditional-image-generation`;
- other image tasks: `depth-estimation`, `image-classification`, `image-feature-extraction`,
  `image-segmentation`, `keypoint-detection`, `mask-generation`, `object-detection`,
  `zero-shot-image-classification`, `zero-shot-object-detection`;
- others: `graph-ml`, `reinforcement-learning`, `robotics`, `tabular-classification`, `tabular-regression`,
  `time-series-forecasting`.

A tag can be wrong, so setting the task skips it; `model_index.json` can't be, so nothing skips that.

**What an architecture can be** (check 7), by its role. "Embedding tags" are `feature-extraction` and
`sentence-similarity`; the "ranking tag" is `text-ranking`. The first row that applies wins:

| Role | Task | Tag | Result |
|---|---|---|---|
| `Rerank` | `generate`, `embed` | any | `TASK_MISMATCH` |
| | `auto`, `rerank` | any | `rerank` when `NumLabels` is 1; otherwise `NOT_A_RERANKER`: with more labels it is a classifier, and with none stated Hugging Face's default is two |
| `Embed` | `generate`, `rerank` | any | `TASK_MISMATCH` |
| | `auto`, `embed` | any | `embed` |
| `Vision` | `embed`, `rerank` | any | `TASK_MISMATCH` |
| | `auto` | an embedding tag, the ranking tag | `UNSUPPORTED_KIND` (not on this architecture) |
| | `auto`, `generate` | any other | `vision` |
| `Text`, arch ends in `ForCausalLM` | `rerank` | any | `UNSUPPORTED_RERANKER` |
| | `auto` | the ranking tag | `UNSUPPORTED_RERANKER` |
| | `embed` | any | `embed`, with `Convert` `embed` |
| | `auto` | an embedding tag | `embed`, with `Convert` `embed` |
| `Text`, any other arch (`GPT2LMHeadModel`) | `embed`, `rerank` | any | `TASK_MISMATCH` |
| | `auto` | an embedding tag, the ranking tag | `UNSUPPORTED_KIND` (not on this architecture) |
| `Text`, any | `generate` | any | `text` |
| | `auto` | `text-generation`, `""` | `text`, with the warnings below |
| | `auto` | any other | `UNSUPPORTED_KIND` (its tag) |

- **Why `ForCausalLM` only:** vLLM's conversion to an embedding model names the converted class after that
  ending. A text-generation model's reranker form (Qwen3-Reranker) needs its own prompt and token settings, which
  podserve doesn't have yet.
- **`text`'s warnings,** only when the task is `auto`, in this order:
  - with no tag: `model has no pipeline_tag; treating it as text-generation because its architecture is <ARCH>`;
  - with a Pooling module: `modules.json has a Pooling module, so this may be an embedding model; it is served as
    text generation (spec.model.task embed, or --task embed, serves it as an embedding model)`. v0.4 served such a
    model as text, so v0.5 still does.
- **`NoKVCache`** is the role's `Encoder`.

### Pooling

An embedding model's `modules.json` says how its token vectors become one. vLLM reads it, and **silently uses the
architecture's default for a mode it doesn't know**, so podserve refuses what vLLM wouldn't do as asked. In order:
1. **The modules,** one at a time, in order. Allowed: a Pooling module (`profile.PoolingTypes`); a Normalize module
   (`sentence_transformers.models.Normalize`, `sentence_transformers.base.modules.normalize.Normalize` or
   `sentence_transformers.sentence_transformer.modules.normalize.Normalize`); and any type whose last part, after
   the last `.`, is `Transformer`. Anything else, such as `sentence_transformers.models.Dense`, is refused: its
   weights are in a subfolder, and vectors without them would be wrong.
2. **No Pooling module,** or no `modules.json`: allowed, with the warning `the repository has no pooling settings;
   vLLM uses its default for <ARCH>`. The next checks don't apply.
3. **The first Pooling module's folder** (`profile.PoolingModule`, `Module.ConfigFile`) must be one plain folder
   name, and its `config.json` must be in `Files`.
4. **The mode** (`PoolingModes`) must be exactly one of `cls`, `cls_token`, `last`, `lasttoken`, `mean` and
   `mean_tokens`.

### Quantised checkpoints (P07 D12)

`Detection.Quantization`, by `Config.QuantMethod`; `""` when that is empty:

| `QuantMethod` | Served when | `Quantization` |
|---|---|---|
| `awq` | `Bits` is 4 | `awq 4-bit` |
| `gptq` | `Bits` is 4 or 8 | `gptq 4-bit`, `gptq 8-bit` |
| `fp8` | always | `fp8` |
| `mxfp4` | arch is `GptOssForCausalLM` | `mxfp4` |
| `compressed-tensors` | `Format`, `Bits`, `Type` are `pack-quantized`, 4, `int`; `int-quantized`, 8, `int`; or `float-quantized`, 8, `float`; and `ActivationBits` is 0 or 8, and neither `Mixed` nor `Sparse` | `compressed-tensors 4-bit int`, `compressed-tensors 8-bit int`, `compressed-tensors 8-bit float` |

Everything else is refused, by what it is: `<METHOD>`, then
- `awq`, `gptq`: ` <B>-bit` when `Bits` is above 0;
- `mxfp4`: ` on <ARCH>`;
- `compressed-tensors`: ` <FORMAT>` when there is one; ` <B>-bit`, and ` <TYPE>` when there is one, when `Bits` is
  above 0; ` with <A>-bit activations` when `ActivationBits` isn't 0 or 8; ` in mixed groups` when `Mixed`; ` with
  sparsity` when `Sparse`.

vLLM may load other formats. podserve serves the ones it can size, on the GPUs it has. T1 ran AWQ, FP8 and
4-bit `compressed-tensors`; the others are expected to work.

### Tool calls (P07 D3)

`Detection.ToolParser` is the vLLM parser podserve turns on, for `text` and `vision` only, and `""` when
`Request.NoToolParser`. It needs both the family and the marks in `ChatTemplate` that say how the model was taught to
call. The first row that applies:

| Architectures | The template has | Parser |
|---|---|---|
| `GptOssForCausalLM` | anything (not empty) | `openai` |
| Qwen (below) | `<tool_call>` and `<function=` | `qwen3_xml` |
| Qwen, `LlamaForCausalLM`, `MistralForCausalLM` | `<tool_call>` and `"name"` | `hermes` |
| `LlamaForCausalLM` | `"parameters"`, and `<\|python_tag\|>` or `ipython` | `llama3_json` |
| any other case | | none: the model is served without tool calling, and `plan` says so |

- **Qwen:** `Qwen2ForCausalLM`, `Qwen2MoeForCausalLM`, `Qwen3ForCausalLM`, `Qwen3MoeForCausalLM`,
  `Qwen3NextForCausalLM`, `Qwen2VLForConditionalGeneration`, `Qwen2_5_VLForConditionalGeneration`,
  `Qwen3VLForConditionalGeneration`, `Qwen3VLMoeForConditionalGeneration`, `Qwen3_5ForConditionalGeneration`,
  `Qwen3_5MoeForConditionalGeneration`.
- **Mistral's own format is off:** its template insists on nine-character call ids, which vLLM's don't have, so a
  second turn fails. `extraArgs` can still set a parser and a template.
- **The user's arguments win whole:** when `extraArgs` sets either tool-calling argument, in any form, podserve sets
  neither (`v1alpha1.SetsToolCalling`).

## Plan's checks, in this order (the first failure wins)

| # | Check | Refusal code |
|---|---|---|
| 1 | `Detect`'s | as above |
| 2 | `NumHiddenLayers`, `NumAttentionHeads`, `HiddenSize` or `MaxPositionEmbeddings` is ≤ 0 | `INVALID_CONFIG` (`missing <json name>`: `num_hidden_layers`, `num_attention_heads`, `hidden_size`, `max_position_embeddings`, checked in that order), for every kind |
| 3 | No weight files (see below), or an index names a file not in the repo | `NO_SAFETENSORS` / `INVALID_CONFIG` |
| 4 | `Request.GPUType` is set (not `auto`) and not in the catalogue | `UNKNOWN_GPU_TYPE` |
| 5 | `Request.MaxModelLen` is above the longest input | `INVALID_CONFIG` |
| 6 | Nothing fits (the search below) | `DOES_NOT_FIT` |

The architecture is checked before field completeness, so an unsupported model that also has
non-standard config keys (e.g. RWKV) gets the more useful `UNSUPPORTED_ARCHITECTURE`.

`Result.Warnings` are `Detection.Warnings`, then `Plan`'s own (the dtype's).

## Weights

- **Weight files:**
  - With an index (`IndexWeightFiles` non-nil): exactly those names. A listed name missing from
    `Files` is `INVALID_CONFIG`.
  - Without an index: every top-level file (no `/` in the name) ending in `.safetensors`.
  - So a Mistral-style repo with both `consolidated.safetensors` and indexed `model-*.safetensors`
    counts only the indexed files.
- **`WeightsBytes`** = the sum of their sizes. If `Config.Dtype` is `float32` and `QuantMethod` is
  empty, halve it, rounding down (the model is served in 16-bit). A quantised checkpoint's size is never halved.
- **Served dtype** (`Result.Dtype`, passed as `--dtype`), the first that applies:
  - `QuantMethod` is `awq` or `gptq`: `float16`, whatever the config says (P07 K5).
  - `Config.Dtype` is `bfloat16` or `float16`: as is.
  - an encoder (`NoKVCache`): `float16`.
  - anything else: `bfloat16`.

  When `Config.Dtype` is empty and one of the last two applied, the warning is `config.json has no dtype;
  serving in <DTYPE>`.

## The longest input (`Result.ModelMaxLen`)

- **`text`, `vision`:** `MaxPositionEmbeddings`.
- **`embed`, `rerank`** (v0.5, P07 K7): `MaxSeqLength` when above 0; otherwise the smaller of
  `MaxPositionEmbeddings` and `TokenizerMaxLength`, the latter ignored when 0. A RoBERTa-style encoder states 514
  or 8194 positions and takes 512 or 8192 tokens; only its tokenizer says so.

## KV cache per token

```
headDim  = Config.HeadDim                 if > 0, else HiddenSize / NumAttentionHeads
kvHeads  = Config.NumKeyValueHeads        if > 0, else NumAttentionHeads

if Config.KVLoraRank > 0:                 # MLA (DeepSeek-style): one latent, not split by TP
    KVBytesPerToken  = NumHiddenLayers * (KVLoraRank + QKRopeHeadDim) * KVBytesPerElement
    perGPUPerToken(t) = KVBytesPerToken
else:
    KVBytesPerToken  = 2 * NumHiddenLayers * kvHeads * headDim * KVBytesPerElement
    perGPUPerToken(t) = KVBytesPerToken / min(t, kvHeads)   # heads split across GPUs; replicated
                                                            # once there are more GPUs than KV heads
```

A GPU count `t` is *valid* for the model when `NumAttentionHeads % t == 0`, and, for non-MLA models,
`kvHeads % t == 0 || t % kvHeads == 0`.

## The reserve (v0.5, P07 D8, K6)

What stays free on each GPU beside the weights and the KV cache, `reserveMiB`, by kind, GPU count `t` and hidden
size. One number serves both the fit and the sizes:

| Kind | `t` = 1 | 2 | 4, 8 |
|---|---|---|---|
| `text`, `HiddenSize` ≤ 4096 | 2400 (`ReserveTextMiB`) | 1536 (`ReserveTextTwoMiB`) | 2400 |
| `text`, `HiddenSize` > 4096 | 2816 (`ReserveTextWideMiB`) | 1536 | 2400 |
| `vision` | 3200 (`ReserveVisionMiB`) | 3200 | 3200 |
| `embed`, `rerank` | 2560 (`ReservePoolingMiB`) | 2560 | 2560 |

Measured on one L4, a text model no wider than 4096 needed 1,924 MiB (Llama 3.1 8B) to 2,222 MiB (Qwen3-8B in 8-bit
floating point), so 2400 leaves at least 178 MiB on each. On four and eight GPUs it is unmeasured; two GPUs needed 1,178.

**Against v0.4,** which reserved 2560 on every GPU: a text model on two GPUs gets 1,024 MiB more on each, other text
models 160 MiB more, and only a text model wider than 4096 on one GPU gets less, by 256 MiB. Unquantised ones never fitted one L4. A quantised one whose v0.4 estimate used those last 256 MiB
may be refused or need two GPUs. That is a named exception to "v0.5 refuses only what v0.4 couldn't serve".

## Search

```
pct    = Request.GPUMemoryPercent, or DefaultGPUMemoryPercent (90)
types  = [Request.GPUType] if set, else the catalogue's deployable types in order
counts = [Request.GPUCount] if set, else GPUCounts (1, 2, 4, 8)

for g in types:
  for t in counts:
    skip unless g has a shape with t GPUs and t is valid for the model
    budgetMiB  = g.UsableMiB * pct / 100
    weightsGPU = ceil(WeightsBytes / t)
    free       = (budgetMiB - reserveMiB) * MiB - weightsGPU          # bytes per GPU for KV
    skip if free <= 0
    if NoKVCache:                                                    # an encoder: it fits
        maxLen = Request.MaxModelLen if set, else ModelMaxLen
        KVBytesPerToken = KVCacheBytes = TokenCapacity = SeqsAtMaxLen = 0
    else:
        capacity   = free / perGPUPerToken(t)                       # tokens (whole replica)
        need       = Request.MaxModelLen if set, else min(ModelMaxLen, MinContextTokens)
        skip if capacity < need
        maxLen     = Request.MaxModelLen if set,
                     else max(need, min(ModelMaxLen, capacity / ContextStepTokens * ContextStepTokens))
                     (the max() only matters for models shorter than one step, e.g. a 512-token model)
    -> Result{GPUType: g.Type, GPUCount: t, Shape: g's t-GPU shape, TensorParallelSize: t,
              MaxModelLen: maxLen, Deployable: g.Deployable,
              WeightsBytes, KVBytesPerToken, KVCacheBytes: free * t, TokenCapacity: capacity,
              SeqsAtMaxLen: capacity / maxLen, GPUMemoryPercent: pct, Dtype, Warnings,
              Kind, Convert, Quantization, ToolParser, NoKVCache, ModelMaxLen}
```

The first fit wins: the cheapest GPU type in catalogue order, with the fewest GPUs.

**Not deployable.** If `Request.GPUType` was `auto` and no deployable type fits, run the same search
over the catalogue's non-deployable types, in order. A fit there returns its profile with
`Deployable: false`. `podserve plan` shows it; `podserve deploy` refuses it with `NOT_DEPLOYABLE`
(`cli.md`).

**Nothing fits:** `DOES_NOT_FIT`. If no type and count even passed the shape and head-divisibility
checks, the message is `needs about <W> GiB for weights; no catalogued GPU shape suits its <H>
attention heads`. Otherwise it is
`needs about <W> GiB for weights; the largest option tried (<N>x <TYPE>) has room for <R> GiB`.
- `W` = `WeightsBytes` in GiB, to 1 decimal place.
- `R` = (budget − reserve) × N, in GiB, to 1 decimal place, for the last type and count tried.

## Worked example (checked live in T0)

**Qwen3-8B** (`Qwen3ForCausalLM`): 36 layers, 32 attention heads, 8 KV heads, head dim 128, bf16,
weights 16,382,… bytes in 5 indexed shards.
- KV per token = 2 × 36 × 8 × 128 × 2 = 147,456 B (144 KiB).
- **1× L4:** budget = 23034 × 90 / 100 = 20,730 MiB. Free = (20,730 − 2,400) MiB − weights ≈ 2.84 GB,
  for a capacity of about 19,250 tokens. Max context = min(40,960, 18,432) = **18,432**.
- **Live** (P07 T16, no compile cache): vLLM reported 2.94 GiB and 21,392 tokens, so the formula is about 10% conservative.

**Qwen3-14B:** about 29.5 GB of weights.
- **1× L4:** free < 0.
- **2× L4:** weights 14.8 GB per GPU. Free ≈ 5.4 GB per GPU. Per GPU per token = 163,840 / 2 =
  81,920 B, for a capacity of about 65,400 tokens (v0.4: 52,298, before the smaller reserve on two GPUs). Max context = min(40,960, …) = **40,960**.
- Tested live in T11.

## The support matrix (v0.5, P07 D9)

`docs/support-matrix.md` is the published list of what podserve serves. It is generated, so it can't promise what `plan`
refuses:
```
go run ./hack/supportmatrix [-proven FILE] > docs/support-matrix.md
```
- **Proven live** comes from the record of live runs, `catalog/proven-live.yaml` (`FILE`'s default): one entry per model,
  its latest run, sorted by model. The file's header says what each field is. Kind, weights and parser on the page are
  what `Plan` gives for the recorded model (`testdata/hf`, or the entry's `recording` for a gated one).
- **An entry is an error,** printed on stderr with exit 1 and no page, when: a field is unknown, or its commit, release
  (`vX.Y.Z`) or date (`YYYY-MM-DD`) isn't one; a model comes twice or out of order; there is no recording of it at that
  commit; `Plan` refuses it, or puts it on another GPU type or count than it ran on; or it claims `toolCalls` and
  `Plan` turns no parser on.
- **Expected to work** comes from `Detect` alone: the kinds with their architectures, each quantisation format and each
  tool-call family (`Detect` on a small made-up config), and one recorded model for each thing podserve refuses. Text
  architectures are counted, not listed: vLLM names 118, and we ran a few.
- **The evidence** of each run is in `plans/proven-live-evidence.yaml`, which isn't published.
- `tests/support-matrix.test.sh` fails when the page is stale, when a wrong entry is accepted, and when a run has no
  evidence.

## Not modelled (conservative by design)

- **Sliding-window and hybrid attention.** Gemma-style local layers and linear-attention layers
  (Qwen3-Next) are counted as full attention, which underestimates the capacity.
- **Prefix caching, chunked prefill and speculative decoding** don't change the capacity estimate.
- **FP8 KV cache:** `KVBytesPerElement` is fixed at 2.
- **vLLM's real KV cache** is read from the engine after the start (v0.5, P07 D8: `status.kvCache`,
  `modelservice.md`); the estimate stays what `plan` could know.
