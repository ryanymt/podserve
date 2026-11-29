# The `podserve` CLI

It defines every command, flag, output line and exit code. T10b implements
it, and `testdata/cli/*.golden` pins it. Placeholders are in `<ANGLE>` brackets; everything else is
literal. Normal output goes to stdout; errors go to stderr, prefixed `podserve: `.

## Exit codes

| Code | Meaning |
|---|---|
| 0 | success |
| 1 | unexpected error (a bug, or an unclassified API error) |
| 2 | usage: bad arguments or flags, or an invalid spec |
| 3 | refused: the settings engine won't serve this model here (any refusal code, or `NOT_DEPLOYABLE`), or there's no GPU quota for it (`NO_GPU_QUOTA`) |
| 4 | not found or unreachable: no such model on the Hub, no such ModelService, platform not initialised, cluster unreachable |
| 5 | timed out waiting |
| 6 | the fetch Job failed (`GATED_NO_TOKEN`, `NO_SAFETENSORS`, size mismatch, other) |
| 7 | the model failed to start (`deploy`: a crash loop, an image that can't be pulled, a container that can't be created; D-028) |

## Output formats

`plan`, `list` and `status` take `-o text` (the default) or `-o json`. Any other value is a usage
error, reported before anything else runs (no Hub, `gcloud` or cluster call), and exits 2:
```
podserve: unknown output format <VALUE>; want text or json
```

## Model sources

`SOURCE` is `hf://ORG/MODEL` or `hf://ORG/MODEL@REVISION`. `--revision` is the alternative to `@`.
Giving both is a usage error (exit 2):
`podserve: give the revision either as @REVISION or with --revision, not both`.
Any other `SOURCE` is also a usage error: `podserve: model source <SOURCE>: want hf://ORG/MODEL`.
The default revision is `main`. Each command resolves the revision to
a commit SHA and prints its first 12 characters.

## `podserve version`

Prints `podserve <VERSION>` and exits 0.

`<VERSION>` is the module version Go recorded at build time (D-030):
- `go install github.com/ryanymt/podserve/cmd/podserve@v0.1.1` gives the tag, `v0.1.1`;
- `go build` in a git checkout gives a pseudo-version such as `v0.0.0-20261119024823-322d7cb47438`,
  or the tag at a tagged commit, with `+dirty` when the tree had changes;
- `go run`, `go test` and builds with no version recorded give `dev`.

## `podserve plan SOURCE [flags]`

Needs no cluster. Uses `HF_TOKEN` from the environment if it's set. It runs `gcloud` for the quota
line (below), and works the same without it.

| Flag | Default | Spec field |
|---|---|---|
| `--revision REV` | `main` | `spec.model.revision` |
| `--gpu TYPE` | `auto` | `spec.accelerator.type` |
| `--gpus N` | `0` (choose) | `spec.accelerator.count` |
| `--max-model-len N` | `0` (choose) | `spec.engine.maxModelLen` |
| `--gpu-memory-percent P` | `90` | `spec.engine.gpuMemoryPercent` |
| `--spot BOOL` | `true` | `spec.accelerator.spot` (which quota the line shows) |
| `--project ID` | gcloud's: `gcloud config get-value project` | (the quota line) |
| `--region R` | gcloud's: `gcloud config get-value compute/region` | (the quota line) |
| `-o, --output text\|json` | `text` | |

Text output for a profile. Labels are padded to 14 columns, sizes are GiB to 1 decimal place, and
integers have no separators:
```
Model:        Qwen/Qwen3-8B @ b968826d9c46 (text-generation, apache-2.0)
Architecture: Qwen3ForCausalLM (supported by vLLM v0.32.0)
Weights:      15.3 GiB, served as bfloat16
GPU:          1x nvidia-l4 on g2-standard-8 (6 CPU, 24Gi)
Parallelism:  tensor-parallel 1
Context:      17408 tokens (model maximum 40960)
KV cache:     2.5 GiB, 18114 tokens, 1 sequence(s) at full context
Deployable:   yes
Quota:        spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-project: limit 16, in use 0, free 16, need 1
```
- **No pipeline tag:** the Model line shows `(no pipeline tag, <LICENSE>)`.
- **Missing licence:** shown as `unknown licence`.
- **Not deployable:** the `Deployable` line is
  `Deployable:   no (podserve v0.1 deploys nvidia-l4 only)`. Exit 0, since `plan` succeeded.
- **Quota:** the line after `Deployable`; see "Quota" below.
- **Warnings:** each `Result.Warnings` entry follows, last, as `warning: <TEXT>`.

JSON output is one object, indented by two spaces:
- for a profile: `{"model": {...}, "profile": {...}, "quota": {...}}`
- for a refusal: `{"model": {...}, "refusal": {"code": ..., "message": ...}}`

`model` holds `repo`, `revision` (full SHA), `pipelineTag`, `license` and `gated`. `profile` is
`profile.Result` with its JSON tags. `quota` is `quota.Check` with its JSON tags, every key always
present: `verdict` (`enough`, `short`, `zero` or `not-checked`), `project`, `region`, `capacity`
(`spot` or `on-demand`), `metric`, `need`, `limit`, `usage` and `free` (numbers), and `why` (`""`
unless not checked). A value the check didn't reach is `""` or `0`. With `-o json`, a refusal also
exits 3.

### Quota

For a profile, `plan` shows the regional GPU quota the planned GPUs count against (D1–D3). It never
fails on it: `plan` prints the line and exits as it would without it. A refusal prints no quota line
and runs no `gcloud`.

- **The project and region:** `--project` and `--region`, or else gcloud's defaults. Each default
  is read with its own run, the project first; when the project has no answer, the region isn't
  read:
  ```
  gcloud config get-value project --quiet
  gcloud config get-value compute/region --quiet
  ```
  The value is the run's stdout, trimmed; empty or `(unset)` means none.
- **The quota:** the catalogue's metric for the profile's GPU type (`catalog/gpus.yaml`, `quota`):
  `spot` with `--spot` (the default), `onDemand` with `--spot=false`. For L4 they are
  `PREEMPTIBLE_NVIDIA_L4_GPUS` and `NVIDIA_L4_GPUS`.
- **The numbers** come from one run:
  ```
  gcloud compute regions describe <REGION> --project <PROJECT> --format=json --quiet
  ```
  The metric's entry in its `quotas` list gives `limit` and `usage`, printed as integers. `free` is
  `limit` − `usage`, never below 0. `need` is the profile's GPU count.
- **How `gcloud` runs:** every run has stdin closed and is killed after 10 seconds (`deps.Output`,
  `quota.Timeout`), so it can't prompt or hang `plan`. Its output never reaches the terminal.
- **The line,** by case: enough room, short (`free` < `need`, with `limit` > 0), no quota (`limit` 0),
  and not checked:
  ```
  Quota:        spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-project: limit 16, in use 0, free 16, need 1
  Quota:        spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-project: limit 16, in use 15, free 1, need 2 (short by 1)
  Quota:        spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-project: limit 0, in use 0, free 0, need 1 (no quota)
  Quota:        not checked (<WHY>)
  ```
  The general form is `<CAPACITY> <METRIC> in <REGION>, project <PROJECT>: limit <L>, in use <U>,
  free <F>, need <N>`, where `<CAPACITY>` is `spot` or `on-demand`.
- **Not checked,** `<WHY>`:

  | Case | `<WHY>` |
  |---|---|
  | no project | `no project: pass --project, or run gcloud config set project PROJECT` |
  | no region | `no region: pass --region, or run gcloud config set compute/region REGION` |
  | `gcloud` isn't installed | `gcloud not found` |
  | a run took 10 seconds | `gcloud timed out after 10s` |
  | a run failed | `gcloud: <ERROR>` (below) |
  | its output isn't JSON | `unreadable gcloud output: <PARSE ERROR>` |
  | the region doesn't list the metric | `<REGION> lists no <METRIC> quota` (H100 in us-central1, for one) |

  `<ERROR>` is the run's stderr: each line trimmed, empty lines dropped, joined with one space,
  without the leading `ERROR: (gcloud.<COMMAND>) `, and cut like a reason line (more than 200
  characters keeps the first 199 and ends with `…`). With nothing on stderr, it is the exit status
  (`exit status 1`). For example:
  `Quota:        not checked (gcloud: Could not fetch resource: - The resource 'projects/nope' was not found)`.
- **What isn't checked** (P03 T1 recorded why, in `testdata/quota/NOTES.md`): zonal limits (none for
  L4); the project-wide `GPUS_ALL_REGIONS`, which `project-info describe` doesn't list; and
  machine-family CPU quota (g2 has none). Quota is not capacity: room in the quota doesn't promise a
  spot node.

### Refusals

The error line on stderr, exit 3:
```
podserve: cannot serve <ORG/MODEL>: <MESSAGE> (<CODE>)
```

`<MESSAGE>` is `profile.Refusal.Message`, exactly as in this table:

| Code | Message |
|---|---|
| `NOT_TEXT_GENERATION` | `its Hub pipeline tag is <PIPELINE_TAG>; podserve v0.1 serves text-generation models only` |
| `GATED_NO_TOKEN` | `the model is gated; set HF_TOKEN to a token whose owner has accepted its licence` |
| `INVALID_CONFIG` | `config.json is unreadable or incomplete: <DETAIL>` |
| `UNSUPPORTED_ARCHITECTURE` | `architecture <ARCH> is not supported by vLLM v0.32.0` |
| `NO_SAFETENSORS` | `the repository has no .safetensors weights; podserve does not load pickle (.bin) weights` |
| `UNKNOWN_GPU_TYPE` | `unknown GPU type <TYPE>; known types: <T1>, <T2>, ...` (catalogue order) |
| `DOES_NOT_FIT` | `needs about <W> GiB for weights; the largest option tried (<N>x <TYPE>) has room for <R> GiB`, or, when no shape suits the attention heads, `needs about <W> GiB for weights; no catalogued GPU shape suits its <H> attention heads` |
| `NOT_DEPLOYABLE` | (CLI only) `it needs <N>x <TYPE>, which podserve v0.1 does not deploy (v0.1 deploys nvidia-l4 only)` |
| `NO_GPU_QUOTA` | (`deploy` only) `project <PROJECT> has no <METRIC> quota in <REGION> (limit 0); request it, or try …`: see `deploy`, "Quota preflight" |

`<DETAIL>` for `INVALID_CONFIG`:

| Case | Detail |
|---|---|
| no config | `config.json could not be read` |
| empty architectures | `no architectures` |
| missing field | `missing <FIELD>`, e.g. `missing num_hidden_layers` |
| index names an absent file | `index lists <FILE>, which is not in the repository` |
| requested context too long | `maxModelLen <N> exceeds the model's maximum <M>` |

### Hub errors

| Case | stderr | Exit |
|---|---|---|
| Not found | `podserve: <ORG/MODEL>@<REV> not found on the Hugging Face Hub` | 4 |
| Access denied | `podserve: the Hugging Face Hub refused access to <ORG/MODEL> with this token; accept the model's licence on huggingface.co` | 3 |

## `podserve init --config FILE [--fetch-image REF]`

- **Reads** `FILE`, which is `terraform output -json`. The required outputs are listed in
  `platform.md`. A missing output prints `podserve: <FILE> has no output "<NAME>"` and exits 2.
- **Builds the fetch image** (D-023), unless `--fetch-image` is given. It runs from the repository root
  (`images/fetch/Dockerfile` must exist); otherwise it prints
  `podserve: images/fetch not found; run init from the podserve repository root or pass --fetch-image`
  and exits 2. Two commands are exec'd:
  ```
  gcloud builds submit images/fetch --project <PROJECT> --region <REGION> \
    --tag <IMAGES_REPO>/fetch:<TAG> \
    --service-account projects/<PROJECT>/serviceAccounts/<BUILD_SA> \
    --gcs-source-staging-dir gs://<BUCKET>/_build/source --gcs-log-dir gs://<BUCKET>/_build/logs
  gcloud artifacts docker images describe <IMAGES_REPO>/fetch:<TAG> --project <PROJECT> \
    --format value(image_summary.digest)
  ```
  `<TAG>` is `<VERSION>` with every `+` replaced by `-`, because a Docker tag allows only
  `[A-Za-z0-9_.-]`. The second command prints the digest. Both commands' own output goes to
  stderr (the build log included), so stdout carries only `init`'s lines. The image reference is `<IMAGES_REPO>/fetch@<DIGEST>`.
- **Applies** with server-side apply: the CRD (embedded), the namespace `podserve`, the service
  accounts `podserve-fetch` and `podserve-model`, and the ConfigMap `podserve/podserve-platform`.
  `vllmImage` = `<DOCKERHUB_MIRROR>/vllm/vllm-openai@<VLLM_DIGEST>`.
- **Prints:**
  ```
  Building the fetch image with Cloud Build...
  Fetch image: <IMAGE_REF>
  Installed CRD modelservices.podserve.dev
  Created namespace podserve and service accounts podserve-fetch, podserve-model
  Saved platform settings to podserve/podserve-platform
  podserve is ready. Next: podserve deploy hf://Qwen/Qwen3-8B
  ```
  With `--fetch-image`, the first two lines are replaced by `Fetch image: <REF> (given)`.

## `podserve deploy (SOURCE [flags] | -f FILE) [--dry-run] [--timeout D]`

**Flags.** It takes `plan`'s flags (not `-o`), plus:

| Flag | Default | Spec field |
|---|---|---|
| `--name NAME` | derived (below) | `metadata.name` |
| `--served-model-name N` | the repo id | `spec.servedModelName` |
| `--spot BOOL` | `true` | `spec.accelerator.spot` |
| `--replicas N` | `1` | `spec.replicas` |
| `--timeout D` | `30m` | |
| `--dry-run` | | |

- **Derived name:** the model part of the repo, lowercased. Characters outside `[a-z0-9-]` become `-`,
  and repeated `-` collapse into one. Then, in this order:
  1. trim `-` from both ends;
  2. if the result is empty or doesn't start with a letter, prefix `m-`;
  3. cut to 40 characters;
  4. trim `-` from the end again.

  So the name always fits `metadata.name` (at most 40 characters, starting with a letter, not
  ending in `-`). `Qwen/Qwen3-8B` becomes `qwen3-8b`, `org/3B-model` becomes `m-3b-model`, and a
  model part of only invalid characters becomes `m`.
- **`-f FILE`** loads a ModelService (YAML). Combining `-f` with `SOURCE` or with spec flags is a
  usage error.

**Order.** Parse, default and validate the spec, then read the platform ConfigMap, then plan, then
(unless `--dry-run`) check the quota, then touch the cluster.

**Validation.** Defaulted, then validated (`modelservice.md`). Each problem prints
`podserve: invalid spec: <PATH>: <MESSAGE>`, then the command exits 2.

**Planning.** Done exactly as in `plan`, with the local `HF_TOKEN`. Planning reads `config.json`, so
a gated model needs a token in two places: locally, to plan, and in the platform's secret, for the
fetch Job. Without the local one, deploy refuses with `GATED_NO_TOKEN`. A refusal, or
`NOT_DEPLOYABLE`, exits 3, with the `plan` error line and no `Planned:` line. A profile prints:
```
Planned: <N>x <TYPE>, tensor-parallel <N>, context <LEN> (<ORG/MODEL> @ <SHA12>)
```

**Quota preflight** (D3). After the `Planned:` line, and before anything is created, `deploy` runs
`plan`'s quota check (see `plan`, "Quota"), with:
- the project and region from the platform ConfigMap (`project`, `region`), never from gcloud's
  config, so it runs one `gcloud compute regions describe` and no `gcloud config`;
- the capacity from `spec.accelerator.spot`;
- `need` = the profile's GPU count × `spec.replicas`.

What it prints, by case:
- **Enough room:** nothing.
- **Short, or not checked:** a warning on stdout, `warning: quota: ` followed by what `plan` prints
  after `Quota:`, and the deploy goes on:
  ```
  warning: quota: spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-project: limit 16, in use 15, free 1, need 2 (short by 1)
  warning: quota: not checked (gcloud timed out after 10s)
  ```
- **No quota** (`limit` 0): a refusal, exit 3, and nothing is created:
  ```
  podserve: cannot serve <ORG/MODEL>: project <PROJECT> has no <METRIC> quota in <REGION> (limit 0); request it, or try on-demand with --spot=false (NO_GPU_QUOTA)
  ```
  For on-demand, the end reads `or try spot with --spot=true (NO_GPU_QUOTA)`.

`usage` counts every GPU in use in the region, this model's own included. The Deployment's
`Recreate` strategy frees them before its new pods start, so redeploying a running model can warn
when it needn't. `--dry-run` skips the preflight.

**`--dry-run`** prints the rendered objects as YAML documents separated by `---`: the ModelService,
the fetch Job, the Deployment, the Service, the PodMonitoring. Owner references carry uid
`00000000-0000-0000-0000-000000000000`. It writes nothing to the cluster, but it reads the platform
ConfigMap. Exit 0.

**Steps.** A stage line is printed as the stage is reached, with elapsed time since `deploy` started
as `m:ss`. The stage name is padded to 10 columns. The CLI prints the `record` and `fetch` lines
itself, around its calls to `pkg/kube`. The `node`, `image`, `loading` and `ready` lines come from
`kube.Options.Progress` during `WaitReady`, which reports the stage each time it changes, and
always `ready` on success. So a deployment that's ready at the first check prints only the `ready`
line. The CLI passes its own clock (`deps.Now` and `deps.Sleep`) to `kube.Options.Clock`.
```
[0:01] record    applied podserve/<NAME>
[0:01] fetch     caching <ORG/MODEL>@<SHA12> into gs://<BUCKET>/models/hf/<ORG/MODEL>/<SHA>...
[0:06] fetch     done
[0:06] node      waiting for a GPU node (<N>x <TYPE>, spot)
[2:51] image     pulling the vLLM image
[2:54] loading   loading weights and warming up
[7:21] ready     <NAME> is ready
Endpoint (in cluster): http://<NAME>.podserve.svc:8000/v1
Try it: podserve port-forward <NAME>   then   curl localhost:8000/v1/models
```
- **The fetch line** names the revision by its first 12 characters, and the GCS prefix with the full
  40-character `<SHA>`, which is where the weights are.
- **Cached weights:** when the fetch Job is already complete, or finds the marker, the second fetch
  line reads `fetch     cached` and has no `done` line.
- **On-demand:** the node line says `on-demand` instead of `spot`.
- **Falling back:** when the pods go back to an earlier stage, that stage's line prints again. For
  example, a spot node is reclaimed during `loading`, and the ReplicaSet's new pod waits for a node:
  ```
  [15:49] loading   loading weights and warming up
  [18:04] node      waiting for a GPU node (2x nvidia-l4, spot)
  [18:34] node      FailedScaleUp: Node scale up in zones us-central1-c associated with this pod failed: GCE out of resources. Pod is at risk of not being scheduled.
  ```
  A reclaimed pod that Kubernetes removes before it is seen to end leaves no `TerminationByKubelet`
  reason; the stage line is then the only sign.
- **Readiness** counts only the newest pod template's pods (D-036): the Deployment's
  `observedGeneration` has caught up with its `generation`, and `updatedReplicas` and
  `readyReplicas` both equal `spec.replicas`.
- **Status:** written through `/status`: `Caching` during fetch, `Deploying` after, `Ready` at the
  end, `Failed` with a message on failure or timeout.

**Waiting reasons** (D-026). While it waits, `deploy` prints the reason each time it changes, on its
own line under the current stage, from `kube.Options.Reason`:
```
[7:55] node      waiting for a GPU node (1x nvidia-l4, spot)
[7:56] node      TriggeredScaleUp: Autopilot is adding a node
[9:42] node      TerminationByKubelet: Pod was terminated in response to imminent node shutdown.
```
- **Format:** `[m:ss] <STAGE padded to 10 columns><REASON>: <MESSAGE>`. The stage is the current
  stage.
- **The message** is Kubernetes' message, with its whitespace collapsed to single spaces (that is
  `Diagnosis.Message`). On a reason line, a message longer than 200 characters keeps its first 199
  and ends with `…`. The failure output, the timeout error, the stored status and `podserve status`
  carry the whole message: an image error's cause (`not found`, `must be lowercase`) comes at its
  end. The exception is `TriggeredScaleUp`, whose message is always
  `Autopilot is adding a node`: Autopilot's own text is a list of instance groups.
- **When a reason line prints:** when the reason or its message differs from the last one printed,
  and for the first reason after each stage line. The same reason and message don't repeat while
  they stay current, so Autopilot's retries print a line only when its verdict changes: another
  zone out of resources, a back-off, a new scale-up after a stage change.
- **Which reason counts.** Scale-up events count only while a pod of the newest template is
  unscheduled, and only that pod's latest. When several reasons apply, the first in this order wins:
  `FailedScaleUp` or `NotTriggerScaleUp`, then `TerminationByKubelet`, then `ErrImagePull`, then
  `TriggeredScaleUp`.
- **The reasons:**
  - `TriggeredScaleUp`, `FailedScaleUp` and `NotTriggerScaleUp`: Autopilot's scale-up events for a
    pod;
  - `TerminationByKubelet`: a pod of the newest template ended before Ready, for example when its spot
    node was reclaimed (its `DisruptionTarget` condition), and its ReplicaSet starts another;
  - `ErrImagePull`: an image pull that has been failing for less than 2 minutes.
- **Not printed:** `FailedScheduling` events. They repeat during every cold start while Autopilot adds
  a node.

**A model that can't start** (D-026, D-027). The deploy fails when a pod of the newest template has:
- a container waiting with `CrashLoopBackOff`, `InvalidImageName`, `CreateContainerConfigError` or
  `CreateContainerError`;
- or an image pull failing (`ErrImagePull`, `ImagePullBackOff`) for 2 minutes or more, counted from
  the first `Failed` event for the pod.

For an image pull, the message is the registry's own error: the message of the pod's latest `Failed`
event that starts with `Failed to pull image`, or the container's waiting message if there is no
such event. The same message is used for the `ErrImagePull` waiting reason during the 2 minutes.

Then `deploy`:
1. writes `Failed`, with the message `<REASON>: <MESSAGE>`;
2. scales the Deployment to zero with a JSON merge patch on `spec.replicas`, so Autopilot releases
   the GPU node;
3. prints, on stderr:
```
podserve: <NAME> failed to start: <REASON>: <MESSAGE>
  last run: exit code <N> (<TERMINATION_REASON>)
  last lines of the vllm container's log:
    <LINE>
    …
podserve: stopped <NAME> (replicas 0) so its GPU is released; fix it and run podserve deploy again, or podserve delete <NAME>
```
4. exits 7.

The `last run` and log lines appear for `CrashLoopBackOff` only. The log is the container's previous
run, at most 20 lines. If it can't be read, the two log lines are replaced by
`  vllm container's log unavailable: <ERROR>`, and the failure is reported anyway.

**Timeout.** It works the same way, but exits 5:
1. it writes `Failed`, with the message `not ready after <D> (stage: <STAGE>)`, plus
   `; last reason: <REASON>: <MESSAGE>` when there was one;
2. it scales the Deployment to zero;
3. it prints:
```
podserve: <NAME> not ready after <D> (stage: <STAGE>); last reason: <REASON>: <MESSAGE>
podserve: stopped <NAME> (replicas 0) so its GPU is released; see: podserve status <NAME>
```
The `; last reason: …` part is left out when no reason was seen.

**If the stop itself fails** (after a failure or a timeout), the last line becomes
`podserve: could not stop <NAME>: <ERROR>; run podserve delete <NAME>`. The exit code stays 7 or 5.

**Deploying again** applies the full Deployment, so its replica count comes back from the spec.

**Failures:**

| Case | stderr | Exit |
|---|---|---|
| No GPU quota | as above (Quota preflight) | 3 |
| Fetch Job failed | `podserve: fetching <ORG/MODEL> failed: <CODE>` plus a hint for `GATED_NO_TOKEN`: `add a token with: gcloud secrets versions add <SECRET_NAME> --data-file=-` | 6 |
| The model can't start | as above | 7 |
| Timeout | as above | 5 |
| Platform not initialised | `podserve: platform not initialised: ConfigMap podserve/podserve-platform not found; run podserve init` | 4 |

## `podserve list [-o text|json]`

```
NAME       MODEL                REVISION      GPU            PHASE   ENDPOINT
qwen3-8b   hf://Qwen/Qwen3-8B   b968826d9c46  1x nvidia-l4   Ready   http://qwen3-8b.podserve.svc:8000/v1
```
- **Layout:** written with `tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)`, so each column is as wide as
  its longest cell plus two spaces, and the last column isn't padded. Rows are sorted by name. A
  missing status value prints `-`. `GPU` is `<COUNT>x <TYPE>` from the status profile, `REVISION`
  the first 12 characters of `status.resolvedRevision`, and `MODEL` the spec's source.
- **Empty:** `No models deployed.`
- **JSON:** an array of `{"name", "source", "revision", "gpuType", "gpuCount", "phase", "endpoint"}`.

## `podserve status NAME [-o text|json]`

Shows one model: its record, and where its serving pods are now (AC4).
```
Name:      qwen3-8b
Model:     hf://Qwen/Qwen3-8B @ b968826d9c46
GPU:       1x nvidia-l4, spot
Phase:     Deploying
Stage:     node
Reason:    TriggeredScaleUp: Autopilot is adding a node
Endpoint:  http://qwen3-8b.podserve.svc:8000/v1
```
- **Layout:** label and value, the labels padded to 11 columns. A missing value prints `-`.
  - `Model` is the spec's source, `@`, and the first 12 characters of `status.resolvedRevision`.
  - `GPU` is `<COUNT>x <TYPE>, spot` (or `on-demand`) from the status profile and
    `spec.accelerator.spot`.
- **A stopped model.** If its phase is `Failed`, or its Deployment has zero replicas, nothing is
  read from pods:
  - `Stage` is `stopped (replicas 0)`, or `-` when there's no Deployment;
  - `Reason` is `status.message`.
- **A model being fetched** (validation finding F1). If its phase is `Pending` or `Caching`, nothing
  is read from pods either, whether or not a Deployment exists (a redeploy's old one may):
  - `Stage` is `fetch`;
  - `Reason` is `status.message`, or `-` when it is empty.
- **Otherwise** `Stage`, `Reason` and the message come from the same diagnosis as `deploy`
  (`kube.Diagnose`, D-025). For a ready model, `Stage` is `ready` and `Reason` is `-`.
- **`-o json`** prints one object: `{"name", "source", "revision", "gpuType", "gpuCount", "spot",
  "phase", "stage", "reason", "message", "endpoint"}`.
  - `stage` is one of `fetch`, `node`, `image`, `loading`, `ready`, `stopped`, or `""`.
  - `reason` is the reason code, `""` for none; `message` is its message. For a stopped model, or
    one being fetched, `reason` is `""` and `message` is `status.message`.
  - `gpuCount` is a number, and `spot` is a boolean.

| Case | stderr | Exit |
|---|---|---|
| Unknown name | `podserve: no model named <NAME>` | 4 |
| Platform not initialised | as for `deploy` | 4 |

## `podserve delete NAME [--timeout D]`

Default timeout `10m`. It deletes the ModelService, waits until its pods are gone, and removes the
revision's finished fetch Job when no other ModelService uses that revision. It prints
`Deleted <NAME> (pods gone after <m:ss>)`.

| Case | stderr | Exit |
|---|---|---|
| Unknown name | `podserve: no model named <NAME>` | 4 |
| Timeout | `podserve: <NAME>'s pods still running after <D>` | 5 |

## `podserve port-forward NAME [--port N]`

Default port `8000`. It checks that the ModelService exists (exit 4 as for `delete`), prints
`Forwarding localhost:<N> -> <NAME> (Ctrl-C to stop)`, then execs
`kubectl port-forward -n podserve svc/<NAME> <N>:8000`, and exits with kubectl's exit code (D-018).
