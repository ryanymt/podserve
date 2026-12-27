# podserve: Serve Hugging Face Models on GKE with vLLM

**podserve** is an open-source stack for deploying and serving Hugging Face models on Google Kubernetes Engine (GKE) behind an OpenAI-compatible API, installed directly into your own GCP project.

Point podserve at a model on the Hugging Face Hub and it computes the hardware sizing and engine settings before any GPU is scheduled, caches weights once in your Cloud Storage bucket, provisions GKE Autopilot GPU capacity on demand, and serves every model behind **one OpenAI-compatible `/v1` endpoint inside your VPC** through GKE Inference Gateway, with Cloud Monitoring observability out of the box. An in-cluster operator reconciles each model, so `kubectl apply` of a `ModelService` works as well as the CLI. **NVIDIA GPUs today; Cloud TPUs and multi-tenant enterprise operations on the roadmap.**

```console
$ podserve plan hf://Qwen/Qwen3-8B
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
Quota:        spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-gcp-project: limit 16, in use 0, free 16, need 1

$ podserve deploy hf://Qwen/Qwen3-8B
Planned: 1x nvidia-l4, tensor-parallel 1, context 18432 (Qwen/Qwen3-8B @ b968826d9c46)
[0:02] record    applied podserve/qwen3-8b
[0:04] fetch     caching Qwen/Qwen3-8B@b968826d9c46 into gs://podserve-models-…/models/hf/Qwen/Qwen3-8B/b968826d9c46…
[5:21] fetch     done
[5:21] node      waiting for a GPU node (1x nvidia-l4, spot)
[5:21] node      TriggeredScaleUp: Autopilot is adding a node
[7:04] node      FailedScaleUp: Node scale up in zones us-central1-c associated with this pod failed: GCE out of resources. Pod is at risk of not being scheduled. (autoscaler: no capacity for a scale-up in us-central1-c)
[7:29] image     pulling the vLLM image
[7:40] loading   loading weights and warming up
[12:11] route     waiting for the gateway to route Qwen/Qwen3-8B
[12:26] ready     qwen3-8b is ready
Endpoint (in the VPC): http://10.10.0.5/v1 (model "Qwen/Qwen3-8B")
Try it: podserve port-forward   then   curl localhost:8000/v1/models
```

**Latest release: `v0.6.1`** — fixes from the `v0.6.0` validation (`podserve delete` on an orphaned adapter, the `ModelService` CRD description for `extraArgs`, and quickstart/guard docs; no model restarts on upgrade from `v0.6.0` — see [CHANGELOG.md](CHANGELOG.md)).

## What's new in v0.6.0

**v0.6.0** serves many LoRA adapters on one base model, each under its own name (full details and the upgrade from `v0.5.0` in [CHANGELOG.md](CHANGELOG.md)):

- **Many fine-tunes, one GPU:** deploy a base with `--lora`, then each adapter with `podserve deploy hf://ORG/ADAPTER --base NAME`. Clients name the adapter in `model`, and `/v1/models` lists it beside its base.
- **Adapters come and go live:** adding or deleting one restarts no pod and cuts no open answer.
- **Checked before anything is created:** `podserve plan` reads an adapter's files and refuses one made on another base, too large, or of a kind vLLM can't serve, with the reason. A wrong base would otherwise answer wrongly with no error.
- **Sleep, wake and scale as before:** an adapter never wakes its base by being deployed; the first request for it does, and every pod loads all of its adapters before it takes requests.
- **Closed to clients:** vLLM's own endpoints for loading adapters are refused at the gateway and in the pod.
- **Upgrading restarts every running model once,** and needs `podserve init` again to install the `Adapter` resource.

## What is included in v0.6.0

v0.1 delivered the single-model, one-command end-to-end foundation on GKE Autopilot; v0.1.1 hardened
it; v0.1.2 added the GPU quota check and cost labels; v0.2.0 added an in-cluster operator and one
gateway endpoint for every model; v0.2.1 hardened stopped-model cleanup, operator logging, and build
packaging; v0.3.0 added autoscaling, scale to zero, and recorded cold starts; v0.4.0 made starts faster; v0.5.0 added vision, embedding, reranker and quantised models, and tool calling; v0.6.0 added LoRA adapters (see [CHANGELOG.md](CHANGELOG.md)):

- **Terraform platform ([`deploy/terraform`](deploy/terraform)):** provisions a VPC and private subnet with Cloud NAT, a proxy-only subnet for the internal load balancer, a private regional GKE Autopilot cluster (1.37+), Cloud Storage buckets for the weights, vLLM's compile cache and Pod snapshots, an Artifact Registry Docker Hub mirror + custom image repository, a Secret Manager slot for optional Hugging Face tokens, Workload Identity Federation bindings (no service-account keys), and three Cloud Monitoring dashboards (model service, capacity, and cold start).
- **Cost attribution:** every resource Terraform creates that takes labels carries `managed-by=podserve` and `podserve-install=<name>`, and GKE cost allocation is on, so podserve's spend can be read on its own in a shared project.
- **Zero-GPU planner (`podserve plan`):** reads the model's configuration from Hugging Face, works out its kind, quantisation and tool-call parser, validates vLLM `v0.32.0` architecture support, and calculates GPU count, tensor parallelism, maximum context length, and KV cache capacity against [`catalog/gpus.yaml`](catalog/gpus.yaml)—or explains clearly why a model cannot be served.
- **GPU quota check:** `podserve plan` shows the regional quota the planned GPUs count against (spot or on-demand, limit, in use, free). A spot GPU counts against the preemptible quota, or the standard one in a project with no preemptible quota (v0.2). `podserve deploy` refuses before creating anything when there is no quota (`NO_GPU_QUOTA`, exit 3) and warns when the room is short.
- **Operator (v0.2, `podserve-operator`):** reconciles each `ModelService` custom resource (`podserve.dev/v1alpha1`): runs an isolated CPU fetch Job (`images/fetch/`) to cache `.safetensors` weights into GCS pinned by commit SHA, launches a spot or on-demand NVIDIA L4 vLLM Deployment streaming directly from GCS (`runai_streamer`, `HF_HUB_OFFLINE=1`), routes it through the gateway, and writes the phase, stage and reason to the status. `kubectl apply` of a `ModelService` alone takes a model to Ready.
- **One endpoint, many models (v0.2):** GKE Inference Gateway on a regional internal Application Load Balancer. A body-based router sends each request to the model its `model` field names (streaming included), each model gets an InferencePool and an llm-d endpoint picker, `/v1/models` lists every model, and a model that isn't deployed gets an OpenAI-style `404` (`model_not_found`).
- **CLI (`podserve init`, `plan`, `deploy`, `list`, `status`, `caches`, `delete`, `port-forward`):** `init` builds and installs the operator and the gateway; `deploy` records the `ModelService` and follows the operator's status stage by stage; `port-forward` with no name reaches the gateway from your laptop; `delete` tears down a model and Autopilot releases its GPU node.
- **Fail fast, say why:** when a model can't start (a crash loop, an image that can't be pulled), the operator stops it, keeps Kubernetes' reason and the last lines of vLLM's log, and scales it to zero so the GPU node is released; `deploy` prints them and exits 7. While a model waits for a node, its status shows Autopilot's reasons and names a quota or a stockout when a scale-up fails. `podserve status NAME` shows a model's phase, stage and reason at any time.
- **Autoscaling and scale to zero (v0.3):** per model, from the flags or `spec.autoscaling`; a model without them keeps a fixed number of pods ([`docs/quickstart.md`](docs/quickstart.md#optional-scale-with-the-load-and-to-zero)).
- **Fast loading (v0.4):** a compile cache per model revision, faster weight reads, the route kept through a sleep, `podserve caches`, and opt-in Pod snapshots and warm node ([`docs/quickstart.md`](docs/quickstart.md#optional-start-from-a-snapshot)).
- **Model kinds (v0.5):** text, vision, embedding and reranker models, quantised checkpoints and tool calling ([`docs/support-matrix.md`](docs/support-matrix.md), [`docs/quickstart.md`](docs/quickstart.md#other-kinds-of-model)).
- **LoRA adapters (v0.6):** `spec.lora` on a base and an `Adapter` object for each adapter, checked, fetched and loaded while the base runs ([`docs/quickstart.md`](docs/quickstart.md#lora-adapters-many-fine-tunes-on-one-gpu)).
- **Capacity and cold-start dashboards (v0.3, [`dashboards/`](dashboards)):** pods asked for and ready, pending pods, node startup time, spot interruptions, wakes and sleeps; and each stage of a model's latest start.
- **Observability ([`dashboards/model-service.json`](dashboards/model-service.json)):** Managed Prometheus `PodMonitoring` and a pre-built Cloud Monitoring dashboard filtered by `model_name` (TTFT, inter-token latency, end-to-end latency, request/token throughput, running vs. waiting queue, KV cache usage, prefix-cache hits, and preemptions).

### Not yet in v0.6

- **Endpoint exposure & auth:** the endpoint is internal to your VPC (reached from a laptop with `podserve port-forward`); API keys, rate limits and external ingress arrive in later releases.
- **Instant wakes:** a wake still waits for a GPU node, 2 to 4 minutes, and longer when the zone has no L4.
- **Speech, video and image generation:** `podserve plan` refuses them and says so. LoRA adapters work on unquantised and FP8 text models that fit one GPU.
- **Uncut answers while models change:** adding or deleting a whole model can cut answers that other models are still sending, two to five minutes later; adding or deleting an adapter doesn't. A client should check that an answer is complete, and retry ([`docs/quickstart.md`](docs/quickstart.md)).
- **Accelerators:** `.safetensors` weights deployed on `nvidia-l4` GPUs (`podserve plan` also models A100 and H100).

See [Vision and roadmap](#vision-and-roadmap) for what comes next.

## Quickstart

**Prerequisites:**
- A GCP project with billing linked.
- Spot NVIDIA L4 GPU quota in your target region (at least `1` for Qwen3-8B, `2` for Qwen3-14B).
- Local tools: [gcloud](https://cloud.google.com/sdk/docs/install), Terraform `>= 1.14`, Go `>= 1.26`, and `kubectl` with `gke-gcloud-auth-plugin`.

See [docs/quickstart.md](docs/quickstart.md) for a step-by-step walkthrough, what each command creates, and troubleshooting tips.

```bash
# Sign in (gcloud for the CLI, application-default credentials for Terraform)
gcloud auth login
gcloud auth application-default login

# Get podserve and build the CLI
git clone https://github.com/ryanymt/podserve.git
cd podserve
go build -o podserve ./cmd/podserve

# Your project and region
export PROJECT=my-gcp-project REGION=us-central1

# A bucket for Terraform's state (kept after destroy)
gcloud storage buckets create gs://$PROJECT-podserve-tfstate --project $PROJECT --location $REGION --uniform-bucket-level-access --public-access-prevention
gcloud storage buckets update gs://$PROJECT-podserve-tfstate --versioning

# The platform: network, private GKE Autopilot cluster, buckets, registries (~10 min)
printf 'project_id = "%s"\nregion     = "%s"\n' $PROJECT $REGION > deploy/terraform/terraform.tfvars
terraform -chdir=deploy/terraform init -backend-config="bucket=$PROJECT-podserve-tfstate"
terraform -chdir=deploy/terraform apply
terraform -chdir=deploy/terraform output -json > platform.json

# Connect, and prepare the cluster (~6 min; builds the fetch and operator images with Cloud Build)
gcloud container clusters get-credentials podserve --region $REGION --project $PROJECT --dns-endpoint
./podserve init --config platform.json
```

> **Gated models (e.g., Llama, Gemma):** if your model requires a Hugging Face license agreement, export `HF_TOKEN` locally and store it in the `podserve-hf-token` Secret Manager secret before running `plan` and `deploy` — see [Hugging Face token in Secret Manager](#hugging-face-token-in-secret-manager).

```bash
# Serve a model (~10 min the first time, a third of it copying 16 GB from the Hub)
./podserve plan hf://Qwen/Qwen3-8B --project $PROJECT --region $REGION
./podserve deploy hf://Qwen/Qwen3-8B
```

Forward a port to the gateway in a second terminal and test the OpenAI-compatible API (every deployed model answers there by its `model` name):

```bash
./podserve port-forward
```

```bash
curl localhost:8000/v1/models
curl localhost:8000/v1/chat/completions -H 'Content-Type: application/json' -d '{"model":"Qwen/Qwen3-8B","messages":[{"role":"user","content":"In one sentence: what is Kubernetes? /no_think"}],"max_tokens":80,"temperature":0}'
```

Clean up when finished. Autopilot releases the GPU node shortly after `podserve delete`. Deleting the `podserve` namespace removes the gateway, and the loop waits until GKE has removed the network endpoint groups it made for it, so `destroy` doesn't fail on the network they hold. `destroy` removes everything except the Terraform state bucket:

```bash
./podserve delete qwen3-8b
kubectl delete namespace podserve
while gcloud compute network-endpoint-groups list --project $PROJECT --filter 'name~^k8s1-.*-podserve-' --format 'value(name)' | grep -q .; do sleep 15; done
terraform -chdir=deploy/terraform destroy
```

## Hugging Face token in Secret Manager

Open models (such as `Qwen/Qwen3-8B`) work with no token. For **gated models** (such as Llama or Gemma):

1. Accept the model's license on huggingface.co.
2. Make your Hugging Face token available in two places — locally via `HF_TOKEN` (used by `podserve plan` and `deploy` to inspect `config.json`) and in Google Cloud Secret Manager (used in the cluster by the operator, which plans the model again, and by the fetch Job when copying weights into GCS):

```bash
export HF_TOKEN=hf_...   # a token from huggingface.co/settings/tokens
printf %s "$HF_TOKEN" | gcloud secrets versions add podserve-hf-token --project $PROJECT --data-file=-
```

`terraform apply` creates the `podserve-hf-token` Secret Manager secret empty so no token ever enters Terraform state. Only the Workload Identity principals of the fetch Job (`podserve-fetch`) and the operator (`podserve-operator`) are granted `roles/secretmanager.secretAccessor`; serving vLLM pods have no access to the secret.

To keep the token when you destroy the platform, put it in a secret of your own and set `hf_token_secret_name` before the first `terraform apply` ([docs/quickstart.md#gated-models](docs/quickstart.md#gated-models)).

## How it works

```mermaid
flowchart LR
  subgraph you["Your machine"]
    cli["podserve CLI"]
    tf["Terraform"]
  end
  hub[("Hugging Face Hub")]
  subgraph gcp["Your GCP project"]
    subgraph gke["GKE Autopilot cluster (private nodes)"]
      ms["ModelService<br/>podserve.dev/v1alpha1"]
      op["podserve operator"]
      job["fetch Job"]
      vllm["vLLM pod<br/>OpenAI-compatible API :8000"]
      gw["Inference Gateway<br/>router + endpoint picker"]
    end
    ilb["Internal load balancer<br/>one address in your VPC"]
    gcs[("Cloud Storage<br/>weights, cache & snapshots")]
    ar["Artifact Registry<br/>Docker Hub mirror + images"]
    sm["Secret Manager<br/>HF token (optional)"]
    mon["Managed Prometheus +<br/>Cloud Monitoring dashboards"]
  end
  tf -- creates --> gke
  tf -- creates --> gcs
  cli -- "1 reads config.json" --> hub
  cli -- "2 applies" --> ms
  ms -- watched by --> op
  op -- "3 starts" --> job
  hub -- weights --> job
  sm -.-> op
  sm -.-> job
  job -- "pinned commit" --> gcs
  op -- "4 creates" --> vllm
  op -- "5 routes" --> gw
  gcs -- "Run:ai Model Streamer" --> vllm
  ar -- image --> vllm
  ilb --> gw -- "by the model field" --> vllm
  vllm -- "/metrics" --> mon
```

`podserve deploy hf://ORG/MODEL` plans and records the model; the in-cluster operator does the rest:

1. **Plans:** reads `config.json` from Hugging Face, validates architecture support for vLLM `v0.32.0`, and computes GPU shape, tensor parallelism, and context length ([`docs/design/profile.md`](docs/design/profile.md)).
2. **Records:** applies a `ModelService` custom resource (`podserve.dev/v1alpha1`) as the source of truth ([`docs/design/modelservice.md`](docs/design/modelservice.md)). From here the CLI only reads the status the operator writes ([`docs/design/operator.md`](docs/design/operator.md)).
3. **Caches:** the operator runs an isolated CPU Kubernetes Job (`images/fetch/`) that copies `.safetensors` weights into your GCS bucket pinned to the commit SHA, skipping the copy on subsequent deploys.
4. **Serves:** the operator applies a Deployment, Service, and `PodMonitoring` resource. GKE Autopilot provisions a spot L4 node when scheduled and releases it after deletion; vLLM runs offline (`HF_HUB_OFFLINE=1`) streaming weights directly from GCS.
5. **Routes:** the operator gives the model an InferencePool, an llm-d endpoint picker, and an HTTPRoute on the shared Gateway, whose body-based router matches the request's `model` field. The model is Ready once four consecutive probes through the Gateway reach it; `deploy` streams each stage (`record` -> `fetch` -> `node` -> `image` -> `loading` -> `route` -> `ready`) with Autopilot's waiting reasons.

A model that can't start, or isn't Ready within its start timeout (30 minutes by default), is stopped with Kubernetes' reason, scaled to zero, and has its gateway objects removed so neither a GPU nor an endpoint picker keeps running. Requests for an unknown, fetching, waking, or stopped model get an OpenAI-style JSON error from podserve's responder (for example, `model_waking` with `Retry-After: 30`); while a model is starting past fetch, the load balancer returns a plain-text `503` until its route is ready.

**Platform design defaults** ([`docs/design/platform.md`](docs/design/platform.md)):
- **Workload Identity Federation:** workloads authenticate directly as Kubernetes service accounts with zero exported service-account keys.
- **Private nodes:** GKE Autopilot nodes have no external IP addresses and reach the internet via Cloud NAT.
- **Supply chain:** upstream vLLM container images are pulled through an Artifact Registry Docker Hub mirror pinned by SHA-256 digest.
- **Internal endpoint:** the gateway is a regional internal Application Load Balancer (`gke-l7-rilb`), with an address in your VPC and none on the internet.

## Baseline performance (v0.1)

Measured on GKE Autopilot in `us-central1` on spot `nvidia-l4` nodes with vLLM `v0.32.0`:

| | Qwen3-8B (1x L4) | Qwen3-14B (2x L4, TP 2) |
|---|---|---|
| First deploy to Ready (incl. Hub -> GCS copy) | 15:48 | 20:22 |
| Redeploy with weights cached in GCS | 7:12 | — |
| Context length selected | 17,408 | 40,960 |
| KV cache: estimated vs vLLM actual | 18,114 vs 19,760 tokens | 52,298 vs 66,496 tokens |
| GPU node released after `podserve delete` | 148 s | 117 s |

Load test (`deploy/examples/loadtest-job.yaml`, Qwen3-8B on 1x L4, 200 prompts of 512 input / 128 output tokens, concurrency 8):
- **TTFT:** p50 `796 ms`, p99 `1,488 ms`
- **Inter-token latency:** p50 `66 ms`
- **Throughput:** `105` output tok/s

v0.1.1's live run measured Qwen3-8B again: first deploy `16:16`, a cached redeploy `3:40`, and the same load test at `105` output tok/s with a median TTFT of `988 ms`. v0.1.2's: first deploy `19:48` (`7:50` of it waiting for a spot node through a stockout), and the load test at `105.6` output tok/s with a median TTFT of `955 ms`. v0.2.0's, with the operator and the gateway: first deploy `12:26` (`2:08` of it waiting for a spot node through a stockout, `15 s` for the route), the load test at `104.9` and `105.7` output tok/s in two runs with a median TTFT of `999` and `1,052 ms`, and a 1,500-token stream through the gateway in `90.8 s`, past the load balancer's 30 s default. v0.2.1's live run measured Qwen3-8B at `12:22` fresh on spot (`15 s` for the route) and `6:55` for a cached on-demand redeploy. v0.3.0's live run scaled Qwen3-8B from 1 to 3 pods under 64 concurrent clients (two extra pods serving `5 min 37 s` after queueing began) and woke an idle model on an on-demand L4 in about 7 minutes (for example, `7:07`: `node 1:59`, `image 0:05`, `loading 4:46`, `route 0:17`). v0.4.0's live run measured Qwen3-8B on one on-demand L4 with default fast loading: first deploy `9:47` and `10:03`, cold-node wake `5:43` and `6:43`, kept-node wake `2:10`, scale-up pod creation to Ready `3:36` and `4:47`, warm-node wake `2:32`, and opt-in Pod snapshot restore `27` to `29 s` from node to Ready. v0.5.0's live run served ten models, each for the first time and on on-demand L4s: first deploys took `7:01` to `11:07` (Qwen3-8B `16:04`, 10 minutes of it waiting for a spot node), wakes from zero took `4:01` for embeddings and `3:30` for the reranker, and Pod snapshots now fit on a `g2-standard-8` (`loading` `99` and `26 s` restored). v0.6.0's live run deployed five LoRA adapters onto Qwen3-8B and Llama 3.1 8B in `37` to `52 s` (`2` to `3 s` pod load), with `12` of `12` open streams kept whole across live add/delete, `96` of `96` requests affinity-routed across two pods, and `4:33` to wake a sleeping base via an adapter request.

## Supported models and GPUs

In v0.6, `podserve deploy` accepts a Hugging Face model when:
- It is a text, vision, embedding or reranker model whose architecture podserve lists and vLLM `v0.32.0` supports.
- Its weights are unquantised, or in a format podserve can size: AWQ, GPTQ, FP8, compressed-tensors, or gpt-oss's MXFP4.
- It ships `.safetensors` weights (pickle `.bin` checkpoints are refused).
- It fits on 1, 2, 4, or 8 `nvidia-l4` GPUs (`podserve plan` also evaluates `nvidia-tesla-a100`, `nvidia-a100-80gb`, and `nvidia-h100-80gb`).

[`docs/support-matrix.md`](docs/support-matrix.md) has every architecture, format, tool-call parser, and LoRA rule, plus the ten base models and five LoRA adapters we ran.

Gated models (such as Llama or Gemma) require a Hugging Face token stored both locally (`HF_TOKEN` for `podserve plan` and `deploy`) and in Secret Manager (`podserve-hf-token` for the operator and fetch Job) — see [Hugging Face token in Secret Manager](#hugging-face-token-in-secret-manager) and [docs/quickstart.md#gated-models](docs/quickstart.md#gated-models).

## Vision and roadmap

The long-term goal is a complete, self-hosted GCP model-serving platform from single-model prototyping to multi-tenant GPU/TPU production:

| Release | Scope |
|---|---|
| v0.1 | One model, one command: Terraform platform, CLI planner & deployer, text models on spot L4, Cloud Monitoring dashboard |
| v0.1.1 | Hardening: `deploy` fails fast and says why, `podserve status`, `go install` from the tag |
| v0.1.2 | GPU quota check in `plan` and `deploy`, cost-attribution labels, fixes from public validation |
| v0.2 | Kubernetes operator reconciling `ModelService`, GKE Inference Gateway: many models behind one endpoint inside the VPC (`v0.2.1`: stopped-model cleanup, JSON logs, build trim) |
| v0.3 | Autoscaling & scale-to-zero: scale on load, scale to zero when idle and wake on request, cold-start and capacity dashboards |
| v0.4 | Fast loading: compile cache and faster weight reads, `ModelCache`, pipelined copy, the route kept through a sleep; opt-in Pod snapshots and warm node |
| v0.5 | Vision, embeddings, rerankers, quantised weights, tool calling, and a support matrix |
| **v0.6** | LoRA adapters: many adapters on one base model, each with its own name on the endpoint |
| v0.7 | Multi-tenancy & GPU quotas, API keys & rate limits, model governance, Model Armor integration |
| v0.8 | Web console: model catalogue, deploy wizard, and interactive playground |
| v0.9 | Canary rollouts, automated benchmarking, latency SLOs, alerts, and cost dashboard |
| v1.0 | General availability: upgrade path, end-to-end CI, signed releases, security hardening |
| v1.1 | Cloud TPU serving, unified GPU and TPU fleet behind one endpoint |
| v1.2 | Multi-cluster & multi-region routing, multi-host models, disaggregated prefill/decode |

## Repository layout

| Path | Contents |
|---|---|
| [`cmd/podserve`](cmd/podserve), [`pkg/`](pkg), [`internal/`](internal) | Go CLI, `ModelService`/`Adapter`/`ModelCache` API types & validation, HF Hub client, GPU memory profiler, quota check, K8s renderer & client, offline test fakes |
| [`cmd/podserve-operator`](cmd/podserve-operator), [`pkg/operator`](pkg/operator) | Go operator: the `ModelService`, `Adapter` and `ModelCache` reconcile, the gateway's responder and forwarder |
| [`catalog/`](catalog) | GPU specs (`gpus.yaml`), model kinds (`kinds.yaml`), supported vLLM architectures and LoRA rules, and live-proven models (`proven-live.yaml`) |
| [`config/crd/`](config/crd) | Generated `ModelService`, `Adapter` and `ModelCache` CustomResourceDefinitions |
| [`deploy/terraform`](deploy/terraform) | GCP platform Terraform modules and offline `terraform test` suite |
| [`deploy/examples`](deploy/examples) | Example vLLM `vllm bench serve` Kubernetes Job |
| [`images/fetch`](images/fetch) | Python fetch Job image (`fetch.py`) and unit tests |
| [`images/operator`](images/operator) | The operator's container image, built by `podserve init` with Cloud Build |
| [`dashboards/`](dashboards) | Cloud Monitoring dashboard JSONs (model service, capacity, cold start) |
| [`docs/`](docs) | [Quickstart guide](docs/quickstart.md), [support matrix](docs/support-matrix.md), and component design contracts ([`docs/design/`](docs/design)) |
| [`hack/`](hack) | Contributor utilities (CRD field extractor, support-matrix generator, quickstart runner, cleanup checker, vLLM metadata extractors) |
| [`tests/`](tests), [`testdata/`](testdata) | Offline test & lint suites, recorded HF fixtures, and golden files |

## Development and testing

Everything builds and runs offline once Go modules, PyYAML, and Terraform providers are cached locally:

```bash
# One-time Terraform provider mirror for offline tests/lint
terraform -chdir=deploy/terraform providers mirror "$HOME/.cache/podserve/tf-mirror"

# Build, test, and lint offline
go build ./...
bash tests/run.sh
bash tests/lint.sh
```

## Contributing, contact, and security

- **Contributing:** See [CONTRIBUTING.md](CONTRIBUTING.md) for workflow, code generation, and testing expectations.
- **Maintainer contact:** [dev@podserve.dev](mailto:dev@podserve.dev) or open a GitHub issue.
- **Security:** Please report vulnerabilities privately to [dev@podserve.dev](mailto:dev@podserve.dev) rather than opening a public issue—see [SECURITY.md](SECURITY.md).

## License

Licensed under the [Apache License, Version 2.0](LICENSE).
