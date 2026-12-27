# ModelService v1alpha1

`ModelService` (group `podserve.dev`, version `v1alpha1`) is what a user
asks podserve to serve. The v0.2 operator takes it over unchanged (P01 Goal).

- **Source of truth:** `pkg/api/v1alpha1/types.go`, with kubebuilder markers (D-019).
- **Generated from it:** the CRDs in `config/crd/` and the DeepCopy code.
  `tests/lint.sh` fails when either is stale. Regenerate them (spine only) with:
  ```
  go tool controller-gen object:headerFile=hack/boilerplate.go.txt paths=./pkg/api/...
  go tool controller-gen crd:crdVersions=v1 paths=./pkg/api/... output:crd:artifacts:config=config/crd
  ```
- **Design-vs-code pair:** `go run ./hack/specfields` prints the field tables below from the Go types;
  the audit compares the two.

## Example

```yaml
apiVersion: podserve.dev/v1alpha1
kind: ModelService
metadata:
  name: qwen3-8b
  namespace: podserve          # the only namespace podserve uses (D-024); may be omitted
spec:
  model:
    source: hf://Qwen/Qwen3-8B
    revision: main             # resolved to a commit SHA at deploy time
    task: auto                 # what the model is for (v0.5); set it only when the Hub's tag is wrong
  # everything below is optional
  servedModelName: Qwen/Qwen3-8B
  accelerator: {type: auto, count: 0, spot: true}
  engine: {maxModelLen: 0, gpuMemoryPercent: 90, extraArgs: []}
  replicas: 1
```

A model that scales with its traffic, and sleeps when it has none (v0.3), has this instead of
`replicas`:

```yaml
  autoscaling: {minReplicas: 0, maxReplicas: 3, idleAfter: 15m}
```

## Fields

<!-- specfields:begin ModelService (hand-written; tests/specfields.test.sh checks its paths, types and defaults against `go run ./hack/specfields`) -->
| Path | Type | Default | Rule |
|---|---|---|---|
| `spec.model.source` | string | (required) | `hf://ORG/MODEL`; max 200 chars |
| `spec.model.revision` | string | `main` | branch, tag or commit SHA; max 128 chars |
| `spec.model.task` | string | `auto` | v0.5: `auto`, `generate`, `embed` or `rerank`; a task the architecture can't do is refused |
| `spec.servedModelName` | string | the repo id `ORG/MODEL` | max 128 chars; `[A-Za-z0-9][A-Za-z0-9._/-]*` |
| `spec.accelerator.type` | string | `auto` | `auto`, `nvidia-l4`, `nvidia-tesla-a100`, `nvidia-a100-80gb`, `nvidia-h100-80gb` |
| `spec.accelerator.count` | int32 | `0` (choose) | one of 0, 1, 2, 4, 8 |
| `spec.accelerator.spot` | bool | `true` | |
| `spec.engine.maxModelLen` | int32 | `0` (choose) | 0 – 1048576 |
| `spec.engine.gpuMemoryPercent` | int32 | `90` | 50 – 98 |
| `spec.engine.extraArgs` | []string | none | at most 32; no reserved argument |
| `spec.replicas` | int32 | `1` | 1 – 8; ignored while `spec.autoscaling` is set |
| `spec.autoscaling.minReplicas` | int32 | `1` | 0 – 8; 0 lets the model sleep |
| `spec.autoscaling.maxReplicas` | int32 | (required) | 1 – 8, at least `minReplicas` |
| `spec.autoscaling.idleAfter` | string | 15m with a minimum of 0, else none | a Go duration, 5m – 24h; only with a minimum of 0 |
| `spec.autoscaling.warmNode` | bool | off | v0.4: keep a GPU node ready while the model is `Idle`; only with a minimum of 0 |
| `spec.snapshots` | bool | the platform's default (off) | v0.4: start the pods from a Pod snapshot of the model's first start; one GPU and text generation only |
| `spec.lora.maxLoras` | int32 | `4` | v0.6: 1 – 8; the adapters one pod runs at the same moment, each a slot of GPU memory. A request for another waits until one has no request left (T1: over 2 minutes behind long answers) |
| `spec.lora.maxLoraRank` | int32 | `32` | v0.6: 8, 16, 32, 64 or 128; the largest rank an adapter may have |
| `spec.lora.maxCpuLoras` | int32 | `8` | v0.6: 1 – 16, at least `maxLoras`; the adapters the model may have in all |
<!-- specfields:end -->

`spec.autoscaling` itself is optional. "Autoscaling" below says what it does, and "Pod snapshots"
`spec.snapshots`.

## What a model is served as (v0.5, P07 D2)

podserve finds a model's **kind** from its files (`profile.md`, "Detecting the kind") and writes it to
`status.profile.kind`:

| Kind | What it serves | `spec.model.task` that asks for it |
|---|---|---|
| `text` | `/v1/chat/completions`, `/v1/completions` | `generate` |
| `vision` | the same, with images inside the request | `generate` |
| `embed` | `/v1/embeddings` | `embed` |
| `rerank` | `/v1/rerank`, `/v1/score` | `rerank` |

- **`auto`,** the default, is right for most models. Set the task when the Hub's pipeline tag is missing or wrong. It
  beats the tag, never the architecture: a BERT encoder can't generate, whatever the spec says (`TASK_MISMATCH`).
- **Changing the task** changes the model's arguments, so it restarts its pods.
- **Images** go inside the request, as `data:` URLs. vLLM fetches no image from a link: any host would be reachable from
  the pod, the metadata server included (P07 D7).
- **Tool calling** is on by itself where podserve knows the model's format (`profile.md`, "Tool calls");
  `status.profile.toolCallParser` names the parser. Setting either of vLLM's two arguments in `spec.engine.extraArgs`
  replaces podserve's choice.
- **Snapshots** are for `text` only.

## Autoscaling (v0.3, P05 D4, D15, D16)

Without `spec.autoscaling`, nothing changes from v0.2: the model keeps `spec.replicas` pods. With it:

| What | Rule | In code |
|---|---|---|
| the **floor** | `max(1, minReplicas)`; `spec.replicas` for a fixed model. The model is `Ready` with this many Ready pods. | `v1alpha1.Floor` |
| the **ceiling** | `maxReplicas`; `spec.replicas` for a fixed model. The quota check counts its GPUs. | `v1alpha1.Ceiling` |
| scaling out | between the floor and the ceiling, on the requests waiting in vLLM and its KV-cache usage, by an HPA that exists only when the ceiling is above the floor (`platform.md`) | `v1alpha1.ScalesOut` |
| sleeping | only with `minReplicas: 0`: with no request for `idleAfter`, the model goes to zero pods, and the next request wakes it (`operator.md`) | `v1alpha1.Sleeps`, `v1alpha1.IdleAfter` |
| the **warm node** (v0.4, P06 D6) | only with `minReplicas: 0` and `warmNode: true`: while the model is `Idle`, a `CapacityBuffer` keeps room for one of its pods, so the node it ran on stays and a wake skips the `node` stage (`operator.md`, `platform.md`) | `v1alpha1.WarmNode` |

- **`spec.replicas` is ignored while `spec.autoscaling` is set.** The two together are valid, because
  the CRD's default puts `replicas: 1` on every object.
- **An omitted `minReplicas` is 1**, never 0: a model sleeps only when the spec asks for it.
- **`idleAfter` has no CRD default**, because it is refused with a minimum of 1 or more. `Default`
  fills in `15m` when the minimum is 0. An object applied with `kubectl` and no `idleAfter` gets the
  same 15 minutes from the operator.
- **The operator owns the Deployment's count.** Its apply leaves `replicas` out, and it sets the count
  through the `scale` subresource (`operator.md`). A fixed model that gains `spec.autoscaling` goes to
  its floor first, and the HPA scales it out again if the load asks for it.
- **The warm node bills an idle GPU** for as long as the model sleeps, so it is off unless the spec asks
  for it. The operator refuses it on a cluster that doesn't serve `CapacityBuffer`s (`operator.md`).
  Turning it on or off changes nothing in the pod's template, so it restarts nothing.
- **Adding or removing `spec.autoscaling` restarts the model's pods.** With it, a pod that is told to stop
  first finishes its requests (`platform.md`, "Finishing requests"), which changes the pod's template.

## LoRA (v0.6, P08 D-112, D-119, D-120)

`spec.lora` lets a model serve LoRA adapters beside itself. `lora: {}` takes the defaults. Each adapter is an `Adapter`
of its own ("Adapter" below).

- **Which models:** an unquantised or FP8 `text` model on one GPU, of an architecture in `catalog/vllm-v0.32.0-lora.yaml`, without
  snapshots. The API server refuses what the spec shows; the plan refuses the rest (`profile.md`, "LoRA").
- **What it costs:** GPU memory from the start, used or not. `podserve plan --lora` shows it.
- **`maxCpuLoras` is the limit on adapters.** Every adapter stays in the pods' memory, so one past it is `Failed`
  (`TOO_MANY_ADAPTERS`), not swapped in and out.
- **Changing `spec.lora` restarts the pods.** Adding or removing an adapter doesn't.
- **The platform's snapshot default never applies** to a model with `spec.lora`.

## Validation beyond the schema (`Validate`, T4)

The CRD schema enforces the types, enums, ranges, patterns and defaults above, and the API server
applies it. The CLI's `Validate` repeats those checks, so `podserve deploy -f` fails before reaching
the cluster, and adds these. Rules 3, 6 and 7 are in the schema too from v0.5, as CEL rules ("The API server's
rules" below).
1. **`metadata.name`:** required. It must be a DNS-1035 label of at most 40 characters, because the
   name is reused for the Deployment and Service.
   Names that podserve uses itself are reserved (v0.3):
   - a name starting with `podserve-`, because podserve's own objects have those names
     (`podserve-router` and the rest, in `platform.md`);
   - a name ending with `-epp`, because `NAME-epp` is the endpoint picker of the model `NAME`.
2. **`metadata.namespace`:** must be empty or `podserve`.
3. **`spec.accelerator.count`:** may be non-zero only if `spec.accelerator.type` is not `auto`.
4. **`spec.engine.extraArgs`:** may not set an argument podserve owns, in any form vLLM v0.32.0's
   parser accepts (D-032). The owned arguments are:
   - `--model`, `--served-model-name`, `--tensor-parallel-size` (`-tp`)
   - `--max-model-len`, `--gpu-memory-utilization`, `--dtype`
   - `--load-format`, `--model-loader-extra-config`
   - `--cudagraph-capture-sizes` (v0.4: the CUDA graph sizes are a platform lever, `platform.md`)
   - `--port`, `--host`, `--download-dir`
   - `--config`, which loads arguments from a file
   - `--runner`, `--convert` (v0.5: they follow the model's kind)
   - `--allowed-media-domains`, `--allowed-local-media-path` (v0.5: which images a vision model may read)
   - vLLM's LoRA arguments (v0.6: `spec.lora` sets them): `--enable-lora`, `--max-loras`, `--max-lora-rank`,
     `--max-cpu-loras`, `--lora-modules`, `--lora-dtype`, `--lora-target-modules`, `--default-mm-loras`,
     `--max-lora-cls-labels`, `--fully-sharded-loras`, `--specialize-active-lora`, `--enable-tower-connector-lora`,
     `--enable-mixed-moe-lora-format`, `--enable-moe-shared-loras`, and the `--no-` form of each switch
   - `--middleware` (v0.6: podserve's guard on the adapter endpoints, `platform.md`)

   Each item that starts with `-` is reduced to its **token**: trimmed, then cut at the first `=`,
   `.` or whitespace. In a token starting with `--`, `_` counts as `-` (vLLM's parser converts it).
   Then:
   - a token equal to an owned argument is refused with `sets <TOKEN>, which podserve owns`, where
     `<TOKEN>` is the token as written;
   - a token that is a proper prefix of an owned argument (argparse accepts abbreviations) is
     refused with `abbreviates <ARG>, which podserve owns`, where `<ARG>` is the shortest owned
     argument it is a prefix of (alphabetically first on a tie). `--` alone and `-` alone aren't
     tokens;
   - anything else is allowed, including a longer flag that only starts with an owned name
     (`--model-impl`, `--config-format`).

   Items that don't start with `-` are values and are never refused.
5. **`spec.engine.maxModelLen`:** if non-zero, must be at least 256.
6. **`spec.autoscaling`** (v0.3): `maxReplicas` must be at least `minReplicas`, and `idleAfter` is
   allowed only with a minimum of 0, between 5 minutes and 24 hours. `warmNode` (v0.4) is allowed only
   with a minimum of 0. `spec.replicas` keeps its own
   check, though it is ignored.
7. **`spec.snapshots`** (v0.4, P06 K35): `true` is allowed only with `spec.accelerator.count` 0 (choose)
   or 1, since GKE can't snapshot a model on more than one GPU, and not with `spec.model.task` `embed` or
   `rerank` (v0.5). A model the plan puts on more than one GPU, or finds to be another kind than `text`, is refused
   by the operator instead (`operator.md`, step 5; `modelservice.SnapshotsRefusal`).
8. **`spec.model.task`** (v0.5): one of its four values.
9. **`spec.lora`** (v0.6): its three limits' ranges, with `maxCpuLoras` at least `maxLoras`; and not with
   `spec.snapshots: true`, more than one GPU, or the task `embed` or `rerank`.

Each problem is a `FieldError{Path, Message}`. `Path` uses the CRD's JSON path, e.g.
`spec.engine.extraArgs[2]`. The CLI prints one line per problem: `invalid spec: PATH: MESSAGE`.
Problems are reported in the order of the table below, with every problem listed, not just the first.

| Path | When | Message |
|---|---|---|
| `metadata.name` | empty | `required` |
| `metadata.name` | not a DNS-1035 label of at most 40 chars | `must be a lowercase DNS label of at most 40 characters (a-z, 0-9, '-', starting with a letter)` |
| `metadata.name` | starts with `podserve-` | `must not start with "podserve-" (podserve's own objects use those names)` |
| `metadata.name` | ends with `-epp` | `must not end with "-epp" (a model's endpoint picker uses that name)` |
| `metadata.namespace` | set and not `podserve` | `must be "podserve" (podserve uses one namespace)` |
| `spec.model.source` | empty | `required` |
| `spec.model.source` | more than 200 chars | `must be at most 200 characters` |
| `spec.model.source` | doesn't match the pattern | `must be hf://ORG/MODEL` |
| `spec.model.revision` | bad pattern or more than 128 chars | `must be a branch, tag or commit SHA (letters, digits, '.', '_', '-', '/'), at most 128 characters` |
| `spec.model.task` | not in the enum | `must be one of auto, generate, embed, rerank` |
| `spec.servedModelName` | bad pattern or more than 128 chars | `must match [A-Za-z0-9][A-Za-z0-9._/-]*, at most 128 characters` |
| `spec.accelerator.type` | not in the enum | `must be one of auto, nvidia-l4, nvidia-tesla-a100, nvidia-a100-80gb, nvidia-h100-80gb` |
| `spec.accelerator.count` | not 0, 1, 2, 4 or 8 | `must be one of 0, 1, 2, 4, 8` |
| `spec.accelerator.count` | non-zero with type `auto` | `needs spec.accelerator.type set (not auto)` |
| `spec.engine.maxModelLen` | below 0 or above 1048576 | `must be between 0 and 1048576` |
| `spec.engine.maxModelLen` | 1 – 255 | `must be 0 (choose) or at least 256` |
| `spec.engine.gpuMemoryPercent` | outside 50 – 98 | `must be between 50 and 98` |
| `spec.engine.extraArgs` | more than 32 items | `at most 32 items` |
| `spec.engine.extraArgs[i]` | sets an owned argument | `sets <TOKEN>, which podserve owns` (rule 4) |
| `spec.engine.extraArgs[i]` | abbreviates an owned argument | `abbreviates <ARG>, which podserve owns` (rule 4) |
| `spec.replicas` | outside 1 – 8 | `must be between 1 and 8` |
| `spec.autoscaling.minReplicas` | outside 0 – 8 | `must be between 0 and 8` |
| `spec.autoscaling.maxReplicas` | missing or 0 | `required, between 1 and 8` |
| `spec.autoscaling.maxReplicas` | below 0 or above 8 | `must be between 1 and 8` |
| `spec.autoscaling.maxReplicas` | in range, but below a `minReplicas` in range | `must be at least spec.autoscaling.minReplicas (<MIN>)` |
| `spec.autoscaling.idleAfter` | set, and `minReplicas` isn't 0 | `needs spec.autoscaling.minReplicas 0 (only a model that can sleep has an idle period)` |
| `spec.autoscaling.idleAfter` | set with a minimum of 0, and not a Go duration from 5m to 24h | `must be a duration from 5m to 24h, such as 15m` |
| `spec.autoscaling.warmNode` | `true`, and `minReplicas` isn't 0 | `needs spec.autoscaling.minReplicas 0 (only a model that sleeps has a warm node)` |
| `spec.snapshots` | `true`, and `spec.accelerator.count` above 1 | `needs one GPU: GKE can't snapshot a model on more than one (spec.accelerator.count is <N>)` |
| `spec.snapshots` | `true`, and `spec.model.task` is `embed` or `rerank` | `is for a text-generation model (spec.model.task is <TASK>)` |
| `spec.lora` | set, and `spec.snapshots` is `true` | `can't be used with spec.snapshots` |
| `spec.lora` | set, and `spec.accelerator.count` above 1 | `needs one GPU (spec.accelerator.count is <N>)` |
| `spec.lora` | set, and `spec.model.task` is `embed` or `rerank` | `is for a text-generation model (spec.model.task is <TASK>)` |
| `spec.lora.maxLoras` | outside 1 – 8 | `must be between 1 and 8` |
| `spec.lora.maxLoraRank` | not one of its values | `must be one of 8, 16, 32, 64, 128` |
| `spec.lora.maxCpuLoras` | outside 1 – 16 | `must be between 1 and 16` |
| `spec.lora.maxCpuLoras` | in range, but below a `maxLoras` in range | `must be at least spec.lora.maxLoras (<N>)` |

At most one problem per field is reported: the first row that applies.

**The API server's rules (v0.5, P07 T2; `spec.lora`'s, v0.6).** The combinations are in the CRD as `x-kubernetes-validations`, so
`kubectl apply` or `patch` gets them refused at once, where v0.4 accepted the object and then stopped the model as
`Invalid`:

| On | Rule | Message |
|---|---|---|
| `spec.accelerator` | a `count` above 0 needs a `type` | `count needs type set (not auto)` |
| `spec.autoscaling` | `maxReplicas` ≥ `minReplicas` | `maxReplicas must be at least minReplicas` |
| `spec.autoscaling` | `idleAfter` only with `minReplicas` 0 | `idleAfter needs minReplicas 0 (only a model that can sleep has an idle period)` |
| `spec.autoscaling` | `idleAfter` from 5m to 24h | `idleAfter must be a duration from 5m to 24h, such as 15m` |
| `spec.autoscaling` | `warmNode` only with `minReplicas` 0 | `warmNode needs minReplicas 0 (only a model that sleeps has a warm node)` |
| `spec` | `snapshots: true` on one GPU | `spec.snapshots needs one GPU: GKE can't snapshot a model on more than one` |
| `spec` | `snapshots: true` not with the task `embed` or `rerank` | `spec.snapshots is for a text-generation model: spec.model.task must not be embed or rerank` |
| `spec` | `lora` not with `snapshots: true` | `spec.lora can't be used with spec.snapshots` |
| `spec` | `lora` on one GPU | `spec.lora needs one GPU` |
| `spec` | `lora` not with the task `embed` or `rerank` | `spec.lora is for a text-generation model: spec.model.task must not be embed or rerank` |
| `spec.lora` | `maxCpuLoras` ≥ `maxLoras` | `maxCpuLoras must be at least maxLoras` |
| an Adapter's `spec.base` | never changes | `base can't be changed: delete the Adapter and create it again` |

- `Validate` still runs in the CLI and the operator: names, reserved arguments and the smallest context are only there.
- An object stored before v0.5 that breaks a rule was `Failed` already. Kubernetes lets a write through that leaves the
  broken part as it was, so the operator can still write its status.
- They were checked with the API server's own library.

`Default` fills these fields when they're empty:
- `metadata.namespace`: `podserve`
- `spec.model.revision`: `main`
- `spec.model.task`: `auto`
- `spec.servedModelName`: the repo id from `spec.model.source` (left empty if the source doesn't parse)
- `spec.accelerator.type`: `auto`
- `spec.accelerator.spot`: `true`
- `spec.engine.gpuMemoryPercent`: `90`
- `spec.replicas`: `1`
- `spec.autoscaling.minReplicas`: `1`, when `spec.autoscaling` is set
- `spec.autoscaling.idleAfter`: `15m`, when `minReplicas` is 0
- `spec.lora.maxLoras`: `4`, `spec.lora.maxLoraRank`: `32` and `spec.lora.maxCpuLoras`: `8`, when `spec.lora` is set

`Load` parses YAML or JSON and rejects unknown fields; the error names the field. It also requires
`apiVersion: podserve.dev/v1alpha1` and `kind: ModelService`, failing otherwise with
`want apiVersion podserve.dev/v1alpha1 and kind ModelService, got <APIVERSION> <KIND>`.

## Annotations (v0.2, D14)

`podserve deploy` sends these with the spec, in one server-side apply (v0.5, P07 T10; until v0.4 a JSON merge patch
came after it). Server-side apply drops an annotation it owned and no longer gets, so `deploy` always sends back the
`restarted-at` the record has (`cli.md`, "Applying"). `kubectl` users may set them too.

| Annotation | Value | Meaning |
|---|---|---|
| `podserve.dev/start-timeout` | a Go duration, e.g. `30m0s` | how long an attempt may take to become `Ready` (`deploy --timeout`), and from v0.3 how long a wake may; missing or invalid means `30m` |
| `podserve.dev/restarted-at` | an RFC 3339 time, e.g. `2026-12-01T10:00:00Z` | a new value starts a new attempt with an unchanged spec |

## Status

Written only through the `/status` subresource: by the CLI in v0.1, and **only by the operator
from v0.2** (D13; D-005 superseded). The CLI writes the spec and the annotations, never the status.

| Field | Meaning |
|---|---|
| `phase` | `Pending` → `Caching` (fetch Job) → `Deploying` → `Ready`; or `Failed`; or `Idle` (v0.3): asleep at zero pods |
| `observedGeneration` | the generation this status describes |
| `attempt.startedAt` | when the operator began the current attempt |
| `attempt.servingSince` | when it first saw the fetch done or cached; the start deadline counts from here (D14) |
| `attempt.readyAt` | when the attempt first became `Ready`; the start deadline stops applying from then (D14) |
| `attempt.generation` | the `metadata.generation` the attempt serves |
| `attempt.restartedAt` | the `podserve.dev/restarted-at` value it serves, `""` for none |
| `stage` | `fetch`, `node`, `image`, `loading`, `snapshot` (v0.4), `route`, `ready`, `idle` (v0.3) or `stopped` (below) |
| `reason` | the current waiting or failure reason code (`cli.md`, waiting reasons), `""` for none |
| `reasonMessage` | the reason's message: Kubernetes' text with whitespace collapsed, plus the autoscaler's cause (D16) |
| `fetch.outcome` | `running`, `reused`, `cached`, `copied` or `failed` |
| `fetch.code` | the fetch Job's error code when `failed`, e.g. `GATED_NO_TOKEN` |
| `fetch.bytes` | v0.4: what a `copied` fetch wrote to the model bucket; absent for the other outcomes |
| `failure.kind` | `Invalid`, `Refused`, `FetchFailed`, `StartFailed` or `Timeout` (below) |
| `failure.message` | the failure in one line, as `deploy` prints it |
| `failure.lastExitCode`, `failure.lastTerminationReason` | the crash-looping container's last run (`StartFailed`) |
| `failure.logTail` | the last lines of its previous log, at most 20 |
| `failure.logError` | why the log couldn't be read |
| `failure.stopError` | why the stop didn't finish: the scale-down or a delete that failed; the operator retries every 30 s |
| `replicas` | v0.3: the pods the model's Deployment asks for (its `spec.replicas`), copied on each pass |
| `readyReplicas` | v0.3: how many of them are Ready (the Deployment's `status.readyReplicas`) |
| `lastStart` | v0.3: the latest start and its stages (below) |
| `resolvedRevision` | the commit SHA |
| `profile` | the chosen profile (GPU type and count, machine, TP, dtype, max context, estimates) |
| `profile.kind` | v0.5: `text`, `vision`, `embed` or `rerank`; absent in a status v0.4 wrote, which means `text` |
| `profile.quantization` | v0.5: the checkpoint's format, as `plan` prints it, e.g. `awq 4-bit`; absent for none |
| `profile.toolCallParser` | v0.5: the vLLM parser podserve turned on; absent when it turned none on |
| `kvCache` | v0.5 (P07 D8): the engine's real KV cache, read once per attempt from vLLM's own metrics (`operator.md`); absent until then. `none: true` for a model without one; else `tokens`, and `bytes`, which is `tokens` × `profile.kvBytesPerToken` |
| `cacheKey` | v0.4: the cache key of the model's engine configuration (`platform.md`, "The cache key"), written when the operator renders its pods, which carry it as the label `podserve.dev/cache-key`. It picks the model's entry in its `ModelCache` (below) |
| `endpoint` | `http://<GATEWAY_ADDRESS>/v1` once `Ready` (v0.1: `http://NAME.podserve.svc:8000/v1`). Kept while `Idle`, since a request there wakes the model; cleared when the model is stopped (v0.3) |
| `message` | a one-line summary: `failure.message` when `Failed` |

**Stages.** The first five are v0.1's (`cli.md`, deploy).
- **`route`** is new: the pods are ready, and the operator is waiting for a request through the
  Gateway to reach the model (D11).
- **`snapshot`** (v0.4, P06 D9) comes between `loading` and `route`, only for a model with Pod snapshots
  on: a pod has started and is frozen while GKE saves its snapshot ("Pod snapshots" below).
- **`stopped`** is a `Failed` model whose Deployment has zero replicas and whose gateway objects the
  operator has deleted (P04 D1). It doesn't wait for GKE to clear the load balancer.
- **`idle`** (v0.3) is an `Idle` model: its Deployment is at zero. From v0.4 its route, pool and policies
  stay, and the operator's own pod stands in its pool, so a wake creates nothing and waits for no new
  backend (P06 D16). Until v0.3 its HTTPRoute was deleted, and a wake created it again (P05 D6).

**The last start (v0.3, P05 D9).** `lastStart` answers "how long did this start take, and where did
the time go":

| Field | Meaning |
|---|---|
| `lastStart.kind` | `deploy` (a new spec), `restart` (a new `restarted-at` on the same spec), `wake` (a request for an `Idle` model) or `recover` (a `Ready` model with fewer Ready pods than its floor) |
| `lastStart.startedAt` | when the start began: `attempt.startedAt` for a deploy or a restart, so the fetch is one of its stages; the wake's pass for a wake; the pass that found too few Ready pods for a recover |
| `lastStart.readyAt` | when it ended with the model `Ready`; absent while it runs, and for a start that failed |
| `lastStart.stages[]` | each stage it went through, in order: `stage`, `startedAt`, and `seconds` once it left the stage. The last one is where the start is |
| `lastStart.engine` | v0.4: `restored` when every Ready pod of the model's floor was restored from a Pod snapshot (GKE's `PodRestored` condition) at the pass that ended the start, otherwise `cold`; set when the start ends `Ready` |

- The operator notes a stage when a pass finds the model there, so a time is good to one pass, about
  5 seconds. A stage shorter than that may not show.
- A start that falls back to an earlier stage (a reclaimed spot node) lists that stage again. At most
  20 entries are kept; the oldest go first.
- **A model that v0.2.1's operator started has no `lastStart`** until its next start.
- A scale-out is no start: the model stays `Ready`, and `lastStart` doesn't change.
- **`engine`** is absent while the start runs, for a start that failed, and in a status v0.3 wrote. GKE
  marks a restored pod `PodRestored` 1 s before Ready on an L4 and up to 21 s after on CPU (P06 T1); the
  route's 15-second streak comes in between, so a restore isn't recorded as `cold` in practice.

**Pod snapshots (v0.4, P06 D2, D8, K34–K39).** A model with Pod snapshots on starts its pods from a GKE
Pod snapshot of its own first start: a pod that starts cold saves one before it is Ready, and later pods of
the same engine configuration (cache key) restore from it, a scale-up's and a wake's included.
- **On** when `spec.snapshots` is `true`, or unset with the platform's default on (`platform.md`, "The
  levers": off unless Terraform's `pod_snapshots` is `true`), the plan puts the model on one GPU, and its kind is
  `text` (v0.5). Any other model never gets the platform's default, and one that sets `true` is refused
  (`Refused`, `operator.md` step 5).
- **What changes:** the pod runs under GKE Sandbox (gVisor), is Guaranteed with the shape's
  `snapshotMemory`, and the operator applies a `PodSnapshotPolicy` for it (`platform.md`, "Pod
  snapshots"). Its cache key names the runtime, so turning snapshots on or off restarts the model's pods
  with a new key.
- **The first start is slower** (278 s of `loading` against 148 s for runc on an L4, the save included, K34),
  and every later start of the same key restores (24 s from scheduled to Ready on the same node).
- **A snapshot that can't be used** gives a cold start: a refused restore, a save that fails or never ends,
  or a start that ends while a pod is saving. The operator then gives the snapshot up for the key
  (`operator.md`, "Pod snapshots"), records it `failed` in the ModelCache, and the model's pods start cold,
  still under gVisor, until a new key or a new attempt (`podserve deploy` again) tries once more.
- **A deleted model's snapshots stay** in the snapshot bucket, as its weights and its ModelCache do (D7):
  `cli.md`'s clean-up removes them.

**`Idle` (v0.3, P05 D1, D6, D7).** Only a model with `spec.autoscaling.minReplicas: 0` gets there.
These things bring it back:
- a request naming it, through the gateway: a `wake`;
- any change of its spec, or a new `podserve.dev/restarted-at`: a new attempt, as for any other phase.
  The model sleeps again after `idleAfter`.

A wake that isn't `Ready` within the start timeout goes back to `Idle`, with the last waiting reason
kept in `reason` and `reasonMessage`. The next request tries again (D-097).

**Failure kinds**, and the exit code `deploy` maps each one to:

| Kind | Exit | When |
|---|---|---|
| `Invalid` | 2 | the spec fails validation (only reachable with `kubectl apply`) |
| `Refused` | 3 | the settings engine refuses the model, or podserve can't deploy its profile |
| `Timeout` | 5 | not `Ready` within the start timeout |
| `FetchFailed` | 6 | the fetch Job failed |
| `StartFailed` | 7 | the model can't start (D15) |

**`Failed` means stopped** (D-027, D14, P04 D1). On a failure or a timeout, after writing the failure
(so stopping can't lose the log), the operator:
- scales the Deployment to `replicas: 0` with a JSON merge patch, so Autopilot releases the GPU node;
- deletes the model's gateway objects (marked in "Children" below), so a request naming the model gets
  the responder's `model_stopped` and no endpoint picker runs for it.

The ModelService and its status, its Service and its PodMonitoring stay. A new attempt restarts the
model and creates the gateway objects again: a spec change (`metadata.generation`) or a new
`podserve.dev/restarted-at`. `podserve delete` removes the model. `operator.md`, step 3, has the
details.

## Children (D-021, D11)

| Object | Name | Owner reference | When the model stops | When it sleeps (v0.3; v0.4 where it differs) |
|---|---|---|---|---|
| Deployment | `NAME` | the ModelService | scaled to 0 | scaled to 0 |
| Service (ClusterIP, port 8000) | `NAME` | the ModelService | stays | stays |
| PodMonitoring | `NAME` | the ModelService | stays | stays |
| HorizontalPodAutoscaler (v0.3) | `NAME` | the ModelService | stays | stays |
| AutoscalingMetric (v0.3) | `NAME` | the ModelService | stays | stays |
| InferencePool | `NAME` | the ModelService | deleted | stays |
| Deployment (endpoint picker) | `NAME-epp` | the ModelService | deleted | stays |
| Service (endpoint picker, ports 9002 and 9090) | `NAME-epp` | the ModelService | deleted | stays |
| HealthCheckPolicy (on the pool) | `NAME` | the ModelService | deleted | stays |
| GCPBackendPolicy (on the pool, 300 s) | `NAME` | the ModelService | deleted | stays |
| HTTPRoute | `NAME` | the ModelService | deleted | deleted in v0.3; stays from v0.4 (the label pool, D16) |
| PodSnapshotPolicy (v0.4, snapshots on) | `NAME` | the ModelService | stays | stays |
| CapacityBuffer (v0.4, the warm node) | `NAME` | the ModelService | deleted | created at 0 by the sleep's last pass, raised to 1 once the pod is gone, deleted at the wake |
| ConfigMap (v0.6, with `spec.lora`): the adapters its pods hold | `NAME-adapters` | the ModelService | stays | stays |
| ConfigMap (v0.6, with `spec.lora`): the adapter names the router sends to it | `NAME-adapter-routes` | the ModelService | stays | stays: a request for an adapter wakes the base |
| Job | `podserve-fetch-HASH` | none (per-revision cache object; see `platform.md`) | stays | stays |

A base that loses `spec.lora` loses its two ConfigMaps, the routes first (`platform.md`, "The two ConfigMaps";
`operator.md`, "Adapters").

The HPA and the AutoscalingMetric exist only when the model scales out (the ceiling above the floor).
The HPA does nothing while the Deployment is at 0, so neither a stop nor a sleep removes it.

Deleting the ModelService deletes all but the Job through Kubernetes garbage collection.
`platform.md` gives each object's contents.

## Adapter (v0.6, P08 D-112)

An `Adapter` (`adapters.podserve.dev`, short name `lora`, category `podserve`) asks podserve to serve one LoRA adapter
from the Hub on a ModelService that has `spec.lora`. Adding, changing or deleting one never restarts the base's pods.

```yaml
apiVersion: podserve.dev/v1alpha1
kind: Adapter
metadata:
  name: owl
  namespace: podserve
spec:
  source: hf://Sauers/Qwen3-8B-tawny-owl-128-neurons
  base: qwen3-8b               # the ModelService's name, not the model's
  servedModelName: owl         # what clients send as `model`
```

<!-- specfields:begin Adapter (hand-written; checked as ModelService's table is) -->
| Path | Type | Default | Rule |
|---|---|---|---|
| `spec.source` | string | (required) | `hf://ORG/ADAPTER`; max 200 chars |
| `spec.revision` | string | `main` | branch, tag or commit SHA; max 128 chars |
| `spec.base` | string | (required) | the name of a ModelService; it can't be changed |
| `spec.servedModelName` | string | the repo id `ORG/ADAPTER` | max 128 chars; `[A-Za-z0-9][A-Za-z0-9._/-]*` |
| `spec.allowBaseMismatch` | bool | off | serve it though its config and card name another base; the shapes must fit all the same |
<!-- specfields:end -->

- **Validation** (`ValidateAdapter`): the name and namespace rules, the source, the revision and the served name are
  ModelService's, with the same messages. `spec.base` empty is `required`; anything but a ModelService's name is
  `must be the name of a ModelService`.
- **Names are unique across both kinds:** the object's name, since `podserve status NAME` and `delete NAME` take either
  kind, and the served name, since clients send it as `model`. `operator.md` says which object loses.
- **Its status** is written by the operator only:

| Field | Meaning |
|---|---|
| `phase` | `Pending` → `Caching` → `Loading` → `Ready`; `Idle` while its base sleeps; or `Failed` (`operator.md`) |
| `reason`, `message` | why it waits or failed: a code, and one sentence |
| `observedGeneration`, `restartedAt` | the generation, and the value of the annotation `podserve.dev/restarted-at`, this status describes |
| `resolvedRevision` | the commit SHA |
| `rank` | the adapter's effective rank: the largest of its `r` and its `rank_pattern` |
| `sizeBytes` | the size of `adapter_model.safetensors` |
| `pods` | the base's Ready pods that hold it, sorted |

- **Its reasons** (`v1alpha1.Adapter…`), beside the codes of the adapter check (`profile.md`), whose messages are the check's:

| Phase | Reason | Message |
|---|---|---|
| `Pending` | `BaseMissing` | `no model named <BASE>` |
| `Pending` | `BaseNotReady` | `its base <BASE> isn't up yet (<PHASE>)`: any phase but `Ready` and `Idle`, `Failed` included; `Pending` for none |
| `Pending` | `PlatformNotInitialised`, `HubUnavailable` | as a model's |
| `Failed` | `INVALID_SPEC` | `<PATH>: <MESSAGE>`, the first problem `ValidateAdapter` finds |
| `Failed` | `NAME_TAKEN` | `the name <NAME> is taken by the model <OBJECT>`, or `the adapter <OBJECT>` |
| `Failed` | `BASE_NO_LORA` | `its base <BASE> serves no adapters; deploy the base again with --lora (spec.lora)` |
| `Failed` | `NOT_FOUND` | `<REPO>@<REVISION> not found on the Hugging Face Hub`, the adapter's or its base's |
| `Failed` | `TOO_MANY_ADAPTERS` | `its base <BASE> takes <N> adapters (maxCpuLoras) and has them already` |
| `Failed` | `FETCH_FAILED` | `fetch job failed: <CODE>` |
| `Failed` | `LOAD_FAILED` | `<POD>: <WHY>`, the launcher's error for it on the first pod that reports one |

- **A `Failed` adapter is tried again** when its spec, its base, or the annotation `podserve.dev/restarted-at` changes;
  `podserve deploy` on a `Failed` one sets the annotation. `NAME_TAKEN` and `TOO_MANY_ADAPTERS` also end by themselves when the name or a
  place frees, and `LOAD_FAILED` is tried again every 5 minutes (`operator.md`, "Adapters").

## ModelCache (v0.4, P06 D7, D13)

A second resource, `modelcaches.podserve.dev` (short name `mcache`, category `podserve`), records
what is cached for one model revision: its weights, and for each engine configuration its compile
cache and its Pod snapshot. The operator writes it; `podserve status` and `podserve caches` read it
(`cli.md`). Nothing in it is set by a user.

- **One per revision,** in namespace `podserve`, named `cache-<HASH>`, where `<HASH>` is the fetch
  Job's: the first 12 hex characters of sha256 of `ORG/MODEL@SHA` (`platform.ModelCacheName`).
  `spec.repo` (`ORG/MODEL`) and `spec.revision` (the commit SHA) say which revision it is.
- **Kept after the revision's last model goes** (D7), as the weights stay in GCS. It has no owner
  reference, so garbage collection never removes it. Clean-up is by hand, the object together with its
  GCS objects (`cli.md`, "Clean-up and upgrade").
- **Its status,** written through `/status`:

| Field | Meaning |
|---|---|
| `weights.state` | `pending` while a fetch runs; `present` once a fetch `copied` the weights, `reused` them or found them `cached`, or, for a revision fetched before v0.4, once a start of its model is under way; `failed` when the last fetch failed |
| `weights.bytes` | what the last `copied` fetch wrote, as `status.fetch.bytes`. Later fetches of the revision keep it, whatever their outcome (v0.5); absent until a fetch has said it |
| `weights.code` | the fetch's error code when `failed`, e.g. `GATED_NO_TOKEN` |
| `weights.updatedAt` | when the state last changed |
| `entries[]` | one per engine configuration, by cache key, the most recently used first, at most 8 (`v1alpha1.MaxCacheEntries`) |
| `entries[].key` | the cache key, as the model's `status.cacheKey` and its pods' label have it |
| `entries[].gpuType` | the GPU type, for a reader (the key covers more, `platform.md`) |
| `entries[].lastUsedAt` | the last time the operator rendered a model with this key or read a report for it |
| `entries[].compileCache` | vLLM's compile cache archive, `compile/<KEY>.tar` in the cache bucket, from the launcher's report (`operator.md`) |
| `entries[].snapshot` | the configuration's Pod snapshot, from GKE's `PodSnapshot` objects (`operator.md`); absent while the model's snapshots are off. It has no `bytes`: GKE doesn't report a snapshot's size |

- **An item** (`compileCache`, `snapshot`) has a `state`, `bytes` when known, a `message` for
  `rejected` and `failed`, and `updatedAt`. Its state is one of:
  - `present`;
  - `absent`;
  - `pending`, being made;
  - `rejected`, a compile cache vLLM refused at start, which stays under its key until removed by hand;
  - `failed`, a snapshot given up for its key (`operator.md`, "Pod snapshots").
- **The entries** are kept in use order by two helpers on `ModelCacheStatus` (T4):
  - `Entry(key, now)` returns the key's entry with `lastUsedAt` set to `now`, moved to the front, or a
    new entry put there. Past 8 entries the last one is dropped.
  - `FindEntry(key)` returns the entry, or `nil`, and changes nothing.
- **The operator never reads GCS** (D-022): every state comes from what the fetch, the launcher and
  GKE report, so an object removed by hand from a bucket still shows until its record is removed too.
