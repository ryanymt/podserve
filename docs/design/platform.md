# Platform contract

It fixes the names, layouts and interfaces that tie together Terraform
(`deploy/terraform/`), the CLI (`cmd/podserve`), the fetch job (`images/fetch/`) and the serving pods.
`pkg/platform/platform.go` is its code; the two must agree.

## Names (fixed, D-024)

| What | Value |
|---|---|
| Namespace | `podserve` |
| Settings ConfigMap | `podserve/podserve-platform` |
| Fetch identity (KSA) | `podserve/podserve-fetch` |
| Serving identity (KSA) | `podserve/podserve-model` |
| Operator identity (KSA, v0.2) | `podserve/podserve-operator` |
| Endpoint pickers' identity (KSA, v0.2) | `podserve/podserve-epp` |
| Body-based router's identity (KSA, v0.2) | `podserve/podserve-router` |
| Gateway (v0.2) | `podserve/podserve-gateway`, class `gke-l7-rilb`, HTTP on 80 |
| Server-side apply field manager | `podserve` |
| Serving port | `8000` (vLLM's OpenAI server) |
| Operator metrics port (v0.3) | `8082`, at `/metrics` |
| Probe header (v0.3) | `X-Podserve-Probe`: the operator's own requests through the gateway (`operator.md`) |
| GCS completion marker | `_PODSERVE_COMPLETE` |

All of podserve's objects live in the `podserve` namespace. `deploy` refuses any other. Terraform's
Workload Identity grants name these service accounts, so they are constants, not settings.

**The model bucket's name** is `<NAME>-models-<HASH>`: the platform name (`podserve` by default),
then the first 12 hex characters of `sha256(<PROJECT_ID>)` (D-031). vLLM shows its `--model` path,
`gs://<BUCKET>/…`, as `root` in `/v1/models`, so the name must not reveal the project ID. The hash
is fixed per project, so a re-apply keeps the bucket. For `my-project` it is
`podserve-models-1c7cd944c28c`.

## The `podserve-platform` ConfigMap

Written by `podserve init`. Every key is required, except `operatorImage` when reading (a v0.1
ConfigMap has none).

| Key | Example | Source |
|---|---|---|
| `project` | `my-project` | Terraform output `project_id` |
| `region` | `us-central1` | Terraform output `region` |
| `bucket` | `podserve-models-1c7cd944c28c` | Terraform output `model_bucket` (below) |
| `vllmImage` | `us-central1-docker.pkg.dev/my-project/podserve-dockerhub/vllm/vllm-openai@sha256:befccf0e…` | Terraform output `dockerhub_mirror` + the digest pinned in `pkg/platform` |
| `fetchImage` | `us-central1-docker.pkg.dev/my-project/podserve/fetch@sha256:…` | built by `podserve init` (D-023), or `--fetch-image` |
| `hfTokenSecret` | `projects/my-project/secrets/podserve-hf-token` | Terraform output `hf_token_secret` (no version) |
| `operatorImage` | `us-central1-docker.pkg.dev/my-project/podserve/operator@sha256:…` | built by `podserve init` (v0.2, D10), or `--operator-image` |

The pinned vLLM image is `vllm/vllm-openai:v0.32.0` = `sha256:befccf0e7e4089aa23926bb6f887a85c0d46c2a99e6de5c5ffdf5cb7957c5b34`
(the multi-arch index digest). It needs NVIDIA driver 580 or later (CUDA 13.0, compatibility mode off).

## Terraform outputs consumed by `podserve init --config`

`podserve init --config FILE` reads `terraform output -json` and needs these outputs, each with a
`value`: `project_id`, `region`, `model_bucket`, `dockerhub_mirror` (the remote repo's path,
`REGION-docker.pkg.dev/PROJECT/REPO`), `images_repo` (the standard repo's path), `hf_token_secret`,
`build_service_account` (email), `cluster_name`.

## IAM (D-013, D-023)

Granted by Terraform to Workload Identity Federation principals, with no Google service accounts for
workloads:

| Principal | Roles | Scope |
|---|---|---|
| `…/subject/ns/podserve/sa/podserve-fetch` | `roles/storage.objectAdmin`, `roles/storage.legacyBucketReader` | model bucket |
| `…/subject/ns/podserve/sa/podserve-fetch` | `roles/secretmanager.secretAccessor` | the HF-token secret |
| `…/subject/ns/podserve/sa/podserve-model` | `roles/storage.objectViewer`, `roles/storage.legacyBucketReader` | model bucket |
| `…/subject/ns/podserve/sa/podserve-operator` | `roles/secretmanager.secretAccessor` | the HF-token secret (v0.2, D9) |
| `…/subject/ns/podserve/sa/podserve-operator` | `roles/logging.viewer` | the project: the autoscaler's visibility log (v0.2, D16) |

`roles/storage.legacyBucketReader` is required. Run:ai Model Streamer's GCS client calls
`get_bucket()` before listing files, and that needs `storage.buckets.get`, which no object role includes.
Without it vLLM crash-loops with a 403 (discovered during live cluster testing).

Two Google service accounts exist for infrastructure only:
- **The node service account:** on the project, `roles/container.defaultNodeServiceAccount`,
  `roles/logging.logWriter`, `roles/monitoring.metricWriter`, `roles/monitoring.viewer` and
  `roles/autoscaling.metricsWriter`; plus `roles/artifactregistry.reader` on the two repositories.
- **The Cloud Build service account** (D-023): `roles/artifactregistry.writer` on the images repo,
  `roles/logging.logWriter`, and `roles/storage.objectAdmin` and `roles/storage.legacyBucketReader`
  on the model bucket for the staging prefix `_build/`. `gcloud builds submit` needs
  `storage.buckets.get` on the staging bucket, which no object role grants (found live in T11).

## GCS layout

```
gs://BUCKET/
  models/hf/ORG/MODEL/SHA/            one pinned revision (vLLM's --model is this, with a trailing /)
    config.json, *.safetensors, tokenizer files, ...
    _PODSERVE_COMPLETE                written last by the fetch job
  _build/                             Cloud Build source staging (D-023)
```

`ModelURI(bucket, repo, sha)` = `gs://BUCKET/models/hf/ORG/MODEL/SHA/`.

## Labels

Every object podserve creates carries `app.kubernetes.io/managed-by: podserve`. The others are listed
below.

| Label | On | Value |
|---|---|---|
| `podserve.dev/model` | ModelService children and the serving pods; never the endpoint picker's pods, or the InferencePool would select them (D11) | the ModelService name |
| `podserve.dev/endpoint-picker-for` | the endpoint picker's pods | the ModelService name |
| `podserve.dev/revision` | ModelService children, fetch Job | the commit SHA |
| `app.kubernetes.io/component` | Deployment and its pods: `server`; fetch Job and its pod: `fetch` | |
| `podserve.dev/fetch` | fetch Job and its pod | `FetchHash(repo, sha)` |

### GCP labels (P03 D5)

So podserve's spend can be read on its own in a shared project, Terraform labels every resource it
creates that takes labels, through the google provider's `default_labels`:

| Label | Value |
|---|---|
| `managed-by` | `podserve` |
| `podserve-install` | the platform name, `var.name` (`podserve` by default) |

- **Labelled:** the cluster, the model bucket, both Artifact Registry repositories and the HF-token
  secret: every resource in `deploy/terraform/` whose type takes labels in provider 8.8.1.
- **Not labelled, since they take none:** the network, subnet, router, Cloud NAT, IAM grants,
  service accounts, the dashboard, and the load balancers GKE creates. Their cost is read from
  their SKUs.
- **GKE cost allocation** is on (`cost_management_config`), so billing can break the cluster's cost
  down by namespace and by Kubernetes label (`podserve.dev/model`).

## The cluster (v0.3, P05 D2, D11)

- **Version:** GKE 1.37 or later, from the REGULAR channel (`min_master_version = "1.37"`). The
  adapter that reads a metric straight from the pods, and its `AutoscalingMetric` kind, need
  1.37.0-gke.3100000. The kind's CRD appears about two minutes after the cluster does (P05 T1).
- **Monitoring** (`monitoring_config`): the system components and GKE's managed kube-state-metrics,
  from which the capacity dashboard reads pods, Deployments and HPAs, with managed Prometheus on.
  Naming any component replaces GKE's defaults, so Terraform lists every one it wants.
- **Autopilot switches on the HPA performance profile** by itself. podserve sets nothing for it.

## The gateway (v0.2, D11, D19)

Checked live in P03 T9 (`testdata/gateway/` holds the manifests that ran). `pkg/render`'s
`Gateway…` functions render these objects (T12); `init` applies the install-wide ones, and the
operator the per-model ones.

**Images** (llm-d v1.0.0, pinned by digest in `pkg/platform`, pulled through Cloud NAT):

| Constant | Image |
|---|---|
| `EPPImage` | `ghcr.io/llm-d/llm-d-router-endpoint-picker@sha256:024188e998f516879f68532016ca24fabca00afbdcc2af9a61b17634e197df2c` |
| `RouterImage` | `ghcr.io/llm-d/llm-d-inference-payload-processor@sha256:96e88e235f5388020c934f52e8385cce3f085fb0903a7ae8ce8c94b748273a88` |

**Install-wide objects** (applied by `podserve init`), all in `podserve`:

| Object | Name | Contents |
|---|---|---|
| Gateway | `podserve-gateway` | `gatewayClassName: gke-l7-rilb`; one listener `http`, `HTTP`, port 80 |
| HTTPRoute (the catch-all) | `podserve-catch-all` | parent `podserve-gateway`; one rule, `PathPrefix /`, to Service `podserve-responder` port 8081 (D19) |
| ConfigMap | `podserve-router` | key `config.yaml`: the payload processor's config (below) |
| ServiceAccount, Role, RoleBinding | `podserve-router` | the router reads ConfigMaps in `podserve`: get, list, watch |
| Deployment | `podserve-router` | the router (below) |
| Service | `podserve-router` | port 9004 (`appProtocol: HTTP2`) to the pods' 9004 |
| GCPRoutingExtension | `podserve-router` | target the Gateway; one extension: `authority: myext.com` (the upstream chart's, as T9 ran it), `timeout: 1s`, events `RequestHeaders`, `RequestBody`, `RequestTrailers`, `requestBodySendMode: FullDuplexStreamed`, backend Service `podserve-router` port 9004 |
| HealthCheckPolicy | `podserve-router` | target Service `podserve-router`; gRPC on fixed port 9005; logging on |
| ConfigMap | `podserve-epp` | key `plugins.yaml`: the endpoint pickers' shared config (below) |
| ServiceAccount, Role, RoleBinding | `podserve-epp` | the pickers' shared identity: pods get/list/watch; `inferencepools` (`inference.networking.k8s.io`) get/list/watch; `inferenceobjectives`, `inferencemodelrewrites` (`llm-d.ai`) get/list/watch |

**The router** runs **two replicas** (owner, T9 checkpoint):
- **Rollout:** `RollingUpdate` with `maxUnavailable: 0` and `maxSurge: 1`, and `minReadySeconds:
  180`. It fails closed, and T9's single pod, once replaced, failed every request for minutes.
- **On two nodes** (v0.3, P05 T23): a `topologySpreadConstraints` entry on `kubernetes.io/hostname`, with `maxSkew: 1`,
  `minDomains: 2`, `DoNotSchedule`, and `matchLabelKeys: [pod-template-hash]`. In T19 both pods were on one VM when Google
  moved it to another host, and every request failed for two seconds. `minDomains` counts a missing second
  node as an empty one; without it, a new cluster's only node gets both pods.
- **The container `router`:** `RouterImage`, args `--config-file /config/config.yaml --v=2
  --tracing=false`, env `NAMESPACE` from the pod's namespace, ports 9004 and 9005, requests 250m
  CPU and 512Mi.
- **The config,** in its ConfigMap:
  ```yaml
  apiVersion: llm-d.ai/v1alpha1
  kind: PayloadProcessorConfig
  plugins:
  - type: body-field-to-header
    parameters: {fieldName: model, headerName: X-Gateway-Model-Name}
  - type: base-model-to-header
  profiles:
  - name: default
    plugins:
      request:
      - pluginRef: body-field-to-header
      - pluginRef: base-model-to-header
  ```

**The endpoint pickers' shared config** (`podserve-epp`, key `plugins.yaml`):
```yaml
apiVersion: llm-d.ai/v1
kind: EndpointPickerConfig
plugins:
- type: queue-scorer
- type: kv-cache-utilization-scorer
- type: prefix-cache-scorer
- type: metrics-data-source
  parameters: {scheme: http, path: /metrics, insecureSkipVerify: true}
- type: core-metrics-extractor
schedulingProfiles:
- name: default
  plugins:
  - {pluginRef: queue-scorer, weight: 2}
  - {pluginRef: kv-cache-utilization-scorer, weight: 2}
  - {pluginRef: prefix-cache-scorer, weight: 3}
```

**Per-model objects** (created by the operator, owned by the ModelService `NAME`; `modelservice.md`).
When the model stops, the operator deletes all six, the HTTPRoute first, and a restart creates them
again (`operator.md`, step 3; P04 D1):

| Object | Name | Contents |
|---|---|---|
| InferencePool | `NAME` | `targetPorts: [{number: 8000}]`, `appProtocol: http`, selector `podserve.dev/model: NAME`, `endpointPickerRef: {name: NAME-epp, port: {number: 9002}, failureMode: FailOpen}` |
| Deployment (picker) | `NAME-epp` | one replica, `Recreate`; pods labelled `podserve.dev/endpoint-picker-for: NAME`, never the model label (D11), and annotated `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"` (v0.3, below); service account `podserve-epp`; the container `epp` below |
| Service (picker) | `NAME-epp` | selector `podserve.dev/endpoint-picker-for: NAME`; ports `grpc-ext-proc` 9002 and `http-metrics` 9090, no `appProtocol` (as T9 ran it) |
| HealthCheckPolicy | `NAME` | target the InferencePool; HTTP `GET /health` on 8000, `timeoutSec: 2`, `checkIntervalSec: 2` |
| GCPBackendPolicy | `NAME` | target the InferencePool; `timeoutSec: 300` (T9: without it streams stop at 31 s), logging on; with `spec.autoscaling`, `connectionDraining` ("Finishing requests") |
| HTTPRoute | `NAME` | parent `podserve-gateway`; one rule matching header `X-Gateway-Model-Name` exactly equal to the served model name, `PathPrefix /`, to the InferencePool `NAME` |

- **The picker's container `epp`:** `EPPImage`.
- **Its args:** `--pool-name NAME --pool-namespace podserve --pool-group inference.networking.k8s.io
  --zap-encoder json --config-file /config/plugins.yaml --grpc-health-port 9003 --v=2
  --tracing=false --metrics-endpoint-auth=false`.
- **Its env:** `NAMESPACE` and `POD_NAME` from the pod.
- **Its ports:** 9002, 9003 and 9090.
- **Its probes:** gRPC on 9003, liveness service `liveness`, readiness service `readiness`.
- **Its resources:** requests 500m CPU and 1Gi; T9 measured about 130m and under 100Mi.
- **Its volume:** the ConfigMap `podserve-epp` at `/config`.
- **The autoscaler leaves it where it is** (v0.3, P05 T23): `safe-to-evict: "false"`, which Autopilot honours for at least 7 days
  and doesn't charge for. In T19 the autoscaler moved the model's only picker to another zone to save a node. Requests went
  on without it (`FailOpen`), but GKE then set its backend up again, and the load balancer cut the 23 answers it was
  streaming. A lost node, or a system pod that needs the room, still moves a picker.
- **No InferenceObjective CRD** is installed; the picker runs without it (T9).

## Autoscaling (v0.3, P05 D3, D15)

A model whose `spec.autoscaling.maxReplicas` is above its floor (`modelservice.md`) has two more
objects, created by the operator and owned by the ModelService `NAME`. `pkg/render`'s `Autoscaling`
renders them:

| Object | Name | Contents |
|---|---|---|
| AutoscalingMetric (`autoscaling.gke.io/v1beta1`) | `NAME` | one `pod` entry: selector `podserve.dev/model: NAME`, one container entry with `endpoint: {port: 8000, path: /metrics}` and two gauges: `name: requests-waiting`, `prometheusMetricName: vllm:num_requests_waiting`, then `name: kv-cache-usage`, `prometheusMetricName: vllm:kv_cache_usage_perc` |
| HorizontalPodAutoscaler (`autoscaling/v2`) | `NAME` | target Deployment `NAME`; `minReplicas` the floor, never 0; `maxReplicas` the ceiling; two `Pods` metrics with an `AverageValue` target: `autoscaling.gke.io\|NAME\|requests-waiting`, 2, then `autoscaling.gke.io\|NAME\|kv-cache-usage`, 0.9 (`900m`); `behavior`: scale up at once (`stabilizationWindowSeconds: 0`), scale down on the highest of the last 5 minutes (300) |

- **Two metrics, because the queue alone can't say when a pod may go** (T1). The HPA takes the larger of
  the two counts.
  - **The queue adds a pod.** A request waits when a pod's batch is full, which another pod relieves. It
    is 0 for every load that fits, so it says nothing about a pod that is still needed.
  - **KV-cache usage keeps one.** At 0.9, two pods stay while their average has passed 45 % in the last
    5 minutes, and three while it has passed 60 %: the rest couldn't take the load. It doesn't add a pod
    by itself, because the HPA ignores differences under 10 %: it would take an average above 99 %.
  - **Its limit:** it works where the cache is what fills a batch, as on an L4. A GPU with much more
    memory can reach vLLM's limit on the batch (256 requests, or 1,024 from 70 GB of GPU memory) with
    the cache half empty, and then only the window delays a scale-in.
- **Not llm-d's queue metric** (`llm_d_epp_flow_control_queue_size`). It needs the picker's flow
  control, off by default, and is also 0 until the pool is saturated. GKE's adapter reads only the scaled
  model's own pods, not the picker's.
- **The path:** GKE's own adapter scrapes each pod and hands the HPA the value. Cloud Monitoring and
  an adapter of ours are not in it.
- **The Deployment has no `spec.replicas`** while `spec.autoscaling` is set, even when the ceiling is
  the floor: server-side apply would otherwise put the count back over the HPA's on every pass. The
  count changes only through the Deployment's `scale` subresource: the HPA's own calls, and the
  operator's for a start, a sleep, a wake and a stop (`operator.md`).
- **With no Ready pod** the HPA does nothing (`ScalingActive: False`; don't depend on the reason): it
  leaves a count of 0 alone, and it doesn't raise a count to its own minimum either. It resumes with the
  first Ready pod. So a sleep and a stop keep both objects, and the operator sets the count to the floor
  itself at every start and wake.
- **The order:** the AutoscalingMetric is applied before the HPA. When the model no longer scales out,
  the operator deletes both, the HPA first.

**Finishing requests (v0.3, P05 D3).** By default vLLM aborts its running requests when its pod is told to
stop. A model with `spec.autoscaling` loses pods while it serves, so its pods finish those requests first.
Three settings do it, and a model without `spec.autoscaling` has none of them, so that an upgrade restarts
no v0.2 model:

| Setting | On-demand | Spot |
|---|---|---|
| vLLM's `--shutdown-timeout`, the last of podserve's own arguments | 120 | 20 |
| the pod's `terminationGracePeriodSeconds` (25 without `spec.autoscaling`) | 130 | 25 |
| `connectionDraining.drainingTimeoutSec` in the model's GCPBackendPolicy | 120 | 20 |

- **A pod with nothing to finish stops at once,** in about 5 seconds. Otherwise it stops after its last
  request. What isn't finished by the timeout is aborted.
- **Spot gets 20 s** because GKE caps a spot pod's grace period at 25 s. When Google reclaims the node,
  the pod gets 15 s at most.
- **The load balancer needs its own setting:** by default it closes a removed pod's connections without
  waiting.
- **`spec.engine.extraArgs` comes later,** so a `--shutdown-timeout` there wins. The grace period doesn't
  follow it.

**A GPU pod's tolerations (v0.3, P05 V4).** A spot pod names none, and Autopilot's webhook adds what it
needs. An on-demand pod names one, `nvidia.com/gpu` `Exists` `NoSchedule`, and the webhook adds the
rest. Without it, a model moved from spot to on-demand kept spot's toleration: no field manager owns
what the webhook adds, so an apply that names no tolerations leaves them all.

## What GKE makes for the gateway

For the Gateway GKE creates and later removes, by itself:
- a forwarding rule and the Gateway's internal address;
- a target proxy and a URL map;
- backend services and health checks, including `serve404` and `serve500`;
- NEGs in each zone;
- an `lb-route-extension` for the router and an `lb-traffic-extension` per pool;
- one firewall rule from the health-check ranges and the proxy-only subnet to every instance in the
  network.

Their names start `gkegw1-` (NEGs: `k8s1-`). Terraform makes no firewall rule (T9).

## The operator's install (v0.2, D10, D12, D19)

Applied by `podserve init`, all in `podserve`:

| Object | Name | Contents |
|---|---|---|
| ServiceAccount | `podserve-operator` | (Workload Identity: IAM above) |
| Role, RoleBinding | `podserve-operator` | `operator.Rules` (`operator.md`) |
| Deployment | `podserve-operator` | one replica, `Recreate`; the container `operator`: the ConfigMap's `operatorImage`, ports 8080 (`forward`), 8081 (`respond`) and 8082 (`metrics`, v0.3), liveness and readiness `GET /` on 8081, requests 250m CPU and 256Mi |
| Service | `podserve-gateway-proxy` | port 8080 to the pod's 8080 (D12) |
| Service | `podserve-responder` | port 8081 to the pod's 8081 (D19) |
| PodMonitoring (v0.3) | `podserve-operator` | the operator's pod, port `metrics`, `/metrics`, every 15 s |

- **Its pod's labels:** `app.kubernetes.io/component: operator` and the managed-by label, and its
  selector uses both.
- **The metrics port has no Service** and no route leads to it, so no client of the gateway can read it.
  The responder's port can't carry the metrics for that reason: the catch-all route points at it
  (P05 D10). The page's contents are in `operator.md`.
- **The image** is `<IMAGES_REPO>/operator`, built from the repository root:
  ```
  gcloud builds submit . --config images/operator/cloudbuild.yaml --substitutions _IMAGE=<IMAGES_REPO>/operator:<TAG>,_VERSION=<VERSION> …
  ```
  `.gcloudignore` keeps the upload to the Go module: `go.mod`, `go.sum`, `cmd/`, `pkg/`,
  `internal/`, `catalog/`, `config/` and `images/operator/`.

## Network (v0.2)

- **The proxy-only subnet** `<NAME>-proxy-only` in the platform network: purpose
  `REGIONAL_MANAGED_PROXY`, role `ACTIVE`, range `10.11.0.0/23`, which overlaps none of the
  platform's ranges (nodes `10.10.0.0/20`, pods `10.32.0.0/14`, Services `10.36.0.0/20`).
- **The APIs** Terraform enables gain `networkservices.googleapis.com` (the routing extension; found
  missing in T9).

## Teardown order (v0.2)

1. `podserve delete` each model.
2. Delete the namespace `podserve`. That takes the Gateway with it, and every Service GKE made
   network endpoint groups (NEGs) for: the router's, the responder's, and each model's pool and
   picker.
3. **Wait until GKE has removed podserve's NEGs.** The check is that `gcloud compute
   network-endpoint-groups list --filter 'name~^k8s1-.*-podserve-'` lists nothing. GKE deletes
   them minutes after their Services, once no backend service of the load balancer uses them.
   - **Not enough:** deleting only the Gateway and waiting for its forwarding rule. In P03 T19 the
     router's and the responder's NEGs outlived the cluster, and `destroy` failed on the network
     they still held.
4. `terraform destroy`.

The leftover check (`hack/leftovers.sh`) also lists, for the region:
- forwarding rules, target HTTP proxies, URL maps, backend services and health checks;
- network endpoint groups;
- subnets in the platform network;
- `lb-route-extensions` and `lb-traffic-extensions`.

## The fetch Job interface (T6 renders it, T7 implements it)

**Name:** `podserve-fetch-HASH`, where HASH = the first 12 hex characters of
sha256("ORG/MODEL@SHA"). The Job has the annotation `podserve.dev/repo: ORG/MODEL`, the label
`podserve.dev/revision: SHA`, and the rendered shape in `testdata/render/*.golden.yaml`.

**Shape:**
- **Service account:** `podserve-fetch`.
- **Ownership:** no owner reference. `ttlSecondsAfterFinished: 3600`, `backoffLimit: 2`.
- **Command:** `python -I /app/fetch.py`. Isolated mode keeps the script's directory off `sys.path`.
- **Scratch volume:** a generic ephemeral volume mounted at `/scratch`, sized at the largest file plus
  2 GiB, never below 10 GiB, storage class `standard-rwo`.

**Environment variables** (the only inputs):

| Variable | Example |
|---|---|
| `PODSERVE_REPO` | `Qwen/Qwen3-8B` |
| `PODSERVE_REVISION` | the 40-character commit SHA |
| `PODSERVE_DEST` | `gs://BUCKET/models/hf/Qwen/Qwen3-8B/SHA` (no trailing slash) |
| `PODSERVE_HF_TOKEN_SECRET` | `projects/P/secrets/S` |
| `PODSERVE_SCRATCH` | `/scratch` |
| `PODSERVE_VERSION` | `v0.2.1`: the operator's version (set from `podserve version` when `podserve init` built the image), from `render.Input.Version`; the marker records it |
| `HF_HUB_DISABLE_PROGRESS_BARS` | `1` |

**Behaviour:**
1. If `DEST/_PODSERVE_COMPLETE` exists, print `{"event":"cached"}` and exit 0.
2. Read the latest version of the secret. If the secret has **no version**, or the version is empty,
   use no token. Any other Secret Manager error is fatal (exit 1).
3. List the revision's files. If the model is gated and there's no token, print
   `{"event":"error","code":"GATED_NO_TOKEN"}` and exit 3.
4. Select files with `FetchFileAllowed`: top-level files ending in `.safetensors`, `.json`, `.txt`,
   `.model`, `.jinja` or `.tiktoken`. With no `.safetensors`, print
   `{"event":"error","code":"NO_SAFETENSORS"}` and exit 4.
5. For each file, one at a time: download into `/scratch`, upload to `DEST/NAME`, check that the
   uploaded size equals the Hub's size, delete the local copy, and print
   `{"event":"file","name":…,"bytes":…,"seconds":…}`.
6. Write `DEST/_PODSERVE_COMPLETE` last, and print `{"event":"done","files":N,"bytes":B,"seconds":S}`.

The marker is JSON: `{"repo":…,"revision":…,"files":[{"name":…,"size":…}],"podserve":"VERSION"}`.

**Exit codes:** 0 ok or cached · 1 unexpected error · 3 `GATED_NO_TOKEN` · 4 `NO_SAFETENSORS` ·
5 size mismatch. Every progress line on stdout is one JSON object.

**Termination log.** Before exiting, `fetch.py` writes its final event as one JSON line to
`/dev/termination-log`, Kubernetes' default `terminationMessagePath`:
- `{"event":"cached"}` when the marker already existed
- the `done` event after a copy
- the `error` event on failure (for unexpected errors, `{"event":"error","code":"UNEXPECTED","message":…}`)

Kubernetes copies it into the pod's `status.containerStatuses[].state.terminated.message`. `pkg/kube`
reads it there, because the dynamic client can't read logs:
- `cached` gives `FetchCached`; any other success gives `FetchCopied`.
- On failure, the error's `code` becomes `FetchError.Code`, or `UNKNOWN` if there's no message.

**Python seam** (`images/fetch/fetch.py`; the tests drive it with fakes):
```
run(env, hub, store, secrets, out, termination_log) -> exit code
hub.model_info(repo, revision, token)               -> (gated: bool, files: [(name, size), ...]) in Hub order
hub.download(repo, revision, name, dest_dir, token) -> local path of the downloaded file
store.exists(bucket, object_name) -> bool
store.upload(bucket, object_name, local_path) -> size of the uploaded object
store.write_text(bucket, object_name, text)
secrets.latest(secret_name) -> str, or None when the secret has no (enabled) version
```
- **Tokens:** a whitespace-only secret value counts as no token. The token is stripped.
- **Order:** files are processed in Hub order.
- **`main()`** wraps the real clients (huggingface_hub, google-cloud-storage,
  google-cloud-secret-manager) behind these methods and calls `run(os.environ, ...)`.

**Dependencies:**
- Runtime, in `images/fetch/requirements.txt`, pinned: `huggingface_hub`, `hf_xet`,
  `google-cloud-storage`, `google-cloud-secret-manager`.
- Test only, not in the image: `PyYAML`. `test_fetch.py` reads T6's fetch-Job golden file with it.

## Token sources

| Who | Token |
|---|---|
| `podserve plan` | `HF_TOKEN` from the local environment, to read a gated model's `config.json` |
| `podserve deploy` | `HF_TOKEN` from the local environment, to plan, as `plan` does. Without it, a gated model is refused with `GATED_NO_TOKEN` before anything is created |
| the operator (`podserve-operator`) | the platform's secret (`hfTokenSecret`, `podserve-hf-token`) in Secret Manager, to read a gated model's `config.json` and resolve its revision when reconciling |
| the fetch Job (`podserve-fetch`) | the platform's secret (`hfTokenSecret`, `podserve-hf-token`) in Secret Manager, to copy the weights |

The serving pods (`podserve-model`) have no access to the secret. So a gated model needs the token
in both places (local `HF_TOKEN` for the CLI, and `podserve-hf-token` in Secret Manager for the
operator and fetch Job). A deploy whose secret has no version fails with `GATED_NO_TOKEN` when the
operator plans the model (before any fetch Job is created), and the CLI shows that message with the
`gcloud secrets versions add` hint.

## Data files and how they're regenerated

- **Architectures:** `catalog/vllm-v0.32.0-architectures.txt` and **exposed metric names:**
  `testdata/vllm-v0.32.0-metrics.txt`. Both are regenerated with:
  ```
  hack/vllm-source.sh v0.32.0 /tmp/vllm-src
  python3 -I hack/vllm-archs.py   /tmp/vllm-src/registry.py > catalog/vllm-v0.32.0-architectures.txt
  python3 -I hack/vllm-metrics.py /tmp/vllm-src/loggers.py  > testdata/vllm-v0.32.0-metrics.txt
  ```
- Both scripts parse the files with `ast`, never executing them. The metric names are the ones
  Prometheus *exposes* (`_total`, `_bucket`, `_sum`, `_count`), which is what the dashboard queries.
