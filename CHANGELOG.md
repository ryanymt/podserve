# Changelog

## v0.6.1

Fixes from the validation of v0.6.0. No rendered pod changes, and upgrading from v0.6.0 restarts no model.

### Fixed

- **`podserve delete NAME` on an orphaned adapter** (whose base model is already gone) now prints
  `Deleted <NAME>` alone instead of saying the missing base will unload it.
- **The `ModelService` CRD description for `spec.engine.extraArgs`** now lists `LoRA` and `middleware`
  among the arguments podserve owns.

### Documented

- **Quickstart troubleshooting (`docs/quickstart.md`):** removed "a LoRA adapter on its own" from the
  `podserve plan` refusal row (`plan` checks an adapter since v0.6.0) and added a row noting that
  `podserve deploy` refuses an adapter without `--base` (`LORA_ADAPTER`).
- **Quickstart Step 6 (`docs/quickstart.md`):** lists the `Adapter` CRD alongside `ModelService` and
  `ModelCache`.
- **Adapter guard threat model (`docs/design/platform.md`):** notes that `kubectl port-forward` and
  `podserve port-forward NAME` (`svc/NAME`, port 8000) arrive on loopback without forwarding headers and
  therefore pass the guard, which requires `pods/portforward` in the `podserve` namespace.

### Upgrading from v0.6.0

1. Check out v0.6.1 of this repository, and build its CLI.
2. From that checkout's root, run `./podserve init --config platform.json` with the same `platform.json`
   as before. It applies the updated `ModelService` CRD description and rebuilds the operator.

There is no `terraform apply`, and **no model restarts**: no rendered pod changes from v0.6.0.

## v0.6.0

One base model now serves many LoRA adapters, each under its own model name on the same endpoint. Adapters come and go while the base runs: none
of its pods restarts, and no open answer is cut. `podserve plan` checks an adapter before anything is created. Upgrading restarts every running model
once, and needs `podserve init` again (see below).

### Measured

On one install in us-central1, on on-demand L4s, one run each. The base is Qwen3-8B on one L4, but for the two-pod test.

| What | Result |
|---|---|
| `podserve deploy` of an adapter (175 to 227 MB), command to Ready | 37 to 52 s, about 40 s of it the copy from Hugging Face; loading takes a pod 2 to 3 s |
| Adding one adapter and deleting another under three clients' streams of nearly 4 minutes each | 12 of 12 answers whole, one of them on the deleted adapter; no pod restarted |
| A new adapter's name while it loads | podserve's 404, then `model_not_ready`, then its own answers |
| Four adapters on two pods with one slot each, long answers open on two of them | 96 of 96 short requests went to the pod already running their adapter, the slowest in 1.2 s |
| A request for an adapter whose base sleeps, to its answer | 4:33, on a new node |
| What LoRA costs the base, at the defaults | room for 14,272 tokens instead of 21,392, and about 5 % of its throughput |

Five adapters ran beside Qwen3-8B and Llama 3.1 8B. [docs/support-matrix.md](docs/support-matrix.md#lora-adapters) names them.

### Added

- **LoRA adapters.** Deploy a text model with `--lora` (or `spec.lora`), then each adapter with
  `podserve deploy hf://ORG/ADAPTER --base NAME`. Clients name the adapter in `model`, as they name a model. `/v1/models` lists each adapter with
  its base as `parent`.
- **`Adapter`, a second kind of object** (`adapters.podserve.dev`), for `kubectl apply` and GitOps. `podserve list`, `status` and `delete` know both kinds.
- **The adapters of a base share its GPU.** By default a base holds up to 8 (`--max-cpu-loras`), uses 4 in one batch (`--max-loras`), and takes ranks up
  to 32 (`--max-lora-rank`). `podserve plan --lora` shows the memory this sets aside, and the shorter context that is left: Qwen3-8B on one L4 has
  11,264 tokens with LoRA on, and 18,432 without.
- **Requests go to the pod that has the adapter loaded.** With several pods and few slots, the endpoint picker prefers a pod that already runs the
  adapter a request names.
- **Sleep, wake and scale work as before.** An adapter deployed on a sleeping base doesn't wake it; a request for either does. A pod
  that starts loads every adapter before it takes requests.
- **`podserve plan` checks an adapter:** `podserve plan hf://ORG/ADAPTER` reads its files and prints its base, rank, size and the layers it changes, or why
  podserve can't serve it. [docs/support-matrix.md](docs/support-matrix.md#lora-adapters) lists the bases and the refusals.

### Changed

- **`podserve plan` on an adapter used to refuse it** with `LORA_ADAPTER`, exit 3. It now checks it, and exits 0 when it can be served. `podserve deploy` of an
  adapter without `--base` is still refused.
- **podserve owns vLLM's LoRA arguments and `--middleware`.** A spec whose `spec.engine.extraArgs` sets one is refused, in the `--no-` form too:
  `--enable-lora`, `--max-loras`, `--max-lora-rank`, `--max-cpu-loras`, `--lora-modules`, `--lora-dtype`, `--lora-target-modules`,
  `--default-mm-loras`, `--max-lora-cls-labels`, `--fully-sharded-loras`, `--specialize-active-lora`, `--enable-tower-connector-lora`,
  `--enable-mixed-moe-lora-format`, `--enable-moe-shared-loras`, `--middleware`.
- **New refusals, each with its own message:** a LoRA base that is a vision, embedding, reranker or mixture-of-experts model, is quantised in any format but FP8, or
  needs more than one GPU; `--lora` with `--snapshots`; and an adapter that isn't LoRA, was made on another base, doesn't fit its shapes, has a rank above the
  base's limit, changes modules vLLM can't, or has no safetensors file.
- **vLLM's own endpoints for loading adapters are closed** at the gateway and in the pod. Models only read adapters from podserve's bucket.
- **`/metrics` and `/v1/models` through the gateway never reach a model,** whatever headers a client sends. `/v1/models` is podserve's own list, and `/metrics` is a 404.

### Fixed

- **A model's pod could miss its signal to stop** if it came at just the wrong moment while vLLM was running, and was then killed with its answers still open. It now
  notices within 0.2 seconds.

### Known limit

- **Adding or deleting a whole model can still cut answers of other models.** We found the cause: the load balancer closes open streams when a route gains or
  loses an InferencePool, two to five minutes after the change, and podserve can't avoid it. Adding or deleting an *adapter* changes no route, so
  it doesn't. A client should check that an answer is complete, and retry.

### Upgrading from v0.5.0

1. **Check your specs first.** v0.6.0 stops a model whose `spec.engine.extraArgs` sets an argument it now owns. This names each one:
   ```bash
   kubectl -n podserve get modelservices -o json | jq -r '.items[] | select([.spec.engine.extraArgs[]? | test("lora|moe|^--middleware")] | any) | .metadata.name'
   ```
   Take the argument out first. If it was there to serve adapters, use `--lora` and `podserve deploy --base` after the upgrade.
2. Check out v0.6.0 of this repository, build the CLI, and use only that one from then on.
3. `terraform -chdir=deploy/terraform apply`: only a variable's description changed, so it has nothing to do on a v0.5.0 platform.
4. **`./podserve init --config platform.json` again, from the checkout's root.** It installs the `Adapter` resource, which the new operator needs, and then the operator.

**Every running model restarts once** with the new operator, since its pod has a new launcher: a model on one GPU doesn't answer for the minutes its start takes.
Nothing else about a model without `--lora` changes.

## v0.5.0

podserve serves more than text models. The same `podserve deploy` now takes vision models (an image with the question),
embedding models, rerankers and quantised checkpoints, and turns tool calling on for the chat models that support it.
`podserve plan` says what a model is before anything is created, or why podserve can't serve it.
[docs/support-matrix.md](docs/support-matrix.md) lists what we ran on a real GPU and what we only expect to work.
Upgrading restarts every running model once, and can stop a few (see below).

### Measured

On one install in us-central1, one run each, on on-demand L4s (one L4 unless the table says two). "Checks" are our own
requests through the gateway: answers streamed and not, tool calls, images, embeddings and rerank.

| Model | What it shows | First deploy to Ready | Checks |
|---|---|---|---|
| Qwen/Qwen3-8B | text | 16:04, 10 minutes of it waiting for a spot node | 9 of 9 |
| Qwen/Qwen3-VL-4B-Instruct | vision | 11:05 | 23 of 23 |
| Qwen/Qwen3-Embedding-0.6B | embeddings | 9:05 | 6 of 6 |
| BAAI/bge-reranker-v2-m3 | rerank | 7:25 | 5 of 5 |
| Qwen/Qwen3-14B-AWQ | AWQ 4-bit, on one L4 instead of two | 7:26 | 9 of 9 |
| Qwen/Qwen3-8B-FP8 | FP8 | 7:22 | 9 of 9 |
| RedHatAI/Qwen3-8B-quantized.w4a16 | compressed-tensors 4-bit | 7:46 | 9 of 9 |
| Qwen/Qwen2.5-7B-Instruct-GPTQ-Int4 | GPTQ 4-bit | 7:01 | 7 of 7 |
| meta-llama/Llama-3.1-8B-Instruct | a gated model | 9:52 | 6 of 7 |
| Qwen/Qwen3-14B | two L4s | 11:07 | 9 of 9 |

- **Llama's miss is the model's own.** It calls tools correctly, but given a tool's result it often talks about the function instead of
  answering: 9 of 25 answers used the result.
- **Waking from zero,** the first request to the first answer, on a new node: the embedding model 4:01, the reranker 3:30.

### Added

- **Vision models.** Qwen2-VL, Qwen2.5-VL, Qwen3-VL and others (the support matrix has the list) answer
  `/v1/chat/completions` with images. **The image goes inside the request,** as a `data:` URL. An image given by its address is
  refused, so nobody can make a model's pod fetch addresses inside your network.
- **Embedding models and rerankers,** at `/v1/embeddings` and `/v1/rerank`. They become ready, sleep and wake like a text
  model. podserve reads how the model turns its tokens into one vector (its pooling) from its repository, and refuses a model
  whose way vLLM doesn't have: vLLM would answer with wrong vectors and no error.
- **Quantised checkpoints:** AWQ (4-bit), GPTQ (4- and 8-bit), FP8, compressed-tensors (4- and 8-bit), and gpt-oss's MXFP4. `podserve plan` sizes
  them, so Qwen3-14B, which needs two L4s, fits one in its AWQ version.
- **Tool calling, with nothing to set.** podserve picks vLLM's parser from the model's architecture and its own chat template:
  Qwen2, Qwen2.5, Qwen3, Qwen3.5, Qwen3-Coder, Llama 3.1 and later 3.x, and gpt-oss. A model whose template has no tool support doesn't get it. To choose
  yourself, set vLLM's own arguments in `spec.engine.extraArgs`.
- **`podserve plan`, `status` and `list` show the kind,** the quantisation and the tool-call parser. A wrong tag on the Hub can be
  overridden with `--task` (or `spec.model.task`).
- **The real KV cache.** `podserve status` shows how much memory vLLM really has for its KV cache, beside the estimate.
- **Your own Hugging Face token secret.** Set the Terraform variable `hf_token_secret_name` to a Secret Manager secret you made, and it
  outlives `terraform destroy`. Without it, nothing changes.

### Changed

- **Better memory estimates.** What podserve keeps aside for vLLM itself now depends on the kind of model, its width and the number of GPUs.
  Most text models get a longer
  automatic context: Qwen3-8B has 18,432 tokens, not 17,408. For the nine models we ran that have a KV cache, the estimate was never above
  what vLLM really had, and 2 to 14 % below it in a start with no compile cache.
- **Pod snapshots need a smaller machine.** The pod asks for 24Gi of memory, not 28, so it fits a g2-standard-8, which is cheaper and easier to
  get than the g2-standard-12. We saved and restored Qwen3-8B twice on it:
  `loading` took about 8 minutes for the start that saves, then 99 and 26 seconds restored on a new node. Snapshots are for text models on one GPU.
- **The API server checks a spec's combinations itself.** For example, `minReplicas: 2` beside `idleAfter` is now refused by `kubectl apply`, and not
  only later by the operator.
- **podserve owns four more arguments:** `--runner`, `--convert`, `--allowed-media-domains` and `--allowed-local-media-path`. A spec whose
  `spec.engine.extraArgs` sets one is refused.
- **podserve refuses some models before it creates anything:** speech, audio and video models, image generation, a LoRA adapter on its own, classifiers,
  rerankers built on a text-generation model, embedding models with extra layers after the pooling, and quantisation formats it can't size. Each has its own message, and exit code 3.
- **The gateway's router pods ask for 1Gi of memory,** not 512Mi: large images pass through them.

### Fixed

- **A large batch no longer takes a model out of service.** vLLM answers nothing, its health check included, while it takes in a batch of
  thousands of texts (4 to 19 seconds for 1 to 5 MB), and podserve took that for a dead engine, so every client got a 503. It now waits up to
  60 seconds. Small requests still wait behind such a batch, so send smaller ones if that matters.
- **Stray 503s from idle connections.** vLLM closed an idle connection after 5 seconds, while Google's load balancer reuses one for 600. vLLM now keeps
  it for 620.
- **One `podserve deploy` is one start.** The CLI wrote the spec and its annotations separately, so the operator could see two changes and
  record a deploy as a restart.
- **A Pod snapshot that couldn't be restored** no longer leaves its pod behind when the operator restarts at the wrong moment.
- **`podserve caches`** keeps a revision's size when a second model uses the same weights.
- **The cold-start dashboard** shows the `snapshot` stage.

### Documented

- **Adding or deleting a model can cut answers that other models are still sending,** short ones too. In our run it happened 105 to 275 seconds after the
  change: the connection ends with a 200 and no last chunk. While no model came or went, none was cut. v0.4.0 has it too: we saw one cut there. A client
  should check that an answer is complete (`finish_reason`, or `[DONE]` in a stream) and retry if it isn't.
- **[The support matrix](docs/support-matrix.md)** is generated from the rules of `podserve plan` and the list of models we ran.

### Upgrading from v0.4.0

1. **Check your models first.** Build the v0.5.0 CLI, and run `podserve plan` for each model you run, with the flags its spec has. It
   needs no cluster. The operator plans every model again after the upgrade, and **stops one it now refuses:**
   - a quantised checkpoint in a format podserve can't size, which v0.4.0 passed to vLLM as it was;
   - a quantised text model with a hidden size above 4,096 (a 14B, for example) that filled the last 256 MiB of an L4 by v0.4.0's estimate. It may need two GPUs;
   - a spec whose `extraArgs` sets one of the four arguments above.
2. Check out v0.5.0 of this repository, and use only its CLI from then on. A v0.4.0 `podserve deploy` removes `spec.model.task`, and causes one extra restart.
3. `terraform -chdir=deploy/terraform apply`. **Leave `hf_token_secret_name` unset unless you mean it:** setting it on an existing platform
   deletes `podserve-hf-token` and the token in it. Copy the token first.
4. `terraform -chdir=deploy/terraform output -json > platform.json`, then `./podserve init --config platform.json` from the checkout's root.

**Every running model restarts once** with the new operator, since its pod changes: it doesn't answer for the minutes its start takes. That start
finds no compile cache for nearly every model, so it compiles once more: vLLM's arguments changed (tool calling, a longer context). **No v0.4.0 snapshot
can be restored:** a model with snapshots starts cold and saves a new one. Give a model its own `maxModelLen` if you want its context to stay as it was.

We haven't run this upgrade from v0.4.0 on a live cluster; we tested v0.5.0 on a fresh install. Moving that install between two builds of v0.5
restarted its models the same way: Qwen3-8B, on one GPU, didn't answer for 4:03.

## v0.4.0

A model starts faster. A wake on a new node now answers in about 6 minutes, and a wake whose node is still there in
about 2, against 7 to 10 in v0.3.0. A first deploy takes about 10 minutes, against 12. Two opt-in levers go further:
Pod snapshots, which restore a started model in about 30 seconds once it has its node, and a warm node, which keeps
a sleeping model's GPU node for its wake. Upgrading restarts every running model once (see below).

### Measured

Qwen3-8B on one on-demand L4 in us-central1, twice each, on the release's code with its defaults (P05's numbers are
v0.3.0's):

| Start | v0.4.0 | v0.3.0 |
|---|---|---|
| First deploy, `podserve deploy` to Ready | 9:47 and 10:03 | 12:02 |
| A wake on a new node, the first request to the first answer | 5:43 and 6:43 | 6:54 and 7:18 (a third: 8:16 to Ready) |
| A wake whose node is still there | 2:10 and 2:10 | 9:45 |
| A pod added under load, created to Ready | 4:47 and 3:36 | 5:37 for two pods (1 to 3), from the autoscaler's request |

Most of it is the `loading` stage: about 2:35 on a new node and 1:40 on a kept one, against 4:46 to 5:06. The new
node itself, 2:29 and 3:36 in the two wakes, is now the largest stage of a wake, and it is Google's: when the zone has no L4, a wake
waits for one.

### Added

- **Faster loading, on by default.** Each is a Terraform variable (`deploy/terraform/variables.tf`), so you can turn
  one off; changing one restarts the models it affects.
  - **`compile_cache`:** vLLM's compile cache is kept in a new bucket, once per model revision and settings, and
    later starts read it instead of compiling: about 1 minute less per start.
  - **`streamer_concurrency`** (16): the weights are read from GCS with 16 threads.
  - **`cuda_graph_sizes`:** vLLM captures CUDA graphs for 14 batch sizes up to 512, not 51.
  - **`read_ahead`:** the model's pod reads the vLLM image's small files before vLLM starts.
  - With each of them on, the load test's throughput stayed within 5 % of it off.
- **A faster first fetch.** The copy from the Hub uploads one file while it downloads the next: 2:15 and 2:32 for
  Qwen3-8B, against 4:39. The status has the bytes copied.
- **Pod snapshots (opt-in):** `podserve deploy ... --snapshots`, or `pod_snapshots = true` for every model on one GPU.
  - The model runs under GKE Sandbox (gVisor). Its first start saves a snapshot of the started vLLM, and later starts
    restore it: `loading` took 18 to 21 seconds, against about 2:35 for a cold start on a new node, and 27 to 29
    seconds passed from the node to Ready.
  - The first start is slower (7 minutes of `loading`, and 34 seconds to save), so snapshots are off by default.
  - **A restore needs the same pod on the same machine type.** GKE matches a snapshot on the pod's arguments and the
    node's exact machine type: moving a model between spot and on demand, or a node of another size during a
    stockout, starts it cold, and that start saves another snapshot. The model's pod needs a g2-standard-12, which
    Google runs out of more often than the g2-standard-8, and which costs more: $1.00 an hour at list price on demand
    in us-central1, against $0.85.
  - `podserve status` says whether a start was `cold` or `restored`. A snapshot holds the model's memory. The
    model's pod is given no secret, and two snapshots we searched for tokens and keys held none.
  - One GPU only: GKE doesn't snapshot a model with tensor parallelism.
- **The warm node (opt-in):** `--warm-node` with `--min-replicas 0` keeps the model's GPU node while it sleeps, so
  its wake skips the new node: 2:32 to the first answer after 15 minutes asleep. The node is billed while the model
  sleeps: a g2-standard-8 with one L4, $0.85 an hour at list price on demand in us-central1, plus Autopilot's
  premium for the node.
- **`podserve caches`** lists what is cached for each model revision: its weights, its compile caches and its
  snapshots, each with a state, including revisions no model uses any more. `podserve status` shows the model's own.

### Changed

- **A wake keeps its route.** A sleeping model keeps its gateway route, and the operator answers through it, so a
  wake no longer waits for the load balancer to learn a new backend: the `route` stage of a wake was 28 to 47
  seconds, against 6:33 in the v0.3.0 validation, and about 2 minutes for a model's first pod in a new zone. A request to a sleeping model still gets `model_waking`.
- **The weights stay when a model is deleted,** as before, and now so do its compile caches, its ModelCache and its
  snapshots. `docs/design/cli.md` ("Removing one revision's cache") shows how to remove them.
- **`--cudagraph-capture-sizes` is podserve's own argument** now. A `ModelService` whose `spec.engine.extraArgs`
  sets it is refused, and **a running model whose spec sets it stops at the upgrade.** Remove it from the spec.

### Fixed

- `podserve init --help` shows `--config FILE`, not `--config terraform output -json`.
- The quickstart names all three dashboards and GKE 1.37.
- The example load-test Job survives a pod that Autopilot preempts (`backoffLimit: 3`).

### Documented

- **The `route` stage of a wake** (`docs/quickstart.md`, `docs/design/operator.md`): how long it takes, and why a
  model's first pod in a new zone takes longer (up to about 2 minutes).
- **Cloud NAT** carries one copy of a model's weights per fresh fetch: about $0.045 per GB, once per revision.
- **`podserve port-forward NAME`** reaches a pod that isn't Ready yet. With snapshots on, a request sent through it
  during the first start may be part of the snapshot.

### Upgrading from v0.3.0

1. Check out v0.4.0 of this repository, and build its CLI.
2. `terraform -chdir=deploy/terraform apply`. It adds two buckets (the compile cache and the snapshots), turns on
   GKE's Pod snapshots on the cluster (an update in place, about 7 minutes; it costs nothing by itself), and adds the
   levers' variables and outputs.
3. `terraform -chdir=deploy/terraform output -json > platform.json`, then `./podserve init --config platform.json`
   from the checkout's root. It installs the new definitions and the new operator.

**Every running model restarts once** with the new operator, since the faster loading changes each model's pod: it
doesn't answer for the minutes its start takes. After that, only a change to a model's pod restarts it, such as a
lever's setting. **A model asleep at the upgrade** has no route yet (v0.3.0 deleted it); its first wake creates it,
so that one wake is as slow as in v0.3.0. Upgrade with `pod_snapshots` off; turn it on later if you want it for
every model, and every model on one GPU then moves to GKE Sandbox with one cold start.

We haven't run this upgrade on a live cluster; we tested v0.4.0 on a fresh install.

## v0.3.0

A model can now scale out under load, go to zero when nobody uses it, and wake on the next request. Two new
dashboards show capacity and cold starts. A `ModelService` from v0.2.1 works unchanged: without
`spec.autoscaling` it keeps its fixed number of pods.

### Added

- **Autoscaling.** `podserve deploy hf://Qwen/Qwen3-8B --min-replicas 1 --max-replicas 3`, or
  `spec.autoscaling` in the `ModelService`. A HorizontalPodAutoscaler adds pods, up to the maximum, when
  requests queue in vLLM or its KV cache fills up, and removes them after 5 quiet minutes.
  - The model stays `Ready` while it scales. Only its minimum of pods has to be ready.
  - A pod of an autoscaled model finishes its requests before it stops: up to 120 seconds on demand, and 20 on spot (15 at
    most when Google takes the node back). A model with a fixed number of pods still cuts them off, as in v0.2.1.
  - In our live run, 64 concurrent clients took Qwen3-8B from 1 pod to 3: 3 seconds after the queue formed the
    autoscaler asked for two more, and they served 5 min 37 s later.
- **Scale to zero.** With `--min-replicas 0`, a model that gets no request for `--idle-after` (15 minutes
  unless you say otherwise, 5 at least) goes to zero pods, and Autopilot removes its GPU node.
  - `podserve status` and `podserve list` show it as `Idle`, and it keeps its endpoint.
  - **The next request wakes it.** The client gets a `503` until the model is up: first podserve's JSON, with
    code `model_waking` and `Retry-After: 30`, then the load balancer's plain-text `503`. Retry on any `503`
    unless its code is `model_stopped`. `docs/design/operator.md` has the table of who answers at each stage.
  - Measured on one on-demand L4, the first answer came about 7 minutes after the first request. Nearly all of it is the
    new GPU node (2 minutes) and loading the weights (5). When Google has no free GPU, a wake waits for one.
    After the start timeout (30 minutes by default) the model goes back to sleep, and the next request tries again.
  - `podserve deploy` wakes it too, and follows it to Ready.
- **Cold starts, recorded.** Every start (a deploy, a restart, a wake, a recovery) writes how long each stage
  took into the status, and `podserve status` shows it:
  `Start:     wake, 7:07 (node 1:59, image 0:05, loading 4:46, route 0:17)`.
- **Two dashboards,** created by `terraform apply`:
  - **podserve - capacity:** pods asked for and ready, what the autoscaler wants, pending pods, node startup
    time, spot interruptions, wakes and sleeps;
  - **podserve - cold start:** the seconds of each stage of a model's latest start.
- **`podserve status` and `podserve list`** show the replicas, ready and asked for.

### Changed

- **The cluster needs GKE 1.37,** for the autoscaler's custom metrics. Terraform now asks for it.
- **Names that podserve uses itself are refused:** a model can't be called `podserve-…` or `…-epp`.
- **`podserve init` checks its checkout.** It builds the operator from the current directory, so a v0.3.0 CLI
  refuses to run from another release's checkout.

### Fixed

- **Busy clients no longer hold the operator up.** For each client request to a model that wasn't ready, the
  operator asked the Kubernetes API for the models again, out of the 5 requests a second it could make in all. In
  v0.2.1, 20 such requests a second could delay its work by half a minute. It now answers them from memory.
- **The operator may send 20 Kubernetes API requests a second,** up from 5, so more models don't slow it down.
- **The gateway survives the loss or pause of one node.** Its two router pods could share a node, and when that node paused,
  every request to every model failed for a moment. They now run on two.
- **Saving a node doesn't cut answers.** GKE could move a model's endpoint picker to empty a node, and the answers being
  streamed were cut a few minutes later. The autoscaler now leaves the pickers where they are.
- **A model is `Ready` after four good answers through the gateway in a row,** not one. The load balancer's
  parts learn a new route at different times, so a model could be called Ready and still answer `503`.
- **A start isn't stopped just as its node arrives.** After a long wait for a GPU, the model still gets 15
  minutes to load.
- **The reason a model waits for a GPU** stays the same until the cause does, and names the zone it was seen in.
- **`--spot=false` on a spot model** removes the spot toleration from its pods.
- **A stopped model's endpoint** is cleared from its status.
- **The operator's log:** no error when a model is deleted while the operator works on it, and one line, not one
  every few seconds, while the gateway has no address.

### Upgrading from v0.2.1

1. Check out v0.3.0 of this repository, and build its CLI. Use only this CLI from now on: v0.2.1's `deploy` would
   remove a model's autoscaling.
2. `terraform -chdir=deploy/terraform apply`. It raises the cluster's minimum version to 1.37, so GKE upgrades a 1.36
   control plane, in about half an hour, and then the nodes. **Your models' pods restart with the nodes.** It
   also adds the two dashboards.
3. `terraform -chdir=deploy/terraform output -json > platform.json`, then `./podserve init --config platform.json`
   from the checkout's root. It installs the new `ModelService` definition and the new operator.

We haven't run this upgrade on a live cluster; we tested v0.3.0 on a fresh install.

**Check before you start:** a model named `podserve-…` or `…-epp` is stopped after the upgrade. Deploy it again under
another name.

**To turn autoscaling on** for a model you already run, deploy it again with the new flags. Turning it on or off restarts
the model's pods, so it doesn't answer for the minutes a start takes.

## v0.2.1

Fixes from the validation of v0.2.0. The `ModelService`'s spec and status fields don't change.

### Fixed

- **Stopping a model takes its gateway objects down.** When a model fails or runs out of time, the
  operator now deletes its HTTPRoute, InferencePool, endpoint picker and policies, as well as
  scaling it to zero. The `ModelService`, with its status, stays.
  - Clients that name a stopped model get the JSON `503` with code `model_stopped`, as v0.2.0's
    notes promised. In v0.2.0 the route stayed, so they got the load balancer's plain-text `503`.
    GKE took 3 to 4 minutes to drop the route in our runs. Until it does, the plain-text `503` still
    comes, and for the last minute or less the two alternate.
  - No endpoint picker runs for a model that serves nothing. Each cost about $0.03 an hour.
  - `podserve deploy` again creates the objects again.
- **`podserve deploy` exits 4, not 1,** when the model it is following is deleted, and says so:
  `no model named <NAME>: it was deleted while deploy followed it`.
- **The operator's log is JSON on every line.** GKE Autopilot's expected warnings no longer appear in
  it, and any other API warning is a JSON line.
- **`podserve init` uploads only what the operator's build needs:** the public repository now has the
  `.gcloudignore` the docs describe. Without it, `init` uploaded the whole checkout.
- **`hack/leftovers.sh`** no longer needs gcloud's beta component, whose install prompt could hang it.
- **Messages don't name an old release:** for example, `podserve serves text-generation models only`.
- **CI** uses actions that run on Node.js 24.

### Documented

- **While a model starts,** once its weights are cached, a client that names it gets the load
  balancer's plain-text `503` (`unconditional drop overload` or `no healthy upstream`, with no
  `Retry-After`) until it is Ready. Treat any `503` as "try again later", unless its code is
  `model_stopped`. `docs/design/operator.md` has the table of who answers at each stage.
- **A Ready model whose spot node is reclaimed** keeps its route while it waits for a new node, with
  no deadline, so clients get the same plain-text `503` until it is back.
- The label table and the `list` and `status` examples match v0.2.

### Upgrading from v0.2.0

1. Check out v0.2.1 of this repository, and build its CLI.
2. From that checkout's root, run `podserve init --config platform.json`, with the same
   `platform.json` as before. It rebuilds the operator and gives it permission to delete the
   gateway objects. `init` builds the operator from the current directory, so an older checkout would
   install the older operator.

There is no `terraform apply`, and no need to delete your models: `init` doesn't touch their
Deployments. The new operator takes down the gateway objects of any model that v0.2.0 had stopped.

## v0.2.0

An operator in the cluster now runs each model, and every model answers on one OpenAI-compatible
endpoint inside your VPC, through GKE Inference Gateway. `podserve` becomes the operator's client:
its commands print the same lines and exit with the same codes as before.

### Added

- **The operator** (`podserve-operator`, in the `podserve` namespace) reconciles each
  `ModelService`: it plans the model again, runs the fetch, creates the model's Deployment, Service,
  PodMonitoring and route, and writes the phase, the stage and the reason to the status.
  - **`kubectl apply` works on its own:** a `ModelService` applied with no CLI goes to Ready.
  - **A model that can't start is stopped,** as v0.1.1's `deploy` did: the status keeps
    Kubernetes' reason and the last lines of vLLM's log, and the model is scaled to zero. A crash
    loop is caught before its third back-off.
  - **A start timeout:** a model that isn't Ready 30 minutes after its fetch is stopped (the fetch
    has its own 30 minutes). The annotation `podserve.dev/start-timeout` changes it, and
    `deploy --timeout` sets it.
  - **Autopilot's cause:** when a scale-up fails, the status says whether a quota or a stockout
    stopped it, from the cluster autoscaler's log, for example
    `(autoscaler: no capacity for a scale-up in us-central1-c)`.
- **One endpoint, many models.** `podserve init` installs a Gateway (`podserve-gateway`) on a
  regional internal Application Load Balancer. Its address is in your VPC, not on the internet.
  - A body-based router sends each request to the model its `model` field names, streaming
    included. Each model gets an InferencePool, an endpoint picker and an HTTPRoute.
  - Requests may run up to 300 seconds, past the load balancer's 30-second default, for long
    streams.
  - `GET /v1/models` lists every deployed model.
  - A model that isn't deployed gets `404` with code `model_not_found` and the deployed models'
    names. One that is deployed but not routed yet gets `503` with `Retry-After: 30`
    (`model_not_ready`), and one that has stopped `503` with `model_stopped`. A request with no
    model gets `400` (`model_required`).
- **`podserve port-forward` with no name** forwards `localhost:8000` to the gateway, so every model
  answers there by its name. With a name, it forwards to that model alone, as before.
- **`deploy`:**
  - a new stage, `route`: the model is Ready once a request through the gateway reaches it;
  - the endpoint line is now the gateway's: `Endpoint (in the VPC): http://<ADDRESS>/v1 (model "<MODEL>")`;
  - it exits 8, naming the command to check, if no operator answers within 60 seconds.
- **`init`** builds the operator image with Cloud Build, as it does the fetch image, installs the
  operator and the gateway, and waits until the operator is running. On a new cluster that takes
  about 2 minutes, while Autopilot adds a node; after 10 minutes it exits 8.
- **Terraform** adds the load balancer's proxy-only subnet, turns on the Network Services API, and
  lets the operator read the Hugging Face token secret and the cluster autoscaler's log.

### Changed

- **The spot quota.** A spot GPU counts against the preemptible quota (`PREEMPTIBLE_NVIDIA_L4_GPUS`)
  when its limit is above 0, and otherwise against the standard one (`NVIDIA_L4_GPUS`): Google runs
  spot VMs on standard quota in a project with no preemptible quota.
  - `plan` names the quota that applies, for example
    `Quota:        spot NVIDIA_L4_GPUS (no PREEMPTIBLE_NVIDIA_L4_GPUS quota) in us-central1, …`, and
    `-o json` has its `metric`;
  - `deploy` refuses a spot model only when both limits are 0:
    `… has no PREEMPTIBLE_NVIDIA_L4_GPUS or NVIDIA_L4_GPUS quota in us-central1 (both limits 0); request either one (NO_GPU_QUOTA)`.
- **The clean-up** deletes the `podserve` namespace, and waits until GKE has removed the network
  endpoint groups it made for the gateway, before `terraform destroy`:
  ```bash
  ./podserve delete qwen3-8b
  kubectl delete namespace podserve
  while gcloud compute network-endpoint-groups list --project $PROJECT --filter 'name~^k8s1-.*-podserve-' --format 'value(name)' | grep -q .; do sleep 15; done
  terraform -chdir=deploy/terraform destroy
  ```
  Without the wait, `destroy` can fail on the network those groups still hold.
- **The cache marker** records the version of the operator that ran the fetch, which is the
  version of the CLI that ran `init`.

### Upgrading from v0.1.x

Running models aren't adopted: redeploy them.
1. Build the v0.2.0 CLI first. A v0.1.x CLI against the operator is unsupported: both would write
   the model's status.
2. Delete your models with `podserve delete`.
3. `terraform apply`. On a v0.1.2 install it adds 4 resources and changes or destroys none.
4. `podserve init --config platform.json`.
5. Deploy the models again.

### Not yet

- No auth on the endpoint, which is reachable only inside the VPC. From a laptop, use
  `podserve port-forward`.
- One replica per model: no autoscaling or scale to zero (v0.3).

## v0.1.2

A small release before the v0.2 operator. `podserve` now checks your GPU quota before it creates
anything, podserve's spend can be read on its own in a shared project, and everything a public test
of v0.1.1 found is fixed.

### Added

- **`podserve plan` shows the GPU quota the model needs.** A new `Quota:` line names the regional
  quota the planned GPUs count against, spot or on-demand, with its limit, the amount in use, the
  room left and the need, for example:
  ```
  Quota:        spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-gcp-project: limit 16, in use 0, free 16, need 1
  ```
  - New flags: `--project` and `--region` (default: gcloud's), and `--spot` (default `true`) to
    see the on-demand quota instead.
  - `(short by N)` marks too little room; `(no quota)` marks a limit of 0.
  - When it can't check, it prints `not checked` with the reason: gcloud isn't installed, no
    project or region is set, gcloud failed or took more than 10 seconds, or the region doesn't
    list that quota (H100 in us-central1, for one). `plan` still works, offline too: gcloud runs
    with stdin closed and is stopped after 10 seconds, so it can't prompt or hang.
  - `plan -o json` has a `quota` object with the same fields.
- **`podserve deploy` checks the quota first.** Before it creates anything, `deploy` runs the same
  check against the platform's own project and region:
  - a limit of 0 refuses the deploy with exit 3 and code `NO_GPU_QUOTA`, and the message suggests
    the other capacity (`--spot=false` or `--spot=true`);
  - too little room, or a check that couldn't run, prints `warning: quota: …` and deploys anyway;
  - `--dry-run` skips the check.
- **Cost labels.** Terraform labels every resource it creates that takes labels with
  `managed-by=podserve` and `podserve-install=<name>` (Terraform's `name`, `podserve` by default):
  the cluster, the model bucket, both Artifact Registry repositories and the HF-token secret. It
  also turns on GKE cost allocation. Filter Cloud Billing by these labels to see podserve's spend.
  Cloud NAT takes no labels: read it by its SKUs.

### Fixed

- **`podserve status` of a model being fetched** said `Stage: node`. It now says `Stage: fetch`,
  with the stored message, and `-o json` has `"stage": "fetch"`.
- **The load-test example** only worked in the project it was written in: its image was hard-coded.
  `hack/quickstart-run.sh` (`LOADTEST=1`) now takes the image from the cluster's
  `podserve-platform` ConfigMap, so it works in any project and region, and
  `deploy/examples/loadtest-job.yaml` says to replace both the project ID and the region.
- **The cache marker** (`_PODSERVE_COMPLETE`) always recorded `"podserve": "dev"`. The fetch Job now
  gets the CLI's version (`PODSERVE_VERSION`), so the marker records which podserve cached the
  weights.
- **An unknown `-o` value** (`-o yaml`) silently printed text. `plan`, `list` and `status` now exit 2
  with `podserve: unknown output format yaml; want text or json`, before doing anything else.
- **`deploy`'s derived name** could be invalid: a repo name starting with a digit gave 42
  characters, and a cut could leave a trailing `-`. The name derived from the repo (when `--name`
  isn't given) now always fits: at most 40 characters, starting with a letter.
- **The docs:**
  - `docs/design/cli.md`'s `plan` example said 18110 tokens; `plan` prints 18114.
  - `docs/design/platform.md` listed only some of the node service account's roles, left
    `PODSERVE_VERSION` out of the fetch Job's inputs, and said `deploy` needs no local Hugging Face
    token (it plans with `HF_TOKEN`).
  - `docs/quickstart.md` called the dashboard "podserve: model service"; it is
    "podserve - model service".

### Upgrading from v0.1.1

- Rebuild the CLI. Running models keep running.
- Run `terraform apply` with v0.1.2's Terraform to add the labels and turn on GKE cost allocation.
  Review its plan before you confirm, as always.

## v0.1.1

A hardening release before the v0.2 operator. `podserve deploy` now says why a model won't start,
instead of waiting 30 minutes.

### Changed

- **`deploy` fails fast, with the reason.**
  - It stops as soon as Kubernetes reports that the model can't start:
    - a crash loop;
    - an image that can't be pulled for 2 minutes;
    - an invalid image name;
    - a container that can't be created.
  - It prints the reason in Kubernetes' own words. For a crash loop it also prints the container's
    exit code and the last lines of vLLM's log, for example
    `vllm: error: unrecognized arguments: --no-such-flag`.
  - It exits 7, a new exit code: "the model failed to start".
- **A failed or timed-out deploy releases the GPU.** The model is scaled to zero, so Autopilot
  releases the GPU node, and its record stays with phase `Failed` and the reason. Run
  `podserve deploy` again to retry, or `podserve delete` to remove it. Before, a crash-looping pod
  kept its GPU node until you deleted the model.
- **`deploy` says why it's waiting.** A line prints under the current stage each time the reason
  changes:
  - `TriggeredScaleUp`: Autopilot is adding a node;
  - `FailedScaleUp` or `NotTriggerScaleUp`: Autopilot couldn't or wouldn't;
  - `TerminationByKubelet`: a spot node was reclaimed and the pod is being replaced;
  - `ErrImagePull`: an image pull is failing, for under 2 minutes so far.

  If the pod goes back to an earlier stage, for example to `node` after its spot node is
  reclaimed, that stage's line prints again. A timeout names the last reason, not just the stage.
- **Readiness counts only the newest pods.** Redeploying a model over a running one no longer
  reports ready from the old pod, and old pods that are still shutting down no longer fail the new
  deploy.
- **The model bucket's name no longer contains your project ID.** vLLM shows the `gs://` path of the
  weights in `/v1/models`, which every API client can read. The bucket is now
  `podserve-models-<12 hex characters of a hash of the project ID>`. See "Upgrading" below.
- **`extraArgs` can't set an argument podserve owns, in any form vLLM accepts.** That covers
  underscores (`--max_model_len`), abbreviations (`--max-model`, `-t`), dotted keys
  (`--model-loader-extra-config.x`), one item with a space (`"--port 8001"`), and `--config FILE`.
- **The Go module is `github.com/ryanymt/podserve`.** You can install the CLI with
  `go install github.com/ryanymt/podserve/cmd/podserve@v0.1.1`, and `podserve version` prints the
  version it was built from.

### Added

- **`podserve status NAME [-o text|json]`.** It shows the model's phase, the stage its pods are at,
  and why it is waiting or failed.

### Fixed

- **`deploy`'s fetch line** printed a GCS path that didn't exist (a 12-character commit ID). It now
  prints the real path, with the full commit SHA.
- **Hub requests for a revision that contains `/`** (such as `refs/pr/1`) went to the wrong URL.
- **`podserve init`** printed Cloud Build's whole log on stdout. The log now goes to stderr.
- **`deploy`** no longer prints Autopilot's routine admission warnings ("Autopilot added
  tolerations…"). Other warnings still print.

### Upgrading from v0.1

The model bucket is renamed, so an existing install moves to a new, empty bucket. Its cached weights
are copied from the Hub once more on the next deploy of each model.
1. `./podserve delete <NAME>` for each model (`./podserve list` shows them).
2. `terraform -chdir=deploy/terraform apply`. It replaces the model bucket.
3. `terraform -chdir=deploy/terraform output -json > platform.json`, then
   `./podserve init --config platform.json`. The platform settings then point at the new bucket.
4. `./podserve deploy …` each model again.

Skipping step 1 leaves running models pointed at the old bucket. A fetch Job less than an hour old
would also be reused against it.

## v0.1

The first release: one command takes a Hugging Face text model to an OpenAI-compatible endpoint on
a GKE Autopilot spot L4.
- `terraform apply` and `podserve init` set up the platform.
- `podserve plan` sizes a model without a GPU.
- `podserve deploy` caches the weights in your GCS bucket and serves them with vLLM.
- A Cloud Monitoring dashboard shows each model.
