# The operator (`podserve-operator`)

The v0.2 operator runs in the cluster and reconciles every
`ModelService` in the `podserve` namespace: it plans it, fetches its weights, creates its serving
and gateway objects, classifies its pods, and writes its status. The CLI becomes a client that
writes the spec and reads the status (`cli.md`). `modelservice.md` defines the status fields;
`platform.md` the names, images and install objects.

- **Code:**
  - `cmd/podserve-operator` (the binary);
  - `pkg/operator` (the reconcile, the loop, the forwarder, the responder, the readiness probe);
  - `pkg/gcp` (Google APIs over REST);
  - `pkg/modelservice` (planning and status helpers shared with the CLI).
- **Types and signatures:** `pkg/operator/types.go` and `pkg/gcp/types.go`.

## Runtime

- **One replica.** The Deployment `podserve/podserve-operator` has strategy `Recreate` and no leader
  election (D7). It runs as the Kubernetes service account `podserve-operator`, whose Workload
  Identity grants are in `platform.md` (D9).
- **The loop (D7):**
  - client-go dynamic informers on ModelServices, Deployments, Pods and Jobs in `podserve`, feeding
    one rate-limited workqueue of ModelService names;
  - a change to a Deployment, Pod or Job enqueues the ModelService named by its
    `podserve.dev/model` label;
  - for a Job, the one named by its `podserve.dev/repo` annotation and revision label: every
    ModelService whose spec source and `status.resolvedRevision` match;
  - one worker calls `Reconcile(ctx, name)` and re-adds the name after the returned
    `RequeueAfter`;
  - an error is logged and the name is requeued with the queue's rate limit.
- **Three servers in the pod:**
  - the TCP forwarder on `:8080` (D12);
  - the HTTP responder on `:8081` (D19);
  - nothing else listens.

  The pod's liveness and readiness probes are `GET /` on 8081.
- **Logs:** stderr is JSON lines only, one per event: `{"ts", "level", "msg", "model"}`, with extra
  fields as needed. Nothing secret is logged: no token, and no secret value.
  - **The API server's warnings** (P04 D4): a warning header is one line at level `WARN`, with `msg`
    `api warning` and the text in `warning`. Autopilot's are dropped, by the rule the CLI uses
    (D-033, `kube.KeepWarning`): code 299 and a text starting `autopilot-`.
  - **client-go's own lines** (klog, such as a watch error) and the standard library's `log` lines
    (the responder's `http.Server` errors) go through the same JSON logger.

## The reconcile (level-triggered)

`Reconcile(ctx, name) (Result, error)` reads the state, takes **at most one step that changes
something**, writes the status, and returns how soon to look again. It never blocks on a fetch, a
rollout or a probe longer than the probe's own 10 s timeout. It never calls the blocking
`kube.EnsureFetchJob` or `kube.WaitReady`; it uses the one-shot reads (`kube.FetchJobState`,
`kube.Serving`, `kube.Get`). It is idempotent: running it twice on an unchanged state writes the
same status and applies the same objects.

Each pass, in order (the first step that applies ends the pass, except where a step says
"continue"):

1. **Read.** Get the ModelService. Not found, or `metadata.deletionTimestamp` set: return
   `Result{}` (garbage collection removes its children; D-021).
2. **The attempt** (D13, D14). An attempt is identified by `metadata.generation` and the
   `podserve.dev/restarted-at` annotation. If `status.attempt` is nil, or its `generation` or
   `restartedAt` differ:
   - write a fresh status: `attempt = {startedAt: now, generation, restartedAt}`, phase `Pending`,
     stage `fetch`, and every other field empty except `observedGeneration = generation`;
   - return `Result{Requeue: true}` (the next pass at once).
3. **A stopped attempt** (P04 D1, D2). If `status.phase` is `Failed`, stop the model:
   1. **Scale down:** make sure its Deployment, if it has one, has `spec.replicas: 0` (JSON merge
      patch, as `kube.Stop`). Every pass checks this.
   2. **Delete its gateway objects** by name (`render.ModelGatewayRefs`, `kube.DeleteOwned`), in this
      order: the HTTPRoute, so the load balancer stops sending to the pool; the HealthCheckPolicy and
      the GCPBackendPolicy, which point at the pool; the InferencePool; the endpoint picker's
      Deployment and Service. Deletes use background propagation, so the picker's pods go with its
      Deployment.
   3. **Record it:** clear `stopError` if set, set `stage` to `stopped` when the model has a
      Deployment, and return `Result{}`.

   - **Only its own objects.** It scales down the Deployment, and deletes an object, only when that
     object's controlling owner reference is this ModelService (its UID). The operator reads the
     object and compares. An object with another owner, or none, is left alone and counts as done, so
     a model named like an install object (`podserve-router`) can't take it down. A Deployment it
     doesn't control counts as no Deployment.
   - **Once per attempt.** The deletes run whether or not there is a Deployment, and an object that
     isn't there counts as done. The operator remembers in memory each attempt whose deletes have all
     gone through (`Reconciler.cleaned`, keyed like the plans of step 5), and later passes of that
     attempt send no request about those six objects. A restarted model that fails again is a new
     attempt, so it is cleaned again. After an operator restart, the first pass cleans every
     `Failed` model once: that is how a model v0.2.0 stopped, which kept its gateway objects, gives
     them back after the upgrade.
   - **An error** ends the stop at that call, so nothing is deleted before what points at it. Record
     its text in `status.failure.stopError` (a delete's names the object: `deleting <KIND> <NAME>:
     <ERROR>`), leave `stage` as it is, and return `RequeueAfter 30s`. The next pass starts again
     from the scale-down.
   - **`stopped`** means the Deployment is at 0 and every delete call has succeeded or found
     nothing. It doesn't wait for the objects to be gone, or for GKE to take the route off the load
     balancer, which takes minutes.
   - **A model that failed before it had a Deployment** keeps the stage it reached, once its deletes
     are done.
   - **What stays:** the ModelService with its status, its Service and its PodMonitoring.

   A failed attempt is never retried on its own. Only a new attempt (step 2) restarts the model, and
   step 7 then creates its gateway objects again.
4. **Validate** (D-019). Default a copy of the spec and run `v1alpha1.Validate`, since `kubectl
   apply` skips the CLI's check. Errors fail the attempt (step 10) with kind `Invalid`, and the
   message is the problems joined by `; ` as `PATH: MESSAGE`.
5. **Plan** (D8), once per attempt. If `status.profile` is empty:
   - read the platform ConfigMap (`kube.PlatformData`); if it's missing, return `RequeueAfter 30s`
     with reason `PlatformNotInitialised` and its message;
   - read the HF token from Secret Manager (`gcp.Client.AccessSecret` on the platform's
     `hfTokenSecret`): a value is the token, and not found means no token;
   - resolve the revision on the Hub and plan with `modelservice.Plan`, the same code as `podserve
     plan` (the catalogue and architectures are embedded);
   - **a gated model without a usable token** fails the attempt as a fetch failure, so `deploy`
     prints v0.1.2's two lines, the `gcloud secrets` hint included, and exits 6 (AC7; master review
     of T10). That covers a `GATED_NO_TOKEN` refusal (the secret has no version), and the Hub's
     `hf.ErrAccessDenied` (its token's owner hasn't accepted the licence). The failure has kind
     `FetchFailed`, `fetch.outcome` `failed`, `fetch.code` `GATED_NO_TOKEN`, and the message
     `fetching <ORG/MODEL> failed: GATED_NO_TOKEN`. No fetch Job is created;
   - any other refusal, or a profile `podserve` can't deploy, fails the attempt with kind
     `Refused` and the message `cannot serve <ORG/MODEL>: <MESSAGE> (<CODE>)`;
   - a Hub error that isn't a refusal (unreachable, 5xx) is a waiting reason `HubUnavailable` with
     its message, `RequeueAfter 30s`;
   - otherwise write `resolvedRevision` and `profile`, and return `Result{Requeue: true}`.
   - **Kept in memory:** the Hub model and the profile, for the attempt. After an operator
     restart, the next pass that needs them plans again against `status.resolvedRevision`, so the
     result is the same.
6. **Fetch**, polled (D-004: the Job has no owner reference), and only while
   `attempt.servingSince` is unset. Once it is set, the weights are in GCS for the attempt, and the
   pass goes straight to step 7: the Job's 1-hour expiry may since have deleted it, and a model
   that loses its pods later must not fetch again. Render the fetch Job (`render.FetchJob`) and
   read it with `kube.FetchJobState` (one-shot):
   - **none:** apply it; phase `Caching`, stage `fetch`, `fetch.outcome` `running`;
     `RequeueAfter 5s`;
   - **running:** phase `Caching`, stage `fetch`; `RequeueAfter 5s`;
   - **failed, and this attempt has seen it running** (`status.fetch` is set): fail the attempt
     with kind `FetchFailed`, `fetch.outcome` `failed`, `fetch.code` the Job's code, and the
     message `fetching <ORG/MODEL> failed: <CODE>`;
   - **failed, and this attempt has never seen it running** (`status.fetch` is empty): it is an
     earlier attempt's. Delete it and return `RequeueAfter 1s`, so a redeploy fetches again;
   - **complete:** `fetch.outcome` is `reused` when the Job was already complete the first time
     this attempt saw it (`status.fetch` still empty), otherwise `cached` or `copied` from its
     termination message. On the
     first pass that sees it complete, set `attempt.servingSince = now`. **Continue.**

   While the fetch runs, the deadline is `startedAt` plus the start timeout (D14, "the fetch has its
   own limit of the same length"). Past it, fail with kind `Timeout`, stage `fetch`.
7. **Children** (D11, D-021). Apply with server-side apply, owned by the ModelService:
   - from `render.Serving`: the Deployment, the Service and the PodMonitoring;
   - from `render.ModelGateway`: the InferencePool, the endpoint picker's Deployment and Service,
     the pool's HealthCheckPolicy and GCPBackendPolicy, and the HTTPRoute.

   The Deployment's replicas come from the spec. The apply is unconditional and idempotent, so a
   restarted model gets back the gateway objects its stop deleted. **Continue.**
8. **Classify** (D15). Read `kube.Serving` and run `kube.Diagnose(serving, now)`:
   - **failed:** for `CrashLoopBackOff`, read the vllm container's previous log, the last 20 lines,
     through `pods/log`. Then fail the attempt with kind `StartFailed`, the message
     `<REASON>: <MESSAGE>`, `failure.lastExitCode` and `failure.lastTerminationReason` from
     `Diagnosis.Last`, and `failure.logTail` (or `failure.logError` when it couldn't be read);
   - **not ready:** phase `Deploying`, stage from the diagnosis, and `reason`/`reasonMessage` from it.
     For `FailedScaleUp` and `NotTriggerScaleUp`, add the autoscaler's cause (below). Past the
     deadline (`servingSince` plus the start timeout), fail with kind `Timeout`. Otherwise
     `RequeueAfter 5s`;
   - **ready: continue.**
9. **Route** (D11). The pods are ready; the model is `Ready` only once a request through the
   Gateway reaches it.
   - Read the Gateway `podserve/podserve-gateway` and its first `status.addresses[].value`.
   - Without an address: stage `route`, reason `RouteNotReady`, message
     `the gateway has no address yet`.
   - With one: probe (below). Reached: phase `Ready`, stage `ready`, no reason,
     `endpoint = http://<ADDRESS>/v1`, and `attempt.readyAt = now` the first time; `RequeueAfter 30s`. Not reached: stage `route`, reason
     `RouteNotReady`, with the probe's message.
   - The deadline applies here too: past it, fail with kind `Timeout`, stage `route`.
   - Otherwise `RequeueAfter 5s`.

   **Once `attempt.readyAt` is set**, later passes run steps 7 to 9 with no deadline:
   - A model in phase `Ready` whose pods are still ready is left as it is (no probe, no write).
   - One whose pods aren't goes back to `Deploying` with its stage and reason, and stays there for
     as long as it takes. When its pods are ready again, the probe decides as before.
   - A failure (D15) still fails and stops it.

   The deadline is decided by `readyAt`, never by the current phase, which is `Deploying` again
   after a reclaim.
10. **Failing an attempt** (D13, D14), whichever step decides it:
    - write `phase: Failed`, `failure.kind`, `failure.message`, the stage reached, and the failure's
      other fields, **before** stopping, so that stopping the pod can't lose the log;
    - copy `failure.message` into `status.message`;
    - then stop as in step 3. The stop's result goes into the same status write when it is known,
      or the next pass.

**The deadline** is the `podserve.dev/start-timeout` annotation (a Go duration; missing or invalid
means `30m`). It counts from `attempt.servingSince` once the fetch is done, and from
`attempt.startedAt` before. It applies only until `attempt.readyAt` is set. The timeout's message is `not ready after <D> (stage: <STAGE>)`, plus
`; last reason: <REASON>: <MESSAGE>` when a reason was current. It is the CLI's v0.1 wording, so
`deploy` prints the same lines.

**Status writes** go through `/status` with a full update of the status (`kube.UpdateStatus`),
always setting `observedGeneration`. A pass that changes nothing writes nothing.

## The autoscaler's cause (D16)

When the diagnosis is `FailedScaleUp` or `NotTriggerScaleUp` for pod `<POD>`, the operator asks
Cloud Logging (`gcp.Client.ScaleUpCause`), at most once a minute per model:
- **The window:** from `attempt.servingSince` to now.
- **The log:** `projects/<PROJECT>/logs/container.googleapis.com%2Fcluster-autoscaler-visibility`.
- **Finding it:** each `decision.scaleUp` entry whose `triggeringPods[].name` is `<POD>` gives an
  `eventId`. The `resultInfo.results[]` entries with those `eventId`s are the pod's scale-up
  results, and the latest one decides:
  - with an `errorMsg`, its `messageId` is the cause;
  - without one, the scale-up worked, and there is no cause (T7's stockout ended this way at 13:52).

  The recorded responses are in `testdata/gcp/`.

The cause is added to `reasonMessage` after the Kubernetes message, word for word:

| `messageId` | Appended |
|---|---|
| `scale.up.error.quota.exceeded` | on-demand: ` (autoscaler: a scale-up in <ZONE> hit a quota; this model counts against <METRIC> in <REGION>)`; spot: ` (autoscaler: a scale-up in <ZONE> hit a quota; this model counts against <SPOT METRIC> in <REGION>, or <METRIC> if the project has no preemptible quota)` |
| `scale.up.error.out.of.resources` | ` (autoscaler: no capacity for a scale-up in <ZONE>)` |
| anything else, or none found | nothing |

- **`<ZONE>`** is read from the instance group URL in the error's `parameters`
  (`…/zones/<ZONE>/instanceGroups/…`). When there's no zone, the words ` in <ZONE>` are left out.
- **`<METRIC>`** is `quota.MetricFor(catalogue, profile GPU type, OnDemand)`, and `<SPOT METRIC>`
  the same with `Spot`. `<REGION>` is the platform's.
- **Why a spot model names both** (D3, D16; P03 T19 finding 5): a project without preemptible
  quota runs spot VMs on the standard quota. The operator can't read quota values, and isn't given
  the permission to, so it can't tell which one applies. It names both (`CauseQuotaSpot`).
- **A spot model whose catalogue entry has no on-demand metric** (none today) gets the on-demand
  form with the spot metric.
- **When the catalogue names no metric,** the quota text ends at `hit a quota)`.

The log never names the metric (T9), so the message doesn't claim the autoscaler named it. A
Logging error is logged by the operator, and the reason stays without a cause.

## The readiness probe (D11)

`Prober.Probe(ctx, address, servedName)`:
- sends `POST http://<ADDRESS>/v1/completions` with the body
  `{"model":"<SERVED>","prompt":"ping","max_tokens":1}`, a 10 s timeout and no retries;
- `Reached` is true only for HTTP 200 **without** the responder's header `X-Podserve-Responder`.

Otherwise `RouteNotReady`'s message is, by case:
- the responder answered: `the gateway sent the request to podserve's responder (<STATUS>): no route to the model yet`;
- another status: `the gateway answered <STATUS>`;
- a transport error: `the gateway didn't answer: <ERROR>`.

## The responder (D19)

An HTTP server on `:8081`, behind the Service `podserve-responder` and the Gateway's catch-all
route. It knows the models from the operator's ModelService informer. Every answer carries
`X-Podserve-Responder: true`; JSON answers have `Content-Type: application/json`.

| Request | Status | Body |
|---|---|---|
| `GET /` | 200 | `ok` (`text/plain`; GKE's default health check, T9) |
| `GET /v1/models` | 200 | `{"object":"list","data":[{"id":"<SERVED>","object":"model","created":<UNIX>,"owned_by":"podserve"}…]}`: every ModelService, sorted by served name; `created` is its creation time |
| a request naming a deployed model that has stopped (phase `Failed`) | 503, no `Retry-After` | `{"error":{"message":"The model '<M>' has stopped; deploy it again to serve it.","type":"ServiceUnavailableError","param":"model","code":"model_stopped"}}`: never `status.message` |
| a request naming any other deployed model | 503, with `Retry-After: 30` | `{"error":{"message":"The model '<M>' is deployed but not routed yet (phase <PHASE>); retry in a moment.","type":"ServiceUnavailableError","param":"model","code":"model_not_ready"}}` |
| a request naming a model that isn't deployed | 404 | `{"error":{"message":"The model '<M>' does not exist. Deployed models: <A>, <B>.","type":"NotFoundError","param":"model","code":"model_not_found"}}` (with no models: `… does not exist. No models are deployed.`) |
| a request with no model | 400 | `{"error":{"message":"The request names no model.","type":"BadRequestError","param":"model","code":"model_required"}}` |
| any other request (no body, not the two GETs) | 404 | `{"error":{"message":"Unknown request: <METHOD> <PATH>.","type":"NotFoundError","param":null,"code":"not_found"}}` |

- **The model** is the `X-Gateway-Model-Name` header the body-based router sets (T9: it sets it
  even when no rule matches). Without the header, it is the `model` field of a JSON body.
- **"Deployed"** means a ModelService whose served name (the spec's, or its default) equals it.
- **`<PHASE>`** is `status.phase`, or `Pending` when empty.
- **`<A>, <B>`** are the deployed served names, sorted, joined by `, `.
- **The format:** the JSON is compact, keys in the order shown, and ends with a newline.

### Which 503 a client gets, by stage (P04 D3)

A request naming a deployed model reaches the responder only while the load balancer has no route
for that model. The operator creates the route in step 7, when the fetch ends, and deletes it when
the model stops.

| The model's stage | Who answers | The answer |
|---|---|---|
| none yet, or `fetch` | the responder | 503 `model_not_ready`: JSON, with `Retry-After: 30` |
| `node`, `image`, `loading` | the load balancer, since the route points at a pool with no ready pod | 503 in plain text (`unconditional drop overload` or `no healthy upstream`), no `Retry-After` |
| `route` | whichever the load balancer has reached: the responder before it has the route, its own plain-text 503 until the pool passes its health check, then the model | as above, then the model's |
| `ready` | the model | its own |
| `stopped`, or any other stage with phase `Failed` | the responder, once the model's route is deleted | 503 `model_stopped`: JSON, no `Retry-After` |

- **GKE takes minutes to apply a route, or its removal.** Just after the fetch ends, the responder
  still answers. Just after a stop, the load balancer may still answer with its plain-text 503. It
  also does for as long as the scale-down or the route's delete keeps failing (`stopError`).
- **The answers alternate while the change spreads.** Measured on v0.2.1 (T9): after a stop, the first
  `model_stopped` came after about 3 minutes, and the last plain-text 503 up to a minute later.
- **v0.2.1 documents the plain-text 503** of a model that is starting, and doesn't change it: routing
  a model only once it is Ready would cost every cold start the minutes a new route takes.

## The forwarder (D12)

A TCP listener on `:8080`, behind the Service `podserve-gateway-proxy`. For each connection:
1. read the Gateway `podserve/podserve-gateway` from the informer cache, and its first
   `status.addresses[].value`;
2. dial `<ADDRESS>:80` with a 10 s timeout, and copy bytes both ways until either side closes.

Without an address, it closes the connection at once and logs `gateway podserve/podserve-gateway
has no address yet`. A failed dial is logged and closes the connection.

## What it watches and touches: the Role

The operator's Role in `podserve` is built from one list, `operator.Rules`, which `render` turns
into the Role (T12). An offline test checks that every action the reconcile performs on the fake
cluster is allowed by it (T10, T14). It creates no RBAC objects (D11).

| API group | Resources | Verbs |
|---|---|---|
| `podserve.dev` | `modelservices` | get, list, watch |
| `podserve.dev` | `modelservices/status` | get, update, patch |
| `""` | `configmaps` | get, list, watch |
| `""` | `pods` | get, list, watch |
| `""` | `pods/log` | get |
| `""` | `events` | get, list, watch |
| `""` | `services` | get, list, watch, create, patch, delete |
| `apps` | `deployments` | get, list, watch, create, patch, delete |
| `apps` | `replicasets` | get, list, watch |
| `batch` | `jobs` | get, list, watch, create, patch, delete |
| `monitoring.googleapis.com` | `podmonitorings` | get, list, watch, create, patch |
| `inference.networking.k8s.io` | `inferencepools` | get, list, watch, create, patch, delete |
| `gateway.networking.k8s.io` | `httproutes` | get, list, watch, create, patch, delete |
| `gateway.networking.k8s.io` | `gateways` | get, list, watch |
| `networking.gke.io` | `healthcheckpolicies`, `gcpbackendpolicies` | get, list, watch, create, patch, delete |

Server-side apply is a `patch`. Creating an object through it also needs `create`. `delete` on the
gateway kinds, Deployments and Services is for a stop (step 3), which deletes only what the
ModelService controls; RBAC can't express that, so the code checks it.

## Google APIs (D9)

`pkg/gcp` calls three endpoints over `net/http`, each with the bearer token from the metadata
server. No client library is used.

| Call | Request | Result |
|---|---|---|
| `Token` | `GET http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token`, header `Metadata-Flavor: Google` | `access_token`; cached until 60 s before `expires_in` runs out |
| `AccessSecret(secret)` | `GET https://secretmanager.googleapis.com/v1/<SECRET>/versions/latest:access`, where `<SECRET>` is the platform's `hfTokenSecret`, `projects/<P>/secrets/<S>` | the base64-decoded `payload.data`; a 404 is "not found" (no version, T9), not an error |
| `ScaleUpCause(project, pod, from, to)` | `POST https://logging.googleapis.com/v2/entries:list` with `{"resourceNames":["projects/<P>"],"filter":"logName=\"projects/<P>/logs/container.googleapis.com%2Fcluster-autoscaler-visibility\" AND timestamp>=\"<FROM>\" AND timestamp<=\"<TO>\"","orderBy":"timestamp asc","pageSize":1000}` | the cause above, following `nextPageToken` |

- **Base URLs are fields of the client,** so tests point them at a local server. The recorded
  responses are in `testdata/gcp/`.
- **Errors** name the call and the HTTP status, and never include the token.

## Identity and image

- **Identity:** the Kubernetes service account `podserve/podserve-operator`, with
  `roles/secretmanager.secretAccessor` on the HF-token secret and `roles/logging.viewer` on the
  project, as a Workload Identity Federation principal (`platform.md`, IAM). There is no Google
  service account.
- **The image** is built by `podserve init` with Cloud Build from the repository root
  (`images/operator/Dockerfile`, `images/operator/cloudbuild.yaml`, `.gcloudignore`). It is a static
  Go binary on a distroless base, and `init` pins it by digest (D10). Its version is the
  `_VERSION` build substitution, linked in with `-X main.version`; with none it is `dev`. It is the
  fetch Job's `PODSERVE_VERSION`, so the cache marker records it (F3).
