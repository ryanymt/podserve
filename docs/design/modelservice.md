# ModelService v1alpha1

`ModelService` (group `podserve.dev`, version `v1alpha1`) is what a user
asks podserve to serve. The v0.2 operator takes it over unchanged (P01 Goal).

- **Source of truth:** `pkg/api/v1alpha1/types.go`, with kubebuilder markers (D-019).
- **Generated from it:** the CRD `config/crd/podserve.dev_modelservices.yaml` and the DeepCopy code.
  `tests/lint.sh` fails when either is stale. Regenerate them (spine only) with:
  ```
  go tool controller-gen object:headerFile=hack/boilerplate.go.txt paths=./pkg/api/...
  go tool controller-gen crd:crdVersions=v1 paths=./pkg/api/... output:crd:artifacts:config=config/crd
  ```
- **Design-vs-code pair:** `go run ./hack/specfields` prints the field table below from the Go types;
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

<!-- specfields:begin (hand-written; tests/specfields.test.sh checks its paths, types and defaults against `go run ./hack/specfields`) -->
| Path | Type | Default | Rule |
|---|---|---|---|
| `spec.model.source` | string | (required) | `hf://ORG/MODEL`; max 200 chars |
| `spec.model.revision` | string | `main` | branch, tag or commit SHA; max 128 chars |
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
<!-- specfields:end -->

`spec.autoscaling` itself is optional. "Autoscaling" below says what it does.

## Autoscaling (v0.3, P05 D4, D15, D16)

Without `spec.autoscaling`, nothing changes from v0.2: the model keeps `spec.replicas` pods. With it:

| What | Rule | In code |
|---|---|---|
| the **floor** | `max(1, minReplicas)`; `spec.replicas` for a fixed model. The model is `Ready` with this many Ready pods. | `v1alpha1.Floor` |
| the **ceiling** | `maxReplicas`; `spec.replicas` for a fixed model. The quota check counts its GPUs. | `v1alpha1.Ceiling` |
| scaling out | between the floor and the ceiling, on the requests waiting in vLLM and its KV-cache usage, by an HPA that exists only when the ceiling is above the floor (`platform.md`) | `v1alpha1.ScalesOut` |
| sleeping | only with `minReplicas: 0`: with no request for `idleAfter`, the model goes to zero pods, and the next request wakes it (`operator.md`) | `v1alpha1.Sleeps`, `v1alpha1.IdleAfter` |

- **`spec.replicas` is ignored while `spec.autoscaling` is set.** The two together are valid, because
  the CRD's default puts `replicas: 1` on every object.
- **An omitted `minReplicas` is 1**, never 0: a model sleeps only when the spec asks for it.
- **`idleAfter` has no CRD default**, because it is refused with a minimum of 1 or more. `Default`
  fills in `15m` when the minimum is 0. An object applied with `kubectl` and no `idleAfter` gets the
  same 15 minutes from the operator.
- **The operator owns the Deployment's count.** Its apply leaves `replicas` out, and it sets the count
  through the `scale` subresource (`operator.md`). A fixed model that gains `spec.autoscaling` goes to
  its floor first, and the HPA scales it out again if the load asks for it.
- **Adding or removing `spec.autoscaling` restarts the model's pods.** With it, a pod that is told to stop
  first finishes its requests (`platform.md`, "Finishing requests"), which changes the pod's template.

## Validation beyond the schema (`Validate`, T4)

The CRD schema enforces the types, enums, ranges, patterns and defaults above, and the API server
applies it. The CLI's `Validate` repeats those checks, so `podserve deploy -f` fails before reaching
the cluster, and adds these:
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
   - `--port`, `--host`, `--download-dir`
   - `--config`, which loads arguments from a file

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
   allowed only with a minimum of 0, between 5 minutes and 24 hours. `spec.replicas` keeps its own
   check, though it is ignored.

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

At most one problem per field is reported: the first row that applies.

`Default` fills these fields when they're empty:
- `metadata.namespace`: `podserve`
- `spec.model.revision`: `main`
- `spec.servedModelName`: the repo id from `spec.model.source` (left empty if the source doesn't parse)
- `spec.accelerator.type`: `auto`
- `spec.accelerator.spot`: `true`
- `spec.engine.gpuMemoryPercent`: `90`
- `spec.replicas`: `1`
- `spec.autoscaling.minReplicas`: `1`, when `spec.autoscaling` is set
- `spec.autoscaling.idleAfter`: `15m`, when `minReplicas` is 0

`Load` parses YAML or JSON and rejects unknown fields; the error names the field. It also requires
`apiVersion: podserve.dev/v1alpha1` and `kind: ModelService`, failing otherwise with
`want apiVersion podserve.dev/v1alpha1 and kind ModelService, got <APIVERSION> <KIND>`.

## Annotations (v0.2, D14)

The CLI sets these with a JSON merge patch on `metadata.annotations` (never server-side apply,
which would drop one the next apply leaves out). `kubectl` users may set them too.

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
| `stage` | `fetch`, `node`, `image`, `loading`, `route`, `ready`, `idle` (v0.3) or `stopped` (below) |
| `reason` | the current waiting or failure reason code (`cli.md`, waiting reasons), `""` for none |
| `reasonMessage` | the reason's message: Kubernetes' text with whitespace collapsed, plus the autoscaler's cause (D16) |
| `fetch.outcome` | `running`, `reused`, `cached`, `copied` or `failed` |
| `fetch.code` | the fetch Job's error code when `failed`, e.g. `GATED_NO_TOKEN` |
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
| `endpoint` | `http://<GATEWAY_ADDRESS>/v1` once `Ready` (v0.1: `http://NAME.podserve.svc:8000/v1`). Kept while `Idle`, since a request there wakes the model; cleared when the model is stopped (v0.3) |
| `message` | a one-line summary: `failure.message` when `Failed` |

**Stages.** The first five are v0.1's (`cli.md`, deploy).
- **`route`** is new: the pods are ready, and the operator is waiting for a request through the
  Gateway to reach the model (D11).
- **`stopped`** is a `Failed` model whose Deployment has zero replicas and whose gateway objects the
  operator has deleted (P04 D1). It doesn't wait for GKE to clear the load balancer.
- **`idle`** (v0.3) is an `Idle` model: its HTTPRoute is gone and its Deployment is at zero. The rest
  of its gateway objects stay, so that a wake has only the route to create (P05 D6).

**The last start (v0.3, P05 D9).** `lastStart` answers "how long did this start take, and where did
the time go":

| Field | Meaning |
|---|---|
| `lastStart.kind` | `deploy` (a new spec), `restart` (a new `restarted-at` on the same spec), `wake` (a request for an `Idle` model) or `recover` (a `Ready` model with fewer Ready pods than its floor) |
| `lastStart.startedAt` | when the start began: `attempt.startedAt` for a deploy or a restart, so the fetch is one of its stages; the wake's pass for a wake; the pass that found too few Ready pods for a recover |
| `lastStart.readyAt` | when it ended with the model `Ready`; absent while it runs, and for a start that failed |
| `lastStart.stages[]` | each stage it went through, in order: `stage`, `startedAt`, and `seconds` once it left the stage. The last one is where the start is |

- The operator notes a stage when a pass finds the model there, so a time is good to one pass, about
  5 seconds. A stage shorter than that may not show.
- A start that falls back to an earlier stage (a reclaimed spot node) lists that stage again. At most
  20 entries are kept; the oldest go first.
- **A model that v0.2.1's operator started has no `lastStart`** until its next start.
- A scale-out is no start: the model stays `Ready`, and `lastStart` doesn't change.

**`Idle` (v0.3, P05 D1, D6, D7).** Only a model with `spec.autoscaling.minReplicas: 0` gets there.
These things bring it back:
- a request naming it, through the gateway: a `wake`;
- any change of its spec, or a new `podserve.dev/restarted-at`: a new attempt, as for any other phase.
  The model sleeps again after `idleAfter`.

A wake that isn't `Ready` within the start timeout goes back to `Idle`, with the last waiting reason
kept in `reason` and `reasonMessage`. The next request tries again (P05 D8).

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

| Object | Name | Owner reference | When the model stops | When it sleeps (v0.3) |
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
| HTTPRoute | `NAME` | the ModelService | deleted | deleted |
| Job | `podserve-fetch-HASH` | none (per-revision cache object; see `platform.md`) | stays | stays |

The HPA and the AutoscalingMetric exist only when the model scales out (the ceiling above the floor).
The HPA does nothing while the Deployment is at 0, so neither a stop nor a sleep removes it.

Deleting the ModelService deletes all but the Job through Kubernetes garbage collection.
`platform.md` gives each object's contents.
