# The operator (`podserve-operator`)

The v0.2 operator runs in the cluster and reconciles every
`ModelService` in the `podserve` namespace: it plans it, fetches its weights, creates its serving
and gateway objects, classifies its pods, and writes its status. The CLI becomes a client that
writes the spec and reads the status (`cli.md`). `modelservice.md` defines the status fields;
`platform.md` the names, images and install objects.

- **Code:**
  - `cmd/podserve-operator` (the binary);
  - `pkg/operator` (the reconcile, the loop, the forwarder, the responder, the readiness probe; from
    v0.3 the sleep and the wake, `idle.go`, and the metrics page, `metrics.go`);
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
- **Three servers in the pod:**
  - the TCP forwarder on `:8080` (D12);
  - the HTTP responder on `:8081` (D19);
  - the operator's metrics on `:8082` (v0.3, P05 D10), which no Service and no route points at;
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

Two passes change more than one thing (v0.3, P05): the wake's pass, which writes the status, applies
the children with the route and raises the count; and a sleep's last pass, which scales to 0 and writes
the status. Each is safe to lose halfway: the next pass finishes it.

**A pass that fails with a not-found** (v0.3, W13) reads the ModelService again before it returns the
error. If the model is gone or being deleted, the pass was overtaken by the delete: it ends as step 1 does,
with no error, and nothing is logged. Any other not-found is an error as before.

Each pass, in order (the first step that applies ends the pass, except where a step says
"continue"):

1. **Read.** Get the ModelService. Not found, or `metadata.deletionTimestamp` set: forget what this
   process remembers of it (`Reconciler.forget`), tell the recorder it is `Gone` (v0.3), and return
   `Result{}` (garbage collection removes its children; D-021). Otherwise tell the recorder the model's
   `lastStart`, as the status has it (`Seen`).
2. **The attempt** (D13, D14). An attempt is identified by `metadata.generation` and the
   `podserve.dev/restarted-at` annotation. If `status.attempt` is nil, or its `generation` or
   `restartedAt` differ:
   - write a fresh status: `attempt = {startedAt: now, generation, restartedAt}`, phase `Pending`,
     stage `fetch`, `lastStart` begun at `now` with the stage `fetch` ("The start record"), and every
     other field empty except `observedGeneration = generation`;
   - forget what this process remembers of the model (`Reconciler.forget`): its streaks, its idle clock
     and any recorded request;
   - return `Result{Requeue: true}` (the next pass at once).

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
   ("Sleep"), which ends here. So an idle model is never planned, validated or classified, and its pass
   reads no pods and no events.

   **3b. A model going idle** (v0.3, P05 D6): phase `Ready` with the reason `GoingIdle`. With a client's
   request recorded, the drain is cancelled; with none, this is a drain pass ("Sleep"). Either way the pass
   ends here. So a drain needs no plan, and no Hub after an operator restart, and nothing applies the
   route that it deletes.

   In any other phase, a recorded request is dropped (`Reconciler.dropRequest`): it was for a sleep that
   is over.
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

   - from `render.Autoscaling` (v0.3): the AutoscalingMetric and the HPA, for a model that scales out.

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
   floor of Ready pods. Copy `replicas` and `readyReplicas` into the status. Then:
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
     forgotten; `RequeueAfter 30s`.
   - Note the stage `route` in the start record. The deadline applies here too. Otherwise
     `RequeueAfter 5s`.

   **A model already in phase `Ready`** whose floor of pods is still ready isn't probed, however slow it
   is: a busy model can keep a probe waiting for longer than the probe's 10 s (T1). Its counts and its
   reason are written when they change. A model that sleeps has its idle check here ("Sleep").
   `RequeueAfter 30s`.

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

## Sleep (v0.3, P05 D5, D6)

Only a model with `spec.autoscaling.minReplicas: 0` sleeps (`v1alpha1.Sleeps`).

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

**2. Going idle.** Write phase `Ready` with the reason `GoingIdle` and `MsgGoingIdle`. Then delete the model's
HTTPRoute (`render.ModelRouteRef`, `kube.DeleteOwned`) and nothing else: the pool, its policies, the endpoint
picker and the HPA stay. `RequeueAfter 5s`. The status comes first, and every drain pass starts by deleting the
route if it is there, so a delete that failed is retried. After a restart the operator goes on with the drain
from the status alone. `MsgGoingIdle` names the idle period as the defaulted spec has it.

**3. The drain** (step 3b), every 5 seconds. The load balancer takes minutes to forget the route (5 min 54 s at
worst in T1), and until then a request may still reach the model. The pod must outlive that. A drain pass
deletes the route, then:
   1. Reads the model's objects (`kube.Serving`), and the Ready pods' metrics, as in the idle check. **If a pod
      has a request running or waiting, cancel.** The finished requests don't count here, because the drain's
      own probes add to them.
   2. **If the route is gone** (the streak in 4 is complete) and every pod could be read: the sleep's last
      pass. Scale the Deployment to 0 (`kube.Scale`). Write phase `Idle`, stage `idle`, no reason, and the
      counts; keep `endpoint`, since a request there wakes the model. Tell the recorder it `Slept`.
      `RequeueAfter 30s`.
   3. **Otherwise, past `DrainLimit`** (10 minutes since this process first saw the drain): if every pod could
      be read, do the same, and log `LogDrainLimit` at `WARN`. If one couldn't, cancel, and log
      `LogDrainGaveUp` at `WARN`: a model nobody can see into is never put to sleep.
   4. Otherwise probe through the gateway. An answer from the responder (`ProbeResult.Responder`) adds to the
      drain's streak: 4 in a row, the last at least 15 s after the first (`DrainStreak`, `DrainStreakSpan`).
      Any other answer, a timeout or a missing address starts it again. `RequeueAfter 5s`, or at once when
      this probe completed the streak.

   - **The counts** are written when they change. The stage and `lastStart` stay as they are.
   - **A model with no Ready pod left** (its spot node was reclaimed, or its container crashed) goes on
     draining: nothing is running, and bringing a GPU back for a model with nothing to do helps nobody. The
     pods aren't classified here, so nothing fails the model; its next wake does, if it can't start.

**Cancelling a drain:** write the status with no reason. Then forget the drain, its streak and the idle clock,
drop the recorded request, and return `Result{Requeue: true}`. In that order, so that a failed write is tried
again. The next pass finds a Ready model and applies its route again. The route takes minutes to come back; the
responder answers until then.

**4. Idle passes** (step 3a), every 30 s:
- delete the model's HTTPRoute if there is one, and scale its Deployment to 0 if it isn't there (`kube.Deployment`
  reads it alone), each only when this ModelService controls it, as in step 3;
- write the counts. The reason and the message stay: they say why the last wake failed, if it did.

The HPA leaves a Deployment at 0 alone, and Autopilot removes the empty GPU node.

## Wake (v0.3, P05 D7, D8)

- **The trigger.** The responder answers a client's request for an `Idle` model and calls
  `Reconciler.Requested(name)`. That records the request in memory and enqueues the model. One lost to an
  operator restart is sent again by the client's retry.
- **The wake's pass** (step 3a):
  1. Begin a start of kind `wake` at `now`, at stage `node`. Write phase `Deploying`, stage `node`, no reason
     and no message.
  2. Once that is written, drop the recorded request and tell the recorder it `Woke`. If the write failed, the
     request stays, and the next pass tries again.
  3. Go on with step 4. In the same pass, step 7 applies every child with the route, and raises the count to
     the floor. The route's minutes then pass while the node, the image and the weights come.
- **From there it is a normal start,** with its own deadline (above).
- **After an operator restart,** the wake's plan is made again against `status.resolvedRevision` (step 5), which
  needs the Hugging Face Hub. While the Hub doesn't answer, the model waits at `node` with the reason
  `HubUnavailable` and no pod, so it costs nothing.
- **Past its deadline,** a wake, or a `recover` of a model with a minimum of 0, goes back to `Idle`: scale the
  Deployment to 0, delete the route, and write phase `Idle`, stage `idle`, the counts, and the timeout's message
  (above) in `message`. `reason` and `reasonMessage` stay as they were, `endpoint` stays, and the start keeps no
  `readyAt`. Log `LogWakeTimeout` at `WARN`. It isn't a sleep for the recorder. Clients were still
  getting the wake's 503s, so there is no request to drain. The next request tries again.
- **A model that can't start** (D15) fails and stops, as in a deploy.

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

`Prober.Probe(ctx, address, servedName)`:
- sends `POST http://<ADDRESS>/v1/completions` with the body
  `{"model":"<SERVED>","prompt":"ping","max_tokens":1}`, a 10 s timeout and no retries;
- marks every probe with the header `X-Podserve-Probe: true` (`platform.ProbeHeader`, v0.3), so that the
  responder doesn't take it for a client's request;
- `Reached` is true only for HTTP 200 **without** the responder's header `X-Podserve-Responder`;
- `Responder` (v0.3) is true for any answer **with** it. A timeout is neither.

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
| a request naming a model that is `Idle`, or that is being woken (v0.3) | 503, with `Retry-After: 30` | `{"error":{"message":"The model '<M>' was asleep and is starting, which takes minutes; retry in a moment.","type":"ServiceUnavailableError","param":"model","code":"model_waking"}}` |
| a request naming a model that is going idle (v0.3) | 503, with `Retry-After: 30` | `{"error":{"message":"The model '<M>' was going to sleep and stays up for this request; retry in a moment.","type":"ServiceUnavailableError","param":"model","code":"model_not_ready"}}` |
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
- **Asleep, waking and going idle** (v0.3): `Idle` is the phase. A model is being woken while the start under way
  is a `wake` (`Model.Start`), until it is `Ready`. It is going idle in phase `Ready` with the reason
  `GoingIdle`.
- **What a request does** (v0.3). One naming an `Idle` model, or one going idle, calls the option `OnRequest`
  with the ModelService's name before it is answered: that wakes the model, or cancels its sleep. Every request
  naming a deployed model calls `OnAnswer` with the name and the code. A request with the header
  `X-Podserve-Probe`, whatever its value, is answered like any other and calls neither.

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
| `idle` (v0.3) | the responder; the request wakes the model | 503 `model_waking`: JSON, with `Retry-After: 30` |
| a wake's `node`, `image`, `loading` (v0.3) | first the responder, until the load balancer has the route again; then the load balancer, until a pod is ready | 503 `model_waking` as above, then the plain-text 503 |
| `ready`, going idle (v0.3) | the model, until the load balancer has dropped the route; then the responder, which keeps the model up | the model's own, then 503 `model_not_ready` with `Retry-After: 30` |

- **GKE takes minutes to apply a route, or its removal.** Just after the fetch ends, the responder
  still answers. Just after a stop, the load balancer may still answer with its plain-text 503. It
  also does for as long as the scale-down or the route's delete keeps failing (`stopError`).
- **Just as a model's pod becomes ready,** for a few seconds, the endpoint picker may answer instead (seen in P05 T19):
  503, with no `Retry-After`, and
  `{"error":{"message":"failed to find endpoint candidates for serving the request","type":"server_error","code":503}}`.
  Its `code` is the number 503, where podserve's codes are strings.
- **The answers alternate while the change spreads.** Measured on v0.2.1 (T9): after a stop, the first
  `model_stopped` came after about 3 minutes, and the last plain-text 503 up to a minute later.
- **v0.2.1 documents the plain-text 503** of a model that is starting, and doesn't change it: routing
  a model only once it is Ready would cost every cold start the minutes a new route takes.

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
  up. They are in the order `fetch`, `node`, `image`, `loading`, `route`.
- **Order:** the four metrics as above, models by name, codes by name. With no models, only the `HELP` and `TYPE`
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
| `""` | `configmaps` | get, list, watch |
| `""` | `pods` | get, list, watch |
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

Server-side apply is a `patch`. Creating an object through it also needs `create`. `delete` on the
gateway kinds, Deployments and Services is for a stop (step 3) and, for HTTPRoutes, a sleep; on the
two autoscaling kinds it is for a model that no longer scales out (step 7). Each deletes only what the
ModelService controls; RBAC can't express that, so the code checks it.

Reading the pods' vLLM metrics needs no permission: it is plain HTTP to the pods' IPs.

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
