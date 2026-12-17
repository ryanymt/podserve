# Quickstart: serve a Hugging Face model on GKE

This is the README's quickstart with each step explained. The commands are the same and in the same
order. A few optional extras are marked as such. Times are from real benchmark runs in `us-central1`.

**What you'll have at the end:** Qwen3-8B on a spot NVIDIA L4 in a private GKE Autopilot cluster in
your project, answering OpenAI-compatible requests. Then you'll remove all of it.

## Before you start

- **A GCP project with billing linked.** Terraform enables the APIs it needs.
- **GPU quota.**
  - Spot ("preemptible") NVIDIA L4 GPUs in your region: at least 1 for Qwen3-8B, 2 for Qwen3-14B.
  - `podserve plan` shows it (step 7), and `deploy` refuses when the limit is 0. You can also check
    it in the console under *IAM & Admin → Quotas*, searching for "Preemptible NVIDIA L4 GPUs".
- **Tools:**
  - [gcloud](https://cloud.google.com/sdk/docs/install).
  - Terraform ≥ 1.14.
  - Go ≥ 1.26, to build the CLI.
  - `kubectl` and `gke-gcloud-auth-plugin`: `gcloud components install kubectl
    gke-gcloud-auth-plugin`, or your package manager.
- **Organisation policies.** podserve creates no service-account keys and gives nodes no external
  IPs. It has been tested in one project whose organisation policies were relaxed, so a stricter
  organisation may block a step. If `terraform apply` fails on a constraint, please open an issue
  with the constraint's name.

## 1. Sign in

```bash
gcloud auth login
gcloud auth application-default login
```

- `gcloud auth login` is for gcloud itself and for `podserve`, which uses gcloud's credentials
  through your kubeconfig.
- Application-default credentials are what Terraform uses.

## 2. Get podserve and build the CLI

```bash
git clone https://github.com/ryanymt/podserve.git
cd podserve
go build -o podserve ./cmd/podserve
```

Run every later command from this directory. `podserve init` builds two images from here:
`images/fetch/` and `images/operator/`.

## 3. Choose your project and region

```bash
export PROJECT=my-gcp-project REGION=us-central1
```

Every command below names the project explicitly, so your gcloud default project doesn't matter.

## 4. A bucket for Terraform's state

```bash
gcloud storage buckets create gs://$PROJECT-podserve-tfstate --project $PROJECT --location $REGION --uniform-bucket-level-access --public-access-prevention
gcloud storage buckets update gs://$PROJECT-podserve-tfstate --versioning
```

- Terraform keeps its state here rather than on your laptop. Anyone on your team can run the next
  apply or destroy.
- Versioning keeps old copies of the state.
- `terraform destroy` doesn't remove this bucket. Delete it yourself when you're done for good
  (see [Clean up](#8-clean-up)).

## 5. Create the platform

```bash
printf 'project_id = "%s"\nregion     = "%s"\n' $PROJECT $REGION > deploy/terraform/terraform.tfvars
terraform -chdir=deploy/terraform init -backend-config="bucket=$PROJECT-podserve-tfstate"
terraform -chdir=deploy/terraform apply
terraform -chdir=deploy/terraform output -json > platform.json
```

`apply` shows its plan and asks for `yes`. It takes about **10 minutes**; the cluster is 8 of them.
It creates:
- **Network:** a VPC, a private subnet with Cloud NAT and Private Google Access, and a proxy-only
  subnet for the internal load balancer. Nodes have no public IPs.
- **Cluster:** a regional GKE Autopilot cluster with private nodes and Workload Identity. Its
  control plane is reached through its DNS endpoint.
- **Storage:** a Cloud Storage bucket for model weights.
- **Artifact Registry:** a Docker Hub mirror (the vLLM image comes through it) and a repository
  for podserve's own images.
- **Secret Manager:** a secret for a Hugging Face token. It is empty; you need it only for gated
  models.
- **Identity:** permissions for the three workloads (`podserve-fetch`, `podserve-model`,
  `podserve-operator`), as Workload Identity principals, so there are no service-account keys.
  Plus a node service account and a Cloud Build service account.
- **Monitoring:** the Cloud Monitoring dashboard "podserve - model service".

It creates **no GPU capacity.** Autopilot adds a GPU machine when a model's pod asks for one, and
removes it when the pod goes.

`platform.json` holds the outputs that `podserve init` reads: bucket and repository names, and the
like. It holds no secrets.

## 6. Connect and prepare the cluster

```bash
gcloud container clusters get-credentials podserve --region $REGION --project $PROJECT --dns-endpoint
./podserve init --config platform.json
```

- `get-credentials` writes a kubeconfig entry for the cluster's DNS endpoint and makes it the
  current context.
- `podserve init` takes a few minutes. It builds two images with Cloud Build into your registry:
  the fetch job's and the operator's.
- Then it installs:
  - the `ModelService` CRD, the `podserve` namespace and a ConfigMap with the platform settings;
  - the operator, which deploys and watches your models;
  - the gateway: one internal endpoint for every model, routed by the request's `model`.
- GKE takes about 10 minutes to give the gateway its address. `init` doesn't wait for it.

It ends with:

```text
podserve is ready. Next: podserve deploy hf://Qwen/Qwen3-8B
```

## 7. Serve a model

```bash
./podserve plan hf://Qwen/Qwen3-8B --project $PROJECT --region $REGION
./podserve deploy hf://Qwen/Qwen3-8B
```

`plan` reads the model's `config.json` from the Hub and shows what `deploy` would do. It needs no
GPU and doesn't touch the cluster. Its last line is your project's spot L4 quota in the region: the
limit, how many are in use, and how many are free for this model:

```text
Model:        Qwen/Qwen3-8B @ b968826d9c46 (text-generation, apache-2.0)
Architecture: Qwen3ForCausalLM (supported by vLLM v0.32.0)
Weights:      15.3 GiB, served as bfloat16
GPU:          1x nvidia-l4 on g2-standard-8 (6 CPU, 24Gi)
Parallelism:  tensor-parallel 1
Context:      17408 tokens (model maximum 40960)
KV cache:     2.5 GiB, 18114 tokens, 1 sequence(s) at full context
Deployable:   yes
Quota:        spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-gcp-project: limit 16, in use 0, free 16, need 1
```

`deploy` checks the same quota before it creates anything (from the project and region `init`
saved). With a limit of 0 it refuses and exits 3; when fewer are free than it needs, it warns and
goes on, since quota in use can free up. `deploy` prints each stage as it happens. Measured, the first time:

| Stage | Took | What's happening |
|---|---|---|
| `fetch` | 4:58 | A Job copies 16 GB of safetensors from the Hub into your bucket, pinned to the commit |
| `node` | 2:13 | Autopilot provisions a spot g2-standard-8 with one L4 |
| `image` | 0:05 | The node pulls vLLM through your Docker Hub mirror (about 2 min on a cold mirror) |
| `loading` | 4:47 | vLLM streams the weights from GCS, profiles memory, and warms up |
| `route` | 0:15 | The operator probes the model through the gateway until a request reaches it |
| **Ready** | **12:22** | Total wall time (including 4 s to record the `ModelService`) |

A second deploy of the same model and revision skips the copy: a cached redeploy took 6:55
(on-demand: `fetch` 0:05, `node` 1:53, `image` 0:05, `loading` 4:36, `route` 0:11).

While it waits, `deploy` also prints why, under the current stage, each time the reason changes.
Two examples:
- `TriggeredScaleUp: Autopilot is adding a node`;
- `TerminationByKubelet: Pod was terminated in response to imminent node shutdown.` when a spot node
  is reclaimed and the pod starts again elsewhere.

If the pod goes back to an earlier stage, for example to `node` after a reclaim, that stage's line
prints again.

If the model can't start, `deploy` doesn't wait out its timeout:
- it stops within a minute or two;
- it scales the model to zero, so the GPU is released;
- it prints the reason and exits 7.

See [When something goes wrong](#when-something-goes-wrong). `./podserve status qwen3-8b` shows a
model's phase, its stage and the reason at any time.

The operator does the work; `deploy` shows its progress. The load balancer programs a new model's
route in the background while the pod starts, so the final `route` stage typically finishes in
under a minute (measured 5–46 s) once vLLM is serving.

### Talk to it

The gateway is internal: reachable from inside your VPC, not from the internet. From your machine,
forward a port to it. Leave this running in a second terminal:

```bash
./podserve port-forward
```

Then:

```bash
curl localhost:8000/v1/models
curl localhost:8000/v1/chat/completions -H 'Content-Type: application/json' -d '{"model":"Qwen/Qwen3-8B","messages":[{"role":"user","content":"In one sentence: what is Kubernetes? /no_think"}],"max_tokens":80,"temperature":0}'
```

- The model name in requests is the Hugging Face repo id. It picks the model: every model you
  deploy answers on the same endpoint.
- A model that isn't deployed gets an OpenAI-style 404 that lists the deployed ones.
- Streaming (`"stream": true`) works too.
- `/no_think` turns off Qwen3's reasoning block for a short answer.

`./podserve list` shows what's deployed, with its GPUs, phase and endpoint.

### The dashboard

In the Cloud Console, open *Monitoring → Dashboards → podserve - model service* and pick the model
in the `model_name` filter at the top. It shows:
- time to first token, inter-token latency and end-to-end latency (p50/p95/p99)
- requests per second, and prompt and generation tokens per second
- requests running and waiting, and KV cache use
- prefix-cache hit rate and preemptions

### Optional: scale with the load, and to zero

By default a model runs a fixed number of pods (one), each on its own GPU, until you delete it. To let it grow with the load and cost
no GPU when nobody uses it:

```bash
./podserve deploy hf://Qwen/Qwen3-8B --min-replicas 0 --max-replicas 3 --idle-after 15m
```

- **Under load,** more pods start when requests queue, up to `--max-replicas`. Each needs a GPU from your quota. They go again
  after 5 quiet minutes. A new pod takes as long as a first start without the download: 5 min 37 s in our run.
- **With no request for `--idle-after`,** the model goes to sleep: no pods, and Autopilot removes the GPU node. `./podserve
  status qwen3-8b` says `Idle`. The smallest value is 5 minutes.
- **The next request wakes it.** It takes minutes, not seconds (about 7 in our runs, on demand, and longer when no GPU is free), and until then clients
  get a `503`. Retry on it, unless its code is `model_stopped`. `status` shows how long each stage took.
- **With `--min-replicas 1`** the model scales out, and always keeps one pod.

Running this on a model that has a fixed number of pods restarts its pods.

**The other two dashboards:** *podserve - capacity* shows pods asked for against ready, node startup time, and wakes and sleeps.
*podserve - cold start* shows the seconds of each stage of a model's latest start.

### Optional: a bigger model on two GPUs

```bash
./podserve deploy hf://Qwen/Qwen3-14B
```

The plan picks two L4s with tensor parallelism and the model's full 40,960-token context. It took
20:22 to Ready the first time. When you're done with it, `./podserve delete qwen3-14b`.

## 8. Clean up

```bash
./podserve delete qwen3-8b
kubectl delete namespace podserve
while gcloud compute network-endpoint-groups list --project $PROJECT --filter 'name~^k8s1-.*-podserve-' --format 'value(name)' | grep -q .; do sleep 15; done
terraform -chdir=deploy/terraform destroy
```

- **The namespace goes first,** and the gateway with it. GKE removes the gateway's load balancer and
  its network endpoint groups (NEGs) a few minutes later. The loop waits for the NEGs, since
  `destroy` can't delete the network while one is left.

- **`podserve delete`** removes the model's objects. Its pods are gone in seconds, and Autopilot
  releases the GPU machine about two minutes later. The cached weights stay in the bucket.
- **`destroy`** asks for `yes` and takes about **6 minutes**. It removes everything `apply` created,
  model bucket included.
- **What remains:**
  - the Terraform state bucket from step 4: `gcloud storage rm -r gs://$PROJECT-podserve-tfstate`
    removes it;
  - the APIs Terraform enabled, which stay on.

## Gated models

Some models, such as Llama and Gemma, need you to accept a licence on huggingface.co first. To
serve one:

1. Accept the licence on the model's Hugging Face page.
2. Make the token available to podserve, in two places:

```bash
export HF_TOKEN=hf_...   # a token from huggingface.co/settings/tokens
printf %s "$HF_TOKEN" | gcloud secrets versions add podserve-hf-token --project $PROJECT --data-file=-
```

- The CLI uses `HF_TOKEN` to read the model's config when planning.
- Both the operator (`podserve-operator`, when it plans the model against the Hub) and the fetch
  Job (`podserve-fetch`, when it copies the weights) read the secret from Secret Manager. Only
  those two Kubernetes service accounts are granted access to it; the serving pods (`podserve-model`)
  are not.

This path is covered by tests but hasn't yet been run against the live Hub.

## When something goes wrong

| What you see | What it means |
|---|---|
| `deploy` sits at `node` and prints `FailedScaleUp` or `NotTriggerScaleUp` | Autopilot can't add a GPU node: no spot L4 is free in your region right now, or the project has no L4 quota there. `deploy` appends an `(autoscaler: …)` suffix from the cluster autoscaler's logs naming the cause (quota vs. stockout). It keeps trying. Wait, check your L4 quota, try another region, or deploy on demand with `--spot=false`, which needs on-demand L4 quota. |
| `podserve: platform not initialised` | Run `./podserve init --config platform.json` against this cluster. |
| `podserve plan` refuses a model | The message names the reason: not a text-generation model, an architecture vLLM doesn't support, no safetensors, gated without a token, or too big for 8 L4s. |
| `deploy` prints `TerminationByKubelet` | A spot node was reclaimed. Kubernetes starts the pod again on a new node, and `deploy` keeps waiting. |
| `deploy` exits 7: `failed to start` | The model can't start, and the message says why. For a crash loop it shows the exit code and the last lines of vLLM's log; a wrong `extraArgs` value is the usual cause. The model is stopped (scaled to zero) so its GPU is released. Fix it and run `deploy` again, or `podserve delete` it. |
| `deploy` times out (exit 5) | The message names the stage and the last reason seen, and the model is stopped. `./podserve status <name>` shows the record; `kubectl -n podserve get pods,events` shows the detail. |
| `terraform apply` fails on an organisation policy constraint | Your organisation blocks something the platform needs. Please open an issue with the constraint's name. |
