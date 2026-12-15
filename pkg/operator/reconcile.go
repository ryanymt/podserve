package operator

// reconcile.go is the level-triggered reconcile (docs/design/operator.md, "The reconcile
// (level-triggered)"): one pass takes one ModelService from a new attempt through planning, the
// polled fetch, its children, the pod classification and the route through the Gateway to Ready, or
// to a recorded failure, after which the model is stopped. Each pass reads one-shot state, takes at
// most one step that changes something, writes the status only when it changed, and returns how
// soon to look again. It never blocks on a fetch, a rollout or a probe longer than the probe's own
// 10 s timeout.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/gcp"
	"github.com/ryanymt/podserve/pkg/hf"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/profile"
	"github.com/ryanymt/podserve/pkg/quota"
	"github.com/ryanymt/podserve/pkg/render"
)

// Reconcile runs one pass for the ModelService name, exactly as operator.md's numbered steps say:
// read, the attempt, a stopped attempt, validate, plan, fetch, children, classify, route, and
// failing an attempt. It takes at most one step that changes something, writes the status only when
// it changed, and returns how soon to look again. It never blocks beyond one probe. An error is for
// the loop to log and retry (an API call that failed); a model's own failure is a Failed status, not
// an error.
func (r *Reconciler) Reconcile(ctx context.Context, name string) (Result, error) {
	// 1. Read. Gone, or being deleted: garbage collection removes its children (D-021).
	ms, err := r.Kube.Get(ctx, name)
	if err != nil {
		if errors.Is(err, kube.ErrNotFound) {
			return Result{}, nil
		}
		return Result{}, err
	}
	if ms.DeletionTimestamp != nil {
		return Result{}, nil
	}
	now := r.Clock.Now()

	// 2. The attempt (D13, D14): a spec change (the generation) or a new restarted-at annotation
	// starts a new one.
	restartedAt := ms.Annotations[v1alpha1.AnnotationRestartedAt]
	if ms.Status.Attempt == nil || ms.Status.Attempt.Generation != ms.Generation || ms.Status.Attempt.RestartedAt != restartedAt {
		st := v1alpha1.ModelServiceStatus{
			Attempt: &v1alpha1.Attempt{
				StartedAt:   metav1.NewTime(now),
				Generation:  ms.Generation,
				RestartedAt: restartedAt,
			},
			Phase:              v1alpha1.PhasePending,
			Stage:              v1alpha1.StageFetch,
			ObservedGeneration: ms.Generation,
		}
		if err := r.writeStatus(ctx, ms, st); err != nil {
			return Result{}, err
		}
		return Result{Requeue: true}, nil
	}

	// 3. A stopped attempt. A failed attempt is never retried on its own; only a new attempt (step
	// 2) restarts the model.
	if ms.Status.Phase == v1alpha1.PhaseFailed {
		return r.stop(ctx, ms, ms.Status.DeepCopy())
	}

	// The pass's working copy of the status; every later step writes through it once.
	st := ms.Status.DeepCopy()
	timeout := startTimeout(ms)

	// 4. Validate (D-019) a defaulted copy: kubectl apply skips the CLI's check.
	def := ms.DeepCopy()
	v1alpha1.Default(def)
	if problems := v1alpha1.Validate(def); len(problems) > 0 {
		lines := make([]string, 0, len(problems))
		for _, p := range problems {
			lines = append(lines, p.Error())
		}
		st.Failure = &v1alpha1.Failure{Kind: v1alpha1.FailureInvalid, Message: strings.Join(lines, "; ")}
		return r.failAndStop(ctx, ms, st)
	}

	// The platform settings everything later renders from.
	data, err := r.Kube.PlatformData(ctx)
	if err != nil {
		if errors.Is(err, kube.ErrPlatformNotInitialised) {
			st.Reason, st.ReasonMessage = ReasonPlatformNotInitialised, err.Error()
			if err := r.writeStatus(ctx, ms, *st); err != nil {
				return Result{}, err
			}
			return Result{RequeueAfter: RequeueReady}, nil
		}
		return Result{}, err
	}
	plat, err := platform.FromData(data)
	if err != nil {
		return Result{}, err
	}
	repo, err := platform.RepoFromSource(def.Spec.Model.Source)
	if err != nil {
		return Result{}, err
	}

	// 5. The plan (D8), once per attempt: the Hub model and the profile are kept in memory, keyed
	// by the attempt, so a later pass of the same attempt doesn't call the Hub again. After an
	// operator restart the plan is made again, against status.resolvedRevision, with the same
	// result.
	key := attemptKey(ms)
	p, planned := r.planFor(key)
	if !planned {
		revision := def.Spec.Model.Revision
		if ms.Status.ResolvedRevision != "" {
			revision = ms.Status.ResolvedRevision
		}
		token, err := r.hfToken(ctx, plat)
		if err != nil {
			return Result{}, err
		}
		m, res, ref, err := modelservice.Plan(ctx, r.Hubs(token), repo, revision,
			modelservice.RequestFor(def, token != ""))
		switch {
		case ref != nil && ref.Code == string(profile.GatedNoToken), errors.Is(err, hf.ErrAccessDenied):
			// A gated model without a usable token fails as a fetch failure, so `podserve deploy`
			// prints v0.1.2's two lines and exits 6 (AC7). No fetch Job is created.
			st.Fetch = &v1alpha1.FetchStatus{Outcome: v1alpha1.FetchFailed, Code: string(profile.GatedNoToken)}
			st.Failure = &v1alpha1.Failure{Kind: v1alpha1.FailureFetchFailed,
				Message: fmt.Sprintf("fetching %s failed: %s", repo, profile.GatedNoToken)}
			return r.failAndStop(ctx, ms, st)
		case errors.Is(err, hf.ErrNotFound):
			st.Failure = &v1alpha1.Failure{Kind: v1alpha1.FailureRefused,
				Message: fmt.Sprintf("%s@%s not found on the Hugging Face Hub", repo, revision)}
			return r.failAndStop(ctx, ms, st)
		case ref != nil:
			st.Failure = &v1alpha1.Failure{Kind: v1alpha1.FailureRefused, Message: ref.Line(repo)}
			return r.failAndStop(ctx, ms, st)
		case err != nil:
			// A Hub error that isn't a refusal (unreachable, 5xx): wait for it to pass.
			st.Reason, st.ReasonMessage = ReasonHubUnavailable, err.Error()
			if err := r.writeStatus(ctx, ms, *st); err != nil {
				return Result{}, err
			}
			return Result{RequeueAfter: RequeueReady}, nil
		}
		if nd := modelservice.NotDeployable(res); nd != nil {
			st.Failure = &v1alpha1.Failure{Kind: v1alpha1.FailureRefused, Message: nd.Line(repo)}
			return r.failAndStop(ctx, ms, st)
		}
		p = plan{model: m, result: res}
		r.keepPlan(key, p)
		if ms.Status.ResolvedRevision == "" {
			st.ResolvedRevision, st.Profile = m.Revision, modelservice.ProfileStatus(res)
			if err := r.writeStatus(ctx, ms, *st); err != nil {
				return Result{}, err
			}
			return Result{Requeue: true}, nil
		}
	}

	// Everything later renders from the attempt's plan.
	in := render.Input{
		Service:               def,
		Repo:                  repo,
		Revision:              ms.Status.ResolvedRevision,
		Profile:               p.result,
		Platform:              plat,
		LargestFetchFileBytes: hf.LargestFetchFile(p.model),
		Version:               r.Version,
	}

	// 6. Fetch, polled (D-004: the Job has no owner reference), and only while servingSince is
	// unset: once it is set the weights are in GCS for the attempt, and the pass goes straight to
	// the children — the Job's 1-hour expiry may since have deleted it, and a model that loses its
	// pods later must not fetch again.
	if st.Attempt.ServingSince == nil {
		job, err := render.FetchJob(in)
		if err != nil {
			return Result{}, err
		}
		state, err := r.Kube.FetchJobState(ctx, job.GetName())
		if err != nil {
			return Result{}, err
		}
		phase := state.Phase
		if !state.Exists {
			if err := r.Kube.CreateFetchJob(ctx, job); err != nil {
				return Result{}, err
			}
			phase = kube.JobRunning
		}
		switch phase {
		case kube.JobRunning:
			// The fetch has its own limit of the same length, from startedAt (D14).
			if now.Sub(st.Attempt.StartedAt.Time) >= timeout {
				st.Failure = &v1alpha1.Failure{Kind: v1alpha1.FailureTimeout,
					Message: fmt.Sprintf("not ready after %s (stage: %s)", timeout, v1alpha1.StageFetch)}
				return r.failAndStop(ctx, ms, st)
			}
			st.Phase, st.Stage = v1alpha1.PhaseCaching, v1alpha1.StageFetch
			if st.Fetch == nil {
				st.Fetch = &v1alpha1.FetchStatus{Outcome: v1alpha1.FetchRunning}
			}
			if err := r.writeStatus(ctx, ms, *st); err != nil {
				return Result{}, err
			}
			return Result{RequeueAfter: RequeueFetch}, nil
		case kube.JobFailed:
			if st.Fetch == nil {
				// An earlier attempt's Job: delete it, so this attempt fetches again.
				if err := r.Kube.DeleteFetchJob(ctx, job.GetName()); err != nil {
					return Result{}, err
				}
				return Result{RequeueAfter: RequeueRetry}, nil
			}
			st.Fetch = &v1alpha1.FetchStatus{Outcome: v1alpha1.FetchFailed, Code: state.Code}
			st.Failure = &v1alpha1.Failure{Kind: v1alpha1.FailureFetchFailed,
				Message: fmt.Sprintf("fetching %s failed: %s", repo, state.Code)}
			return r.failAndStop(ctx, ms, st)
		}
		// Complete: how the weights got into GCS, and when the start deadline began (D14).
		if st.Fetch == nil {
			st.Fetch = &v1alpha1.FetchStatus{Outcome: v1alpha1.FetchReused}
		} else if st.Fetch.Outcome == v1alpha1.FetchRunning {
			st.Fetch = &v1alpha1.FetchStatus{Outcome: v1alpha1.FetchOutcome(state.Outcome)}
		}
		if st.Attempt.ServingSince == nil {
			at := metav1.NewTime(now)
			st.Attempt.ServingSince = &at
		}
	}

	// 7. Children (D11, D-021): the serving objects and the model's gateway objects, owned by the
	// ModelService, applied with server-side apply. Unconditional and idempotent.
	owner := ownerOf(ms)
	objs, err := children(in, owner)
	if err != nil {
		return Result{}, err
	}
	if err := r.Kube.ApplyChildren(ctx, objs...); err != nil {
		return Result{}, err
	}

	// 8. Classify (D15).
	serving, err := r.Kube.Serving(ctx, name)
	if err != nil {
		return Result{}, err
	}
	d := kube.Diagnose(serving, now)

	switch {
	case d.Failed:
		st.Stage = v1alpha1.Stage(d.Stage)
		f := &v1alpha1.Failure{Kind: v1alpha1.FailureStartFailed, Message: fmt.Sprintf("%s: %s", d.Reason, d.Message)}
		if d.Last != nil {
			f.LastExitCode = &d.Last.ExitCode
			f.LastTerminationReason = d.Last.Reason
		}
		if d.Reason == kube.ReasonCrashLoop && r.Kube.Logs != nil {
			lines, err := r.Kube.Logs.PreviousLog(ctx, d.Pod, "vllm", LogTailLines)
			switch {
			case err != nil:
				f.LogError = err.Error()
			case len(lines) > 0:
				f.LogTail = lines
			}
		}
		st.Failure = f // the waiting reason is cleared; the failure says why
		return r.failAndStop(ctx, ms, st)
	case !d.Ready:
		st.Phase, st.Stage = v1alpha1.PhaseDeploying, v1alpha1.Stage(d.Stage)
		st.Reason, st.ReasonMessage = string(d.Reason), d.Message
		if d.Reason == kube.ReasonScaleUpFailed || d.Reason == kube.ReasonNoScaleUp {
			st.ReasonMessage += r.scaleUpCause(ctx, ms, plat, p.result, d, now)
		}
		if message, failed := timedOut(st, now, timeout); failed {
			st.Failure = &v1alpha1.Failure{Kind: v1alpha1.FailureTimeout, Message: message}
			return r.failAndStop(ctx, ms, st)
		}
		if err := r.writeStatus(ctx, ms, *st); err != nil {
			return Result{}, err
		}
		return Result{RequeueAfter: RequeueFetch}, nil
	}

	// 9. Route (D11): the pods are Ready; the model is Ready only once a request through the
	// Gateway reaches it. Once attempt.readyAt is set, later passes run steps 7 to 9 with no
	// deadline: a Ready model whose pods are still Ready is left alone until the next look, and one
	// whose pods aren't goes back to Deploying for as long as it takes, isn't probed again until
	// its pods are Ready. A failure (D15) still fails and stops it.
	if st.Phase == v1alpha1.PhaseReady && st.Stage == v1alpha1.StageReady && d.Ready {
		return Result{RequeueAfter: RequeueReady}, nil
	}
	st.Phase, st.Stage = v1alpha1.PhaseDeploying, v1alpha1.StageRoute
	st.Reason = ReasonRouteNotReady
	address, err := r.Kube.GatewayAddress(ctx)
	if err != nil {
		return Result{}, err
	}
	switch {
	case address == "":
		st.ReasonMessage = MsgNoAddress
	default:
		if probe := r.Prober.Probe(ctx, address, def.Spec.ServedModelName); probe.Reached {
			st.Phase, st.Stage = v1alpha1.PhaseReady, v1alpha1.StageReady
			st.Reason, st.ReasonMessage = "", ""
			st.Endpoint = "http://" + address + "/v1"
			if st.Attempt.ReadyAt == nil { // the first time: from here on the deadline no longer applies (D14)
				at := metav1.NewTime(now)
				st.Attempt.ReadyAt = &at
			}
			if err := r.writeStatus(ctx, ms, *st); err != nil {
				return Result{}, err
			}
			return Result{RequeueAfter: RequeueReady}, nil
		} else {
			st.ReasonMessage = probe.Message
		}
	}
	if message, failed := timedOut(st, now, timeout); failed {
		st.Failure = &v1alpha1.Failure{Kind: v1alpha1.FailureTimeout, Message: message}
		return r.failAndStop(ctx, ms, st)
	}
	if err := r.writeStatus(ctx, ms, *st); err != nil {
		return Result{}, err
	}
	return Result{RequeueAfter: RequeueFetch}, nil
}

// ownerOf is the owner reference the ModelService's children carry.
func ownerOf(ms *v1alpha1.ModelService) metav1.OwnerReference {
	yes := true
	return metav1.OwnerReference{
		APIVersion:         v1alpha1.GroupVersion.String(),
		Kind:               v1alpha1.Kind,
		Name:               ms.Name,
		UID:                ms.UID,
		Controller:         &yes,
		BlockOwnerDeletion: &yes,
	}
}

// children renders everything one model needs applied: from render.Serving the Deployment, the
// Service and the PodMonitoring, and from render.ModelGateway the InferencePool, the endpoint
// picker's Deployment and Service, the pool's HealthCheckPolicy and GCPBackendPolicy, and the
// HTTPRoute — each owned by owner.
func children(in render.Input, owner metav1.OwnerReference) ([]*unstructured.Unstructured, error) {
	dep, svc, pm, err := render.Serving(in, owner)
	if err != nil {
		return nil, err
	}
	gw, err := render.ModelGateway(in, owner)
	if err != nil {
		return nil, err
	}
	depU, err := asChild(dep, "apps/v1", "Deployment")
	if err != nil {
		return nil, err
	}
	svcU, err := asChild(svc, "v1", "Service")
	if err != nil {
		return nil, err
	}
	return append([]*unstructured.Unstructured{depU, svcU, pm}, gw...), nil
}

// asChild converts a typed object for ApplyChildren: unstructured, with apiVersion and kind set,
// and without status (a write to the main resource cannot set it).
func asChild(obj runtime.Object, apiVersion, kind string) (*unstructured.Unstructured, error) {
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, err
	}
	u := &unstructured.Unstructured{Object: m}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	delete(u.Object, "status")
	return u, nil
}

// hfToken reads the HF token from Secret Manager: the secret's value; a secret with no version
// means no token.
func (r *Reconciler) hfToken(ctx context.Context, plat platform.Platform) (string, error) {
	value, found, err := r.GCP.AccessSecret(ctx, plat.HFTokenSecret)
	if err != nil || !found {
		return "", err
	}
	return string(value), nil
}

// startTimeout is the attempt's deadline: the podserve.dev/start-timeout annotation, a Go
// duration; missing, invalid or non-positive means DefaultTimeout.
func startTimeout(ms *v1alpha1.ModelService) time.Duration {
	if d, err := time.ParseDuration(ms.Annotations[v1alpha1.AnnotationStartTimeout]); err == nil && d > 0 {
		return d
	}
	return DefaultTimeout
}

// deadlineOf is when the start deadline began: servingSince once the fetch is done, startedAt
// before.
func deadlineOf(a *v1alpha1.Attempt) time.Time {
	if a.ServingSince != nil {
		return a.ServingSince.Time
	}
	return a.StartedAt.Time
}

// timedOut says whether the attempt ran past its deadline (D14). The deadline is decided by
// attempt.readyAt, never by the current phase: it applies only until readyAt is set — a model that
// was Ready and loses its pods later (a spot reclaim) waits, however long it takes. The message is
// v0.1's wording, plus the last reason when one is current, so `podserve deploy` prints the same
// lines.
func timedOut(st *v1alpha1.ModelServiceStatus, now time.Time, timeout time.Duration) (string, bool) {
	if st.Attempt.ReadyAt != nil || now.Sub(deadlineOf(st.Attempt)) < timeout {
		return "", false
	}
	message := fmt.Sprintf("not ready after %s (stage: %s)", timeout, st.Stage)
	if st.Reason != "" {
		message += fmt.Sprintf("; last reason: %s: %s", st.Reason, st.ReasonMessage)
	}
	return message, true
}

// writeStatus sets observedGeneration and writes the status through /status, skipping the write
// when it equals the stored one: a pass that changes nothing writes nothing.
func (r *Reconciler) writeStatus(ctx context.Context, ms *v1alpha1.ModelService, st v1alpha1.ModelServiceStatus) error {
	st.ObservedGeneration = ms.Generation
	if reflect.DeepEqual(st, ms.Status) {
		return nil
	}
	return r.Kube.UpdateStatus(ctx, ms.Name, st)
}

// stop is step 3's stop, shared with step 10: scale the model's own Deployment to zero (D-027), so
// Autopilot releases its GPU node while the ModelService and its Service stay, then delete its six
// gateway objects, in render.ModelGatewayRefs' order, so the load balancer stops answering for it.
// The scale-down comes first, and nothing is touched that this ModelService doesn't control: a
// Deployment with another controller, or none, counts as no Deployment, and DeleteOwned leaves an
// object of the six kinds with another owner alone. The deletes run whether or not there is a
// Deployment, once per attempt: a later pass of an attempt in cleaned sends no request about them.
// An error — a scale-down or a delete that failed — is recorded in failure.stopError with the stage
// left as it is, and the next pass starts again from the scale-down, in 30 s. Otherwise stopError is
// cleared and the stage becomes stopped, but only when the model has its own Deployment: one that
// failed before it had one keeps the stage it reached.
func (r *Reconciler) stop(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus) (Result, error) {
	serving, err := r.Kube.Serving(ctx, ms.Name)
	if err != nil {
		return Result{}, err
	}
	own := serving.Deployment != nil && metav1.IsControlledBy(serving.Deployment, ms)
	var stopErr error
	if own {
		replicas, _, _ := unstructured.NestedInt64(serving.Deployment.Object, "spec", "replicas")
		if replicas != 0 {
			stopErr = r.Kube.Stop(ctx, ms.Name)
		}
	}
	if stopErr == nil && !r.hasCleaned(ms) {
		if stopErr = r.Kube.DeleteOwned(ctx, ms.UID, render.ModelGatewayRefs(ms.Name)...); stopErr == nil {
			r.noteCleaned(ms)
		}
	}
	if stopErr != nil {
		if st.Failure != nil {
			st.Failure.StopError = stopErr.Error()
		}
		if err := r.writeStatus(ctx, ms, *st); err != nil {
			return Result{}, err
		}
		return Result{RequeueAfter: RequeueReady}, nil
	}
	if st.Failure != nil {
		st.Failure.StopError = ""
	}
	if own {
		st.Stage = v1alpha1.StageStopped
	}
	return Result{}, r.writeStatus(ctx, ms, *st)
}

// failAndStop is step 10, whichever step decided it: write phase Failed, the failure and its
// message, the stage reached, before stopping — so that stopping the pod can't lose the failure —
// then stop as in step 3. The stop's result goes into the same status write when it is known, or
// the next pass.
func (r *Reconciler) failAndStop(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus) (Result, error) {
	st.Phase = v1alpha1.PhaseFailed
	st.Reason, st.ReasonMessage = "", ""
	st.Message = st.Failure.Message
	if err := r.writeStatus(ctx, ms, *st); err != nil {
		return Result{}, err
	}
	return r.stop(ctx, ms, st)
}

// attemptKey is the key an attempt's memory is kept under — the plans of step 5 and cleaned of step
// 3: the name, its UID, the generation and the restarted-at annotation.
func attemptKey(ms *v1alpha1.ModelService) string {
	return fmt.Sprintf("%s/%s/%d/%s", ms.Name, ms.UID, ms.Generation, ms.Annotations[v1alpha1.AnnotationRestartedAt])
}

// planFor returns the attempt's kept plan, if this process planned it.
func (r *Reconciler) planFor(key string) (plan, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.plans[key]
	return p, ok
}

// keepPlan keeps one attempt's plan for the passes that follow.
func (r *Reconciler) keepPlan(key string, p plan) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.plans == nil {
		r.plans = make(map[string]plan)
	}
	r.plans[key] = p
}

// hasCleaned says whether this process has already deleted an attempt's gateway objects (step 3).
func (r *Reconciler) hasCleaned(ms *v1alpha1.ModelService) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cleaned[attemptKey(ms)]
}

// noteCleaned records an attempt whose gateway objects have all gone through: a later pass of it
// sends no request about the six. An attempt is never removed, and a restarted model that fails
// again is a new attempt, so it is cleaned again.
func (r *Reconciler) noteCleaned(ms *v1alpha1.ModelService) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cleaned == nil {
		r.cleaned = make(map[string]bool)
	}
	r.cleaned[attemptKey(ms)] = true
}

// lastCause returns the model's last autoscaler query, if this process made one.
func (r *Reconciler) lastCause(name string) (causeMemo, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	memo, ok := r.causes[name]
	return memo, ok
}

// noteCause records one autoscaler query: at most one per CauseInterval per model (D16).
func (r *Reconciler) noteCause(name string, memo causeMemo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.causes == nil {
		r.causes = make(map[string]causeMemo)
	}
	r.causes[name] = memo
}

// scaleUpCause is the autoscaler's cause for a failed or refused scale-up (D16), word for word, to
// add to the reason message; "" for none. Cloud Logging is asked at most once per CauseInterval per
// model, over the window from servingSince to now. A Logging error is logged, and the reason stays
// without a cause.
func (r *Reconciler) scaleUpCause(ctx context.Context, ms *v1alpha1.ModelService, plat platform.Platform,
	res profile.Result, d kube.Diagnosis, now time.Time,
) string {
	if memo, ok := r.lastCause(ms.Name); ok && now.Sub(memo.at) < CauseInterval {
		return causeText(memo.cause, plat, res, ms)
	}
	from := ms.Status.Attempt.StartedAt.Time
	if ms.Status.Attempt.ServingSince != nil {
		from = ms.Status.Attempt.ServingSince.Time
	}
	cause, err := r.GCP.ScaleUpCause(ctx, plat.Project, d.Pod, from, now)
	if err != nil {
		slog.Warn("cloud logging failed; the reason stays without its cause", "model", ms.Name, "err", err.Error())
	}
	r.noteCause(ms.Name, causeMemo{at: now, cause: cause})
	return causeText(cause, plat, res, ms)
}

// causeText renders one Cause as operator.md's table gives it: the quota names its metric (the
// catalogue's for the profile's GPU type, spot unless the spec says otherwise), a stockout doesn't,
// and anything else says nothing. A spot model with both metrics names both (CauseQuotaSpot): the
// operator can't read quota values, and a spot limit of 0 runs on the standard one (D3, D16).
func causeText(c gcp.Cause, plat platform.Platform, res profile.Result, ms *v1alpha1.ModelService) string {
	zone := ""
	if c.Zone != "" {
		zone = " in " + c.Zone
	}
	switch c.Kind {
	case gcp.CauseQuota:
		spot := ms.Spec.Accelerator.Spot == nil || *ms.Spec.Accelerator.Spot
		cat, _, err := modelservice.Catalog()
		if err != nil {
			return fmt.Sprintf(CauseQuotaNoMetr, zone) // the embedded catalogue is broken; it names no metric
		}
		spotMetric, odMetric := quota.MetricFor(cat, res.GPUType, quota.Spot), quota.MetricFor(cat, res.GPUType, quota.OnDemand)
		if spot && spotMetric != "" && odMetric != "" {
			return fmt.Sprintf(CauseQuotaSpot, zone, spotMetric, plat.Region, odMetric)
		}
		if metric := quota.MetricFor(cat, res.GPUType, quota.CapacityOf(spot)); metric != "" {
			return fmt.Sprintf(CauseQuota, zone, metric, plat.Region)
		}
		return fmt.Sprintf(CauseQuotaNoMetr, zone)
	case gcp.CauseOutOfResources:
		return fmt.Sprintf(CauseNoCapacity, zone)
	default:
		return ""
	}
}
