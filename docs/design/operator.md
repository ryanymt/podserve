# The operator (`podserve-operator`)

The v0.2 operator runs in the cluster and reconciles every
`ModelService` in the `podserve` namespace: it plans it, fetches its weights, creates its serving
and gateway objects, classifies its pods, and writes its status. The CLI becomes a client that
writes the spec and reads the status (`cli.md`). `modelservice.md` defines the status fields;
`platform.md` the names, images and install objects.

- **Code:**
  - `cmd/podserve-operator` (the binary);
  - `pkg/operator` (the reconcile, the loop, the forwarder, the responder, the readiness probe; from
    v0.3 the sleep and the wake, `idle.go`, and the metrics page, `metrics.go`; from v0.4 the label pool,
    `label.go`, and ModelCache, `modelcache.go`);
  - `pkg/gcp` (Google APIs over REST);
  - `pkg/modelservice` (planning and status helpers shared with the CLI).
- **Types and signatures:** `pkg/operator/types.go` and `pkg/gcp/types.go`.

## Runtime

- **One replica.** The Deployment `podserve/podserve-operator` has strategy `Recreate` and no leader
  election (D7). It runs as the Kubernetes service account `podserve-operator`, whose Workload
  Identity grants are in `platform.md` (D9).
- **The loop (D7):**
  - client-go dynamic informers on ModelServices, Deployments, Pods and Jobs in `podserve`, feeding
    one rate-limited workqueue of ModelService names. One on the Gateways feeds only the forwarder;
  - a change to a Deployment, Pod or Job enqueues the ModelService named by its
    `podserve.dev/model` label;
  - for a Job, the one named by its `podserve.dev/repo` annotation and revision label: every
    ModelService whose spec source and `status.resolvedRevision` match;
  - a client's request for a sleeping model enqueues it too (`Reconciler.Requested`, v0.3, "Wake");
  - a base's adapters have a key of their own in the same queue, `adapters/<BASE>` (v0.6, "Adapters");
  - once the caches have synced, and before the first pass, the label pool's sweep runs, and again every
    10 minutes (v0.4, "The label pool");
  - one worker calls `Reconcile(ctx, name)` and re-adds the name after the returned
    `RequeueAfter`;
  - an error is logged and the name is requeued with the queue's rate limit.
- **A client's request costs no Kubernetes API request** (v0.3, P05 T22). All of the operator's API requests share
  one client with a limit (below). Until v0.2.1 the responder listed the ModelServices for each request it answered, and
  the forwarder read the Gateway for each connection. The limit was 5 a second then: after 10 s of 20 client requests a
  second, a read of the reconcile waited 28 s, and a sleeping model is woken by just such clients.
  - **The responder and the forwarder read the informers' caches,** which the loop keeps: the ModelServices and the
    Gateway.
  - **While the operator starts,** the caches are empty. A request that needs one waits for it, at most 5 s
    (`cacheWait`). After that the responder answers as if no model were deployed and the forwarder as if the Gateway had
    no address, and a `WARN` says which cache is missing. `GET /` needs none.
- **The limit on API requests** (v0.3, P05) is 20 a second, and 40 at once after a quiet spell (`apiQPS`, `apiBurst`).
  Until v0.2.1 it was client-go's default, 5 and 10. A pass makes 15 requests for a Ready model every 30 s, 17 with
  autoscaling, and 17 for a starting one about every 5 s.
  - **v0.4 recounted** (P06 T3). A Ready model's pass makes no more: its label is known off and changes only
    with its state, and its ModelCache is read only during a start. The first pass after the operator starts
    asks once whether the model has a warm-node buffer (1 more). A starting model's pass adds at most 3: its
    ModelCache read and status write, and a label patch when the label changes; a pass of step 8 that runs
    the label's streak reads the Gateway (1 more), so at most 21 every 5 s. Once per start, the pass that ends
    the fetch reads and writes the ModelCache twice (the weights at step 6, then the entry at step 8: 22), and
    the revision's first pass creates it (1 more); a conflict is read and written again once (2 more). All
    stay far below 20 a second. A drain pass no longer deletes a route
    (1 fewer). An idle pass makes 1 to 2 as before, and up to 3 more with a warm node: the buffer's read, a
    list of the model's pods while the buffer is at 0, and its apply. The sweep makes 1, plus one patch per
    stray label, every 10 minutes. The launchers' reports and drains are plain HTTP to the pods, as the
    metrics are: no API request.
- **Four servers in the pod:**
  - the TCP forwarder on `:8080` (D12);
  - the HTTP responder on `:8081` (D19), and the same responder on `:8000` (v0.4, P06 D16), the port of
    every model's pool, for the pools the operator's pod stands in ("The label pool");
  - the operator's metrics on `:8082` (v0.3, P05 D10), which no Service and no route points at;
  - nothing else listens.

  The pod's liveness and readiness probes are `GET /` on 8081.
- **Its own pod's name** comes from `POD_NAME` (the downward API, v0.4): the label pool's labels go on that
  pod. Without it (a test, a local run) the operator logs `LogNoPodName` at `WARN` once at start, patches no
  label, and puts no model to sleep.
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

Two passes change more than one thing (v0.3, P05): the wake's pass, which writes the status, applies
the children with the route and raises the count; and a sleep's last pass, which scales to 0 and writes
the status. Each is safe to lose halfway: the next pass finishes it.

**A pass that fails with a not-found** (v0.3, W13) reads the ModelService again before it returns the
error. If the model is gone or being deleted, the pass was overtaken by the delete: it ends as step 1 does,
with no error, and nothing is logged. Any other not-found is an error as before.

**v0.4 adds to each pass** (P06): the label the operator's own pod carries for the model, decided by the
step the pass ends in and patched after its status write ("The label pool"); the warm node's buffer, only
while the model is `Idle` ("The warm node"); and the model revision's ModelCache, at the fetch and while a
start is under way ("ModelCache").

Each pass, in order (the first step that applies ends the pass, except where a step says
"continue"):

1. **Read.** Get the ModelService. Not found, or `metadata.deletionTimestamp` set: forget what this
   process remembers of it (`Reconciler.forget`), tell the recorder it is `Gone` (v0.3), take its label off
   the operator's pod (v0.4), and return `Result{}` (garbage collection removes its children, the warm
   node's buffer included; D-021). Otherwise tell the recorder the model's `lastStart`, as the status has it
   (`Seen`). **A model that isn't `Idle`** has no warm-node buffer (v0.4): if this process doesn't know it has
   none, delete it ("The warm node"); a delete that fails is logged, and the pass goes on to step 2.
2. **The attempt** (D13, D14). An attempt is identified by `metadata.generation` and the
   `podserve.dev/restarted-at` annotation. If `status.attempt` is nil, or its `generation` or
   `restartedAt` differ:
   - write a fresh status: `attempt = {startedAt: now, generation, restartedAt}`, phase `Pending`,
     stage `fetch`, `lastStart` begun at `now` with the stage `fetch` ("The start record"), and every
     other field empty except `observedGeneration = generation`;
   - forget what this process remembers of the model (`Reconciler.forget`): its streaks, its idle clock
     and any recorded request;
   - return `Result{Requeue: true}` (the next pass at once).

   **The start's kind** is `restart` when only `restartedAt` differs from the attempt before, and `deploy`
   otherwise. One `podserve deploy` is one attempt because it is one write (v0.5, P07 T10; `cli.md`, "Applying"):
   until v0.4 it wrote the spec and then the annotations, and a pass in between made two attempts of one deploy,
   the second a `restart`. The operator doesn't guess which writes belong together.

   This holds in any phase: a new attempt wakes an `Idle` model and ends a drain.
3. **A stopped attempt** (P04 D1, D2). If `status.phase` is `Failed`, stop the model:
   1. **Scale down:** make sure its Deployment, if it has one, has `spec.replicas: 0` (JSON merge
      patch, as `kube.Stop`). Every pass checks this.
   2. **Delete its gateway objects** by name (`render.ModelGatewayRefs`, `kube.DeleteOwned`), in this
      order: the HTTPRoute, so the load balancer stops sending to the pool; the HealthCheckPolicy and
      the GCPBackendPolicy, which point at the pool; the InferencePool; the endpoint picker's
      Deployment and Service. Deletes use background propagation, so the picker's pods go with its
      Deployment.
   3. **Record it:** clear `stopError` if set, clear `endpoint` (v0.3: nothing answers there), copy
      `replicas` and `readyReplicas` ("Status writes"), set `stage` to `stopped` when the model has a
      Deployment, and return `Result{}`.
   4. **The label off** (v0.4): every pass of a `Failed` model takes its label off the operator's pod, after
      its status write.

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
   **3a. An idle model** (v0.3, P05 D1). If `status.phase` is `Idle`: with a client's request recorded,
   this is the wake's pass ("Wake"), which **continues** with step 4. With none, it is an idle pass
   ("Sleep"), which ends here, with the label on. So an idle model is never planned, validated or
   classified, and its pass reads no events, and no pods but the warm node's list ("The warm node").

   **3b. A model going idle** (v0.3, P05 D6): phase `Ready` with the reason `GoingIdle`. With a client's
   request recorded, the drain is cancelled; with none, this is a drain pass ("Sleep"). Either way the pass
   ends here, with the label on. So a drain needs no plan, and no Hub after an operator restart.

   In any other phase, a recorded request is dropped (`Reconciler.dropRequest`): it was for a sleep that
   is over.
4. **Validate** (D-019). Default a copy of the spec and run `v1alpha1.Validate`, since `kubectl
   apply` skips the CLI's check. Errors fail the attempt (step 10) with kind `Invalid`, and the
   message is the problems joined by `; ` as `PATH: MESSAGE`.
   - **The warm node needs the cluster** (v0.4, P06 D6). A spec that passes, and has a warm node
     (`v1alpha1.WarmNode`), on a cluster that doesn't serve CapacityBuffers (`kube.Client.Serves` on
     `kube.CapacityBuffers`, through discovery) fails the attempt the same way, with the message
     `MsgNoCapacityBuffer`. Discovery's answer is kept for the process; a discovery that fails is the
     pass's error, and the next pass asks again.
   - **Pod snapshots need a bucket and the cluster** (v0.4, P06 K35). Once the platform is read, a model that
     asks for snapshots it can't have fails the attempt as `Invalid` (`snapshotInvalid`: `MsgNoSnapshotBucket`,
     `MsgNoPodSnapshots`; "Pod snapshots").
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
     `Refused` and the message `cannot serve <ORG/MODEL>: <MESSAGE> (<CODE>)`. So does, after those, a spec
     that sets `spec.snapshots: true` for a model that isn't served as text (v0.5), or on a plan of more than one GPU (v0.4), by `modelservice.SnapshotsRefusal`;
   - a Hub error that isn't a refusal (unreachable, 5xx) is a waiting reason `HubUnavailable` with
     its message, `RequeueAfter 30s`;
   - otherwise write `resolvedRevision` and `profile`, and return `Result{Requeue: true}`.
   - **Kept in memory:** the Hub model and the profile, for the attempt. After an operator
     restart, the next pass that needs them plans again against `status.resolvedRevision`, so the
     result is the same.
   - **`status.profile` is what the pods are rendered from** (v0.5, P07 T9). A newer podserve can plan the same
     revision differently, and v0.4 wrote no kind. So every pass that has the plan sets `profile` from it; the
     pass's own status write carries it, when it differs. No write is added, no attempt begins, and a pass that
     fails after planning loses nothing. An `Idle` or `Failed` model isn't planned, so its profile stays as it was
     until it starts again.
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

   Each of these passes but the earlier attempt's delete records what it found on the revision's ModelCache,
   and a `copied` fetch's bytes in `fetch.bytes` (v0.4, "ModelCache").

   While the fetch runs, the deadline is `startedAt` plus the start timeout (D14, "the fetch has its
   own limit of the same length"). Past it, fail with kind `Timeout`, stage `fetch`.
7. **Children** (D11, D-021). Apply with server-side apply, owned by the ModelService:
   - from `render.Serving`: the Deployment, the Service and the PodMonitoring;
   - from `render.ModelGateway`: the InferencePool, the endpoint picker's Deployment and Service,
     the pool's HealthCheckPolicy and GCPBackendPolicy, and the HTTPRoute.

   - from `render.Autoscaling` (v0.3): the AutoscalingMetric and the HPA, for a model that scales out.
   - from `render.SnapshotPolicy` (v0.4), first in the apply: the model's PodSnapshotPolicy, while its snapshots
     are on and not given up. Without it, one an earlier pass left is deleted once per attempt ("Pod snapshots").

   The apply is unconditional and idempotent, so a restarted model gets back the gateway objects its stop
   deleted.
   - **A model that doesn't scale out** has neither autoscaling object, so any it had before are deleted
     (`render.AutoscalingRefs`, `kube.DeleteOwned`): autoscaling was removed from the spec, or its maximum
     fell to the floor. Once per attempt per process, as step 3's deletes are (`Reconciler.unscaled`).
   - **The count** (v0.3, P05 D15). Without `spec.autoscaling` the Deployment's `replicas` come from the
     spec, in the apply. With it the apply carries none. After step 8's read, a `spec.replicas` below the
     floor (`v1alpha1.Floor`) is raised to it with `kube.Scale`. This is how a restarted model leaves 0, a
     woken one gets its pod, and a floor of 2 is reached: the API server creates a Deployment at 1, and an
     HPA without a Ready pod never raises a count (T1). It is never lowered here.
   - **A fixed model that gains `spec.autoscaling`** goes to its floor: the apply gives up `replicas`, the
     API server sets 1, and the operator raises that. The HPA scales it out again if the load asks for it.

   **Continue.**
8. **Classify** (D15; v0.3, P05 D16). Read `kube.Serving`, set its `Floor` to `v1alpha1.Floor`, and run
   `kube.Diagnose(serving, now)`. `cli.md`, "Which reason counts", says what makes a model Ready: its
   floor of Ready pods. Copy `replicas` and `readyReplicas` into the status. v0.4 then:
   - writes `status.cacheKey` and, while a start is under way, records its pods' reports on the ModelCache
     ("ModelCache");
   - sends `POST /undrain` to each of the model's running pods that carries its pool label, has started
     (`kube.PodStarted`) and isn't Ready (`kube.PodReady`): a pod a cancelled sleep, a new attempt or an
     operator restart left drained ("Sleep"). An error is ignored; the next pass asks again. A pod frozen for
     its snapshot is asked too, and its call times out ("Pod snapshots");
   - with the model's snapshots on, reads its `PodSnapshot`s first, then gives up a snapshot that can't serve
     and records the ModelCache's snapshot item ("Pod snapshots");
   - decides the label ("The label pool"), from this pass's count of Ready pods of the newest template.

   Then:
   - **failed:** for `CrashLoopBackOff`, read the vllm container's previous log, the last 20 lines,
     through `pods/log`. Then fail the attempt with kind `StartFailed`, the message
     `<REASON>: <MESSAGE>`, `failure.lastExitCode` and `failure.lastTerminationReason` from
     `Diagnosis.Last`, and `failure.logTail` (or `failure.logError` when it couldn't be read);
     A start under way notes the stage first, so the record ends where it failed;
   - **not ready:** phase `Deploying`, stage from the diagnosis, and `reason`/`reasonMessage` from it.
     For `FailedScaleUp` and `NotTriggerScaleUp`, add the autoscaler's cause (below). Note the stage in
     the start record, which begins a `recover` for a model that was `Ready` ("The start record"). Past
     the deadline (below), end the start. Otherwise `RequeueAfter 5s`;
   - **ready: continue.** The diagnosis may carry a reason all the same, a pod's above the floor. A model
     that is already `Ready` shows it, with its cause, in `reason` and `reasonMessage`, and clears them
     when it goes.
9. **Route** (D11). The pods are ready; the model is `Ready` only once a request through the
   Gateway reaches it.
   - Read the Gateway `podserve/podserve-gateway` and its first `status.addresses[].value`.
   - Without an address: stage `route`, reason `RouteNotReady`, message
     `the gateway has no address yet`.
   - With one: probe (below). Not reached: stage `route`, reason `RouteNotReady`, with the probe's
     message.
   - **Reached, a streak of them** (v0.3, P05 D12, W11): the model is `Ready` after 4 probes in a row
     reached it, the last at least 15 s after the first (`ReadyStreak`, `ReadyStreakSpan`). The load
     balancer's parts learn a route at different times, and one probe asks only one of them. Until then:
     stage `route`, reason `RouteNotReady`, message `MsgSettling`.
     - The streak is this process' (`memory.ready`). A probe that doesn't reach the model, a missing
       address, pods that aren't ready and a new attempt each start it again.
     - Both numbers count: a status write starts the next pass at once, so four probes can take a second.
   - **Ready:** phase `Ready`, stage `ready`, no reason, `endpoint = http://<ADDRESS>/v1`,
     `attempt.readyAt = now` the first time, the start record finished, and the streak and the idle clock
     forgotten; `RequeueAfter 30s`. The same pass reads the real KV cache (v0.5, below), before its status write.
   - Note the stage `route` in the start record. The deadline applies here too. Otherwise
     `RequeueAfter 5s`.

   **A model already in phase `Ready`** whose floor of pods is still ready isn't probed, however slow it
   is: a busy model can keep a probe waiting for longer than the probe's 10 s (T1). Its counts and its
   reason are written when they change. A model that sleeps has its idle check here ("Sleep").
   `RequeueAfter 30s`. The one exception (v0.4) is the label's streak: while the model's label is on or
   unknown, this pass probes once for it ("The label pool") and returns `RequeueAfter 5s`. A busy model's
   probe that times out counts for that streak, so it ends in four probes ("The label pool").

   **The real KV cache** (v0.5, P07 D8, T9): `status.kvCache` is what vLLM made, which the profile only estimates.
   - **When:** once per attempt. The pass that makes the model `Ready` reads it, and while it is absent each later
     pass of a `Ready` model tries again. A new attempt starts without one. That holds for a model that never sleeps
     too, and for one v0.4's operator made `Ready`.
   - **From:** `PodMetrics.Read` on the Ready pods of the newest template (`kube.NewestReadyPods`, the ones
     `NewestReady` counts): the first pod whose page says it (`Load.KVCache.Known`). With no such pod, no
     `PodMetrics` or no profile, nothing is read.
   - **What:** `none: true` for `kv_cache_size_tokens="None"` (K8); otherwise `tokens`, and `bytes` = `tokens` ×
     `profile.kvBytesPerToken`.
   - **Never a reason to wait:** a page that can't be read, or doesn't say, delays nothing and logs nothing
     (`LogUnreadable` is the idle check's).
   - **A later start of the same attempt** (a wake, a recover) can have a somewhat larger one, from the compile cache
     (K37). The status keeps the first: the smaller, so the safe one to compare the estimate with.

   **How the page says it** (`kube.ParseLoad`): the label `kv_cache_size_tokens` of `vllm:cache_config_info`, a gauge
   that is always 1. The first line of that name whose label is `None` or a whole number above 0 counts. A line
   without the label, with another value, or that can't be parsed says nothing, and **never** makes the page an error:
   the idle check needs the rest of it. The labels are read as pairs, since a value can hold commas, braces and
   escaped quotes.

   One whose pods aren't ready goes back to `Deploying` with its stage and reason (step 8). When its pods
   are ready again, the streak decides as before. A failure (D15) still fails and stops it.
10. **Failing an attempt** (D13, D14), whichever step decides it:
    - write `phase: Failed`, `failure.kind`, `failure.message`, the stage reached, and the failure's
      other fields, **before** stopping, so that stopping the pod can't lose the log;
    - copy `failure.message` into `status.message`;
    - then stop as in step 3. The stop's result goes into the same status write when it is known,
      or the next pass.

**The deadline.** A start may take the `podserve.dev/start-timeout` annotation (a Go duration; missing or
invalid means `30m`). Until the fetch is done, it counts from `attempt.startedAt` (step 6). After that, in
steps 8 and 9, it depends on the start (v0.3, P05 D9):

| The start | Counts from | Past it |
|---|---|---|
| `deploy` or `restart` | `attempt.servingSince` | the attempt fails with kind `Timeout` (step 10) |
| `wake` | `lastStart.startedAt` | back to `Idle` ("Wake") |
| `recover` of a model with a minimum of 0 | `lastStart.startedAt` | back to `Idle` ("Wake") |
| any other `recover` | no deadline: it takes as long as it takes (D-056) | |

- **At least 15 minutes after the node arrives** (`NodeGrace`, v0.3, P05 D13). A stockout can use up the
  whole timeout and end a start just as its node comes. So once the start has left the stage `node`, its
  deadline is no earlier than 15 minutes after that: after the `startedAt` of the stage that follows the
  last `node` in `lastStart.stages`. A start that is at `node`, again or still, has no grace.
- **The message** is `not ready after <D> (stage: <STAGE>)`, plus `; last reason: <REASON>: <MESSAGE>` when
  a reason was current. `<D>` is what the start was given, from where it counts to its deadline, in whole
  seconds as Go prints a duration: `30m0s`, or longer with the grace. It is the CLI's v0.1 wording, so
  `deploy` prints the same lines.

**Status writes** go through `/status` with a full update of the status (`kube.UpdateStatus`),
always setting `observedGeneration`. A pass that changes nothing writes nothing.
- **`replicas` and `readyReplicas`** (v0.3) are the Deployment's `spec.replicas` and
  `status.readyReplicas`, as the pass read them, or the count the pass itself has just set. Both are 0
  without a Deployment. Steps 3, 3a and 8 write them.

## The start record (v0.3, P05 D9)

`status.lastStart` is the model's latest start; `modelservice.md`, "The last start", has its fields.

**A start begins:**
- **`deploy` or `restart`:** with the attempt, in step 2, at `attempt.startedAt`. It is a `restart` when only
  `restartedAt` differs from the attempt before, and a `deploy` otherwise;
- **`wake`:** in the wake's pass;
- **`recover`:** in the pass that finds a model not ready (step 8) whose last start has finished, at `now`.

**While it runs,** each pass of steps 6, 8 and 9 notes the stage the model is at. When that differs from the
last entry of `stages`, the last entry gets its `seconds` and the new stage is added, beginning `now`. A stage
the start comes back to is added again. With more than 20 entries (`v1alpha1.MaxStartStages`) the oldest
goes.

**It ends** when the model is `Ready`: `readyAt = now`, and the last stage gets its `seconds`. A start that
fails or misses its deadline has no `readyAt`, and its last stage no `seconds`.

- **`seconds`** is the difference of the two times in whole Unix seconds, so a start's stages add up to
  `readyAt` minus `startedAt` exactly.
- **A scale-out or a scale-in is no start,** and neither is a sleep: `lastStart` stays as it is.
- **A status without `lastStart`** was written by v0.2.1's operator.
  - Mid-start (`attempt.readyAt` unset), the first pass that would note a stage makes the record the attempt
    implies: kind `restart` if `attempt.restartedAt` is set and `deploy` if not, `startedAt` the attempt's,
    and the current stage beginning `now`. Its deadline counts from `servingSince`, as above.
  - A model that has been `Ready` gets one at its next start. Losing its pods is a `recover`.

## The label pool (v0.4, P06 D16)

A model's route, InferencePool, health check and endpoint picker stay from its deploy to its stop: a sleep and a
wake never touch them, so a wake no longer waits minutes for the load balancer to learn a new backend. The pool
selects the label `pool.podserve.dev/NAME: "true"` (`platform.PoolLabel`). The model's pods always carry it
(`platform.md`). The operator's own pod carries it while the model has no Ready pod of its newest template, so
that a request through the pool reaches the responder on 8000 instead of a plain 503: it wakes an `Idle` model,
and says a starting one is starting. The pool's health check asks `GET /` on 8081 of each endpoint: the model
pod's launcher, or the operator's responder.

- **The patch:** a JSON merge patch of one key on the operator's own pod (`POD_NAME`), `kube.PatchPodLabel`:
  `{"metadata":{"labels":{"pool.podserve.dev/NAME":"true"}}}` to set it, `null` to remove it. Only that pod,
  only that key (the route review's R12).
- **What this process knows** (`Reconciler.labels`): each model's key on, off or unknown, as its last patch
  that went through, or the sweep's read, left it. A pass patches only when the label it decides differs from
  what is known; unknown counts as differing. A patch that fails makes the key unknown and is the pass's
  error (the status is already written), so the loop tries again.
- **After the status write** (R4): the pass decides the label from the state it has just written, and patches
  last. So a pass that writes `Ready` takes the label off only once `Ready` is written: if the write fails,
  the label stays on with the status that still says the start.

**The label, by the step the pass ends in:**

| The pass | The label |
|---|---|
| step 1: the model is gone, or being deleted | off |
| step 2, a new attempt; steps 4 to 6 (`Pending`, `Caching`), and a pass that returns an error | as it is |
| a `Failed` model (step 3), or a pass that fails the attempt (step 10) | off |
| step 3a, an idle pass | on |
| a wake past its deadline, back to `Idle` | on, patched whatever this process knows (below) |
| step 3b, a drain pass, cancelled or not | on |
| steps 8 and 9, with no Ready pod of the newest template (`kube.NewestReady` 0) | on, and the label's streak starts again |
| steps 8 and 9, with one or more, and the label known off | off |
| steps 8 and 9, with one or more, and the label on or unknown | the label's streak: off once it is complete; until then on when known on, as it is when unknown |

The wake's pass goes on to the later steps, which decide; so does a cancelled drain's next pass. A model's
pod of an older template doesn't count (a restart's old pod is leaving), nor does one being deleted.

**The label's streak** (`memory.label`; the route review's R5): `LabelStreak` (4) probes in a row reached the
model, the last at least `LabelStreakSpan` (15 s) after the first, while a pod of the newest template was
Ready. It is the label's own, separate from step 9's streak (`memory.ready`), because step 9 runs only once
the floor's pods are Ready, and a model with a floor of 2 would keep the operator in its pool while one pod
serves.
- In step 9's `route` stage, step 9's own probe counts for both streaks.
- Otherwise (step 8's not-ready branch, or a model already `Ready`), a pass that runs the streak sends a probe
  of its own, through the Gateway as step 9's, and returns `RequeueAfter 5s` while the streak runs.
- **A probe that times out** after it went out through the Gateway (`ProbeResult.Timeout`) counts as one that
  reached the model: the responder answers at once, so a probe kept waiting was taken by a model pod, a busy
  one. The streak then ends in four probes rather than probing a busy model, and holding the one worker for
  10 s a pass, for as long as its load lasts (the T3 review's M3). Step 9's own streak still starts again on a
  timeout, as in v0.3.
- A probe that doesn't reach the model otherwise, a missing address, and no Ready pod of the newest template
  each start it again.
- For a model with a floor of 1, the probe that completes step 9's streak completes the label's too, so the
  label comes off in the pass that writes `Ready`, after the write.

**The sweep** (R4): once the loop's caches have synced, before the first pass, and every 10 minutes
(`PoolSweepInterval`), `SweepPoolLabels` reads the operator's pod and removes each `pool.podserve.dev/` key whose
model isn't in the cache or is being deleted: a model deleted while the operator was down. It then sets what
this process knows from the pod as read, for each model whose key it doesn't know (at the first sweep, every
one), checked and set under one lock: the sweeps run beside the worker, and a later one must not undo what a
pass learned between the sweep's read and its set (the T3 review). A sweep that fails logs `LogSweepFailed` at `WARN`; the next one tries
again.
- **What the sweep doesn't correct:** a key changed by hand while this process knows it. The sweep can't tell that
  from a read that raced a pass's patch. So the one pass that matters for a sleeping model, a wake past its
  deadline going back to `Idle`, patches the label on whatever is known: its start's label streak ran beside it
  for up to the whole timeout. The patch is idempotent, and the path is rare (T12, kept at its review). A container restart keeps the pod's labels, and a new pod has none: either way, the next pass of each
model puts back what its state asks for.

**The operator's pod** prefers one zone, which `init` records (`platform.md`, `operatorZone`), and carries
`cluster-autoscaler.kubernetes.io/safe-to-evict: "false"`. While it is replaced, every model whose pool it
stands in has no healthy endpoint: plain 503s for the new pod's start plus 18 s or more, and no wake (R6).

## Sleep (v0.3, P05 D5, D6; v0.4, P06 D16)

Only a model with `spec.autoscaling.minReplicas: 0` sleeps (`v1alpha1.Sleeps`), and only with an operator that
has its pod's name and its launchers (`Reconciler.PodName`, `Reconciler.Launchers`): without them the idle check
doesn't run.

**1. The idle check,** in step 9, on each pass of a model in phase `Ready`. The operator reads the model's
Ready pods (`kube.ReadyPods`) with `PodMetrics.Read`, which asks each pod's own vLLM `/metrics` at its IP, all
under one 2-second deadline. The **idle clock** (`memory.idle`) holds when something last moved, and the pods'
finished requests, summed:
- **It is set to `now` and the new sum** when the clock is new, when any pod has a request running or waiting,
  when the sum differs from the last one (a pod coming or going counts), or when a pod can't be read.
- **Otherwise,** once `now` is at least `v1alpha1.IdleAfter` past it, the model goes idle.
- **It is new** after each `Ready` (step 9), after a cancelled drain, and after an operator restart. So a woken
  model stays up for its whole idle period, and losing the clock only delays a sleep.
- **A pod that can't be read counts as busy.** The operator logs `LogUnreadable` at `WARN` when a model's pods
  stop being readable, once, and says nothing until they can be read again.

**2. Going idle** (the sleep's step 1). Write phase `Ready` with the reason `GoingIdle` and `MsgGoingIdle`, then
put the label on. `RequeueAfter 5s`. Nothing is deleted: the route stays (v0.3 deleted it here). After a
restart the operator goes on with the sleep from the status alone. `MsgGoingIdle` names the idle period as the
defaulted spec has it.

**3. The drain passes** (step 3b), every 5 seconds (`RequeueAfter 5s`). The model's pods stay up while the
load balancer learns to send the model's requests to the operator: the drain asks each pod's launcher to fail
the pool's health check, and the model sleeps only once the operator's own answers come back through the pool.
`memory.drainAt` is when this process first saw the drain under way (its first drain pass, or the pass that
went idle). Each drain pass, in order:
   1. **Reads** the model's objects (`kube.Serving`) and the metrics of its running pods (`kube.RunningPods`:
      Ready or not, since a drained pod isn't Ready).
   2. **Cancels** if a pod has a request running or waiting. Until the drain (step 4 below), it also cancels
      when the pods' finished requests, summed, rise above this process's first reading in the drain
      (`memory.finished`): the model answered a request after it went idle (the route review's R11). A sum
      that falls (a pod went, or its container restarted) answered nothing: `memory.finished` falls to it,
      so the next request still counts. After the
      drain the finished requests don't count: a probe or a request the load balancer still sent before it
      learned adds to them, and was answered.
   3. **Past `DrainLimit`** (10 minutes since `drainAt`): cancel, and log `LogDrainGaveUp` at `WARN`. Its words
      name no cause, since the drain may have waited on unreadable pods or on a label never known on.
   4. **Waits, then drains.** Until `drainAt` plus the wait W, the pass ends here. W is `PoolWait` (60 s) when
      this process has had an answer through the model's pool within `PoolMemory` (6 hours), and `PoolWaitNew`
      (300 s) otherwise (`Reconciler.pools`, which `forget` doesn't clear: a probe answered with the header
      value `pool`, or a client's request the pool's responder answered). The load balancer took 12 to 25 s
      to send to the operator in a zone the pool had used, and 104 s to more than 167 s in a new one (T1); W is
      a first guess, and step 5 checks it. Once W has passed, the label is known on (a patch or the sweep said
      so) and every running pod could be read with nothing running or waiting: send `POST /drain` to each
      running pod that carries the model's pool label (`Launchers.Drain`), so its launcher's `GET /` fails and
      the load balancer stops sending to it. A v0.3 pod has neither the label nor a launcher, and is skipped.
      A drain that fails is the pass's error, and the next pass drains again. Note `memory.drainedAt = now`. The
      pass that drains ends there and probes nothing; the next pass probes first.
   5. **Checks, then sleeps.** Each pass after the drain probes through the gateway. An answer from the
      responder (`ProbeResult.Responder`, through the pool or the catch-all) adds to the drain's streak (4 in
      a row, the last at least 15 s after the first: `DrainStreak`, `DrainStreakSpan`); any other answer, a
      timeout or a missing address starts it again. An answer with the value `pool` is also an answer through
      the pool for W. **The sleep's last pass** is the one whose probe completes the streak, when every running
      pod could be read and none has a request running or waiting: scale the Deployment to 0 (`kube.Scale`);
      write phase `Idle`, stage `idle`, no reason, and the counts, keeping `endpoint`, since a request there
      wakes the model; tell the recorder it `Slept`; apply the warm node's buffer at 0 when the model has one
      ("The warm node"). `RequeueAfter 30s`. **If the streak isn't complete `DrainAnswerLimit` (60 s) after
      `drainedAt`** (a pass at `drainedAt` plus 60 s or later whose probe doesn't complete it), cancel, log `LogPoolSilent` at `WARN` with the model, and tell the recorder (`PoolSilent`,
      the metric `podserve_pool_silent_total`): the model stays up rather than sleep where requests would get
      plain 503s and wake nothing.

   - **The counts** are written when they change. The stage and `lastStart` stay as they are.
   - **A model with no running pod left** (its spot node was reclaimed, or its container crashed) goes on: it
     has nothing to drain, and step 5 checks the answers as before. The pods aren't classified here, so nothing
     fails the model; its next wake does, if it can't start.
   - **A model going idle at the upgrade from v0.3** has no route (v0.3 deleted it) and v0.3 pods: they get no
     drain call, and step 5's probes are answered through the catch-all, which counts. It sleeps as above.

**Cancelling a drain** (a client's request, or steps 2, 3 and 5 above): send `POST /undrain` to each running
pod that carries the model's pool label; an error is logged at `WARN` (`LogUndrainFailed`, with the model and
the error) and the cancel goes on (step 8's undrain asks again). Write the status with no reason. Then forget the drain (`drainAt`, `drainedAt`, the finished sum),
its streak and the idle clock, drop the recorded request, and return `RequeueAfter 5s`. In that order, so that
a failed write is tried again. The label stays on until its streak takes it off ("The label pool"). A pod that
was drained turns Ready again within seconds of the undrain; a pass that still finds it not Ready goes to
`Deploying` and records a `recover`, which ends at `Ready` with step 9's streak.

**4. Idle passes** (step 3a), every 30 s:
- scale the model's Deployment to 0 if it isn't there (`kube.Deployment` reads it alone), only when this
  ModelService controls it, as in step 3;
- keep the warm node's buffer ("The warm node");
- write the counts. The reason and the message stay: they say why the last wake failed, if it did;
- put the label on. Nothing is deleted or applied: the route, the pool and its policies stay. A model asleep at
  the upgrade from v0.3 has no route and a pool that selects its model label; its first wake's step 7 applies
  the new ones, so that wake waits for a new backend once, as v0.3's did (the route review's R7, choice a).

The HPA leaves a Deployment at 0 alone, and Autopilot removes the empty GPU node unless a warm node keeps it.

## Wake (v0.3, P05 D7, D8)

- **The trigger.** The responder answers a client's request for an `Idle` model and calls
  `Reconciler.Requested(name)`. That records the request in memory and enqueues the model. One lost to an
  operator restart is sent again by the client's retry.
- **The wake's pass** (step 3a):
  1. Begin a start of kind `wake` at `now`, at stage `node`. Write phase `Deploying`, stage `node`, no reason
     and no message.
  2. Once that is written, drop the recorded request and tell the recorder it `Woke`. If the write failed, the
     request stays, and the next pass tries again. Delete the warm node's buffer, if the model has one (v0.4); a
     delete that fails is logged, and the pass goes on.
  3. Go on with step 4. In the same pass, step 7 applies every child, and raises the count to the floor. In
     v0.4 the route, the pool and its health check were never deleted, so the load balancer already sends the
     model's requests to the operator's pod, which keeps the label until the label's streak ("The label
     pool"); a pod that comes up joins the same backend.
- **From there it is a normal start,** with its own deadline (above).
- **After an operator restart,** the wake's plan is made again against `status.resolvedRevision` (step 5), which
  needs the Hugging Face Hub. While the Hub doesn't answer, the model waits at `node` with the reason
  `HubUnavailable` and no pod, so it costs nothing.
- **Past its deadline,** a wake, or a `recover` of a model with a minimum of 0, goes back to `Idle`: scale the
  Deployment to 0, and write phase `Idle`, stage `idle`, the counts, and the timeout's message (above) in
  `message`, with the label on (v0.4: the route stays; v0.3 deleted it). `reason` and `reasonMessage` stay as they were, `endpoint` stays, and the start keeps no
  `readyAt`. Log `LogWakeTimeout` at `WARN`. It isn't a sleep for the recorder. Clients were still
  getting the wake's 503s, so there is no request to drain. The next request tries again.
- **A model that can't start** (D15) fails and stops, as in a deploy.

## The warm node (v0.4, P06 D6)

A model with a warm node (`v1alpha1.WarmNode`: `minReplicas` 0 and `warmNode: true`) keeps its GPU node while
it is `Idle`, through a `CapacityBuffer` that names its Deployment (`render.WarmNodeBuffer`, `platform.md` "The
warm node"). The buffer exists only while the model is `Idle`:
- **Created at 0** by the sleep's last pass, after its status write (server-side apply).
- **Raised to 1** by the first idle pass whose list of the model's pods (by its model label, `kube.ModelPods`)
  finds none that hasn't finished: the pod has gone, and its node is free for the buffer's room. A pod in phase
  `Succeeded` or `Failed` (evicted, or stopped by a spot node's shutdown) is kept until it is garbage-collected,
  but holds no node. Raised while the pod still held the node, the room
  wouldn't fit beside it and GKE could add a second node.
- **Kept by each idle pass:** it reads the buffer; one that is missing is applied at 0 (a wake that missed its
  deadline went back to `Idle` without a sleep, or the buffer was deleted by hand), and a later idle pass raises
  it as above. One at 1 costs the pass that read and nothing more.
- **Deleted** by the wake's pass, right after its status write and before step 7 raises the count, so the
  model's own pod gets the node; and by any pass that finds the model not `Idle` (step 1), only when this
  process doesn't know it has none (`Reconciler.buffers`): once per process per model, and after each buffer
  this process applied. A delete goes through `kube.DeleteOwned` (only the buffer this ModelService controls). A
  model being deleted loses it with its other children.
- **A buffer error never ends a pass** (the T10–T15 review's M1 and M2). A read, a list of the pods, an apply or a
  delete of the buffer that fails is logged at `WARN` (`LogBufferFailed`, with the model and the error), and the
  pass goes on as if the buffer needed nothing: an idle pass still writes its counts and puts the label on, the
  sleep's last pass returns its result with no error, a wake still raises the count and still has its deadline, and
  step 1 goes on to step 2. A failed delete leaves `Reconciler.buffers` as it was, so the next pass deletes again;
  a failed apply, so the next idle pass applies again. The warm node only saves a wake its node; a model's
  reachability and its start's limits never wait on it. Deletes that keep failing leave a buffer at 1 that bills
  its node; the `WARN` at each pass is the alarm.
- **A cluster that doesn't serve CapacityBuffers** refuses the field at step 4. A buffer GKE refuses at the apply
  is a buffer error, as above. GKE may also accept a buffer and never provision it (`ReadyForProvisioning`
  false); the operator doesn't read the buffer's conditions, so that shows only on the buffer itself
  (`kubectl describe capacitybuffer NAME`), and the model then wakes on a new node (parked: the review's minor 3).
- **What it costs:** the node, billed while the model sleeps: one L4 on demand is a g2-standard-8, $0.85 an hour at
  list price in us-central1, plus Autopilot's premium for the node (P06 measured its hours, not Billing's dollars). The wake's
  `node` stage is then the time to schedule a pod on a node that is there.

## Pod snapshots (v0.4, P06 D2, D8, D9, K6, K34–K39)

A model with snapshots on (`render.SnapshotsOn`: `spec.snapshots`, or the platform's `podSnapshots` when it is unset,
and from v0.5 a text model, on a plan of one GPU) runs its pods under GKE Sandbox. GKE saves the first pod that starts cold and restores the
model's later pods from that save (`platform.md` "Pod snapshots"). The operator keeps the policy that asks GKE for
this, says where the pods are, and gives up a snapshot that can't serve. It never reads the snapshot bucket (D-022).
The snapshots are off unless asked for (K34): their first start is slower than runc's.

- **The checks.** Step 4, once the platform is read (`snapshotInvalid`), fails the attempt as `Invalid`:
  - `MsgNoSnapshotBucket`: the spec sets `spec.snapshots: true` and the platform has no `snapshotBucket` (a v0.3
    ConfigMap);
  - `MsgNoPodSnapshots`: the model asks for snapshots (`v1alpha1.SnapshotsAsked`) and the cluster doesn't serve
    `PodSnapshotPolicies` (discovery, once per process). The check comes before the plan, so with the field unset
    and the platform's default on it fails a model on more than one GPU too, which the default wouldn't apply to.
    podserve's Terraform turns the feature on with the bucket, so only a cluster changed by hand gets there.

  Step 5 refuses, after `NotDeployable`, a spec that sets `spec.snapshots: true` for a model that isn't served as text (code
  `SNAPSHOTS_TEXT_ONLY`, v0.5), then one on a plan of more than one GPU (`SNAPSHOTS_NEED_ONE_GPU`), both by
  `modelservice.SnapshotsRefusal`; `deploy` refuses the same before it creates
  anything (exit 3). With the field unset, the platform's default just doesn't apply to such a model.
- **The policy** (step 7, `snapshotPolicy`) is `render.SnapshotPolicy`: a `PodSnapshotPolicy` named after the
  model and owned by it, applied before the Deployment in the same apply so no pod is created before it:
  - the storage config `podserve` (`init`'s);
  - the model label as its selector;
  - trigger `workload`, `postCheckpoint: resume`: the launcher asks for the save, and the saved pod serves on;
  - grouped by the pod label `podserve.dev/snapshot-group`, `NAME.KEY` (`platform.SnapshotGroup` of the model and
    its cache key), one snapshot per group. A new key is a new group, so a pod never restores another
    configuration's save.

  With snapshots off, or given up, there is no policy: one that an earlier spec or a give-up left is deleted
  (`kube.DeleteOwned` with `render.SnapshotPolicyRef`), once per attempt, as step 7's autoscaling deletes are.
- **What a pass reads** (step 8): the model's `PodSnapshot`s (`kube.ListPodSnapshots`, by `spec.policyName`) go
  into `Serving.PodSnapshots`, with `Serving.Snapshots` set, before `kube.Diagnose`. A list that fails logs
  `LogSnapshotStepFailed` at `WARN`; the pass goes on without them, and gives nothing up. Without the list a
  refused restore's `StartError` can't be told from a start failure, so on that pass a failure whose last
  termination is `StartError` doesn't fail the model: the next pass that reads the list decides (K42). Diagnose
  then finds:
  - **Frozen pods:** the vllm container has started, the pod isn't Ready and has no `PodRestored=True`, and its
    own `PodSnapshot` (annotation `podsnapshot.gke.io/origin-pod`) is still saving (`kube.SnapshotSaving`: no
    `Checkpoint` condition, or reason `AwaitingCheckpoint`). Such a pod is at stage `snapshot`, which comes after
    `loading`. They're listed in `Diagnosis.Frozen`. Started and not Ready alone isn't enough: a drained pod and an
    unhealthy one look the same (K38).
  - **Refused restores:** the vllm container isn't running, and either the pod has GKE's `GKEPodSnapshotting`
    warning (type `Warning`), which says it falls back to a cold start (T1's fixtures), or its last run ended
    `StartError` **and its group has a ready `PodSnapshot`** (`kube.SnapshotReady`, the label
    `podserve.dev/snapshot-group` the same on the pod and the object): there was something to restore. GKE's
    `Normal` events with that reason report a save or a restore that worked. They're listed in `Diagnosis.Refused`,
    with the time of the first `Failed` event at or after the pod's first `Pulled` (so an image pull's failures
    don't count; any `Failed` event without a `Pulled`), the warning's and a message cut at 200 characters. The
    waiting reason is `GKEPodSnapshotting` with that message (`cli.md`, "Which reason counts").
    For such a pod, a `CrashLoopBackOff` or D15's earlier catch whose last termination is `StartError` is no
    failure (K6): the give-up deals with it. A `StartError` with nothing to restore (a first start, or after a
    give-up, which deletes the group's `PodSnapshot`s) is a failure as in v0.3: under gVisor a real start failure
    ends `StartError` too, and it fails fast with its log tail (the T20 review's M2). A pod that comes up after
    such starts (T1's restore race) runs, so it isn't refused.
  - **The engine,** once Ready: `restored` when every Ready pod of the floor (every Ready pod of the newest template
    without a floor) has `PodRestored=True`, otherwise `cold`. The pass that writes `Ready` records it as
    `lastStart.engine` (`recordEngine`; `cold` with snapshots off).
- **The give-up** (`snapshots`, on every pass of step 8 while the model's snapshots are on and were read; and
  `snapshotStartEnds`, right before a start's `missedDeadline` or `failAndStop`). A snapshot that can't serve is
  given up for the attempt and the cache key:

  | What | When | The item's message |
  |---|---|---|
  | A refused restore | `RestoreRefusedLimit` (2 min) after the earlier of its first `Failed` event and GKE's warning | `GaveUpRefused`: the pod and the refusal's message |
  | A frozen pod | `SnapshotLimit` (10 min) after this process first saw it frozen | `GaveUpStuck` |
  | A failed save (`kube.SnapshotFailed`, the key's group) whose origin pod is live | at once | `GaveUpFailed`: its message |
  | A start that ends, missed deadline or failure, with a pod frozen | at once | `GaveUpStartEnded` |

  A give-up, in this order, each step tried again by the next pass when it fails (`LogSnapshotStepFailed`):
  1. records the ModelCache snapshot item `failed`, with its message cut at 200 characters, and logs
     `LogSnapshotGaveUp` at `WARN` with the model, the key and the message, once;
  2. deletes the policy;
  3. deletes the `PodSnapshot`s of the key's group (by the label `podserve.dev/snapshot-group`);
  4. for a refused restore or a stuck save, deletes the pod: its ReplicaSet makes a new one, which starts cold
     with no policy to save it. A failed save deletes no pod: GKE resumed it, and it serves.

     **Every pass while given up looks for that pod** (v0.5, P07 T11), so a delete that failed is asked for again,
     by a restarted operator too. After step 3 nothing on the pod may say it was refused, but the give-up's message
     does: the pod is the one a `GaveUpRefused` or `GaveUpStuck` message names, from this process or from the
     ModelCache's item. It is deleted when it is a live pod (below) and not Ready: one that came up after all
     serves on. `GaveUpFailed` and `GaveUpStartEnded` name none, whatever text they carry. Nothing is kept in memory
     for it.

  While given up, a pod of the model still there `ForceDeleteAfter` (90 s) after its `deletionTimestamp` (the
  delete's time plus the pod's own grace period) is deleted again with no grace period, once per pass at most. It
  reads only the pod, so it survives an operator restart (T1's deadlocked restore needed `--force`).

  **A failed `PodSnapshot` of the key's group whose origin pod is gone** gives nothing up: GKE marks a pod's object failed when the pod
  goes before its trigger too (a spot reclaim or a scale-down during `loading`, T1), and "failed objects stay for
  ever". The pass deletes it (`LogSnapshotStepFailed` when that fails) and leaves the item as the rest says.

  **A live pod**, here and in the item below, is one of the model's pods that is listed, has no `deletionTimestamp`
  and hasn't finished (phase `Failed` or `Succeeded`). A spot reclaim or an eviction leaves the pod listed, in phase
  `Failed` with no `deletionTimestamp`, until it is garbage-collected: it is gone, not live (K42).

  **Given up** means this process gave it up for the attempt and key, or the key's ModelCache entry has its
  snapshot `failed` with `updatedAt` at or after `attempt.startedAt` (after an operator restart). A new attempt (a
  restart, a new spec) or a new key tries again. The pods stay under GKE Sandbox while given up: the render doesn't
  depend on it, so a give-up never rolls the Deployment.
- **The ModelCache's snapshot item** (on every pass of step 8 while the model's snapshots are on, were read and the
  cluster serves ModelCaches; written only when its state changes from what this process last wrote for the key,
  and once after a restart), for the key's group, the first that applies:
  1. `failed`, given up (above), with its message;
  2. `present`: a `PodSnapshot` of the group is ready (`kube.SnapshotReady`);
  3. `pending`: one is saving and its origin pod is live and not Ready;
  4. `absent`.

  It has no `bytes`: a `PodSnapshot` has no size. With snapshots off, the item isn't written.
- **The undrain** (step 8) sends a frozen pod its `POST /undrain` like any started pod that isn't Ready. The
  launcher can't answer while it is frozen, so the call takes `LauncherDeadline` (2 s) and its error is ignored.
- **Ownership** (K39): the policy is the model's child, deleted with it. `PodSnapshot`s are GKE's, with no owner
  reference: the operator only reads them and deletes them at a give-up. A deleted model's snapshots stay, with
  their files, as its ModelCache and its weights do (D7). `cli.md`'s clean-up removes them, and `terraform destroy`
  empties the bucket. Deleting a `PodSnapshot` doesn't always delete its files (T1: 82 GB stayed).

## ModelCache (v0.4, P06 D7, D13)

The operator records what is cached for each model revision in its ModelCache (`modelservice.md` "ModelCache"),
named `platform.ModelCacheName(ORG/MODEL, SHA)` for the model's source and `status.resolvedRevision`. It never
reads GCS (D-022): every state comes from what the fetch, the launchers and (T20) GKE report.
- **Created** with `spec.repo` and `spec.revision` by the first pass that records anything for the revision,
  when there is none, with no owner reference: it stays after the revision's last model goes (D7). Clean-up is
  by hand (`cli.md`).
- **Only when the cluster serves ModelCaches** (discovery, once per process; v0.3's CRDs don't have it). When
  it doesn't, nothing is recorded, and `LogNoModelCache` is logged once at `WARN`.
- **Never a reason to wait:** a ModelCache that can't be read or written logs `LogModelCacheFailed` at `WARN`
  with the model, the cache's name and the error, and the pass goes on. A write is a full update of the status
  through `/status`, made only when the status changes; a conflict is read again in the same pass, once.

**At the fetch** (step 6, `recordFetch`), from `status.fetch` as the pass has just set it:

| `status.fetch` | `weights` |
|---|---|
| `outcome: running` | `state: pending` |
| `outcome: failed`, with its `code` | `state: failed`, `code` the fetch's |
| `outcome: copied` | `state: present`, `bytes` the Job's done event's `bytes`; `status.fetch.bytes` the same |
| `outcome: cached` or `reused` | `state: present` |

`code` is kept only with `failed`. **`bytes` stays as it was in every other case** (v0.5, P07 T11), `running`, `failed`
and a `copied` with no size included: a revision's files never change, and a second model of it, or a redeploy after the
Job has expired, fetches again and finds them there. Until v0.4 its `running` dropped the size.

`updatedAt` is `now` when the state changes. A state that is already as recorded changes nothing, so a fetch
that runs for minutes writes once at its start and once at its end. `bytes` comes from
`kube.FetchJobState.Bytes` (the `done` event's, `platform.md` "The fetch Job interface").

**While a start is under way** (step 8, `recordCaches`: `lastStart` has no `readyAt`, which includes the pass
that writes `Ready`):
- **`status.cacheKey`** is `render.CacheKey` of the model's render input: the key its pods carry as the label
  `podserve.dev/cache-key`, with the compile cache on or off (the snapshots use it too, T20). Every pass of
  step 8 writes it, started or not.
- **The entry** for that key is touched (`ModelCacheStatus.Entry(key, now)`: moved to the front, `lastUsedAt`
  now, `gpuType` the profile's GPU type) by the start's first pass of step 8, and by each pass whose reports
  change one of its items.
- **The weights of a revision fetched before v0.4:** its attempt's step 6 doesn't run again, so its ModelCache,
  made by step 8, would have none. Step 8 runs only once the weights are in the bucket (`servingSince`), so a
  write of step 8 that finds no `weights` records them `present`, with no bytes (the T3 review; AC7).
- **The reports** of the model's running pods that have started (`kube.PodStarted`) are read
  (`Launchers.Reports`). A report whose `cacheKey` is the model's key sets the entry's `compileCache` (with
  the compile cache off, a launcher reports the key `""`, which matches none):

| The report's `compileCache.state` | The entry's `compileCache` |
|---|---|
| `hit`, `stored`, `exists` | `present`, with `bytes` from the report when above 0, otherwise the item's bytes as they were |
| `miss` | `pending`: vLLM is compiling, and the launcher stores it next |
| `not-stored` | `absent` |
| `rejected` | `rejected`, with the report's `error` as its `message` |
| `off`, `pending`, `error` | no change: it says nothing of what is stored |

  - With several pods, the strongest report wins: `rejected`, then `present`, then `pending`, then `absent`.
  - A `rejected` item stays as it is: the archive stays in the bucket under its key until removed by hand
    (`cli.md`).
  - A pod that can't be read, or whose report has another key (an older template), changes nothing.
  - `updatedAt` is `now` when the item's state changes.
- **Snapshots:** the snapshot item is kept on every pass of step 8 while the model's snapshots are on ("Pod
  snapshots"), not only while a start is under way.

A Ready model's routine passes read no report and touch no entry, so a ModelCache costs nothing while models
serve.

## Adapters (v0.6, P08 D-111 to D-122)

An `Adapter` (`modelservice.md`) is served by the pods of its base, a ModelService with `spec.lora`. One pass looks
after all the adapters of one base: `ReconcileAdapters(ctx, base) (Result, error)`, in `adapter.go`. It is
level-based, as `Reconcile` is, and it never touches the base's ModelService, its Deployment or a gateway object. So
nothing about an adapter restarts a pod, wakes a base or begins an attempt.

**The queue.** The key is `adapters/<BASE>` (`operator.AdaptersKey`). No ModelService's name has a `/`, so the one
worker tells the two kinds of pass apart, and never runs two at once. These events add it:

| A change to | Adds the key of |
|---|---|
| an Adapter, its delete included | its `spec.base` |
| a ModelService, its delete and its status included | its own name |
| a Pod | the model its `podserve.dev/model` label names |
| a fetch Job | the base of every Adapter whose source and `status.resolvedRevision` match the Job's, as for a ModelService |

- A name can matter to another base. So when an Adapter or a ModelService is created or deleted, or an Adapter's
  `generation` changes, the keys of the bases of all Adapters are added.
- Without `Reconciler.Syncer` (a test, a local run) no such key is added.
- `init` applies the CRDs before the operator's Deployment, so the operator's informer on Adapters always has its
  resource.

**What a pass goes by.** Nothing it needs is only in memory:
- **the Adapters** that exist and aren't being deleted, and the ModelServices, for the names. Two lists;
- **the two ConfigMaps** of every base (`platform.md`, "The two ConfigMaps"), one list (`kube.Client.BaseAdapters`):
  the *held list*, what the base's pods are to hold, and the *routes*, the names the router sends to the base. A name
  on the held list has been fetched. Data that can't be read counts as empty, and is written again;
- **the pods' reports,** what each really holds.

### The pass

1. **Read** the lists, and with an adapter to serve the platform ConfigMap. The base is gone, or being deleted: each
   of its adapters is `Pending`, `BaseMissing`. Forget what this process remembers of the base's adapters and return
   `Result{}`. Its ConfigMaps go with it, by their owner reference. An Adapter has no owner reference, so it stays,
   and is served again when a base of that name comes back.
2. **A base without `spec.lora`:** delete its two ConfigMaps (`render.AdapterConfigMapRefs`, `kube.DeleteOwned`; the
   routes go first) if the list showed either, and each of its adapters is `Failed`, `BASE_NO_LORA`. Return
   `Result{}`. The pods restart without LoRA (step 7 of the model's own pass); the old ones finish their requests.
3. **Refuse what needs no Hub,** for each adapter, the first that applies:
   - `INVALID_SPEC`: `v1alpha1.ValidateAdapter`, on a defaulted copy;
   - `NAME_TAKEN`: its object name is a ModelService's object name, or its served name one's served name, whatever that
     model's phase or age; or its served name is another Adapter's that is older (`creationTimestamp`, then the
     object's name). A model always wins, so that no adapter can take a name from a model. The object names of two Adapters can't be equal.
4. **Check** (D-117) each adapter left, once the base has a `status.resolvedRevision`, whatever its phase, so that a
   refusal comes before the base's start does. `modelservice.CheckAdapter` with the adapter's repo, the base's repo at
   its `status.resolvedRevision`, the base's `maxLoraRank`, `allowBaseMismatch`, and the platform's HF token, as for a
   model.
   - **The revision** is `status.resolvedRevision` while the status describes this `generation` and `restarted-at`;
     otherwise `spec.revision`, resolved again.
   - **Once.** The answer is kept in memory under everything it depends on: the Adapter's UID, generation and
     `restarted-at`, the base's repo and revision, and `maxLoraRank`. A new process, a base with another model or a
     new limit checks again.
   - **One check a pass,** the oldest adapter first, since each is several requests to the Hub and models wait for the
     same worker. With others left, the pass ends with `Requeue`.
   - **A refusal** is `Failed` with its code and message. `hf.ErrAccessDenied` is `GATED_NO_TOKEN`, and
     `hf.ErrNotFound`, of either repo, is `NOT_FOUND`.
   - **Any other error** is `Pending`, `HubUnavailable`; no platform ConfigMap is `Pending`, `PlatformNotInitialised`,
     for all of them, and the pass ends there. Both are asked again in 30 s, and the other adapters' checks don't wait
     for it.
   - **An adapter that is being served is never taken down by an unanswered check:** one on the held list at the URI
     of its `status.resolvedRevision`, whose status describes this generation and `restarted-at` and isn't `Failed`
     for anything but `LOAD_FAILED`, counts as passed until its check says otherwise.
5. **Places.** The base takes `maxCpuLoras` adapters: the oldest of those not `Failed` by steps 3 and 4 or by their
   fetch. The others are `TOO_MANY_ADAPTERS`. When a place frees, the next pass gives it to the oldest of them.
6. **Fetch** each adapter that passed and isn't on the held list at its URI, while the base is `Ready` or `Idle`;
   until then it is `Pending`, `BaseNotReady`. It is a model's fetch (`platform.md`, "Fetching an adapter"), polled as
   step 6 of the model's pass does: no Job: apply it; running: `Caching`; failed: `FETCH_FAILED` when this status was
   `Caching` at this revision, else an earlier Job's, which is deleted, and the next pass, 1 s later, fetches again.
   `FETCH_FAILED` stays until the Adapter's generation or `restarted-at` changes. There is no time limit, and no
   ModelCache: that is the models' record.
7. **Read the pods:** the base's Ready pods (`kube.ReadyPods`) and their reports. A pod *holds* an adapter when its
   report has the name `loaded` at the held list's URI. Read their metrics only while a name is leaving.
8. **Leaving** (R5). A name leaves when it is on the held list and no adapter of the base has it, or its adapter is
   `Failed` for anything but `LOAD_FAILED`, or its adapter has been fetched at another URI (a new revision: the old
   one serves until then). In order:
   1. it comes off the routes;
   2. `RouterWait` (5 s) later, both router replicas have seen that (T1: 0.9 to 1.2 s);
   3. it comes off the held list once no Ready pod uses it (`kube.PodLoad.Uses`). A pod whose metrics can't be read
      counts as using it. After `LeaveLimit` (300 s, the load balancer's own limit on a request) more, it comes off
      all the same;
   4. the push takes it off the pods. A new revision takes its place on the held list in the same write.

   With no Ready pod, steps 2 and 3 have nothing to wait for. The waits count from when this process first saw the
   name off the routes, so an operator restart only makes them longer.
9. **Joining.** An adapter fetched (step 6) enters the held list, unless its name is still leaving there or the list
   has `maxCpuLoras` names.
10. **The routes** are the names that were on the held list when the pass read it, aren't leaving, and that every
    Ready pod holds. With no Ready pod, all of them: that is how a request can wake the base, whose pods load the list
    before they turn Ready.
    - A pod whose report can't be read changes nothing: a routed name stays, another waits.
    - A name enters only once its adapter's check has passed, or while step 4 counts it as passed: one refused, and
      halfway through its leave when the operator restarts, isn't routed again.
    - **A name moves from one base to another in two steps** (the router's one map, `platform.md`): it enters these
      routes only when no other base's routes have it, and `RouterWait` after this process last saw one that did.
11. **Write** the ConfigMap that differs, the routes first, then the held list (`render.AdapterConfigMaps`,
    server-side apply). Both exist from the base's first pass on. Because a name enters the routes only from the list
    as read, the routes never name an adapter the list doesn't.
12. **Push** the whole held list (`render.AdapterList`) to each Ready pod whose report differs from it
    (`AdapterSyncer.SyncAdapters`): another set of names and URIs. A pod with a `failed` adapter is sent it again
    every `LoadRetry` (5 min), and at once for an adapter whose `restarted-at` is new. A pod whose report has no
    `adapters` (from before `spec.lora`) isn't sent any. A push that fails is logged (`LogSyncFailed`) and the next
    pass sends it again. The ConfigMap is for the pods that start; the push is for the others, since a mounted
    ConfigMap takes the kubelet about a minute.
13. **Write each Adapter's status** that differs, through `/status`, always with `observedGeneration` and
    `restartedAt`. A status that begins to describe a new generation or `restarted-at` drops `resolvedRevision`,
    `rank` and `sizeBytes` until its check.

**The phases:**

| Phase | When |
|---|---|
| `Pending` | not checked yet (no reason), or with a reason of `modelservice.md`'s table |
| `Caching` | its fetch Job runs |
| `Loading` | fetched, and not yet held by every Ready pod and routed; on an `Idle` base, not yet routed |
| `Ready` | the base is `Ready`, every Ready pod holds it, and it is routed |
| `Idle` | on the held list and routed, and the base is `Idle`: a request for it wakes the base from here on |
| `Failed` | a refusal, `FETCH_FAILED`, or `LOAD_FAILED`: a Ready pod reports it `failed` |

- **While the base isn't up** (any phase but `Ready` and `Idle`), an adapter that passed is `Pending`, `BaseNotReady`,
  and its name stays on the held list and the routes as steps 8 to 10 say: the starting pod reads the list. A base
  going idle is `Ready`.
- **`LOAD_FAILED` is tried again,** unlike the other failures that aren't recomputed: the adapter stays on the held
  list, off the routes.
- **`pods`** are the Ready pods that hold it.

**What a pass returns:** `Requeue` with a check left; `RequeueAfter` 1 s after deleting an earlier Job; 5 s while
anything is `Caching`, `Loading`, leaving, waiting for a name, or a push failed; 30 s with a `HubUnavailable`,
`PlatformNotInitialised` or `LOAD_FAILED`, or a Ready pod; otherwise `Result{}`: the events do. The shortest wins. So
a pod that turned Ready, or was sent another list, has the right one within 30 s.

**What it costs:** 3 lists a pass, and 2 reads more for a base with `spec.lora` (its pods and the platform ConfigMap),
plus what changes. A model without `spec.lora` takes the 3 lists, once per event of its own.

**What follows from the base's own changes:**
- **Its delete:** the adapters wait as `BaseMissing`.
- **`spec.lora` removed:** `BASE_NO_LORA`; adding it back serves them again.
- **A limit changed:** the pods restart. `maxLoraRank` checks every adapter again; `maxCpuLoras` lowered makes the
  newest `TOO_MANY_ADAPTERS`. A pod that starts before they have left refuses the longer list and serves none, until
  the first push after it turns Ready.
- **Another model or revision:** every adapter is checked against it as soon as the base has resolved it, so one that
  doesn't fit has left before the new pods are up.
- **A sleep:** nothing is unloaded; the pods go, and the adapters are `Idle`. **A wake** loads the list before the pod
  turns Ready.
- **A scale-out:** the new pod loads the list before it turns Ready. When it couldn't load one, that adapter is off
  the routes until it could: a 503 that says to retry, not one request in two answered 404.

**A deleted Adapter has no finalizer** (`kubectl delete` never waits for the operator). What carries its removal is
the difference between the held list, the pods' reports and the Adapters that exist: the next pass finds a name no
Adapter has, and takes it through step 8. A delete made while the operator was down, or a restart halfway, is the same
difference.

## The autoscaler's cause (D16)

When the diagnosis is `FailedScaleUp` or `NotTriggerScaleUp` for pod `<POD>`, the operator asks
Cloud Logging (`gcp.Client.ScaleUpCause`) about that event.
- **Which event** (v0.3, P05 V5): the diagnosis' `Pod`, `Zones` and `EventAt`. In a stockout the autoscaler tries
  one zone after another, so the latest result in its log often belongs to another zone's try. That made the
  reason flicker, and name a zone the event didn't.
- **How often.** A cause that was found stays for as long as the diagnosis is about the same event (the same
  reason, pod, zones and time), with no further query.
  - The same event with no cause found, or after a query that failed, is asked about again after a minute
    (`CauseInterval`), since the log runs behind the events.
  - An event that names no zone and differs only in its time is a refusal that the autoscaler repeats. It keeps
    the last answer, and is asked about again when a minute has passed since the last query.
  - Any other event is asked about at once, and never shows the last one's cause.
- **The window:** from an hour before the event (`CauseWindow`) to now. The autoscaler backs off for at most 30
  minutes after a failure, and a model that scales out may have been deployed weeks ago. An event without a time
  counts as now.
- **The log:** `projects/<PROJECT>/logs/container.googleapis.com%2Fcluster-autoscaler-visibility`.
- **Finding it:** each `decision.scaleUp` entry whose `triggeringPods[].name` is `<POD>` gives an
  `eventId`. The `resultInfo.results[]` entries with those `eventId`s are the pod's scale-up
  results. Those with an `errorMsg` are its failures, and the `messageId` of one of them is the cause:
  - **for an event that names zones** (`FailedScaleUp`), the failure in one of those zones that is nearest to the
    event in time, within 2 minutes of it (`gcp.EventSlack`);
  - **for one that names none** (`NotTriggerScaleUp`), the latest failure up to 2 minutes after the event: the one
    the autoscaler is backing off from.

  A result without an `errorMsg` is a scale-up that worked. It is no failure, and doesn't clear another's. The
  recorded responses are in `testdata/gcp/`.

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

`Prober.Probe(ctx, address, kind, servedName)`:
- sends one `POST` to `http://<ADDRESS>` with the path and body of `platform.ReadyRequest(kind, servedName)`
  (`platform.md`, "The readiness request"), a 10 s timeout and no retries. **By kind from v0.5** (P07 D2, T9): an
  embedding model and a reranker answer no completions, and would never be Ready;
- marks every probe with the header `X-Podserve-Probe: true` (`platform.ProbeHeader`, v0.3), so that the
  responder doesn't take it for a client's request;
- `Reached` is true only for HTTP 200 **without** the responder's header `X-Podserve-Responder`;
- `Responder` (v0.3) is true for any answer **with** it, whatever its value. A timeout is neither;
- `Pool` (v0.4) is true when its value is `pool` (`platform.ResponderPool`): the operator answered through the
  model's pool, not the catch-all.

**The kind** of every probe, step 9's, the label's and the drain's: the plan's (`Result.Kind`) in steps 8 and 9, and
`status.profile.kind` in a drain, which has no plan. An empty one, in a status v0.4 wrote, is a text model's.

Otherwise `RouteNotReady`'s message is, by case:
- the responder answered: `the gateway sent the request to podserve's responder (<STATUS>): no route to the model yet`;
- another status: `the gateway answered <STATUS>`;
- a transport error: `the gateway didn't answer: <ERROR>`.

## The responder (D19)

An HTTP server on `:8081`, behind the Service `podserve-responder` and the Gateway's catch-all
route. It knows the models from the operator's ModelService informer, and the adapters (v0.6) from its Adapter informer. Every answer carries
`X-Podserve-Responder: true`; JSON answers have `Content-Type: application/json`.

**v0.4: the same responder on `:8000`** (P06 D16), the port every model's pool sends to, for the pools the
operator's pod stands in ("The label pool"). It is built with `ForPool()`: the same answers, word for word, with
`X-Podserve-Responder: pool` (`platform.ResponderPool`) instead of `true` (`platform.ResponderCatchAll`). Each
request on it naming a deployed model, the operator's own probes included, calls the option `OnPool` with the
ModelService's name (`Reconciler.PoolAnswered`): that is how the sleep knows the pool has answered through this
pod. `OnRequest` and `OnAnswer` are called as on 8081. The endpoint picker asks each pod of its pool for
`GET /metrics` on 8000; the operator answers it as any unknown request (404), and the picker then sends the
model's requests to the model's own pods whenever one is up. Both servers have a 10 s `ReadHeaderTimeout`.

| Request | Status | Body |
|---|---|---|
| `GET /` | 200 | `ok` (`text/plain`; GKE's default health check, T9) |
| any request to an adapter endpoint (v0.6, below) | 404 | the last row's |
| `GET /v1/models` | 200 | `{"object":"list","data":[{"id":"<SERVED>","object":"model","created":<UNIX>,"owned_by":"podserve"}…]}`: every ModelService, sorted by served name; `created` is its creation time. v0.6 adds every adapter, sorted among them, each with one key more, last: `"parent":"<ITS BASE'S SERVED NAME>"` |
| a request naming a deployed model that has stopped (phase `Failed`) | 503, no `Retry-After` | `{"error":{"message":"The model '<M>' has stopped; deploy it again to serve it.","type":"ServiceUnavailableError","param":"model","code":"model_stopped"}}`: never `status.message` |
| a request naming a model that is `Idle`, or that is being woken (v0.3) | 503, with `Retry-After: 30` | `{"error":{"message":"The model '<M>' was asleep and is starting, which takes minutes; retry in a moment.","type":"ServiceUnavailableError","param":"model","code":"model_waking"}}` |
| a request naming a model that is going idle (v0.3) | 503, with `Retry-After: 30` | `{"error":{"message":"The model '<M>' was going to sleep and stays up for this request; retry in a moment.","type":"ServiceUnavailableError","param":"model","code":"model_not_ready"}}` |
| a request naming any other deployed model | 503, with `Retry-After: 30` | `{"error":{"message":"The model '<M>' isn't ready to answer yet (phase <PHASE>); retry in a moment.","type":"ServiceUnavailableError","param":"model","code":"model_not_ready"}}` (v0.4, `MsgModelNotReady`; until v0.3 "is deployed but not routed yet": through the pool a loading model is routed, the route review's R14) |
| a request naming a model that isn't deployed | 404 | `{"error":{"message":"The model '<M>' does not exist. Deployed models: <A>, <B>.","type":"NotFoundError","param":"model","code":"model_not_found"}}` (with no models: `… does not exist. No models are deployed.`) |
| a request with no model | 400 | `{"error":{"message":"The request names no model.","type":"BadRequestError","param":"model","code":"model_required"}}` |
| any other request (no body; or not the two GETs, and not a `POST` or on `/metrics`, whatever its headers: v0.6) | 404 | `{"error":{"message":"Unknown request: <METHOD> <PATH>.","type":"NotFoundError","param":null,"code":"not_found"}}` |

- **The model** is the `X-Gateway-Model-Name` header the body-based router sets (T9: it sets it
  even when no rule matches). Without the header, it is the `model` field of a JSON body.
- **"Deployed"** means a ModelService whose served name (the spec's, or its default) equals it.
- **`<PHASE>`** is `status.phase`, or `Pending` when empty.
- **`<A>, <B>`** are the deployed served names, the adapters' included (v0.6), sorted, joined by `, `.
- **The format:** the JSON is compact, keys in the order shown, and ends with a newline.
- **Asleep, waking and going idle** (v0.3): `Idle` is the phase. A model is being woken while the start under way
  is a `wake` (`Model.Start`), until it is `Ready`. It is going idle in phase `Ready` with the reason
  `GoingIdle`.
- **The adapter endpoints** (v0.6, D-115). A path with a segment `load_lora_adapter`, `unload_lora_adapter` or `adapters`, by the
  guard's rule (`platform.md`, "The guard"), is answered before anything else is read: no model is looked up, nothing is
  woken, and nothing is counted.
- **A request naming an adapter** (v0.6). A model of that served name comes first; then the Adapters (`WithAdapters`). One `Failed` with `NAME_TAKEN`, or whose
  base isn't there, isn't deployed: it is in neither list, and its name gets the 404. For the others, the first that applies:

  | The adapter | The answer | Its base |
  |---|---|---|
  | `Failed` | 503 `model_stopped` | nothing |
  | its base is `Failed`, `Idle`, being woken or going idle | the base's answer in that state, with the adapter's name | woken, or kept up, as by a request for itself |
  | otherwise | 503 `model_not_ready`, with the adapter's phase | nothing |

  `<M>` is always the name the client sent. `OnRequest`, `OnAnswer` and `OnPool` get the base's ModelService name: an adapter
  has no metrics of its own.
- **The base-model header is never read** (v0.6): a request that carries a forged `X-Gateway-Base-Model-Name` names the
  model its own model header or body does, or none.
- **What a request does** (v0.3). One naming an `Idle` model, or one going idle, calls the option `OnRequest`
  with the ModelService's name before it is answered: that wakes the model, or cancels its sleep. Every request
  naming a deployed model calls `OnAnswer` with the name and the code. A request with the header
  `X-Podserve-Probe`, whatever its value, is answered like any other and calls neither.

### Which 503 a client gets, by stage (P04 D3; v0.4, P06 D16)

A request naming a deployed model reaches the responder through the catch-all while the load balancer has no
route for the model, and through the model's pool (v0.4) while the operator's pod carries the model's label
and the load balancer has found it healthy there. The operator creates the route in step 7, when the fetch
ends, and deletes it when the model stops; v0.4's sleep and wake leave it alone.

| The model's stage | Who answers | The answer |
|---|---|---|
| none yet, or `fetch`, at a first deploy | the responder through the catch-all: no route yet | 503 `model_not_ready`: JSON, with `Retry-After: 30` |
| a deploy's or a restart's `node`, `image`, `loading`, `snapshot` (v0.4) | the catch-all until the new route is on the load balancer; then the operator through the pool, once the load balancer finds it healthy there (up to about 3 minutes for a new pool, with the load balancer's plain-text 503 in between) | 503 `model_not_ready` |
| `idle`, and a wake's `node`, `image`, `loading`, `snapshot` (v0.4) | the operator through the pool; a request to an `Idle` model wakes it | 503 `model_waking`: JSON, with `Retry-After: 30` |
| `route`, any start | the operator, then the model, as the load balancer learns the pod: 3 to 12 s in a zone the pool has used, 93 to 151 s in a new one (T1) | the responder's, then the model's |
| `ready` | the model alone: the label is off | its own |
| `ready`, going idle | the model; the operator only while the endpoint picker is down (labelled beside a serving model, it got none of 370 requests: the route review's R10); after the drain (the sleep's step 4), the operator | the model's own, or 503 `model_not_ready` "going to sleep", which cancels the sleep |
| a `recover` with no Ready pod (a spot node reclaimed) | the operator once healthy in the pool; the load balancer's plain-text 503 before | 503 `model_not_ready` |
| `stopped`, or any other stage with phase `Failed` | the operator through the pool until its label's removal and the pool's delete reach the load balancer; the plain-text 503 then; then the responder through the catch-all once the route's delete has | 503 `model_stopped`: JSON, no `Retry-After`; or the plain-text 503 |
| any, while the operator's pod is replaced | nobody, for every model whose pool it stands in: the new pod's start plus 18 s or more (T1) | the plain-text 503, and no wake |

- **GKE takes minutes to apply a route, or its removal.** Just after the fetch ends, the responder
  still answers through the catch-all. Just after a stop, the load balancer may still answer with its
  plain-text 503 (`unconditional drop overload` or `no healthy upstream`, no `Retry-After`). It also does
  for as long as the scale-down or the route's delete keeps failing (`stopError`).
- **Just as a model's pod becomes ready,** for a few seconds, the endpoint picker may answer instead (seen in P05 T19):
  503, with no `Retry-After`, and
  `{"error":{"message":"failed to find endpoint candidates for serving the request","type":"server_error","code":503}}`.
  Its `code` is the number 503, where podserve's codes are strings.
- **The answers alternate while the change spreads.** Measured on v0.2.1 (T9): after a stop, the first
  `model_stopped` came after about 3 minutes, and the last plain-text 503 up to a minute later.
- **Just after a stop from `ready`,** the operator isn't in the pool (the label is off while a model serves), so the
  first answers are the endpoint picker's JSON 503 above, then the load balancer's plain-text 503 until the route's
  delete reaches it. Measured on v0.4 (P06 T17, Qwen3-14B stopped by an invalid spec): the picker's 503 at 3 s,
  the plain-text 503 from 14 to 175 s, `model_stopped` from 186 s.
- **Measured for the label pool** (P06 T1): a full sleep and wake with no plain-text 503; with the picker up,
  the operator got no request while the model had metrics, saturated included; with the picker down, 30 of
  121.
- **A wake's `route` stage** (v0.4, the v0.3.0 validation's X4). A sleeping model keeps its route and its pool, with
  the operator's pod standing in it, so a wake doesn't wait for the load balancer to learn a new backend, as v0.3's
  did (it recreated the route: 6:33 in the validation, 4:33 in P05's T1). The stage is the time the load balancer
  takes to send requests to the new pod once it is Ready: 28 to 47 s in P06 T17's eight wakes on L4. A pod that is
  the first in a zone its pool hasn't used takes longer, since the load balancer learns a new zone's network
  endpoints slowly: 93 to 151 s in T1, and 134 s in T17 for a start after a spec change. Until then the operator answers `model_waking`. A first deploy has no pool yet, so its
  `route` stage includes the new route: 34 and 39 s in T17's two, and 3:11 and 4:25 for two models deployed at the
  same time.

## The forwarder (D12)

A TCP listener on `:8080`, behind the Service `podserve-gateway-proxy`. For each connection:
1. read the Gateway `podserve/podserve-gateway` from the informer cache, and its first
   `status.addresses[].value`;
2. dial `<ADDRESS>:80` with a 10 s timeout, and copy bytes both ways until either side closes.

Without an address, it closes the connection at once. It logs that once, at `WARN`, when the address goes
missing: `gateway podserve/podserve-gateway has no address yet`. It logs once at `INFO` when a connection finds
one again: `gateway podserve/podserve-gateway has an address` (v0.3; before, every connection logged the first).
With an address from the start, it logs neither. A failed dial is logged and closes the connection.

## The metrics page (v0.3, P05 D10)

`GET /metrics` on `:8082` (`platform.MetricsPort`, `platform.MetricsPath`), scraped by the install's PodMonitoring
`podserve-operator`. It is Prometheus text, `Content-Type: text/plain; version=0.0.4; charset=utf-8`, written by
hand. Never on the responder's 8081, which the catch-all route opens to the VPC.

```
# HELP podserve_start_stage_seconds Seconds each finished stage of the model's latest start took.
# TYPE podserve_start_stage_seconds gauge
podserve_start_stage_seconds{model="qwen3-8b",kind="wake",stage="node"} 106
podserve_start_stage_seconds{model="qwen3-8b",kind="wake",stage="image"} 3
podserve_start_stage_seconds{model="qwen3-8b",kind="wake",stage="loading"} 260
podserve_start_stage_seconds{model="qwen3-8b",kind="wake",stage="route"} 63
# HELP podserve_wakes_total Times a request woke the model, since the operator started.
# TYPE podserve_wakes_total counter
podserve_wakes_total{model="qwen3-8b"} 1
# HELP podserve_sleeps_total Times the model went to sleep, since the operator started.
# TYPE podserve_sleeps_total counter
podserve_sleeps_total{model="qwen3-8b"} 1
# HELP podserve_pool_silent_total Times a sleep was cancelled because the operator's answers through the model's pool didn't come, since the operator started.
# TYPE podserve_pool_silent_total counter
podserve_pool_silent_total{model="qwen3-8b"} 0
# HELP podserve_responder_answers_total Requests for the model that podserve's responder answered, since the operator started.
# TYPE podserve_responder_answers_total counter
podserve_responder_answers_total{model="qwen3-8b",code="model_not_ready"} 0
podserve_responder_answers_total{model="qwen3-8b",code="model_stopped"} 0
podserve_responder_answers_total{model="qwen3-8b",code="model_waking"} 15
```
- **`model`** is the ModelService's name, never a name from a request, so a client can't add series.
- **Every counter of a known model is there from the start, at 0.** Managed Prometheus drops a counter's first
  point, so one that appeared at 1 would lose its first count (T1). A model is known from its first `Seen` to its
  `Gone`; a count for a model that isn't known is dropped.
- **The stages** are those of the latest start that have their `seconds`. One the start went through twice is added
  up. They are in the order `fetch`, `node`, `image`, `loading`, `snapshot`, `route`. `snapshot`, a start that saved its
  Pod snapshot, is there from v0.5 (P07 T11).
- **`podserve_pool_silent_total`** (v0.4, P06 D16) counts the sleeps step 5 cancelled ("Sleep").
- **Order:** the five metrics as above, models by name, codes by name. With no models, only the `HELP` and `TYPE`
  lines.
- **Label values** are escaped as the format asks: `\\`, `\"` and `\n`.
- **The operator's restart** sets the counters back to 0, which Prometheus expects, and the stages come back from the
  statuses.

## What it watches and touches: the Role

The operator's Role in `podserve` is built from one list, `operator.Rules`, which `render` turns
into the Role (T12). An offline test checks that every action the reconcile performs on the fake
cluster is allowed by it (T10, T14). It creates no RBAC objects (D11).

| API group | Resources | Verbs |
|---|---|---|
| `podserve.dev` | `modelservices` | get, list, watch |
| `podserve.dev` | `modelservices/status` | get, update, patch |
| `podserve.dev` | `modelcaches` (v0.4) | get, list, watch, create |
| `podserve.dev` | `modelcaches/status` (v0.4) | get, update, patch |
| `podserve.dev` | `adapters` (v0.6) | get, list, watch |
| `podserve.dev` | `adapters/status` (v0.6) | update |
| `""` | `configmaps` | get, list, watch, create (v0.6), patch (v0.6), delete (v0.6) |
| `""` | `pods` | get, list, watch, patch (v0.4), delete (v0.4) |
| `""` | `pods/log` | get |
| `""` | `events` | get, list, watch |
| `""` | `services` | get, list, watch, create, patch, delete |
| `apps` | `deployments` | get, list, watch, create, patch, delete |
| `apps` | `deployments/scale` (v0.3) | get, patch, update |
| `apps` | `replicasets` | get, list, watch |
| `batch` | `jobs` | get, list, watch, create, patch, delete |
| `monitoring.googleapis.com` | `podmonitorings` | get, list, watch, create, patch |
| `autoscaling` (v0.3) | `horizontalpodautoscalers` | get, list, watch, create, patch, delete |
| `autoscaling.gke.io` (v0.3) | `autoscalingmetrics` | get, list, watch, create, patch, delete |
| `inference.networking.k8s.io` | `inferencepools` | get, list, watch, create, patch, delete |
| `gateway.networking.k8s.io` | `httproutes` | get, list, watch, create, patch, delete |
| `gateway.networking.k8s.io` | `gateways` | get, list, watch |
| `networking.gke.io` | `healthcheckpolicies`, `gcpbackendpolicies` | get, list, watch, create, patch, delete |
| `autoscaling.x-k8s.io` (v0.4) | `capacitybuffers` | get, create, patch, delete |
| `podsnapshot.gke.io` (v0.4) | `podsnapshots` | get, list, delete |
| `podsnapshot.gke.io` (v0.4) | `podsnapshotpolicies` | get, create, patch, delete |

Server-side apply is a `patch`. Creating an object through it also needs `create`. `delete` on the
gateway kinds, Deployments and Services is for a stop (step 3) (until v0.3, for HTTPRoutes, a sleep too); on
the two autoscaling kinds it is for a model that no longer scales out (step 7); on CapacityBuffers, for a model
that isn't `Idle` (v0.4). Each deletes only what the ModelService controls; RBAC can't express that, so the
code checks it.
- **`delete` on pods** (v0.4) is for a snapshot's give-up: the pod whose restore GKE refused, or whose save
  is stuck ("Pod snapshots"). The code deletes only the model's own pods.
- **The `podsnapshot.gke.io` rules** (v0.4) are for the model's policy, a child, and for reading GKE's
  `PodSnapshot`s and deleting them at a give-up. `PodSnapshot`s are GKE's: the operator never creates or patches
  one (K39). The cluster-scoped `PodSnapshotStorageConfig` is `init`'s, with the installer's rights.
- **`patch` on pods** (v0.4) is for the label pool: one key on the operator's own pod. RBAC can't name a
  Deployment's pod, so the grant covers every pod in `podserve`; the code patches only its own (`POD_NAME`),
  one key at a time. An admission policy limiting it is parked (`PARKING.md`).
- **Writing ConfigMaps** (v0.6) is for a LoRA base's two. RBAC can't name them, since they carry the model's name, so the grant covers
  every ConfigMap in `podserve`, the platform's included; the code writes only those two, and deletes only what the
  ModelService controls.
- **ModelCaches** are created and their status written, never deleted (D7). Discovery, which tells whether the
  cluster serves them and CapacityBuffers, needs no Role: every signed-in identity may ask.

Reading the pods' vLLM metrics, and their launchers' reports, drains (v0.4) and adapter lists (v0.6), needs no permission: it is
plain HTTP to the pods' IPs.

## Google APIs (D9)

`pkg/gcp` calls three endpoints over `net/http`, each with the bearer token from the metadata
server. No client library is used.

| Call | Request | Result |
|---|---|---|
| `Token` | `GET http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token`, header `Metadata-Flavor: Google` | `access_token`; cached until 60 s before `expires_in` runs out |
| `AccessSecret(secret)` | `GET https://secretmanager.googleapis.com/v1/<SECRET>/versions/latest:access`, where `<SECRET>` is the platform's `hfTokenSecret`, `projects/<P>/secrets/<S>` | the base64-decoded `payload.data`; a 404 is "not found" (no version, T9), not an error |
| `ScaleUpCause(project, event, from, to)` | `POST https://logging.googleapis.com/v2/entries:list` with `{"resourceNames":["projects/<P>"],"filter":"logName=\"projects/<P>/logs/container.googleapis.com%2Fcluster-autoscaler-visibility\" AND timestamp>=\"<FROM>\" AND timestamp<=\"<TO>\"","orderBy":"timestamp asc","pageSize":1000}` | the cause above, following `nextPageToken` |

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
