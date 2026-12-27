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
| Launcher port (v0.4) | `8081` in every model pod, named `launcher`: the probes, the pool's health check, the report and the drain ("The launcher") |
| Pool label (v0.4) | `pool.podserve.dev/NAME: "true"`, the model's InferencePool's selector (P06 D16) |

All of podserve's objects live in the `podserve` namespace. `deploy` refuses any other. Terraform's
Workload Identity grants name these service accounts, so they are constants, not settings.

**The model bucket's name** is `<NAME>-models-<HASH>`: the platform name (`podserve` by default),
then the first 12 hex characters of `sha256(<PROJECT_ID>)` (D-031). vLLM shows its `--model` path,
`gs://<BUCKET>/…`, as `root` in `/v1/models`, so the name must not reveal the project ID. The hash
is fixed per project, so a re-apply keeps the bucket. For `my-project` it is
`podserve-models-1c7cd944c28c`.

**The other buckets** (v0.4, P06 D2, D4) are named the same way: `<NAME>-cache-<HASH>` holds vLLM's
compile cache ("The compile cache"), and `<NAME>-snapshots-<HASH>` GKE's Pod snapshots. Both have
the model bucket's `force_destroy` and no soft delete, so `terraform destroy` removes them and a
deleted object stops billing.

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

**v0.4's keys** (P06 D11) are optional, and a missing one means off, or none. So a v0.3 ConfigMap
reads as every lever off, and `Platform.Data` writes no key for a lever that is off:

| Key | Example | Source | Rule |
|---|---|---|---|
| `cacheBucket` | `podserve-cache-1c7cd944c28c` | Terraform output `cache_bucket` | required when `compileCache` is `true` |
| `compileCache` | `true` | Terraform output `compile_cache` | `true` or `false` |
| `streamerConcurrency` | `16` | Terraform output `streamer_concurrency` | a whole number from 0 to 256; 0 is off |
| `cudaGraphSizes` | `1 2 4 8 16 32 48 64 96 128 192 256 384 512` | Terraform output `cuda_graph_sizes` | ascending whole numbers above 0, separated by spaces; empty is off |
| `readAhead` | `true` | Terraform output `read_ahead` | `true` or `false` |
| `operatorZone` | `us-central1-a` | Terraform output `operator_zone` | a zone of the cluster, or empty |
| `snapshotBucket` | `podserve-snapshots-1c7cd944c28c` | Terraform output `snapshot_bucket` | required when `podSnapshots` is `true` |
| `podSnapshots` | `true` | Terraform output `pod_snapshots` | `true` or `false` |

A value that breaks its rule fails `FromData` with a `*platform.DataError{Key, Value, Want}`, whose
message is ``ConfigMap podserve/podserve-platform: <KEY> is "<VALUE>", want <WANT>; re-run `podserve init` ``.
`compileCache` true with no `cacheBucket` is one too: `cacheBucket is "", want a bucket name while compileCache
is true`, and `podSnapshots` true with no `snapshotBucket`: `snapshotBucket is "", want a bucket name while podSnapshots
is true`. The operator's pass fails with it and is retried, as for a missing key, until `init` writes a value that parses.

### The levers (v0.4, P06 D3, D11)

Each is a platform setting with a Terraform variable, so a user can turn one off without a CRD change.
A change reaches a model at its next render, and restarts its pods, since their template changes.

| Lever | Variable (default) | On, the model's pod gets | Off |
|---|---|---|---|
| the compile cache | `compile_cache` (`true`) | the launcher's `--cache-bucket` and `--cache-key` ("The compile cache") | vLLM compiles at every start, into the pod's own `/cache/vllm` |
| the streamer's threads | `streamer_concurrency` (`16`) | `"concurrency":N` in `--model-loader-extra-config`, before `memory_limit` | vLLM's default |
| the CUDA graph sizes | `cuda_graph_sizes` (the 14 above) | `--cudagraph-capture-sizes` and one argument per size, right after the loader's config | vLLM's own 51 sizes |
| the read-ahead | `read_ahead` (`true`) | the launcher's `--read-ahead` ("The launcher") | nothing is read ahead |
| Pod snapshots | `pod_snapshots` (`false`) | for a model that leaves `spec.snapshots` unset, on one GPU: "Pod snapshots" below | runc, and no snapshot |

- **The defaults** are T1's measurements on an L4 (P06 `evidence/t1-spike/NOTES.md`): together the first
  three took a warm-node load from 199 s to 94 s and gave 19 % more throughput. The read-ahead halved the
  imports on new CPU nodes (53 s to 28.1 and 28.6 s with the folder list podserve ships; 27 s with every
  file), and on a new L4 node it took Python's start from 106.5 s to 79.7 s and `loading` from 178 s to
  148 s (T1 part B, `u3` and `u2`, one run each). It runs before vLLM, so it can't cost throughput: on by
  D3. On a node that already has the image it costs about 3.4 s, in parallel with the cache's fetch.
- **Pod snapshots are off by default** (K34): a restore was Ready 24 s after it was scheduled, and throughput
  held, but the start that takes the snapshot runs under GKE Sandbox and took 278 s of `loading` against runc's
  148 s (T1 part B, `u1`). D3 turns a lever on only when it cuts its stage in every run. A model asks for them
  with `spec.snapshots: true`; `pod_snapshots` makes that the default for models that leave the field unset.
- **`--cudagraph-capture-sizes` is podserve's,** with the lever on or off: `Validate` always refuses it in
  `spec.engine.extraArgs` (`modelservice.md`, rule 4). **Known limit:** `--compilation-config` is allowed, so
  a user can still set `cudagraph_capture_sizes` inside it; vLLM then gets the sizes twice and its own
  precedence decides. Refusing `--compilation-config` whole would take away its other settings.

The pinned vLLM image is `vllm/vllm-openai:v0.32.0` = `sha256:befccf0e7e4089aa23926bb6f887a85c0d46c2a99e6de5c5ffdf5cb7957c5b34`
(the multi-arch index digest). It needs NVIDIA driver 580 or later (CUDA 13.0, compatibility mode off).

## Terraform outputs consumed by `podserve init --config`

`podserve init --config FILE` reads `terraform output -json` and needs these outputs, each with a
`value`: `project_id`, `region`, `model_bucket`, `dockerhub_mirror` (the remote repo's path,
`REGION-docker.pkg.dev/PROJECT/REPO`), `images_repo` (the standard repo's path), `hf_token_secret`,
`build_service_account` (email), `cluster_name`.

v0.4 adds eight, each a string (P06 D11, K35): `cache_bucket`; `compile_cache` and `read_ahead` (`true` or
`false`); `streamer_concurrency` (a number as text); `cuda_graph_sizes` (the sizes joined by single
spaces, `""` for none); `operator_zone`; `snapshot_bucket`; `pod_snapshots` (`true` or `false`). `init` needs
every one of them: a v0.3 output file has none, so a v0.3 platform takes v0.4's `terraform apply` before v0.4's
`init` (cli.md, init). They come from these variables, which validate the ConfigMap's rules above:

| Variable | Type | Default |
|---|---|---|
| `compile_cache` | bool | `true` |
| `streamer_concurrency` | number, a whole number from 0 to 256 | `16` |
| `cuda_graph_sizes` | list(number), ascending whole numbers above 0 | `[1, 2, 4, 8, 16, 32, 48, 64, 96, 128, 192, 256, 384, 512]` |
| `read_ahead` | bool | `true` |
| `operator_zone` | string | `""`: the output is then the first of the cluster's `node_locations` in sorted order, or `""` while there are none |
| `pod_snapshots` | bool | `false` (K34) |

**A Hugging Face token of your own** (v0.5, P07 D11): the variable `hf_token_secret_name`, a string, `""` by default.
- **Unset:** Terraform creates the empty secret `podserve-hf-token`, and `terraform destroy` deletes it with the token
  in it, as before.
- **Set to the name of a Secret Manager secret in the same project:** Terraform creates no secret. It gives the fetch Job
  and the operator `roles/secretmanager.secretAccessor` on that one, and `hf_token_secret` is
  `projects/<PROJECT>/secrets/<NAME>`. The secret and its token outlive the platform. A name only, matching
  `^[A-Za-z0-9_-]{1,255}$`; anything else is refused, a full resource name included.
- **Terraform reads neither the secret nor its versions** (no data source), so no token gets into its state. A name that
  doesn't exist fails the apply, at the grants.
- **Setting it on an existing platform deletes `podserve-hf-token` and the token in it.** Copy the token first.
- **An upgrade from v0.4 that leaves it unset keeps the secret:** it gains a `count`, and a `moved` block takes the
  existing one to its new address, so nothing is replaced.
- The leftover check (`hack/leftovers.sh`) lists every secret in the project. Yours is expected there, and its header
  says so; `podserve-hf-token` is a leftover.

**`init` and the snapshot bucket** (K35): `init` writes `snapshotBucket`, and `podSnapshots` when it is `true`, and
applies the cluster-scoped `PodSnapshotStorageConfig` `podserve` for the bucket (`render.SnapshotStorageConfig`,
server-side apply, as its other objects; with no namespace, the one object `init` applies outside `podserve`). A
cluster that doesn't serve the kind fails the apply: v0.4's `terraform apply` turns the cluster's Pod snapshot
feature on first.
```yaml
apiVersion: podsnapshot.gke.io/v1
kind: PodSnapshotStorageConfig
metadata: {name: podserve, labels: {app.kubernetes.io/managed-by: podserve}}
spec: {snapshotStorageConfig: {gcs: {bucket: <SNAPSHOT_BUCKET>, tokenSource: federatedP4SA}}}
```
GKE's own identity writes the snapshots, so model pods get no right on that bucket (T1). Its status says `Ready`
even for a bucket that doesn't exist, so it proves nothing.

## IAM (D-013, D-023)

Granted by Terraform to Workload Identity Federation principals, with no Google service accounts for
workloads:

| Principal | Roles | Scope |
|---|---|---|
| `…/subject/ns/podserve/sa/podserve-fetch` | `roles/storage.objectAdmin`, `roles/storage.legacyBucketReader` | model bucket |
| `…/subject/ns/podserve/sa/podserve-fetch` | `roles/secretmanager.secretAccessor` | the HF-token secret |
| `…/subject/ns/podserve/sa/podserve-model` | `roles/storage.objectViewer`, `roles/storage.legacyBucketReader` | model bucket |
| `…/subject/ns/podserve/sa/podserve-model` | `roles/storage.objectViewer`, `roles/storage.objectCreator` | cache bucket (v0.4, P06 D4) |
| `…/subject/ns/podserve/sa/podserve-operator` | `roles/secretmanager.secretAccessor` | the HF-token secret (v0.2, D9) |
| `…/subject/ns/podserve/sa/podserve-operator` | `roles/logging.viewer` | the project: the autoscaler's visibility log (v0.2, D16) |
| `service-<NUMBER>@gcp-sa-gkenode.iam.gserviceaccount.com` | `roles/storage.admin` | snapshot bucket (v0.4, P06 K35) |
| `service-<NUMBER>@container-engine-robot.iam.gserviceaccount.com` | `roles/storage.objectUser` | snapshot bucket (v0.4, P06 K35) |

The last two are GKE's own service agents, `<NUMBER>` the project number: they save and restore Pod snapshots
(`tokenSource: federatedP4SA`). T1 found these roles; it didn't try narrower ones.

`roles/storage.legacyBucketReader` is required. Run:ai Model Streamer's GCS client calls
`get_bucket()` before listing files, and that needs `storage.buckets.get`, which no object role includes.
Without it vLLM crash-loops with a 403 (discovered during live cluster testing).

**The cache bucket's rights** (v0.4) let a model pod read an archive and create one, but not replace
or delete one, so each key is written once. T1 checked it: a second create gets 412, an overwrite and a
delete 403. A known limit: any model pod may create any key that isn't written yet, so a model could
plant an archive for another model's configuration first. Every model pod runs as `podserve-model`,
one identity, so the bucket can't tell them apart.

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

**Parts a fetch left behind** (v0.4, P06 D12). The fetch uploads a large file in parts (the XML API's
multipart upload). A fetch killed mid-file leaves its parts, which bill until the upload is aborted, so
the model bucket has a lifecycle rule: `AbortIncompleteMultipartUpload` at age 1 day.

**The cache bucket** (v0.4):
```
gs://CACHE_BUCKET/
  compile/KEY.tar                     one engine configuration's compile cache (`CacheObjectName(key)`)
```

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
| `pool.podserve.dev/NAME` | v0.4: the model's pod template, always; the operator's pod while the model has no Ready pod of its newest template (`operator.md`) | `"true"` |
| `podserve.dev/cache-key` | v0.4: the model's pod template | the model's cache key (`status.cacheKey`) |
| `inference.llm-d.ai/ipp-managed` | v0.6: a LoRA base's ConfigMap `NAME-adapter-routes`, which the router watches by it | `"true"` |

### GCP labels (P03 D5)

So podserve's spend can be read on its own in a shared project, Terraform labels every resource it
creates that takes labels, through the google provider's `default_labels`:

| Label | Value |
|---|---|
| `managed-by` | `podserve` |
| `podserve-install` | the platform name, `var.name` (`podserve` by default) |

- **Labelled:** the cluster, the model bucket, the compile-cache and snapshot buckets (v0.4), both Artifact
  Registry repositories and the HF-token secret: every resource in `deploy/terraform/` whose type takes labels in provider 8.8.1.
- **Not labelled, since they take none:** the network, subnet, router, Cloud NAT, IAM grants,
  service accounts, the dashboards, and the load balancers GKE creates. Their cost is read from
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
| HTTPRoute (the catch-all) | `podserve-catch-all` | parent `podserve-gateway`; a rule for the adapter endpoints (v0.6, below), then one for `PathPrefix /`, both to Service `podserve-responder` port 8081 (D19) |
| ConfigMap | `podserve-router` | key `config.yaml`: the payload processor's config (below) |
| ServiceAccount, Role, RoleBinding | `podserve-router` | the router reads ConfigMaps in `podserve`: get, list, watch |
| Deployment | `podserve-router` | the router (below) |
| Service | `podserve-router` | port 9004 (`appProtocol: HTTP2`) to the pods' 9004 |
| GCPRoutingExtension | `podserve-router` | target the Gateway; one extension: `authority: myext.com` (the upstream chart's, as T9 ran it), `timeout: 1s`, events `RequestHeaders`, `RequestBody`, `RequestTrailers`, `requestBodySendMode: FullDuplexStreamed`, backend Service `podserve-router` port 9004 |
| HealthCheckPolicy | `podserve-router` | target Service `podserve-router`; gRPC on fixed port 9005; logging on |
| ConfigMap | `podserve-epp` | key `plugins.yaml`: the endpoint pickers' shared config (below) |
| ConfigMap (v0.6) | `podserve-epp-lora` | key `plugins.yaml`: the config of a LoRA base's picker (below); right after `podserve-epp` |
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
  CPU and 1Gi of memory (512Mi before v0.5: 16 requests of 20 MB at once, as images make them, took 627 MiB in P07 T1).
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

**A LoRA base's picker** (v0.6, P08 D-121) mounts `podserve-epp-lora` instead: the same config with
`- type: lora-affinity-scorer` after `prefix-cache-scorer` in `plugins`, and
`- {pluginRef: lora-affinity-scorer, weight: 4}` last in the profile. The scorer gives a pod 1.0 when the request's adapter
runs there, 0.8 when a slot is free, 0.6 when the adapter waits there, and else 0. The other models' pickers don't change
at the upgrade.

**The adapter endpoints are closed at the gateway** (v0.6, P08 D-115). The catch-all route's first rule matches
`PathPrefix` `/v1/load_lora_adapter`, `/v1/unload_lora_adapter` and `/adapters` (`platform.BlockedPaths`), and what a pod says of itself, `/metrics` and `/v1/models`
(open on the pod's port 8000), whatever the method, and sends them to the responder, which answers 404 or its own list (`operator.md`). gke-l7-rilb takes the longer path before a
model route's `PathPrefix /` with a header, so one rule covers every model, those of v0.7 and later too. T1 tried 15
variants of the paths: trailing and doubled slashes, dot segments and an encoded letter are all covered. The two that
aren't, another case and a missing `/v1`, are paths vLLM doesn't serve, and the guard refuses them. The rule took 117 s
to hold after the apply. Rejected: the same rule in each LoRA base's route, which held too, but is one per base.

**Per-model objects** (created by the operator, owned by the ModelService `NAME`; `modelservice.md`).
When the model stops, the operator deletes all six, the HTTPRoute first, and a restart creates them
again (`operator.md`, step 3; P04 D1):

| Object | Name | Contents |
|---|---|---|
| InferencePool | `NAME` | `targetPorts: [{number: 8000}]`, `appProtocol: http`, selector `pool.podserve.dev/NAME: "true"` (v0.4; `podserve.dev/model: NAME` before), `endpointPickerRef: {name: NAME-epp, port: {number: 9002}, failureMode: FailOpen}` |
| Deployment (picker) | `NAME-epp` | one replica, `Recreate`; pods labelled `podserve.dev/endpoint-picker-for: NAME`, never the model label (D11), and annotated `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"` (v0.3, below); service account `podserve-epp`; the container `epp` below |
| Service (picker) | `NAME-epp` | selector `podserve.dev/endpoint-picker-for: NAME`; ports `grpc-ext-proc` 9002 and `http-metrics` 9090, no `appProtocol` (as T9 ran it) |
| HealthCheckPolicy | `NAME` | target the InferencePool; HTTP `GET /` on the fixed port 8081 (`portSpecification: USE_FIXED_PORT`), `timeoutSec: 2`, `checkIntervalSec: 2` (v0.4; `GET /health` on 8000 before) |
| GCPBackendPolicy | `NAME` | target the InferencePool; `timeoutSec: 300` (T9: without it streams stop at 31 s), logging on; with `spec.autoscaling`, `connectionDraining` ("Finishing requests") |
| HTTPRoute | `NAME` | parent `podserve-gateway`; one rule matching header `X-Gateway-Model-Name` exactly equal to the served model name, `PathPrefix /`, to the InferencePool `NAME`; for a LoRA base a second match, the same with `X-Gateway-Base-Model-Name` (`platform.BaseModelHeader`) |

- **No match on the method.** `gke-l7-rilb` refuses a route with one (`GWCER104: Matching by method is not supported`), and until that route is gone
  it takes no other change to the gateway either: every model waits at `route` (P08 T14).
- **A request with no body** passes through the router with the client's own headers, while a body's `model` overwrites them. So a `GET` with a forged
  `X-Gateway-Model-Name` reaches that model's vLLM (T1). The catch-all route takes the adapter endpoints, `/metrics` and `/v1/models` first (the block
  rule above), and the responder answers any request but a `POST` without reading the header, so none wakes a model. **Known limit:** such a request can
  still read harmless things from a model that is up: `/health`, `/version`.
- **An adapter's requests** come through its base's route: the router sets `X-Gateway-Base-Model-Name` to the base's served
  name for every name on `NAME-adapter-routes` ("The two ConfigMaps"). So no adapter has a gateway object.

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
- **A model added or deleted can cut other models' answers** (v0.5, P07 T16; the cause: P08 T1, D-124). The load balancer closes answers it is still sending, 105 to 275 s after it took the change: with a 200, no last chunk and
  no error in its log. It does so **when a route gains or loses an InferencePool as its backend.** T1 made one change at a time with three 218 s streams open: a route attached to a pool cut all three, and so did detaching it.
  A pool with no route, a pool's deletion, a plain Service with its route, added and deleted, and adapters, added and removed three times each, cut none. GKE gives each pool a traffic extension, the hook that calls its picker; our
  reading is that the proxy rebuilds its connections when its routes start or stop reaching one.
  - **podserve can't avoid it:** every model has a pool for its picker, and pools made ahead of time were rejected (D-124). Deploy and delete models when few answers are open, and have clients retry.
  - **What doesn't cause it:** adding or removing an adapter changes no gateway object, and a model that falls asleep or wakes changes no route.
- **No InferenceObjective CRD** is installed; the picker runs without it (T9).

**The label pool** (v0.4, P06 D16). The pool selects `pool.podserve.dev/NAME: "true"`, not the model's
label, so that the operator's own pod can join it while the model sleeps and answer its requests: the
route, the pool and the picker are kept through a sleep (`operator.md`, "The label pool").
- **The model's pods** always carry the label (their template has it).
- **The health check asks the launcher,** `GET /` on 8081, in each model pod ("The launcher"), and the
  operator's responder on the operator's pod. So no request reaches a model pod before its start is done,
  or after it was asked to drain. T1 measured 0 of 700 requests sent to a starting pod with the check on
  8081, against 105 of 300 with it on vLLM's `/health`.
- **The pool's port stays 8000.** The operator's pod listens on 8000 too (below).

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
- **A model with no KV cache** (v0.5, `Profile.NoKVCache`: an encoder that embeds or reranks) has only the queue's
  gauge and the queue's metric: it has no cache to fill, so the usage gauge says nothing about whether a pod is still
  needed.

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

## The model's pod (v0.4, P06)

`pkg/render` renders it; `testdata/render/*.golden.yaml` holds the whole shape. What v0.4 changes in the
serving container `vllm` and its pod:
- **The command** is `python3 -c <LAUNCHER>`: the launcher's source, run by the vLLM image's own Python
  (D-003 keeps the upstream image). `render.Input.Launcher` carries the source and the read-ahead's
  folders; `launcher.Files()` gives them, and render's goldens use the fixture in
  `testdata/render/launcher/`, so a change to the launcher changes no golden.
- **The args** are the launcher's flags, `--`, then vLLM's command line:
  ```
  --env-hash=<HASH> [--cache-bucket=<BUCKET> --cache-key=<KEY>] [--read-ahead=<FOLDERS>] [--snapshot] [--kind=<KIND>] [--adapter-max-bytes=<N>] --
  vllm serve <MODEL_URI> --load-format=runai_streamer --model-loader-extra-config=<JSON>
  [--cudagraph-capture-sizes <SIZE>...] --served-model-name=<NAME> --tensor-parallel-size=<TP>
  --max-model-len=<LEN> --gpu-memory-utilization=0.<PCT> --dtype=<DTYPE> [<KIND_ARGS>...] [<LORA_ARGS>...] --port=8000
  [--shutdown-timeout=<S>] [<EXTRA_ARGS>...]
  ```
  - `<HASH>` is `render.EnvHash` of the container's environment: the first 12 hex characters of the
    SHA-256 of one `NAME=VALUE\n` line per variable, in order. The environment isn't covered by GKE's
    snapshot hash, and the command line is.
  - `<JSON>` is an object with sorted keys and no spaces (Go's `json.Marshal` of a map): always
    `"memory_limit":4294967296`, plus `"concurrency":N` with the streamer lever on and
    `"distributed":true` with tensor parallelism above 1. So `{"concurrency":16,"memory_limit":4294967296}`
    for one GPU, and `{"concurrency":16,"distributed":true,"memory_limit":4294967296}` for two.
  - The graph sizes come right after the loader's config, so a podserve flag always ends their list.
  - `<LORA_ARGS>` and `--adapter-max-bytes` (v0.6) are "A LoRA base's pod"'s.
  - `<KIND_ARGS>` (v0.5) are the next section's. `--kind` is there for `embed` and `rerank` only.
- **The env:** `HF_HUB_OFFLINE=1`, `VLLM_CACHE_ROOT=/cache/vllm`, `VLLM_HTTP_TIMEOUT_KEEP_ALIVE=620` (v0.5), then for a
  vision model `VLLM_MEDIA_URL_ALLOW_REDIRECTS=0` (v0.5). The load balancer reuses an idle connection to a pod for up to
  600 s, a fixed time, and vLLM's default closes it after 5 s. A request sent as it closes is a 503: 20 of 203 small
  requests beside large embedding batches (P07 T16).
- **The ports:** `http` 8000 (vLLM) and `launcher` 8081.
- **The probes ask the launcher:** startup `GET /started` on `launcher`, every 2 s, timeout 2 s,
  failure threshold 900 (30 minutes, as before); readiness `GET /` on `launcher`, every 2 s, timeout 2
  s, failure threshold 2. No liveness probe.
- **The volume `cache`:** an `emptyDir` with `sizeLimit: 4Gi` (more for a LoRA base, v0.6), at `/cache`.
- **`automountServiceAccountToken: false`.** The pod needs no Kubernetes API; the launcher gets its GCS
  token from the GKE metadata server (checked live: on CPU nodes in T1 part A, and on an L4 by `u0` in
  part B), and no token lands in a snapshot.
- **The node selector** gains `cloud.google.com/gke-accelerator-count: "<N>"` (v0.3.0's fix).
- **The template's labels** gain `pool.podserve.dev/NAME: "true"` and `podserve.dev/cache-key: <KEY>`.

### The arguments of each kind (v0.5, P07 D2, D3, D7)

| `Profile.Kind` | `<KIND_ARGS>`, in order |
|---|---|
| `text`, `""` | `--enable-auto-tool-choice` and `--tool-call-parser=<PARSER>`, when `Profile.ToolParser` is set |
| `vision` | `--allowed-media-domains=none (send the image inside the request)` (`platform.MediaDomains`, one argument), then the tool-calling two as for `text` |
| `embed` | `--runner=pooling`, then `--convert=<CONVERT>` when `Profile.Convert` is set |
| `rerank` | `--runner=pooling` |

- **No image by link:** the domain list holds one value that no URL's host can equal, so vLLM refuses every `http` URL and
  its error says what to do. An empty list would allow every host. Redirects are off as well.
- **They are in the cache key,** as every argument is: a model that gains tool calling compiles once more.
- **A `text` model with no parser** has exactly v0.4's arguments.

### The readiness request (v0.5, P07 D2)

`platform.ReadyRequest(kind, served)` gives the smallest real request each kind answers. The launcher sends it to its own
engine before the pod is Ready, and the operator through the gateway before the model is (`operator.md`). Ready is a 200:

| Kind | Path | Body |
|---|---|---|
| `text`, `vision`, `""` | `/v1/completions` | `{"model":"<SERVED>","prompt":"ping","max_tokens":1}` |
| `embed` | `/v1/embeddings` | `{"model":"<SERVED>","input":"ping"}` |
| `rerank` | `/v1/rerank` | `{"model":"<SERVED>","query":"ping","documents":["ping"]}` |

### The launcher (P06 D10, D15, D16; K2, K3)

`pkg/render/launcher/launcher.py`, embedded (`launcher.Source`). It runs vLLM as its child, in every
model pod, whatever the levers.

**Its command line:** `python3 -c SRC [FLAG...] -- ENGINE...`.
- Flags: `--env-hash=H` (recorded only), `--cache-bucket=B` and `--cache-key=K` (both or neither, and
  then `VLLM_CACHE_ROOT` must be set), `--read-ahead=L` (base64 of a gzipped list of folders, one per
  line), `--snapshot` (v0.4, K37: the pod has Pod snapshots on; "Pod snapshots" below), `--kind=K` (v0.5:
  `embed` or `rerank`; without it the model answers completions), `--adapter-max-bytes=N` (v0.6: a LoRA base; "The
  launcher and the adapters").
- A usage error (no engine, an unknown flag, another `--kind`, one cache flag alone, the cache with no
  `VLLM_CACHE_ROOT`) prints `launcher: <WHAT>` on stderr and exits 2. An engine that can't be started
  exits 127.
- The engine's port and served name are read from its own args (`--port=`, `--served-model-name=`).
- The environment can move its seams, for the tests: `PODSERVE_LAUNCHER_PORT` (8081),
  `PODSERVE_GCS_URL` (`https://storage.googleapis.com`), `PODSERVE_METADATA_URL`
  (`http://metadata.google.internal`), `PODSERVE_CACHE_TIMEOUT` (60 s), `PODSERVE_CACHE_MAX_BYTES`
  (1 GiB), `PODSERVE_READ_AHEAD_TIMEOUT` (30 s), `PODSERVE_CHECKPOINT_PATH` (`/proc/gvisor/checkpoint`) and
  `PODSERVE_SNAPSHOT_WAIT` (60 s). The pod sets none of them.

**A start, in order:**
1. **Its port answers at once,** before anything else.
2. **The compile cache and the read-ahead run together** ("The compile cache" below). The engine
   starts when the cache is unpacked, missed or given up (at most 60 s), and the read-ahead is done or
   given up (at most 30 s).
3. **The engine starts,** with the launcher's environment.
4. **It waits for vLLM's `/health`,** asking every 0.2 s with a 1 s timeout. If the engine exits first
   after a cache hit, and the launcher isn't terminating, the launcher empties the cache folder, reports
   `rejected` and starts it once more without. Any other early exit ends the launcher with the engine's
   code: an engine that exits after a SIGTERM was stopped, not refused the cache, so the state stays `hit`.
5. **After a miss,** it stores the cache, within the cache's limit (`PODSERVE_CACHE_TIMEOUT`, 60 s).
6. **With `--snapshot`, after a start that wasn't a cache hit** (`compileCache.state` other than `hit`, the
   cache off included), the engine is stopped (SIGTERM, then its exit) and started once more, and the launcher
   waits for `/health` again. vLLM then reads the compile cache it has just written in `VLLM_CACHE_ROOT`, so
   the snapshot holds a hit's larger KV cache (K37). An engine that exits early in this second start ends the
   launcher with its code, as in step 4.
7. **`/started` turns 200,** once the store is done or given up (review M5 at the T2 checkpoint: the store
   comes first, so a snapshot taken after `started` never holds an upload in flight).
8. **With `--snapshot`, the save** (K37): once a `GET /started` has been answered 200 (the kubelet's probe, so
   the pod shows `started` while it is frozen), the launcher writes `1` to `PODSERVE_CHECKPOINT_PATH` and reads
   the answer. GKE freezes the pod there and saves it. `resume` means this pod was saved and serves on (`saved`);
   `restore` means this is a new pod restored from the save (`restored`); anything else, a path that doesn't exist
   or an error, is `error`, and the start goes on cold. It is never fatal. A SIGTERM before the write skips it.
   Without that 200 within `PODSERVE_SNAPSHOT_WAIT` after step 7, it doesn't save (`error`, with the reason
   `no startup probe answered`) and goes on cold: a pod frozen before the kubelet saw it start would show
   `loading`, out of the operator's sight, and its startup probe could fail during the save (the T20 review's m6).
9. **One real request** of the model's kind ("The readiness request" above), retried every 0.2 s until it answers 200.
   Then the start is done.

**The read-ahead** (D15): 64 threads read every regular file under 1 MiB in each listed folder, not
its subfolders and not symlinks, so their pages are cached before Python imports them. A list that
doesn't decode, or a folder that's missing, is no error for the start. The image streams over the
network on a new node, and each file waits its turn: read ahead, the imports took half as long on new
CPU nodes (T1).

**Its answers on 8081:**

| Request | Answer |
|---|---|
| `GET /` | 200 `ok` once the start is done, while vLLM's `/health` passes (asked at each request) and no drain was asked; a `/health` that doesn't answer within 1 s is an engine at work (taking in megabytes holds vLLM's API server for seconds) and still counts as passing for 60 s after its last 200, while a refused connection or another status counts as down at once (v0.5); otherwise 503 with one word and a newline: `starting`, `draining`, `terminating` or `unhealthy` |
| `GET /started` | 200 `ok` once vLLM's `/health` first passed (with `--snapshot` after a miss, its second start's: step 6) and, after a miss, the store is done or given up; 503 `starting` before |
| `GET /report` | 200, the report (below) |
| `POST /drain`, `POST /undrain` | 200 `ok`: `GET /` fails with `draining` until the undrain (D16, the sleep's step 4). **Known limit:** no authentication; any pod that can reach the model pod's IP can drain it. podserve's namespace has no NetworkPolicy (parked, `PARKING.md`) |
| `POST /loras/sync` (v0.6) | "The launcher and the adapters" |
| another path | 404; a known path with the wrong method, 405 |

**The report** (`GET /report`, JSON), which the operator reads at the pod's IP (D13):
```json
{"envHash": "cde357956cd5", "cacheKey": "k196986ea991c911c2824",
 "compileCache": {"state": "stored", "bytes": 47247360, "seconds": 0.88, "error": ""},
 "readAhead": {"state": "done", "files": 16174, "bytes": 25165824, "seconds": 7.24},
 "snapshot": {"state": "off", "seconds": 0.0, "error": ""},
 "engine": {"starts": 1, "pid": 74, "started": true, "ready": true, "draining": false, "terminating": false}}
```
- `cacheKey` is `""` with the cache off.
- `compileCache.state`: `off`, `pending` (being fetched), `hit`, `miss`, `stored`, `exists`,
  `not-stored`, `rejected` or `error`; `error` holds the reason for the last three.
- `readAhead.state`: `off`, `running`, `done`, `timeout` or `error`.
- `snapshot` (v0.4): `{"state": S, "seconds": F, "error": E}`. `state` is `off` (no `--snapshot`), `waiting`
  (until the write), `saved`, `restored` or `error`; `seconds` is the write's wall time, the save's length in
  the pod that was saved; `error` holds the reason for `error`. A restored pod reports the state it was saved
  with until the answer is read, then `restored`.
- `engine.ready` is the start done; `engine.pid` is absent before the first start.

**SIGTERM** (and SIGINT) marks the launcher `terminating` at once, so `GET /` fails, and is passed to
the engine. The launcher exits with the engine's code, or 128 + N when a signal N killed it. Before the
engine has started, a SIGTERM ends the launcher at once with 143 (128 + 15): it doesn't wait for the cache
or the read-ahead, and no engine starts after it. While terminating, the engine is never restarted.
Once ready, the launcher looks for the engine's exit every 0.2 s and never blocks on it: until v0.5 a SIGTERM that
landed just as it entered that wait could go unhandled until the engine exited (P08 T8: 5 of 128 tries, 0 of 384 since).

### The compile cache (P06 D4, D10)

The launcher moves vLLM's compile cache between the pod's `VLLM_CACHE_ROOT` and the cache bucket, as
one uncompressed tar per cache key, `compile/<KEY>.tar`.
- **The fetch:** `GET https://storage.googleapis.com/storage/v1/b/<BUCKET>/o/compile%2F<KEY>.tar?alt=media`,
  with the token of `GET http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token`
  (header `Metadata-Flavor: Google`). The archive is unpacked with tarfile's `data` filter, so a member
  that would land outside the folder is refused. The archive is read into memory, at most
  `PODSERVE_CACHE_MAX_BYTES` (1 GiB; Qwen3-8B's is 47 MB). A 404 is a `miss`. Any other failure, a refused
  member, an archive over the cap or the 60 s limit is an `error`: the folder is emptied and the engine
  compiles from nothing.
- **The store,** only after a `miss`, once vLLM is healthy: the folder packed and sent once,
  `POST https://storage.googleapis.com/upload/storage/v1/b/<BUCKET>/o?uploadType=media&ifGenerationMatch=0&name=compile/<KEY>.tar`,
  `Content-Type: application/x-tar`. 200 is `stored`, 412 `exists` (another pod stored it first), and any
  other answer, an archive over the cap or the 60 s limit `not-stored`. It is never fatal.
- **A rejected archive** stays in the bucket under its key until removed by hand (`cli.md`, "Removing
  one revision's cache"); the pod that rejected it never stores one. The ModelCache shows it.
- **Measured** (T1, Qwen3-8B on an L4): 47 MB; packed in 0.4 s, uploaded in 0.5 to 0.6 s, downloaded in
  1.4 s, unpacked in 0.3 s. A hit saves about 53 s of compiling and gives the KV cache about 1 GiB
  more, since nothing is compiled while vLLM measures the GPU's free memory.

### The cache key (P06 K9)

`render.CacheKey(in)` = `platform.CacheKey` of:
- the vLLM image's digest (`platform.ImageDigest(vllmImage)`);
- the profile's GPU type;
- the runtime class: `runc`, or `gvisor` for a pod with snapshots on ("Pod snapshots");
- the repo and the revision;
- vLLM's arguments after the model's URI, `spec.engine.extraArgs` included, without
  `--served-model-name`, `--port` and `--shutdown-timeout`.

`platform.CacheKey` is `k` and the first 20 hex characters of the SHA-256 of
`podserve-cache-key v1\n`, then `image=<DIGEST>\n`, `gpu=<TYPE>\n`, `runtime=<CLASS>\n`,
`model=<REPO>@<REVISION>\n`, and `arg=<ARG>\n` for each argument in order. It starts with a letter and has
21 characters, so it is a label value and part of an object name as it is.
- **It covers what makes a compiled cache wrong for another pod.** An argument that doesn't change what
  is compiled, such as the streamer's concurrency, still changes the key, which costs one compile. Simple
  and safe beats exact here.
- **The model's `status.cacheKey`,** its pods' `podserve.dev/cache-key` label and its ModelCache entry
  all carry it (`modelservice.md`).

### Pod snapshots (P06 D2, D8; K33–K37)

A model with snapshots on (`render.SnapshotsOn`: `spec.snapshots`, or the platform's `podSnapshots` when it is
unset, a plan on one GPU, and from v0.5 the kind `text`; `operator.md` "Pod snapshots") gets a pod that GKE can save and restore:
- **`runtimeClassName: gvisor`:** GKE Sandbox. GKE saves a pod's sandbox, so only a sandboxed pod has a
  snapshot.
- **No driver-version selector** (K33): a sandbox GPU node is labelled with its driver's version
  (`cloud.google.com/gke-gpu-driver-version=580.173.02` in T1), never `latest`, so the pod leaves the label
  out and takes the sandbox's driver. 580 meets vLLM v0.32's floor.
- **Guaranteed:** every container's limits equal its requests for `cpu` and `memory`, and the serving
  container's memory is the GPU shape's `snapshotMemory` (`catalog/gpus.yaml`) where the
  shape has one, else its `memory`. On one L4 it is 24Gi, the shape's own memory, so the pod fits a
  `g2-standard-8` (P07 K9); 25Gi already gets a `g2-standard-12`. v0.4 had 28Gi (P06 K36). In P07 T1, 2 saves and 4
  restores of Qwen3-8B passed at 24Gi with no OOM kill, but the fullest left 986 MiB. A restore that fails falls back
  to a cold start.
- **`VLLM_HOST_IP=127.0.0.1`** in the env, after `VLLM_HTTP_TIMEOUT_KEEP_ALIVE`: a restored pod has a new IP, and vLLM's
  workers talk over loopback.
- **The launcher's `--snapshot`,** after `--read-ahead`: the restart and the save ("The launcher" above).
- **The label `podserve.dev/snapshot-group: <NAME>.<KEY>`** (`platform.SnapshotGroup`) on the template, which
  the model's `PodSnapshotPolicy` groups by, one snapshot per group (`operator.md`).
- **The cache key's runtime is `gvisor`,** so a snapshot pod never shares a compile cache with a runc one.

Measured (T1 part B, Qwen3-8B on an L4, one run each): the start that takes the snapshot had 278 s of `loading`
under gVisor, the 34.5 s save included (19.35 GB at about 560 MB/s), against 148 s for runc. A restore on the
same node was Ready 24 s after it was scheduled. Throughput was 2.515 req/s cold and 2.519 restored, against
runc's 2.418.

## A LoRA base's pod (v0.6, P08)

A model with `spec.lora` (`modelservice.md`) serves adapters beside itself. The launcher downloads and loads them; no
adapter is named in the pod's template, so adding or removing one changes no pod and no gateway object. A model without
`spec.lora` has none of what follows, and its pod differs from v0.5's only in the launcher's text (D-122).

| Where | What `spec.lora` adds |
|---|---|
| the launcher's flags, last before `--` | `--adapter-max-bytes=<Profile.LoRA.AdapterMaxBytes>`, the largest `adapter_model.safetensors` it takes |
| vLLM's arguments, right after `<KIND_ARGS>` | `--enable-lora`, `--max-loras=<maxLoras>`, `--max-lora-rank=<maxLoraRank>`, `--max-cpu-loras=<maxCpuLoras>`, `--middleware=podserve_guard.Guard` (`platform.GuardMiddleware`) |
| the env, last | `VLLM_ALLOW_RUNTIME_LORA_UPDATING=1`, then `PYTHONPATH=/cache/guard` (`platform.GuardDir`), where the launcher writes the guard |
| the volumes, last, and the container's mounts, last | `adapters`: the ConfigMap `NAME-adapters`, `optional: true`, mounted read-only at `/etc/podserve/adapters` (`platform.AdaptersDir`). The whole folder, never a `subPath`, which the kubelet doesn't update |
| the volume `cache` | `sizeLimit: <4 + G>Gi` |
| the `ephemeral-storage` request | `<10 + G>Gi` |
| the picker's volume | the ConfigMap `podserve-epp-lora` instead of `podserve-epp` ("The gateway") |
| the HTTPRoute | a second match ("The gateway") |

- **`G`** is `maxCpuLoras × AdapterMaxBytes` in GiB, rounded up: room for as many of the largest adapters as the base may
  have. Qwen3-8B at the defaults: `G` 3, so 7Gi and 13Gi.
- **The arguments are in the cache key,** as every argument is, so turning LoRA on or changing a limit compiles once
  more. The adapters aren't: they change nothing that is compiled (T1).
- **Never with Pod snapshots.** `render.SnapshotsOn` is false for a model with `spec.lora`, the platform's `podSnapshots`
  included.
- **The limits** come from `spec.lora`; `AdapterMaxBytes` from the plan (`profile.md`, "LoRA's memory"). A base whose
  `Profile.LoRA` is missing is an error: `render: spec.lora is set and the profile has no LoRA`.

**Fetching an adapter** is a model's fetch: `render.FetchJob` with the adapter's repo and commit,
`hf.FetchScratchBytes(profile.Model{Files: …})` and no extra files. So its name, prefix and completion marker are a
model's, and one adapter on two bases is fetched once.

### The two ConfigMaps

Each LoRA base has both, from its first apply on, also with no adapter. `render.AdapterConfigMaps(name, served string,
held []render.HeldAdapter, routed []string, owner Owner) (list, routes *corev1.ConfigMap)` renders them (`adapters.go`), in
`podserve`, with the managed-by label, `podserve.dev/model: NAME` and the base's owner reference.
`render.AdapterConfigMapRefs(name)` names them, for the delete when `spec.lora` goes. The operator applies them
(`operator.md`).

| Name | Read by | Data |
|---|---|---|
| `NAME-adapters` (`platform.AdaptersConfigMap`) | the launcher, mounted | `adapters.json`: the list the pods hold, `render.AdapterList(held)` |
| `NAME-adapter-routes` (`platform.AdapterRoutesConfigMap`) | the router, by the label `inference.llm-d.ai/ipp-managed: "true"` | `baseModel`: the base's served name; `adapters`: the routed served names, a JSON list, which is YAML (`["owl","sydney"]`, and `[]` for none) |

**The list** is one JSON object, with no spaces, sorted by name. It is also `/loras/sync`'s body:
```json
{"adapters":[{"name":"owl","uri":"gs://BUCKET/models/hf/ORG/ADAPTER/SHA/"}]}
```
`name` is the served name and `uri` is `platform.ModelURI` of the adapter's repo and commit, where the fetch Job copies
it like any model. With none: `{"adapters":[]}`.

**The router** (T1, and its source): it follows a change in 0.9 to 1.2 s in both replicas, an empty list included. It
keeps one map of adapter to base for all ConfigMaps, and a name removed from one ConfigMap is dropped from that map even
when another has just added it. So a name leaves one base's ConfigMap before it enters another's (`operator.md`).

### The launcher and the adapters

**`--adapter-max-bytes=N`** turns this on; it must be a whole number above 0, or the launcher exits 2. From the engine's own
arguments the launcher takes the bucket (the model URI's), the base's served name and `--max-cpu-loras`; if one is
missing, that is a usage error too. The environment moves its seams, for the tests: `PODSERVE_ADAPTERS_DIR`
(`/etc/podserve/adapters`), `PODSERVE_LORAS_DIR` (`/cache/loras`), `PODSERVE_GUARD_DIR` (`/cache/guard`),
`PODSERVE_ADAPTER_TIMEOUT` (120 s, one adapter's download) and `PODSERVE_LORA_CALL_TIMEOUT` (60 s, one call to vLLM).

**Its start** gains two steps ("A start, in order" above):
- **before step 3,** it writes the guard to `<GUARD_DIR>/podserve_guard.py`. If it can't, it prints
  `launcher: cannot write the guard: <WHY>` and exits 1: a base never runs with open adapter endpoints;
- **between steps 5 and 9,** it reads `<ADAPTERS_DIR>/adapters.json` and loads what the list names. When a `/loras/sync`
  came first, its list is taken instead. The start goes on when every adapter is `loaded` or `failed`. A missing file is
  an empty list; one that breaks the rules below is logged and counts as empty.

**A list's rules,** the file's and the sync's. One broken rule refuses the whole list, and nothing changes:

| Rule | The reason given |
|---|---|
| a JSON object with the one key `adapters`, a list of objects with the two keys `name` and `uri`, both strings | `want {"adapters":[{"name":...,"uri":...}]}` |
| at most `--max-cpu-loras` adapters | `<N> adapters, and the base takes <MAX>` |
| `name` matches `[A-Za-z0-9][A-Za-z0-9._/-]*`, at most 128 characters | `bad name <JSON STRING>` |
| no name twice, and none the base's served name | `the name <NAME> is taken` |
| `uri` is `gs://<THE POD'S OWN BUCKET>/models/hf/<ORG>/<ADAPTER>/<SHA>/`: `ORG` and `ADAPTER` as `[A-Za-z0-9][A-Za-z0-9._-]*`, `SHA` 40 lower-case hex characters | `bad uri <JSON STRING>` |

**`POST /loras/sync`** on 8081 takes a list and makes it what the pod holds. It answers at once, and one background
worker does the work:

| Answer | When |
|---|---|
| 200 `ok` | the list was taken; it replaces any list still waiting |
| 400, the reason | the list breaks a rule |
| 413 `too large` | the body is over 64 KiB, or has no `Content-Length` |
| 404 `not found` | the launcher runs without `--adapter-max-bytes` |

- A `GET` is a 405. A sync before the engine is up is kept for the start.
- **Known limit,** as for `/drain`: no authentication. A pod in the VPC that reaches a model pod's IP can make it hold
  other adapters that podserve has fetched, or none, until the operator's next pass sends the right list. It can't
  name another bucket, prefix or file.

**One pass of the worker,** never two at once, the start's load included:
1. **Unload** each adapter held that the list lacks, or has with another `uri`: `POST /v1/unload_lora_adapter
   {"lora_name": NAME}` to vLLM on loopback. 200 and 404 are done. Anything else keeps it, `loaded` with the error in
   its report, and the next pass tries again; until then its name is not loaded with another `uri`, since vLLM would
   answer `already been loaded` for the old one.
2. **Delete the folder** of an unloaded adapter, unless another adapter held uses it. vLLM may still read the folder for a
   request in progress, so the operator syncs a removal only once nothing uses the adapter (`operator.md`).
3. **Download and load** each adapter the list has and the pod doesn't hold, in the list's order, one at a time. A
   `failed` one is tried again by every pass. Before each adapter the worker looks for a newer list, and starts over with
   that one.

**The download** goes to `<LORAS_DIR>/<FOLDER>`, `FOLDER` the first 20 hex characters of the SHA-256 of the `uri`. The
name is never part of a path. It makes three GETs with the pod's own token, as the compile cache's fetch does:
`_PODSERVE_COMPLETE`, `adapter_config.json` and `adapter_model.safetensors`, each `?alt=media`, and nothing else.
- Without the marker, it fails: `not fetched yet`.
- The marker gives both files' sizes. A file it lacks: `<FILE> is not in the bucket`. Weights above
  `--adapter-max-bytes`, or a config above 1 MiB: `<FILE> is <N> bytes; the limit is <MAX>`, and neither file is asked for.
- A file whose bytes don't add up to that size: `<FILE> has <N> bytes, not <SIZE>`. It stops reading one byte past the size.
- Files are written to `<FOLDER>.part`, which becomes `<FOLDER>` when both are complete. A folder already there is used
  as it is. A failed download leaves nothing behind.

**The load:** `POST /v1/load_lora_adapter {"lora_name": NAME, "lora_path": FOLDER'S PATH}` on loopback. 200 is `loaded`,
and so is a 400 whose text has `already been loaded` (a call that timed out here and ended there). Anything else is
`failed` with vLLM's message (the `error.message` of its JSON), and the folder is deleted. When the call got no answer, the load
may still end in vLLM: the adapter is `failed`, the folder stays, and a later list that lacks the name, or has it with another
`uri`, unloads it first, as a held one.

**The report** gains `adapters`, only with `--adapter-max-bytes`: a list sorted by name, of what the last list taken
names and what is still held:
```json
"adapters": [{"name": "owl", "uri": "gs://…/", "state": "loaded", "bytes": 226521064, "seconds": 2.51, "error": ""}]
```
- `state`: `pending` (not reached yet), `loading` (being downloaded or loaded), `loaded` (vLLM answers for the name) or
  `failed`. `bytes` is the weights' size, 0 before it is known; `seconds` the download and the load.
- **An adapter's failure never fails the base:** the pod turns Ready and serves the rest.
- Each change of state is a log line, `{"launcher":"adapter","name":…,"state":…,"seconds":…,"error":…}`.

### The guard (D-115)

vLLM's own adapter endpoints would let any client load a file from the pod's disk or take an adapter away. Two things
close them: the gateway's rule ("The gateway") and, for a caller that goes straight to a pod's port 8000, the guard, an
ASGI class that vLLM loads (`--middleware`).
- **What it refuses:** an HTTP request whose path, percent-decoded, in lower case and split at `/`, has a segment equal to
  `load_lora_adapter`, `unload_lora_adapter` or `adapters` (blanks around it ignored). vLLM serves SageMaker's
  `POST /adapters` and `DELETE /adapters/{NAME}` beside its own two.
- **From whom:** everyone but a caller on `127.0.0.1` or `::1` with none of the headers `X-Forwarded-For`, `Forwarded`,
  `Via`, `X-Real-Ip` and `X-Envoy-External-Address`. uvicorn takes the caller's address from `X-Forwarded-For` when the
  peer is on loopback, so the address alone proves nothing. `kubectl port-forward`, and `podserve port-forward NAME`
  (`svc/NAME`, port 8000), arrive on loopback inside the pod with no forwarding headers, so they pass the guard and
  reach vLLM's adapter endpoints. That needs `pods/portforward` in podserve's namespace, an operator's right, and
  podserve doesn't try to stop it; P09's security baseline (`[P08/plan-R7]`) may revisit it.
- **Its answer:** 403, `application/json`,
  `{"error":{"message":"adapters are managed by podserve","type":"Forbidden","param":null,"code":403}}`.
- Every other request passes unchanged. T1 tried 15 variants of the paths from another pod, and six forged headers.
- **The source** is `GUARD` in `launcher.py`, a string: the launcher is one file, and the vLLM image has nothing of ours.

## The warm node (v0.4, P06 D6)

A model with `spec.autoscaling.warmNode` (`modelservice.md`) keeps a node while it sleeps, as an active
`CapacityBuffer` (`autoscaling.x-k8s.io/v1beta1`) that names its Deployment.
`render.WarmNodeBuffer(name, replicas, owner)` renders it, and refuses any count but 0 or 1:

| Field | Value |
|---|---|
| `metadata.name` | `NAME` (`platform.BufferName`), in `podserve`, with the model's labels and owner reference |
| `spec.provisioningStrategy` | `buffer.x-k8s.io/active-capacity` |
| `spec.scalableRef` | `{apiGroup: apps, kind: Deployment, name: NAME}` |
| `spec.replicas` | 0 or 1 |

- **GKE makes the pod's shape from the Deployment** (its own `PodTemplate`,
  `capacitybuffer-NAME-pod-template`): the same resources, runtime class, node selectors and
  tolerations. podserve renders no placeholder.
- **Its pods are fake** (`FakePodsInjected`): the autoscaler counts them and nothing runs. No pod object
  exists, so nothing joins the model's pool or Service (checked with an L4 in T1 part B: the buffer held
  `u0`'s g2-standard-12 for 20 minutes with no pod of `u0` on it, and `u0`'s next pod landed on it).
- **Only while the model is `Idle`:** created at 0 by the sleep's last step, raised to 1 once the pods
  are gone, and deleted by any pass that finds the model not `Idle` (`operator.md`). Raised while a pod
  still holds the node, its room wouldn't fit beside the pod, and GKE could add a second node.
- **Autopilot takes a buffer only for a pod billed by its node,** as a GPU pod is. A general-purpose
  pod's buffer is refused ("can't create a buffer with pod based billing"), so the warm node is a
  GPU model's.
- **A cluster that doesn't serve `CapacityBuffer`** refuses the field (`operator.md`), found through
  discovery.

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
| Deployment | `podserve-operator` | one replica, `Recreate`; the container `operator`: the ConfigMap's `operatorImage`, ports 8000 (`serving`, v0.4, first), 8080 (`forward`), 8081 (`respond`) and 8082 (`metrics`, v0.3), liveness and readiness `GET /` on 8081, requests 250m CPU and 256Mi; v0.4's additions below |
| Service | `podserve-gateway-proxy` | port 8080 to the pod's 8080 (D12) |
| Service | `podserve-responder` | port 8081 to the pod's 8081 (D19) |
| PodMonitoring (v0.3) | `podserve-operator` | the operator's pod, port `metrics`, `/metrics`, every 15 s |

- **Its pod's labels:** `app.kubernetes.io/component: operator` and the managed-by label, and its
  selector uses both. The pool labels it adds to its own pod at run time (v0.4) are no part of the
  template, so `init`'s apply never removes them.
- **v0.4 adds** (P06 D16, red team R6), each in `render.Install(image, rules, zone)`:
  - **`containerPort` 8000, named `serving`,** first: the pool's port, where the responder answers for a
    model that sleeps.
  - **The env `POD_NAME`** from `metadata.name`, so the operator can patch its own pod's labels.
  - **The template annotation `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"`,** as the pickers
    have, so the autoscaler doesn't move the pod every sleeping model's requests reach.
  - **A preferred node affinity** to the zone `init` read from `operator_zone`: weight 100,
    `topology.kubernetes.io/zone In [<ZONE>]`. A new pod lands in the zone the load balancer has
    already learned for the pools (a new zone costs 93 to 151 s, T1). With an empty zone there is no
    affinity. A preference, not a rule: with no room there the pod still runs elsewhere.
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
  2 GiB, never below 10 GiB, storage class `standard-rwo`. From v0.4 (P06 D12) it holds two files at
  once, so it is sized at the two largest files together plus 2 GiB, never below 10 GiB
  (`hf.FetchScratchBytes`, `render.Input.FetchScratchBytes`).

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

**One more, only for a model with a Pooling module** (v0.5, P07 D2), after the ones above: `PODSERVE_EXTRA_FILES`, a
JSON list of the files to copy from subfolders, such as `["1_Pooling/config.json"]` (`hf.FetchExtraFiles`,
`render.Input.FetchExtraFiles`). It is set whatever the model's kind, since the Job is the revision's.
- **Each name is checked again:** exactly `FOLDER/config.json`, `FOLDER` matching `[A-Za-z0-9_][A-Za-z0-9._-]*`. A value
  that isn't a JSON list of such names is an unexpected error (exit 1, message `PODSERVE_EXTRA_FILES: …`), before any call.
- **A named file the revision doesn't list** is an unexpected error too, `<NAME> is not in the repository`: an embedding
  model without its pooling settings would give wrong vectors.

**Behaviour:**
1. If `DEST/_PODSERVE_COMPLETE` exists, print `{"event":"cached"}` and exit 0. **From v0.5,** first look for each extra
   file at `DEST/NAME`. When all are there, that's the answer, with no Hub or Secret Manager call. Otherwise do steps 2
   and 3, copy only the missing extra files as in step 5, leave the marker as it is, and end with `cached`: the revision
   was fetched before podserve copied them.
2. Read the latest version of the secret. If the secret has **no version**, or the version is empty,
   use no token. Any other Secret Manager error is fatal (exit 1).
3. List the revision's files. If the model is gated and there's no token, print
   `{"event":"error","code":"GATED_NO_TOKEN"}` and exit 3.
4. Select files with `FetchFileAllowed`: top-level files ending in `.safetensors`, `.json`, `.txt`,
   `.model`, `.jinja` or `.tiktoken`; from v0.5 also the extra files. With no `.safetensors`, print
   `{"event":"error","code":"NO_SAFETENSORS"}` and exit 4.
5. For each file, in Hub order, one at a time: download into `/scratch`, upload to `DEST/NAME` (an extra file keeps
   its folder), check that the
   uploaded size equals the Hub's size, delete the local copy, and print
   `{"event":"file","name":…,"bytes":…,"seconds":…}`.

   **Pipelined from v0.4** (P06 D12): one file downloads while the previous one uploads.
   - At most one download and one upload run at a time, so scratch holds at most two files.
   - Uploads, `file` events and the marker keep Hub order: a file's upload starts after the previous
     file's upload ended.
   - A failed download or upload stops the copy: the other side is waited for, scratch is left empty,
     no marker is written, and the exit is the failure's (a size mismatch is still exit 5, with
     `{"event":"error","code":"SIZE_MISMATCH","file":NAME}`).
   - **The real store uploads a large file in parts:** a file of `CHUNKED_UPLOAD_MIN_BYTES` (256 MiB) or
     more goes through `transfer_manager.upload_chunks_concurrently`, in `CHUNK_BYTES` (64 MiB) parts
     on `CHUNK_WORKERS` (8) threads (`worker_type=transfer_manager.THREAD`, as T1 measured it; the
     library's default is processes). A smaller file is one upload, as before. Either way the size is read
     back from GCS afterwards (`blob.reload()`). A failed part fails the upload: the library cancels the
     multipart upload and raises, and the bucket's lifecycle rule removes what a killed one leaves ("GCS
     layout").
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
- v0.4: the `done` event's `bytes` is what `status.fetch.bytes` and the ModelCache's `weights.bytes`
  record (`modelservice.md`); the reader is T3's (`operator.md`).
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

With `hf_token_secret_name` set (v0.5), the platform's secret is that one instead of `podserve-hf-token`.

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
- **The KV cache tile** (v0.5, P07 T11) of `dashboards/model-service.json`. A model with no KV cache exports
  `vllm:kv_cache_usage_perc` as a constant 0, which reads as an unused cache, so the tile leaves its pods out:
  `avg(vllm:kv_cache_usage_perc{M} unless on (cluster, location, namespace, pod) vllm:cache_config_info{kv_cache_size_tokens="None"})`,
  `M` the model's filter. `vllm:cache_config_info` has no `model_name` label. `unless` and not `and`, so the tile stays
  as it was if that metric is ever missing.
- **The read-ahead's folders** (v0.4, P06 D15): `pkg/render/launcher/ahead-dirs.txt`, one folder per
  line, 1,928 of them: every folder holding a file that a vLLM start opens in the pinned image, traced
  by T1's `evidence/t1-spike/trace.py` on a CPU pod of that image. `launcher.AheadDirs()` passes it
  gzipped (best compression, an empty header) and in base64: 15.6 KB. Regenerate it with the pinned
  image changes: run `trace.py` in a pod of the new image and keep the folders of the paths it lists.
- **The read-ahead's argument:** `pkg/render/launcher/ahead-dirs.b64`, that list gzipped and in base64,
  kept as a file because Go's gzip writes other bytes in other Go versions, and the argument is in every
  read-ahead pod's args. It holds Go 1.26's bytes. Regenerate it after the list changes, with Go 1.26:
  `cd pkg/render/launcher && GOTOOLCHAIN=go1.26.12 go run gen_ahead_dirs.go`. A test pins its sha256
  and checks that it unzips to the list.
- **vLLM's other tables** (v0.5): `testdata/vllm-v0.32.0-tables.txt`, `TABLE ARCH` per line, which the test of
  `catalog/kinds.yaml` checks its names against. Regenerate it with
  `python3 -I hack/vllm-archs.py --tables /tmp/vllm-src/registry.py > testdata/vllm-v0.32.0-tables.txt`, and then read
  `kinds.yaml` again by hand: it says why each family is in it.
- **LoRA's rules** (v0.6): `catalog/vllm-v0.32.0-lora.yaml` (`profile.md`, "LoRA"). Regenerate it with
  `python3 -I hack/vllm-lora.py /tmp/vllm-src > catalog/vllm-v0.32.0-lora.yaml`. The script stops when a base podserve
  lists no longer takes LoRA the same way.
- The scripts parse the files with `ast`, never executing them. The metric names are the ones
  Prometheus *exposes* (`_total`, `_bucket`, `_sum`, `_count`), which is what the dashboard queries.
