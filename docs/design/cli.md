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
| 4 | not found or unreachable: no such model on the Hub, no such ModelService (one deleted while `deploy` follows it included), platform not initialised, cluster unreachable |
| 5 | timed out waiting |
| 6 | the fetch Job failed (`GATED_NO_TOKEN`, `NO_SAFETENSORS`, size mismatch, other), an adapter's included (v0.6) |
| 7 | the model failed to start (`deploy`: a crash loop, an image that can't be pulled, a container that can't be created; D-028), or an adapter failed to load (v0.6) |
| 8 | no operator answered (v0.2, D13): `deploy` saw no attempt for its spec, or the status stopped changing; `init` waited 10 minutes for the operator to start |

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
| `--task TASK` | `auto` | `spec.model.task` (v0.5): `auto`, `generate`, `embed` or `rerank` |
| `--gpu TYPE` | `auto` | `spec.accelerator.type` |
| `--gpus N` | `0` (choose) | `spec.accelerator.count` |
| `--max-model-len N` | `0` (choose) | `spec.engine.maxModelLen` |
| `--gpu-memory-percent P` | `90` | `spec.engine.gpuMemoryPercent` |
| `--spot BOOL` | `true` | `spec.accelerator.spot` (which quota the line shows) |
| `--project ID` | gcloud's: `gcloud config get-value project` | (the quota line) |
| `--region R` | gcloud's: `gcloud config get-value compute/region` | (the quota line) |
| `-o, --output text\|json` | `text` | |
| `--lora BOOL` | `false` | `spec.lora` (v0.6): plan the model with LoRA on ("A base with LoRA" below) |
| `--max-loras N` | `4` | `spec.lora.maxLoras` (v0.6) |
| `--max-lora-rank R` | `32` | `spec.lora.maxLoraRank` (v0.6): for an adapter, its base's limit |
| `--base hf://ORG/MODEL[@REV]` | the one the adapter names | (v0.6) the base to check an adapter against |
| `--allow-base-mismatch BOOL` | `false` | the Adapter's `spec.allowBaseMismatch` (v0.6) |

Text output for a profile. Labels are padded to 14 columns, sizes are GiB to 1 decimal place, and
integers have no separators:
```
Model:        Qwen/Qwen3-8B @ b968826d9c46 (text-generation, apache-2.0)
Architecture: Qwen3ForCausalLM (supported by vLLM v0.32.0)
Kind:         text, served at /v1/chat/completions
Tool calls:   hermes
Weights:      15.3 GiB, served as bfloat16
GPU:          1x nvidia-l4 on g2-standard-8 (6 CPU, 24Gi)
Parallelism:  tensor-parallel 1
Context:      18432 tokens (model maximum 40960)
KV cache:     2.6 GiB, 19252 tokens, 1 sequence(s) at full context
Deployable:   yes
Quota:        spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-project: limit 16, in use 0, free 16, need 1
```
- **`Kind`** (v0.5) is `profile.kind` and where clients send requests: `text, served at /v1/chat/completions`,
  `vision, served at /v1/chat/completions (images inside the request)`, `embed, served at /v1/embeddings` or
  `rerank, served at /v1/rerank`.
- **`Tool calls`** (v0.5), for `text` and `vision` only: the parser podserve turns on, or
  `off (podserve knows no tool-call format for this model)`.
- **A quantised checkpoint** (v0.5) has its format in the `Weights` line: `9.3 GiB, awq 4-bit, served as float16`.
- **A model with no KV cache** (v0.5) has the line `KV cache:     none`.
- **The model's maximum** in the `Context` line is `profile.modelMaxLen`: for an embedding model or a reranker, the
  longest input it takes (`profile.md`, "The longest input").
- **A `--task`** that isn't one of the four is a usage error, before anything else runs, exit 2:
  `podserve: unknown task <VALUE>; want auto, generate, embed or rerank`. `deploy` checks it as an invalid spec instead.
- **No pipeline tag:** the Model line shows `(no pipeline tag, <LICENSE>)`.
- **Missing licence:** shown as `unknown licence`.
- **With LoRA on** (v0.6), a line follows `KV cache`: `LoRA:         1.0 GiB, 4 adapters at once, rank up to 32`,
  from `profile.lora`'s `bytes`, `maxLoras` and `maxLoraRank`.
- **Not deployable:** the `Deployable` line is
  `Deployable:   no (podserve deploys nvidia-l4 only)`. Exit 0, since `plan` succeeded.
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

### A base with LoRA (v0.6, P08 D-119)

`--lora`, `--max-loras` or `--max-lora-rank` plans a model with `Request.LoRA` set: any of the three given turns it on
(`--lora=false` alone doesn't). The context and the KV cache are then what is left beside the adapters' slots, and the
refusals are `profile.md`'s, "Which bases take LoRA" and "The search with LoRA". Both limits are checked first, whatever
SOURCE is, as usage errors, exit 2, before anything else runs:
```
podserve: --max-loras must be between 1 and 8
podserve: --max-lora-rank must be one of 8, 16, 32, 64, 128
```
`-o json`'s `profile` then has `lora` (`profile.LoRAMemory`), and no `lora` key otherwise.

### An adapter (v0.6, P08 D-117, D-118)

`plan` on an adapter describes it, or refuses it (`profile.md`, "The adapter check"). SOURCE is read as an adapter when
`--base` is given, or when the repo is one: planning it as a model gives `LORA_ADAPTER`, which `plan` never prints.
`modelservice.CheckAdapter` does the reading and the check, for the CLI and the operator alike.
```
Adapter:      Sauers/Qwen3-8B-tawny-owl-128-neurons @ 620d13b2ae1d (apache-2.0)
Base:         Qwen/Qwen3-8B
Rank:         32 (limit 32)
Changes:      down_proj, gate_proj, up_proj on 36 layers
Weights:      216.0 MiB
```
- **`Base`** is the base it was checked against. When the adapter names another, other letter case aside, the line goes
  on: ` (made on <NAMED>)`.
- **`Rank`** is the effective rank, and the limit `--max-lora-rank`. **`Weights`** is written as `status` writes a size.
- **Missing licence:** `unknown licence`. **Warnings** follow, last, as `warning: <TEXT>`.
- **No quota line,** and no `gcloud` runs: an adapter takes no GPU of its own.
- **`-o json`:** `{"adapter": {...}}`, `profile.AdapterResult` with its JSON tags. For a refusal,
  `{"adapter": {"repo", "revision", "license", "gated"}, "refusal": {"code", "message"}}`, exit 3.
- **The base:** `--base`, at its revision or `main`; without it, the repo the adapter names (`Adapter.NamedBase`) at
  `main`. The base is read with the same token. A base the Hub doesn't have, or refuses, is a Hub error (below) naming the
  base. An adapter that names none is a usage error, exit 2, before the check:
  `podserve: <ORG/ADAPTER> doesn't say which model it was made on; pass --base hf://ORG/MODEL`.
- **`--base` that isn't a model source** is `SOURCE`'s usage error, with its text.
- **A model's flag on an adapter,** any of `--task`, `--gpu`, `--gpus`, `--max-model-len`, `--gpu-memory-percent`,
  `--spot`, `--project`, `--region`, `--lora` and `--max-loras`, is a usage error, exit 2, naming the first in this order:
  `podserve: <ORG/ADAPTER> is a LoRA adapter; <FLAG> is for a model`. With `--base` it comes before any Hub call.
- **`--allow-base-mismatch`** on a model does nothing.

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
- **The spot fallback** (D3; P03 T19 finding 5; owner, 2026-12-01): a project without preemptible
  quota runs spot VMs on the standard quota (Google's documented rule; P02's run 5a and T19's B7 saw
  it). So for spot, when the spot metric is listed with limit 0, the check is of the `onDemand`
  metric instead. The line names the metric that applies, and says why:
  `spot NVIDIA_L4_GPUS (no PREEMPTIBLE_NVIDIA_L4_GPUS quota) in …`. A spot metric the region doesn't
  list is "not checked", as before, with no fallback. `-o json`'s `metric` is the metric that
  applies; its keys don't change.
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
  Quota:        spot NVIDIA_L4_GPUS (no PREEMPTIBLE_NVIDIA_L4_GPUS quota) in us-central1, project my-project: limit 16, in use 0, free 16, need 1
  Quota:        spot NVIDIA_L4_GPUS (no PREEMPTIBLE_NVIDIA_L4_GPUS quota) in us-central1, project my-project: limit 0, in use 0, free 0, need 1 (no quota)
  Quota:        on-demand NVIDIA_L4_GPUS in us-central1, project my-project: limit 0, in use 0, free 0, need 1 (no quota)
  Quota:        not checked (<WHY>)
  ```
  The third and fourth lines are the spot fallback: the spot limit is 0, so the standard quota
  applies; in the fourth, both limits are 0.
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

`<MESSAGE>` is `profile.Refusal.Message`, exactly as in this table. v0.5's codes come from `profile.md`, "Detecting
the kind"; `UNSUPPORTED_KIND` takes the place of v0.4's `NOT_TEXT_GENERATION`:

| Code | Message |
|---|---|
| `LORA_ADAPTER` | `the repository is a LoRA adapter, not a whole model; deploy it beside its base model with --base NAME (an Adapter object)` |
| an adapter's, and a LoRA base's (v0.6) | `profile.md`, "The adapter check", "Which bases take LoRA" and "The search with LoRA" |
| `BASE_NO_LORA` | (`deploy` and the operator, v0.6) `its base <NAME> serves no adapters; deploy the base again with --lora (spec.lora)` |
| `UNSUPPORTED_KIND` (`model_index.json`) | `it is a diffusion pipeline (model_index.json); podserve serves text, vision, embedding and reranker models only` |
| `UNSUPPORTED_KIND` (its tag) | `its Hub pipeline tag is <TAG>; podserve serves text, vision, embedding and reranker models only (if the tag is wrong, set spec.model.task, or --task)` |
| `UNSUPPORTED_KIND` (not on this architecture) | `its Hub pipeline tag is <TAG>, which podserve does not serve on <ARCH>` |
| `TASK_MISMATCH` | `spec.model.task is <TASK>, but podserve serves <ARCH> only as <TASKS>`, where `<TASKS>` is `generate`, `embed` or `rerank`, what its role serves |
| `NOT_A_RERANKER` | `<ARCH> with <N> labels is a classifier, not a reranker; podserve serves only one with one label`, or, with none stated, `<ARCH> with no stated number of labels (two by default) is a classifier, …` |
| `UNSUPPORTED_RERANKER` | `it is a reranker on the text-generation architecture <ARCH>, which needs settings podserve does not have; podserve serves rerankers on <A1>, <A2>, ...` (the `Rerank` architectures, sorted) |
| `UNSUPPORTED_POOLING` (a module) | `modules.json has a <TYPE> module; podserve serves embedding models made of Transformer, Pooling and Normalize modules only` |
| `UNSUPPORTED_POOLING` (its folder) | `modules.json has its Pooling module in "<PATH>"; podserve reads a plain folder name only` (`<PATH>` as a Go `%q`) |
| `UNSUPPORTED_POOLING` (its settings) | `modules.json needs <FOLDER>/config.json, which is not in the repository` |
| `UNSUPPORTED_POOLING` (its mode) | `its pooling mode is <MODES>; podserve serves one of cls, lasttoken and mean`, where `<MODES>` is `PoolingModes` joined by ` + `, or `not stated` |
| `UNSUPPORTED_QUANTIZATION` | `its weights are quantised as <WHAT>; podserve serves awq (4-bit), gptq (4- and 8-bit), fp8, compressed-tensors (4- and 8-bit int, 8-bit float) and gpt-oss's mxfp4 only` (`<WHAT>`: `profile.md`, "Quantised checkpoints") |
| `GATED_NO_TOKEN` | `the model is gated; set HF_TOKEN to a token whose owner has accepted its licence` |
| `INVALID_CONFIG` | `config.json is unreadable or incomplete: <DETAIL>` |
| `UNSUPPORTED_ARCHITECTURE` | `architecture <ARCH> is not one podserve serves on vLLM v0.32.0` |
| `NO_SAFETENSORS` | `the repository has no .safetensors weights; podserve does not load pickle (.bin) weights` |
| `UNKNOWN_GPU_TYPE` | `unknown GPU type <TYPE>; known types: <T1>, <T2>, ...` (catalogue order) |
| `DOES_NOT_FIT` | `needs about <W> GiB for weights; the largest option tried (<N>x <TYPE>) has room for <R> GiB`, or, when no shape suits the attention heads, `needs about <W> GiB for weights; no catalogued GPU shape suits its <H> attention heads` |
| `SNAPSHOTS_NEED_ONE_GPU` | (`deploy` and the operator, v0.4) `spec.snapshots: GKE can't snapshot a model on more than one GPU, and the plan puts this one on <N>` |
| `SNAPSHOTS_TEXT_ONLY` | (`deploy` and the operator, v0.5) `spec.snapshots: podserve snapshots text-generation models only, and this one is served as <KIND>`; checked before the one above |
| `NOT_DEPLOYABLE` | (CLI only) `it needs <N>x <TYPE>, which podserve does not deploy (it deploys nvidia-l4 only)` |
| `NO_GPU_QUOTA` | (`deploy` only) `project <PROJECT> has no <METRIC> quota in <REGION> (limit 0); request it, or try …`, or for spot `project <PROJECT> has no <SPOT METRIC> or <METRIC> quota in <REGION> (both limits 0); request either one`: see `deploy`, "Quota preflight" |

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

## `podserve init --config FILE [--fetch-image REF] [--operator-image REF]`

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

**v0.2 adds the operator and the gateway** (D10, D11, D19).
- **Builds the operator image,** after the fetch image and unless `--operator-image` is given. It
  runs from the repository root. Both image directories are checked before either build runs, the
  fetch image's first: `images/operator/Dockerfile` must exist, otherwise it prints
  `podserve: images/operator not found; run init from the podserve repository root or pass --operator-image`
  and exits 2. Two commands are exec'd, their output going to stderr:
  ```
  gcloud builds submit . --project <PROJECT> --region <REGION> \
    --config images/operator/cloudbuild.yaml --substitutions _IMAGE=<IMAGES_REPO>/operator:<TAG>,_VERSION=<VERSION> \
    --service-account projects/<PROJECT>/serviceAccounts/<BUILD_SA> \
    --gcs-source-staging-dir gs://<BUCKET>/_build/source --gcs-log-dir gs://<BUCKET>/_build/logs
  gcloud artifacts docker images describe <IMAGES_REPO>/operator:<TAG> --project <PROJECT> \
    --format value(image_summary.digest)
  ```
  The image reference is `<IMAGES_REPO>/operator@<DIGEST>`, saved as the ConfigMap's
  `operatorImage`. `<VERSION>` is the string `podserve version` prints, `+` and all. The build
  passes it to `go build -ldflags "-X main.version=<VERSION>"`. So the operator reports the version
  of the CLI that installed it, and records it in every cache marker it writes, through the fetch
  Job's `PODSERVE_VERSION` (F3). Go's build info is empty in Cloud Build, which gets no `.git`.
- **Applies,** after the ConfigMap, with server-side apply:
  - the operator's install objects;
  - the endpoint pickers' shared ConfigMap, service account, Role and RoleBinding;
  - the router's objects;
  - the Gateway and its catch-all route.

  `platform.md` names each object. `pkg/render` renders them (T12) and `kube.Install` applies them.
- **Checks the checkout's version first** (v0.3, P05). `init` builds both images from the current
  directory and tags them with the CLI's version, so a v0.2.1 checkout under a v0.3.0 CLI would
  install v0.2.1's operator under a v0.3.0 tag. After the two directory checks, and before any build,
  it compares `<VERSION>` with the checkout's release: the second word of the first line of
  `CHANGELOG.md`, in the current directory, that starts with `## `, when that word is `vX.Y.Z`.

  | `<VERSION>` | The checkout | `init` |
  |---|---|---|
  | `dev` | anything | says nothing and goes on |
  | a development build: anything but a plain `vX.Y.Z` (a pseudo-version such as `v0.0.0-20261119024823-322d7cb47438` or `v0.3.1-0.20270105…`, a pre-release, or any version with `+dirty`) | has a release | prints the warning and goes on |
  | `vX.Y.Z` | the same release | says nothing and goes on |
  | `vX.Y.Z` | another release | prints the error on stderr and exits 2 |
  | `vX.Y.Z`, or a development build | no `CHANGELOG.md`, or no release at its top | prints the note and goes on |

  ```
  warning: this CLI is a development build (<VERSION>); the images are built from this checkout (<RELEASE>)
  podserve: this CLI is <VERSION>, but this checkout is <RELEASE> (CHANGELOG.md); run init from a checkout of <VERSION>, or pass both --fetch-image and --operator-image
  note: no release in CHANGELOG.md here, so init can't check that this checkout is <VERSION>
  ```
  The warning and the note are the first lines `init` prints on stdout. With both `--fetch-image` and
  `--operator-image` given, nothing is built, so `init` needs no checkout and checks nothing.
- **Doesn't wait for the Gateway.** In T9 a new Gateway took about 10 minutes to answer, which is
  less than the first model's fetch. The forwarder refuses connections until it has an address
  (D12).
- **Waits for the operator** (T19's finding, the owner's choice on 2026-12-01). After the Gateway
  line, `init` reads the Deployment `podserve/podserve-operator` until it runs a Ready pod of its
  current template:
  - **Ready** means `status.observedGeneration` ≥ `metadata.generation`, and both
    `status.updatedReplicas` and `status.readyReplicas` ≥ 1. The Deployment is one replica with
    the `Recreate` strategy, so an old pod never counts. A missing Deployment is not ready; any
    other read error prints `podserve: <ERROR>` and exits 1.
  - **The reads:** the first at once, then every 5 seconds.
  - **If the first read isn't ready,** it prints this once:
    ```
    Waiting for the operator to start (on a new cluster, Autopilot adds a node first: about 2 minutes)...
    ```
  - **When a read is ready,** it goes on to `podserve is ready`.
  - **When a read isn't ready and 10 minutes have passed since the first,** it prints this and
    exits 8:
    ```
    podserve: the operator isn't running after 10m0s; check it with: kubectl -n podserve get deploy podserve-operator
    ```
  - **Why:** in T19, on a new Autopilot cluster, the operator's pod waited about 90 seconds for the
    cluster's first node. `deploy`, run right after `init` as the quickstart does, gave up after its
    60 seconds and exited 8. `podserve is ready` now means the operator is running.
- **Prints,** in v0.2:
  ```
  Building the fetch image with Cloud Build...
  Fetch image: <IMAGE_REF>
  Building the operator image with Cloud Build...
  Operator image: <IMAGE_REF>
  Installed CRD modelservices.podserve.dev
  Created namespace podserve and service accounts podserve-fetch, podserve-model
  Saved platform settings to podserve/podserve-platform
  Installed the operator (podserve/podserve-operator)
  Installed the gateway (podserve/podserve-gateway); GKE gives it an address in about 10 minutes
  podserve is ready. Next: podserve deploy hf://Qwen/Qwen3-8B
  ```
  With `--operator-image`, its two lines are replaced by `Operator image: <REF> (given)`. When the
  operator isn't running at the first read, the waiting line comes between the Gateway line and
  `podserve is ready`.

**v0.4 adds the cache bucket, the levers, the operator's zone and the snapshot bucket** (P06 D4, D11, D16, K35).
- **Eight more outputs,** each a string (`platform.md`, "Terraform outputs"): `cache_bucket`,
  `compile_cache`, `streamer_concurrency`, `cuda_graph_sizes`, `read_ahead`, `operator_zone`,
  `snapshot_bucket`, `pod_snapshots`. A missing one is refused like the others,
  `podserve: <FILE> has no output "<NAME>"`, exit 2: a v0.3 platform takes v0.4's `terraform apply` first.
- **The ConfigMap** gets them as `cacheBucket`, `compileCache`, `streamerConcurrency`,
  `cudaGraphSizes`, `readAhead`, `operatorZone`, `snapshotBucket` and `podSnapshots`, through
  `platform.Platform` (`platform.md`, "The levers"), so a lever that is off (`false`, `0`, or no sizes)
  has no key, and an empty zone or snapshot bucket none. Turning `pod_snapshots` on changes the cache key of
  every model on one GPU that leaves `spec.snapshots` unset (its runtime becomes `gvisor`), so the operator rolls
  each of them onto GKE Sandbox and their next start is a cold one that takes a snapshot (K34).
- **The snapshot bucket's storage config:** with a snapshot bucket, `init` also applies the cluster-scoped
  `PodSnapshotStorageConfig` `podserve` (`platform.md`, "init and the snapshot bucket"). It prints no line
  of its own.
- **A value that doesn't parse** is refused before anything is built or applied, naming the
  ConfigMap key, exit 2:
  ```
  podserve: <FILE>: <KEY> is "<VALUE>", want <WHAT>
  ```
  `<KEY>`, `<VALUE>` and `<WHAT>` are `platform.DataError`'s fields, from `platform.FromData`. Terraform
  validates the same rules, so only an edited outputs file gets here.
- **Every CRD** is applied (`config/crd`, `crd.All()`), with a line for each; the third is v0.6's (P08):
  ```
  Installed CRD modelservices.podserve.dev
  Installed CRD modelcaches.podserve.dev
  Installed CRD adapters.podserve.dev
  ```
- **The operator's Deployment** prefers the zone in `operator_zone` (`platform.md`, "The operator's
  Deployment"); with an empty one it has no zone preference.

## `podserve deploy (SOURCE [flags] | -f FILE) [--dry-run] [--timeout D]`

**Flags.** It takes `plan`'s flags (not `-o`), plus:

| Flag | Default | Spec field |
|---|---|---|
| `--name NAME` | derived (below) | `metadata.name` |
| `--served-model-name N` | the repo id | `spec.servedModelName` |
| `--spot BOOL` | `true` | `spec.accelerator.spot` |
| `--replicas N` | `1` | `spec.replicas` |
| `--min-replicas N` | `1` | `spec.autoscaling.minReplicas` (v0.3) |
| `--max-replicas N` | none | `spec.autoscaling.maxReplicas` (v0.3) |
| `--idle-after D` | `15m` with `--min-replicas 0` | `spec.autoscaling.idleAfter` (v0.3) |
| `--warm-node BOOL` | `false` | `spec.autoscaling.warmNode` (v0.4) |
| `--snapshots BOOL` | unset: the platform's default | `spec.snapshots` (v0.4, P06 K35); set only when the flag is given |
| `--lora BOOL`, `--max-loras N`, `--max-lora-rank R` | as `plan`'s | `spec.lora` (v0.6) |
| `--max-cpu-loras N` | `8` | `spec.lora.maxCpuLoras` (v0.6) |
| `--base NAME` | none | deploy SOURCE as an adapter on this model ("Deploying an adapter" below, v0.6) |
| `--allow-base-mismatch BOOL` | `false` | the Adapter's `spec.allowBaseMismatch` (v0.6) |
| `--timeout D` | `30m` | |
| `--dry-run` | | |

`--snapshots`' help is `start the model's pods from a GKE Pod snapshot (text models on one GPU only)` (v0.6).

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
  usage error: `podserve: -f FILE cannot be combined with SOURCE or spec flags`.
- **The autoscaling flags** (v0.3, P05 D4; `--warm-node` from v0.4, P06 D6). Any of the four sets
  `spec.autoscaling`, with only the fields whose flags were given; `Default` and `Validate` do the rest. So `--min-replicas 0` without
  `--max-replicas` fails with
  `podserve: invalid spec: spec.autoscaling.maxReplicas: required, between 1 and 8`.
  - **`--idle-after`** goes into the spec as typed. `Validate` checks it, so a value that isn't a
    duration is an invalid spec, not a flag error.
  - **With `--replicas`** they are a usage error, exit 2, before anything else runs:
    `podserve: --replicas sets a fixed count; it cannot be combined with --min-replicas, --max-replicas, --idle-after or --warm-node`.
  - **`spec.replicas`** stays unset by `deploy` then, so the CRD's default of 1 shows. It is ignored.
  - **`--warm-node`** (v0.4) keeps a GPU node, billed, while the model sleeps (`modelservice.md`,
    "Autoscaling"). It needs `--min-replicas 0`; otherwise `Validate` refuses it:
    `podserve: invalid spec: spec.autoscaling.warmNode: needs spec.autoscaling.minReplicas 0 (only a model that sleeps has a warm node)`.
    `--warm-node=false` sets nothing beyond `spec.autoscaling`.

- **The LoRA flags** (v0.6). `--lora`, or any of the three limits, sets `spec.lora`, with only the limits whose flags were
  given; `Default` fills the rest and `Validate` checks them all, so `plan`'s two usage errors aren't `deploy`'s. With
  `--snapshots`, `--gpus` above 1, or `--task embed` or `rerank`, `Validate` refuses it:
  `podserve: invalid spec: spec.lora: can't be used with spec.snapshots` (`modelservice.md`).
  **Deploying again without them turns LoRA off,** as every deploy applies the full spec: the pods restart, and the
  model's adapters fail with `BASE_NO_LORA`.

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
- `need` = the profile's GPU count × `spec.replicas`, or × `spec.autoscaling.maxReplicas` for a model
  that scales (`v1alpha1.Ceiling`): the most GPUs it can use.

What it prints, by case:
- **Enough room:** nothing.
- **Short, or not checked:** a warning on stdout, `warning: quota: ` followed by what `plan` prints
  after `Quota:`, and the deploy goes on:
  ```
  warning: quota: spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-project: limit 16, in use 15, free 1, need 2 (short by 1)
  warning: quota: not checked (gcloud timed out after 10s)
  ```
- **No quota** (`limit` 0 for the metric that applies): a refusal, exit 3, and nothing is created.
  - **Spot:** only when both limits are 0, since a spot limit of 0 falls back to the standard
    quota (`plan`, "The spot fallback"):
    ```
    podserve: cannot serve <ORG/MODEL>: project <PROJECT> has no <SPOT METRIC> or <METRIC> quota in <REGION> (both limits 0); request either one (NO_GPU_QUOTA)
    ```
  - **On-demand:**
    ```
    podserve: cannot serve <ORG/MODEL>: project <PROJECT> has no <METRIC> quota in <REGION> (limit 0); request it, or try spot with --spot=true (NO_GPU_QUOTA)
    ```
  - **A spot request with no on-demand metric in the catalogue** (none today) refuses at a spot
    limit of 0, as before: `… (limit 0); request it, or try on-demand with --spot=false`.
- **The request:** `quota.Request.Standard` is the GPU type's on-demand metric, set by `plan` and
  `deploy` alike.

`usage` counts every GPU in use in the region, this model's own included. The Deployment's
`Recreate` strategy frees them before its new pods start, so redeploying a running model can warn
when it needn't. `--dry-run` skips the preflight.

**`--dry-run`** prints the rendered objects as YAML documents separated by `---`: the ModelService
(with the annotations `deploy` would set), the fetch Job, for a model with snapshots on its
PodSnapshotPolicy (v0.4), for one with `spec.lora` its two ConfigMaps, as with no adapter (v0.6), the Deployment, the Service, the
PodMonitoring, for a model that scales out the AutoscalingMetric and the HorizontalPodAutoscaler
(v0.3), then the InferencePool, the endpoint picker's Deployment and Service, the pool's
HealthCheckPolicy and GCPBackendPolicy, and the HTTPRoute. The operator renders the same objects with
the same functions (`platform.md`). Owner references carry uid
`00000000-0000-0000-0000-000000000000`. It writes nothing to the cluster, but it reads the platform
ConfigMap. Exit 0.

### `deploy` as a client (v0.2, D13, D14)

From v0.2 the operator does the work: it plans again, fetches, creates the children, classifies the
pods, stops a failed model and writes the status. `deploy` writes the spec, then **only reads the
status**. It prints the same lines and exits with the same codes as v0.1, and it never writes the
status or scales a Deployment itself.

**Applying.**
1. Read the ModelService, if one exists. Any error but not-found ends the deploy before it writes (exit 1): step 2
   needs the record's `restarted-at`.
2. Server-side apply the spec **and the annotations** in one write (field manager `podserve`; one write from v0.5, P07
   T10, so that no pass of the operator sees half a deploy). A file's own annotations go with it, and:
   - `podserve.dev/start-timeout` is `--timeout` as a Go duration (`30m0s`);
   - `podserve.dev/restarted-at` is the current time in RFC 3339 when the existing model's
     `status.phase` was `Failed`, or (v0.3, P05 D17) when it was `Idle`, or `Ready` with the reason
     `GoingIdle`. A stopped or sleeping model restarts even with an unchanged spec (D14). Otherwise it is the value the
     record has, sent back unchanged; with none, the file's, if any. Leaving it out would delete it, and that is a new
     attempt.
   - **v0.4's CLI on a record v0.5 deployed** leaves it out: one extra restart, once. Use one version.
3. Read back `metadata.generation` (`<G>`) and the `restarted-at` value (`<R>`, `""` for none).
   **Its attempt** is a `status.attempt` with `generation` `<G>` and `restartedAt` `<R>`.
4. Print `[m:ss] record    applied podserve/<NAME>`.

**Waiting for the operator.**
- `deploy` reads the ModelService every 2 seconds until its attempt appears. After 60 seconds without
  one, it prints this and exits 8:
  ```
  podserve: no operator answered: <NAME> has no attempt for generation <G> after 60s; check the operator with: kubectl -n podserve get deploy podserve-operator
  ```
- Then it follows the status, reading it every 5 seconds. If the status hasn't changed for the start
  timeout plus 2 minutes, it prints this and exits 8:
  ```
  podserve: no operator answered: <NAME>'s status hasn't changed for <D>; check the operator with: kubectl -n podserve logs deploy/podserve-operator
  ```
- A status from an older attempt is never read as this one's.
- **If the model is deleted under it** (P04 D6), by `podserve delete` in another shell for one,
  `deploy` prints this and exits 4:
  ```
  podserve: no model named <NAME>: it was deleted while deploy followed it
  ```
  That holds for every read of the model from here on: waiting for its attempt, following its
  status, and waiting for its stop. Any other error of those reads prints `podserve: <ERROR>` and
  exits 1.

**Steps.** A stage line is printed each time `status.stage` changes, with the elapsed time since
`deploy` started as `m:ss` and the stage name padded to 10 columns. The texts are v0.1's, plus
`route`:
```
[0:01] record    applied podserve/<NAME>
[0:03] fetch     caching <ORG/MODEL>@<SHA12> into gs://<BUCKET>/models/hf/<ORG/MODEL>/<SHA>...
[0:09] fetch     done
[0:09] node      waiting for a GPU node (<N>x <TYPE>, spot)
[2:51] image     pulling the vLLM image
[2:54] loading   loading weights and warming up
[7:21] route     waiting for the gateway to route <SERVED>
[9:40] ready     <NAME> is ready
Endpoint (in the VPC): http://<GATEWAY_ADDRESS>/v1 (model "<SERVED>")
Try it: podserve port-forward   then   curl localhost:8000/v1/models
```
- **The fetch line** prints the first time the attempt's `status.stage` is `fetch`. It uses the
  revision `deploy` planned locally (`<SHA>`, and its first 12 characters for `<SHA12>`) and the
  platform's bucket. The second fetch line prints when `status.fetch.outcome` becomes `copied`
  (`done`) or `cached` or `reused` (`cached`). The operator usually writes the outcome and the next
  stage together, so the second fetch line prints before that read's stage line (found in T19).
- **The node line** says `on-demand` instead of `spot` when `spec.accelerator.spot` is false.
- **The snapshot line** (v0.4, a model with Pod snapshots on) reads `snapshot  saving a Pod snapshot of the started
  model`, between `loading` and `route` (K42).
- **Falling back:** when the stage goes back to an earlier one, its line prints again, as in v0.1.
- **A model already `Ready`** for this attempt prints only its `ready` line and the endpoint lines.
- **`<GATEWAY_ADDRESS>`** is taken from `status.endpoint`, which the operator writes once a probe
  through the Gateway has reached the model (D11).

**Waiting reasons.** While it waits, `deploy` prints `status.reason` and `status.reasonMessage` as a
reason line:
- **Format:** `[m:ss] <STAGE padded to 10 columns><REASON>: <MESSAGE>`.
- **When:** each time the reason or its message changes, and for the first reason after each stage
  line.
- **Cutting:** the message is cut to 200 characters, as in v0.1.
- **Not once it is Ready** (v0.3): a reason the status still carries is a pod's above the floor, and
  `deploy` isn't waiting for that one. `status` shows it.

The reasons are v0.1's, which the operator now computes with the same rules (D15, "Which reason
counts" below), plus:
- `RouteNotReady` in the `route` stage (`operator.md`, the readiness probe);
- `PlatformNotInitialised` and `HubUnavailable`, while the operator can't plan;
- for `FailedScaleUp` and `NotTriggerScaleUp`, the autoscaler's cause, appended by the operator
  (D16, `operator.md`);
- `GKEPodSnapshotting` (v0.4), a pod whose restore GKE refused, while the operator gives the snapshot up
  (`operator.md` "Pod snapshots"). The stage `snapshot` (v0.4) has a line of its own, like every stage: a pod
  frozen while GKE saves it.

**When its attempt fails,** `deploy` prints by `status.failure.kind` and exits:

| Kind | Output (stderr) | Exit |
|---|---|---|
| `FetchFailed` | `podserve: <failure.message>`; for code `GATED_NO_TOKEN` also `podserve: add a token with: gcloud secrets versions add <SECRET_NAME> --data-file=-` | 6 |
| `StartFailed` | the block below | 7 |
| `Timeout` | `podserve: <NAME> <failure.message>`, then the stop line | 5 |
| `Refused` | `podserve: <failure.message>` | 3 |
| `Invalid` | `podserve: invalid spec: <failure.message>` | 2 |

`StartFailed` prints v0.1's block from the failure record:
```
podserve: <NAME> failed to start: <failure.message>
  last run: exit code <failure.lastExitCode> (<failure.lastTerminationReason>)
  last lines of the vllm container's log:
    <failure.logTail line>
    …
podserve: stopped <NAME> (replicas 0) so its GPU is released; fix it and run podserve deploy again, or podserve delete <NAME>
```
- **`last run`** prints when `lastExitCode` is set.
- **The log lines** print when `logTail` isn't empty. Otherwise, when `logError` is set, they are
  replaced by `  vllm container's log unavailable: <failure.logError>`.
- **The stop line:** the operator writes the failure first and stops the model after (D13). So
  `deploy`, having seen `Failed`, waits up to 30 seconds for `status.stage` `stopped` or
  `failure.stopError`. With `stopError`, the last line is
  `podserve: could not stop <NAME>: <failure.stopError>; run podserve delete <NAME>`. With neither,
  it prints the stopped line.
- **The same line when only a delete failed** (P04 D2): a stop also deletes the model's gateway
  objects, and the error then names one, `deleting <KIND> <NAME>: <ERROR>`. The GPU is already
  released, the operator retries every 30 s, and `podserve delete <NAME>` still finishes the job.
- **A timeout's stop line** ends `see: podserve status <NAME>`, as in v0.1.

**Which reason counts** (D-080, after D-051 and D-026), as the operator classifies.
- **Order:** when several reasons apply, the first in this order wins: `FailedScaleUp` or
  `NotTriggerScaleUp`, then `TerminationByKubelet`, then `GKEPodSnapshotting` (v0.4, with the model's snapshots
  on), then `ErrImagePull`, then `TriggeredScaleUp`.
- **Scale-up events** count only while a pod of the newest template is unscheduled, and only that
  pod's latest.
- **The message** is Kubernetes', whitespace collapsed. `TriggeredScaleUp`'s is always
  `Autopilot is adding a node`.
- **Not reported:** `FailedScheduling` events.
- **Failures:** a container waiting with `CrashLoopBackOff`, `InvalidImageName`,
  `CreateContainerConfigError` or `CreateContainerError`. Also a container of the newest template
  restarted twice or more with a non-zero last exit and a `BackOff` event (D15, the earlier catch).
  Also an image pull failing for 2 minutes or more, whose message is the registry's own error.
  **With the model's snapshots on** (v0.4, K6), a crash loop, or the earlier catch, whose last termination is
  `StartError` is no failure when the pod had something to restore (its group has a ready `PodSnapshot`) or GKE
  warned that it falls back to a cold start: that is a refused restore, which the operator gives up. A
  `StartError` with nothing to restore fails as before (`operator.md` "Pod snapshots").
- **The image-pull message** is the message of the pod's latest `Failed` event that starts with
  `Failed to pull image`, or the container's waiting message if there is no such event. It is used
  for the `ErrImagePull` waiting reason too. The 2 minutes count from the first `Failed` event.
- **Readiness counts only the newest pod template's pods** (P05 D16, which supersedes D-036): at least
  the model's floor of them are Ready. The floor is `max(1, minReplicas)` with `spec.autoscaling`, or
  `spec.replicas` without. The newest template's pods are those of the ReplicaSet with the highest
  revision. Two lags of the Deployment's controller matter:
  - **A scale alone never makes a Ready model not Ready.** It changes the Deployment's `generation`, so
    `observedGeneration` is behind for a moment. That counts only when the newest ReplicaSet's pod
    template differs from the Deployment's, apart from the `pod-template-hash` label, which is how the
    controller itself finds the new ReplicaSet. Then, or with no ReplicaSet, no pod is the new
    template's yet: not Ready, stage `node`.
  - **A new template isn't Ready on an old pod.** With strategy `Recreate` the controller writes the new
    `observedGeneration` before it creates the new ReplicaSet. So Ready also needs the Deployment's
    `status.updatedReplicas` to be at least the floor.

  Ready needs a `spec.replicas` of at least the floor too: a model being scaled to 0 isn't Ready on the
  pod that is about to go.
- **Pods above the floor** (v0.3) never change the phase or the stage, and never fail the model,
  whatever state they are in.
  - **The floor's pods** are the first of the newest template's live pods, as many as the floor, in
    this order: Ready ones, then those that aren't failing, the furthest along first, then the failing
    ones.
  - **Not Ready:** the stage and the reason are the floor's pods' alone. With fewer live pods than the
    floor, the stage is `node`.
  - **Ready:** the first reason of a pod above the floor shows in `reason` and `reasonMessage`, with
    the model still Ready.
- **`TerminationByKubelet`:** a pod of the newest template ended before Ready, for example when its
  spot node was reclaimed (its `DisruptionTarget` condition), and its ReplicaSet starts another. A
  reclaimed pod that Kubernetes removes before it is seen to end leaves no reason; the stage line
  falling back is then the only sign.

**Deploying again** applies the full spec. A changed spec, or a stopped model, starts a new attempt.
An unchanged spec of a running model follows its current attempt.

**Deploying a model that sleeps** (v0.3, P05 D17). `deploy` means "make it serve", so it also starts an
`Idle` model, or one that is going idle, and follows it to `Ready`:
- **It is a restart,** a new attempt, which is more than a wake does: the operator plans the model
  again against the Hub, and runs the fetch Job's check of the cached weights.
- **The model sleeps again** after `spec.autoscaling.idleAfter` without a request.
- **Any change of the spec starts an `Idle` model too,** whoever makes it. Editing `idleAfter` or
  `maxReplicas` with `kubectl` wakes the model, and a GPU starts.
- **A model that is already waking** is followed as it is. If that wake runs out of time, the operator
  puts the model back to `Idle`, and `deploy` prints this and exits 5:
  ```
  podserve: <NAME> went back to sleep: it was not ready in time (<REASON>: <REASON_MESSAGE>); run podserve deploy again to start it
  ```
  Without a reason, the part in parentheses and the space before it are left out.

**Failures before the operator:**

| Case | stderr | Exit |
|---|---|---|
| No GPU quota | as above (Quota preflight) | 3 |
| A refusal, or `NOT_DEPLOYABLE` | the `plan` error line (Planning) | 3 |
| Platform not initialised | `podserve: platform not initialised: ConfigMap podserve/podserve-platform not found; run podserve init` | 4 |

### Deploying an adapter (v0.6, P08 D-112, D-118)

`podserve deploy hf://ORG/ADAPTER --base NAME`, or `-f FILE` with an `Adapter`, applies an `Adapter`
(`modelservice.md`) and follows it.

**Flags:** `--base`, `--name`, `--revision`, `--served-model-name`, `--allow-base-mismatch`, `--timeout` and `--dry-run`.
- `--name` is derived from the adapter's repo as a model's is.
- Any other flag of a model with `--base` is a usage error, naming the first of them in the order of the tables above:
  `podserve: --base deploys a LoRA adapter; <FLAG> is for a model`.
- `--allow-base-mismatch` without `--base` is one too: `podserve: --allow-base-mismatch is for a LoRA adapter; give its
  base with --base` (one line). So is `-f` with either.
- Without `--base`, an adapter is refused as before, with `LORA_ADAPTER`.

**Order.** Each step that fails ends the deploy, with nothing written:
1. Build, default and validate the Adapter: `podserve: invalid spec: <PATH>: <MESSAGE>`, exit 2.
2. Read the platform ConfigMap, as for a model.
3. Read the base. With none: `podserve: no model named <BASE>: deploy the base model first`, exit 4. With no `spec.lora`:
   the refusal `BASE_NO_LORA`, exit 3.
4. Read the ModelService with the Adapter's own name. If there is one:
   `podserve: a model named <NAME> exists already; give the adapter another name with --name`, exit 2.
5. Check it, as `plan` does, against the base's source at its `status.resolvedRevision` (or its `spec.model.revision`
   when it has none yet), its `maxLoraRank` and the Adapter's `allowBaseMismatch`. A refusal prints
   `podserve: cannot serve <ORG/ADAPTER>: <MESSAGE> (<CODE>)`, exit 3. Otherwise it prints, and then each warning:
   ```
   Planned: rank 32, 216.0 MiB, on qwen3-8b (Sauers/Qwen3-8B-tawny-owl-128-neurons @ 620d13b2ae1d)
   ```
There is no quota check. **`--dry-run`** then prints two YAML documents, the Adapter and its fetch Job
(`render.FetchJob`), and writes nothing.

**Applying.** As for a model, in one server-side apply, with the annotation `podserve.dev/restarted-at` only: the time now
when the existing Adapter's phase is `Failed`, else the value it has, else none. Its status is this deploy's once
`status.observedGeneration` is the generation read back and `status.restartedAt` that annotation's value. Until then it is
read every 2 seconds, for 60 seconds at most; past that, exit 8:
```
podserve: no operator answered: <NAME> has no status for generation <G> after 60s; check the operator with: kubectl -n podserve get deploy podserve-operator
```

**Following.** The status is read every 5 seconds. A line prints when the phase changes, and in `Pending` and `Loading`
also when the reason or its message does:
```
[0:01] record    applied podserve/owl
[0:03] pending   BaseNotReady: its base qwen3-8b isn't up yet (Deploying)
[2:10] caching   Sauers/Qwen3-8B-tawny-owl-128-neurons@620d13b2ae1d into gs://<BUCKET>/models/hf/<ORG/ADAPTER>/<SHA>
[2:31] loading   on qwen3-8b
[2:34] ready     owl is ready
Endpoint (in the VPC): http://<GATEWAY_ADDRESS>/v1 (model "owl")
Try it: podserve port-forward   then   curl localhost:8000/v1/models
```
- **`Pending`** and **`Loading`** with a reason print `<REASON>: <MESSAGE>`, cut as a model's reason line is. `Pending`
  without one prints `waiting for the operator`.
- **`Idle`** ends the deploy like `Ready`, exit 0, with the line
  `[m:ss] idle      <BASE> sleeps; the first request for <SERVED> wakes it`, and the same two last lines. Deploying an
  adapter never wakes its base.
- **The endpoint** is the base's `status.endpoint`. When the base has none, the two last lines are left out.
- **The errors:**

| Case | stderr | Exit |
|---|---|---|
| `Failed`, reason `FETCH_FAILED` | `podserve: <message>` | 6 |
| `Failed`, reason `LOAD_FAILED` | `podserve: <NAME> failed to load: <message>` | 7 |
| `Failed`, reason `INVALID_SPEC` | `podserve: invalid spec: <message>` | 2 |
| `Failed`, any other reason | `podserve: cannot serve <ORG/ADAPTER>: <message> (<reason>)` | 3 |
| not done after `--timeout` | `podserve: <NAME> is not ready after <D> (<PHASE>); the operator keeps trying, see: podserve status <NAME>` | 5 |
| deleted meanwhile | `podserve: no adapter named <NAME>: it was deleted while deploy followed it` | 4 |

## `podserve list [-o text|json]`

```
NAME       MODEL                          KIND   REVISION      GPU           REPLICAS  PHASE      ENDPOINT
e5         hf://intfloat/e5-small-v2      embed  ffb93f3bd404  1x nvidia-l4  1/1       Ready      http://10.10.0.5/v1
qwen3-14b  hf://Qwen/Qwen3-14B            text   40c069824f4f  2x nvidia-l4  0/1       Deploying  -
qwen3-32b  hf://Qwen/Qwen3-32B            text   9216db5781bf  4x nvidia-l4  0/0       Idle       http://10.10.0.5/v1
```
- **Layout:** written with `tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)`, so each column is as wide as
  its longest cell plus two spaces, and the last column isn't padded. Rows are sorted by name. A
  missing status value prints `-`. `GPU` is `<COUNT>x <TYPE>` from the status profile, `REVISION`
  the first 12 characters of `status.resolvedRevision`, and `MODEL` the spec's source.
- **`KIND`** (v0.5) is `status.profile.kind`; `text` for a profile without one, which v0.4 wrote; `-` with no profile.
- **`REPLICAS`** (v0.3) is `<READY>/<ASKED FOR>`, from `status.readyReplicas` and `status.replicas`.
  It is `-` while the status has no `stage`, or while `stage` is `fetch`: there is no Deployment yet.
- **Empty:** `No models deployed.`
- **JSON:** an array of `{"name", "source", "kind", "quantization", "toolCallParser", "revision", "gpuType",
  "gpuCount", "replicas", "readyReplicas", "phase", "endpoint"}`. The counts are numbers. `kind` (v0.5) is as in the
  column, `""` with no profile; `quantization` and `toolCallParser` (v0.5) are the status profile's, `""` for none.
- **`ENDPOINT`** is `status.endpoint`: from v0.2 the gateway's URL, `http://<GATEWAY_ADDRESS>/v1`,
  the same for every model. It is `-` until the model has been `Ready`, and for a stopped model
  (v0.3). An `Idle` model keeps it: a request there wakes the model.
- **Adapters** (v0.6) are rows of the same table and the same array, sorted by name with the models:
  ```
  NAME      MODEL                                        KIND  REVISION      GPU           REPLICAS  PHASE  ENDPOINT
  owl       hf://Sauers/Qwen3-8B-tawny-owl-128-neurons   lora  620d13b2ae1d  on qwen3-8b   -         Ready  http://10.10.0.5/v1
  qwen3-8b  hf://Qwen/Qwen3-8B                           text  b968826d9c46  1x nvidia-l4  1/1       Ready  http://10.10.0.5/v1
  ```
  `KIND` is `lora`, `GPU` is `on <BASE>`, `REPLICAS` is `-`, and `ENDPOINT` the base's while the adapter is `Ready` or
  `Idle`. In JSON every row gains `base`, `""` for a model; an adapter's `quantization`, `toolCallParser` and `gpuType` are
  `""` and its counts 0. A cluster whose `init` predates v0.6 has none: its missing resource is no error.

## `podserve status NAME [-o text|json]`

Shows one model: its record, and where its serving pods are now (AC4).
```
Name:      qwen3-8b
Model:     hf://Qwen/Qwen3-8B @ b968826d9c46
GPU:       1x nvidia-l4, spot
Phase:     Deploying
Stage:     node
Reason:    TriggeredScaleUp: Autopilot is adding a node
Endpoint:  -
```
From v0.3 two more lines follow `Endpoint`, here for a model that was woken:
```
Phase:     Ready
Stage:     ready
Reason:    -
Endpoint:  http://10.10.0.5/v1
Replicas:  1 ready of 1 (autoscaling 0-3, idle after 15m)
Start:     wake, 7:12 (node 1:46, image 0:03, loading 4:20, route 1:03)
```
From v0.5 a `Kind` line follows `Model`, and a `KV cache` line follows `GPU`:
```
Name:      qwen3-14b-awq
Model:     hf://Qwen/Qwen3-14B-AWQ @ 31c69efc2946
Kind:      text, awq 4-bit, tool calls hermes
GPU:       1x nvidia-l4, spot
KV cache:  8.3 GiB, 54384 tokens (estimated 8.2 GiB)
Phase:     Ready
```
- **Layout:** label and value, the labels padded to 11 columns. A missing value prints `-`.
  - `Kind` (v0.5) is `list`'s `KIND`, then `, <QUANTIZATION>` and `, tool calls <PARSER>` when the status profile has
    them.
  - `KV cache` (v0.5) is what vLLM made, from `status.kvCache`, against `status.profile.kvCacheBytes`, which `plan`
    printed, in GiB to 1 decimal place:

    | `status.kvCache` | The line |
    |---|---|
    | `tokens` | `<GiB of bytes> GiB, <TOKENS> tokens (estimated <E> GiB)` |
    | `none: true` | `none` |
    | absent | `not read yet (estimated <E> GiB)`; `none` when the estimate is 0; `-` with no profile |
  - `Model` is the spec's source, `@`, and the first 12 characters of `status.resolvedRevision`.
  - `GPU` is `<COUNT>x <TYPE>, spot` (or `on-demand`) from the status profile and
    `spec.accelerator.spot`.
- **v0.2: from the status only** (D13). `status` reads no pods; the operator classifies them.
  - **A `Failed` model:** `Stage` is `stopped (replicas 0)` when `status.stage` is `stopped`,
    otherwise `status.stage`. `Reason` is `status.message`.
  - **Otherwise:** `Stage` is `status.stage`, or `-` when empty. `Reason` is
    `<REASON>: <REASON_MESSAGE>` from `status.reason` and `status.reasonMessage`, or `-` when there's
    no reason.
  - **For a ready model,** `Stage` is `ready` and `Reason` is `-`, unless the status has a reason:
    `GoingIdle` while it goes to sleep, or why a pod above the floor is waiting (v0.3).
- **`Replicas`** (v0.3): `<READY> ready of <ASKED FOR>`, from `status.readyReplicas` and
  `status.replicas`. `-` under `list`'s rule. For a model with `spec.autoscaling`, ` (autoscaling
  <MIN>-<MAX>)` follows, or ` (autoscaling 0-<MAX>, idle after <IDLE_AFTER>)` with a minimum of 0.
  These come from the spec, `<IDLE_AFTER>` as the spec has it, or `15m` when it has none.
- **`Start`** (v0.3, P05 AC5): the latest start, from `status.lastStart`. `-` when there is none, as
  for a model v0.2.1's operator started. Times are `m:ss`, as `deploy` prints them.
  - **Finished:** `<KIND>, <TIME> (<STAGE> <TIME>, …)`, where the first time runs from `startedAt` to
    `readyAt`, and each stage's is its `seconds`. The stages are in the status's order, with a stage
    the start fell back to listed again.
  - **Running, or never finished** (`readyAt` isn't set):
    `<KIND>, not ready yet (<STAGE> <TIME>, <STAGE>)`. The last stage has no time, unless the status
    has its `seconds`.
  - With no stages, the parentheses and the space before them are left out.
  - **The engine** (v0.4): a finished start whose `lastStart.engine` is set gets `, <ENGINE>` after its time:
    `wake, 0:51, restored (node 0:05, image 0:02, loading 0:24, route 0:20)`. A start without one prints as
    before.
- **The cache lines** (v0.4, P06 AC7) follow `Start` when the model's ModelCache exists: the one
  named for its repo and `status.resolvedRevision` (`modelservice.md`, "ModelCache"). Otherwise
  they are left out, as for a model with no revision yet, or on a cluster whose `init` predates
  v0.4 (a `NotFound` for the object or the resource). Here for a model that slept:
  ```
  Start:     wake, 1:52 (image 0:02, loading 1:31, route 0:19)
  Cache:     cache-93b36b699f72 (key k196986ea991c911c2824)
  Weights:   present, 15.3 GiB
  Compile:   present, 45.1 MiB
  Snapshot:  -
  ```
  - `Cache` is the ModelCache's name, then ` (key <KEY>)` with `status.cacheKey` when there is one.
  - `Weights` is from `status.weights`; `Compile` and `Snapshot` are from the entry whose key is
    `status.cacheKey`. Each is `-` when there is nothing, or `<STATE>`, then `, <SIZE>` when bytes
    are known (above 0), then ` (<NOTE>)` when there is one: the weights' `code`, an item's
    `message`. So `failed (GATED_NO_TOKEN)`, `rejected, 0.5 MiB (the engine exited before it was healthy)`.
  - `<SIZE>` is in MiB below 1 GiB, otherwise in GiB, to one decimal place, rounded half away from
    zero (1 MiB = 2^20 bytes, 1 GiB = 2^30).
  - Any other error reading the ModelCache prints `podserve: <ERROR>` and exits 1.
- **`-o json`** prints one object: `{"name", "source", "kind", "quantization", "toolCallParser", "revision",
  "gpuType", "gpuCount", "spot", "kvCache", "estimatedKVCacheBytes", "phase", "stage", "reason", "message",
  "endpoint", "replicas", "readyReplicas", "lastStart", "cache"}`. `replicas`, `readyReplicas` and `lastStart` are
  v0.3's; `cache` is v0.4's; `kind`, `quantization`, `toolCallParser`, `kvCache` and `estimatedKVCacheBytes` are v0.5's.
  - `kind`, `quantization` and `toolCallParser` are as in `list`'s JSON.
  - `kvCache` is `status.kvCache` as stored, or `null`; `estimatedKVCacheBytes` is the status profile's
    `kvCacheBytes`, a number, 0 with no profile.
  - `stage` is `status.stage`: one of `fetch`, `node`, `image`, `loading`, `snapshot` (v0.4), `route`,
    `ready`, `idle`, `stopped`, or `""`.
  - `reason` is `status.reason`, `""` for none.
  - `message` is `status.reasonMessage`, or for a `Failed` model `status.message`.
  - `gpuCount` is a number, and `spot` is a boolean.
  - `replicas` and `readyReplicas` are numbers. `lastStart` is `status.lastStart` as stored
    (`modelservice.md`), or `null`.
  - `cache` is `null` where the text leaves the cache lines out, otherwise `{"name", "key",
    "weights", "compileCache", "snapshot"}`: `key` is `status.cacheKey` (`""` for none), `weights` the
    ModelCache's `status.weights` as stored, and the other two the entry's items as stored. Each of
    the three is `null` when absent.

**A LoRA base** (v0.6) has one more line, after `KV cache`, and only with `spec.lora`:
```
LoRA:      2 of 8 adapters (owl, sydney), 4 at once, rank up to 32
```
The names are the objects' of the Adapters whose `spec.base` it is, sorted; with none it is `0 of 8 adapters, 4 at once, …`.
Every model's JSON gains `lora`: `null`, or `{"maxLoras", "maxLoraRank", "maxCpuLoras", "adapters"}`, the last a list of
those names, never `null`.

**An adapter** (v0.6). NAME is looked up as a ModelService first, then as an Adapter:
```
Name:      owl
Adapter:   hf://Sauers/Qwen3-8B-tawny-owl-128-neurons @ 620d13b2ae1d
Base:      qwen3-8b
Model:     owl
Rank:      32
Weights:   216.0 MiB
Phase:     Ready
Reason:    -
Endpoint:  http://10.10.0.5/v1
Pods:      qwen3-8b-6c5f7d9b8-x2k4q
```
- `Model` is the name clients send, `spec.servedModelName`. `Rank` and `Weights` are `-` while 0. `Reason` is
  `<REASON>: <MESSAGE>`, or `-`. `Endpoint` is as in `list`. `Pods` are joined by `, `.
- **`-o json`:** `{"name", "source", "kind", "revision", "base", "servedModelName", "rank", "sizeBytes", "phase",
  "reason", "message", "endpoint", "pods"}`, with `kind` `lora`, `revision` as in `list`, and `pods` a list, never `null`.

| Case | stderr | Exit |
|---|---|---|
| Unknown name | `podserve: no model named <NAME>` | 4 |
| Platform not initialised | as for `deploy` | 4 |

## `podserve caches [-o text|json]` (v0.4)

Lists every ModelCache: what is cached for each model revision, including revisions no model uses
any more (P06 AC7, D7).
```
NAME                MODEL                REVISION      WEIGHTS            KEYS  COMPILED  SNAPSHOTS  MODELS
cache-8c1e5b0f2d4a  hf://Qwen/Qwen3-14B  40c069824f4f  failed             0     0         0          -
cache-93b36b699f72  hf://Qwen/Qwen3-8B   b968826d9c46  present, 15.3 GiB  3     2         1          a-second-8b,qwen3-8b
```
- **Layout:** as `list`'s, with `tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)`. Rows are sorted by
  `MODEL`, then by the full revision.
  - `MODEL` is `hf://` and `spec.repo`; `REVISION` the first 12 characters of `spec.revision`.
  - `WEIGHTS` is `<STATE>`, then `, <SIZE>` when bytes are known, with the size written as in
    `status`; `-` with no `status.weights`. Unlike `status`, it leaves out the failure's `(CODE)`.
  - `KEYS` counts the entries; `COMPILED` those whose `compileCache.state` is `present`, and
    `SNAPSHOTS` those whose `snapshot.state` is `present`.
  - `MODELS` names the ModelServices whose source's repo is `spec.repo` and whose
    `status.resolvedRevision` is `spec.revision`, sorted and joined by `,`; `-` for none.
- **Empty:** `No caches.`
- **JSON:** an array, `[]` when empty, of `{"name", "repo", "revision", "weights", "entries",
  "models"}`: `revision` in full, `weights` and `entries` as stored (`weights` `null` when absent,
  `entries` `null` when there are none), and `models` an array, never `null`.

| Case | stderr | Exit |
|---|---|---|
| The cluster doesn't serve ModelCaches (its `init` predates v0.4) | ``podserve: this cluster has no ModelCache resource; run `podserve init` from v0.4 to install it`` | 4 |

## `podserve delete NAME [--timeout D]`

Default timeout `10m`. It:
1. deletes the ModelService;
2. waits until its pods are gone: those labelled `podserve.dev/model=<NAME>` and, from v0.2, its
   endpoint picker's, labelled `podserve.dev/endpoint-picker-for=<NAME>`;
3. removes the revision's finished fetch Job when no other ModelService uses that revision.

It prints `Deleted <NAME> (pods gone after <m:ss>)`.

**Adapters** (v0.6). NAME is looked up as a ModelService first, then as an Adapter.
- **An adapter** is deleted at once, and the operator takes it off the pods (`operator.md`). It prints
  `Deleted <NAME>; <BASE> unloads it once its open answers end, within about 5 minutes`, or `Deleted <NAME>` alone when
  `<BASE>` is already gone (v0.6.1; on any other error reading `<BASE>`, it keeps the longer line). Its files stay in
  the bucket.
- **A model with adapters** leaves them. After its own line it prints
  `note: <N> adapter(s) wait for a model named <NAME>: <A1>, <A2>; remove them with podserve delete`, sorted.

| Case | stderr | Exit |
|---|---|---|
| Unknown name | `podserve: no model named <NAME>` | 4 |
| Timeout | `podserve: <NAME>'s pods still running after <D>` | 5 |

## `podserve port-forward [NAME] [--port N]`

Default port `8000`. It execs `kubectl` and exits with kubectl's exit code (D-018).
- **With no NAME (v0.2, D12):** the gateway, through the operator's TCP forwarder. It prints
  `Forwarding localhost:<N> -> the gateway (Ctrl-C to stop)`, then execs
  `kubectl port-forward -n podserve svc/podserve-gateway-proxy <N>:8080`. Every deployed model
  answers there by its `model`.
- **With NAME:** that model's Service, as in v0.1. It checks that the ModelService exists (exit 4 as
  for `delete`), prints `Forwarding localhost:<N> -> <NAME> (Ctrl-C to stop)`, then execs
  `kubectl port-forward -n podserve svc/<NAME> <N>:8000`.
  **An `Idle` model's Service has no pods,** so `kubectl` fails, and nothing wakes the model. Use the
  gateway, with no NAME: a request there wakes it.

The code lives in `cmd/podserve/portforward.go`.

## Clean-up and upgrade (v0.2)

**Clean-up**, in the order `platform.md` gives ("Teardown order"):
```bash
./podserve delete <NAME>                       # each model
kubectl delete namespace podserve
while gcloud compute network-endpoint-groups list --project $PROJECT --filter 'name~^k8s1-.*-podserve-' --format 'value(name)' | grep -q .; do sleep 15; done
terraform -chdir=deploy/terraform destroy
```
Why the namespace, and the wait:
- **The namespace:** deleting `podserve` takes the Gateway and every Service GKE made network
  endpoint groups (NEGs) for: the router's, the responder's, each model's pool and picker.
  Deleting only the Gateway left the router's and the responder's NEGs behind.
- **The wait:** GKE removes the NEGs minutes after their Services, once no backend service of the
  load balancer uses them. So the wait covers the load balancer's backends too.
- **Why it matters:** in P03 T19, deleting only the Gateway and waiting for its forwarding rule
  wasn't enough. The cluster went with the router's and the responder's NEGs still in place, and
  `destroy` failed on the network they held.

**Removing one revision's cache** (v0.4, P06 D7). Deleting a model leaves its revision's weights, its
compile cache archives and its ModelCache in place, so the next deploy of that revision starts from
them. To remove them once no model uses the revision (`podserve caches` shows `-` under `MODELS`):
```bash
gcloud storage rm -r gs://<MODEL_BUCKET>/models/hf/<ORG>/<MODEL>/<SHA>
gcloud storage rm gs://<CACHE_BUCKET>/compile/<KEY>.tar        # each key in the ModelCache's entries
kubectl -n podserve delete modelcache <NAME>
```
**A deleted model's Pod snapshots** (v0.4, K39) stay too: GKE's `PodSnapshot`s, which have no owner, and their
files, under a folder named after each. Remove them after the model is deleted:
```bash
for s in $(kubectl -n podserve get podsnapshots -o jsonpath='{range .items[?(@.spec.policyName=="<NAME>")]}{.metadata.name}{"\n"}{end}'); do
  kubectl -n podserve delete podsnapshot "$s"
  gcloud storage rm -r "gs://<SNAPSHOT_BUCKET>/$s"   # GKE doesn't always delete the files (T1)
done
```
The full clean-up above removes everything, the ModelCaches and the `PodSnapshot`s with the namespace, and the
buckets with `terraform destroy`.

**Upgrading v0.5 to v0.6** (P08):
1. **Check your specs first.** v0.6 stops a model whose `extraArgs` sets an argument podserve now owns: vLLM's LoRA
   arguments and `--middleware` (`modelservice.md`). The CHANGELOG has a command that names each such model.
2. Upgrade the CLI, and check out the same v0.6 release of the repository. Use only this CLI from then on.
3. `terraform -chdir=deploy/terraform apply`. It has nothing to do on a v0.5 platform: only a variable's description
   changed.
4. From the checkout's root, run `podserve init --config FILE` with the v0.6 CLI. It installs the `Adapter` CRD, which
   the new operator needs, the LoRA picker's config (`podserve-epp-lora`), and then the operator.

**Every running model restarts once** with the new operator, since the launcher is new.

**Upgrading v0.4 to v0.5** (P07):
1. **Check your models first,** with the v0.5 CLI and no cluster: `podserve plan SOURCE` for each, with the flags its
   spec has. The operator plans every model again after the upgrade and stops one it now refuses. v0.5 newly refuses:
   - a checkpoint in a quantisation format it can't size (`UNSUPPORTED_QUANTIZATION`), which v0.4 passed to vLLM as it was;
   - a quantised text model wider than 4,096 that filled the last 256 MiB of an L4 by v0.4's estimate: it may need two
     GPUs, or be refused with `--gpus 1` or a `maxModelLen` of its own;
   - a spec whose `extraArgs` sets `--runner`, `--convert`, `--allowed-media-domains` or `--allowed-local-media-path`.
2. Upgrade the CLI, and check out the same v0.5 release of the repository. Use only this CLI from then on: a v0.4
   `deploy` writes with the same field manager, so it removes `spec.model.task`.
3. `terraform -chdir=deploy/terraform apply`. It changes nothing unless you set `hf_token_secret_name`; read
   `platform.md` before you do, since it deletes podserve's own secret and the token in it.
4. From the checkout's root, run `podserve init --config FILE` with the v0.5 CLI.

**Every running model restarts once** with the new operator: the launcher is new, and most models gain tool calling. The
compile cache misses once for a model whose arguments changed, and a Pod snapshot is taken again.

**Upgrading v0.3 to v0.4** (P06):
1. Upgrade the CLI, and check out the same v0.4 release of the repository. Use only this CLI from then
   on: a v0.3 `deploy` writes with the same field manager, so it removes `spec.autoscaling.warmNode`
   and `spec.snapshots`.
2. `terraform -chdir=deploy/terraform apply`. It adds two buckets (the compile cache and the
   snapshots), enables GKE's Pod snapshots on the cluster (an update in place, about 7 minutes; it
   costs nothing by itself), and adds the loading levers' variables and outputs.
3. From the checkout's root, run `podserve init --config FILE` with the v0.4 CLI, where `FILE` is a
   fresh `terraform output -json`. It applies the updated `ModelService` CRD, the new `ModelCache`
   CRD, the `PodSnapshotStorageConfig`, the operator's Role, and the new operator.

**Every running model restarts once** with the new operator (P06 D-095), since the default loading
levers change each model's pod; after that, only a change to a model's pod restarts it. **A model
asleep at the upgrade** has no route yet (v0.3 deleted it on sleep), so its first wake creates the
route and is as slow as in v0.3; later sleeps keep it. **`--cudagraph-capture-sizes` is owned by
podserve** from v0.4: a running model whose `spec.engine.extraArgs` sets it fails validation and is
stopped (`modelservice.md`); remove it from the spec before upgrading. Upgrade with `pod_snapshots`
off, and enable it later if you want it for every single-GPU model (each then moves to GKE Sandbox
with one cold start).

**Upgrading v0.2.1 to v0.3** (P05):
1. Upgrade the CLI, and check out the same v0.3 release of the repository. Use only this CLI from then
   on: a v0.2.1 `deploy` writes with the same field manager, so it removes `spec.autoscaling`.
2. `terraform -chdir=deploy/terraform apply`. It raises the cluster's minimum version to 1.37 (P05 D2),
   so GKE upgrades a 1.36 control plane, in about half an hour, and then the nodes, which restarts the
   models' pods. It also adds two dashboards.
3. From the checkout's root, run `podserve init --config FILE` with the v0.3 CLI, where `FILE` is a
   fresh `terraform output -json`. It applies the new CRD, the operator's Role and the operator.

A v0.2.1 ModelService works unchanged: without `spec.autoscaling` it keeps its `spec.replicas`. A model
named `podserve-…` or `…-epp` fails validation from v0.3 and is stopped (`modelservice.md`); deploy it
under another name.

**Upgrading v0.2.0 to v0.2.1** (P04):
1. Upgrade the CLI, and check out v0.2.1 of the repository.
2. From that checkout's root, run `podserve init --config FILE` with the v0.2.1 CLI, where `FILE` is
   the same `terraform output -json` as at the install. `init` builds the operator from the current
   directory and tags it with the CLI's version, so a v0.2.0 checkout would give v0.2.0's operator
   under a v0.2.1 tag.

`init` re-applies the operator's Role, which gains `delete` on the gateway objects, and then its
Deployment. No `terraform apply` is needed. `init` doesn't touch the models' own Deployments, and
v0.2.1's operator renders them as v0.2.0's did, so the upgrade gives a running model no new pod. A
model that v0.2.0 stopped loses its HTTPRoute, InferencePool and endpoint picker on the new
operator's first pass.

**Upgrading a v0.1.x install:**
1. Upgrade the CLI first. A v0.1.x CLI against the operator is unsupported, since both would write
   the status.
2. Delete the models.
3. `terraform apply`, then `podserve init`.
4. Deploy again.
