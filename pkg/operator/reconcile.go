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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/hf"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/profile"
	"github.com/ryanymt/podserve/pkg/render"
	"github.com/ryanymt/podserve/pkg/render/launcher"
)

// Reconcile runs one pass for the ModelService name, exactly as operator.md's numbered steps say:
// read, the attempt, a stopped attempt, validate, plan, fetch, children, classify, route, and
// failing an attempt. It takes at most one step that changes something, writes the status only when
// it changed, and returns how soon to look again. It never blocks beyond one probe. An error is for
// the loop to log and retry (an API call that failed); a model's own failure is a Failed status, not
// an error. A pass that fails with a not-found (W13) reads the ModelService once more: gone, or
// being deleted, the pass was overtaken by the delete and ends as step 1 does, with no error; any
// other not-found is an error as before.
func (r *Reconciler) Reconcile(ctx context.Context, name string) (Result, error) {
	res, err := r.pass(ctx, name)
	if err == nil {
		// v0.4: the label the pass decided, patched last, after its status write ("The label pool"). A
		// patch that failed is the pass's error.
		return res, r.applyLabel(ctx, name, r.takeWant(name))
	}
	r.takeWant(name) // a pass that returns an error leaves the label as it is
	if !notFoundErr(err) {
		return res, err
	}
	ms, readErr := r.Kube.Get(ctx, name)
	if readErr != nil && !notFoundErr(readErr) {
		return res, err // the read failed for another reason: the original error stands
	}
	if readErr == nil && ms.DeletionTimestamp == nil {
		return res, err // the model is there: the not-found was one of its children's
	}
	return r.modelGone(ctx, name)
}

// notFoundErr says whether err is a not-found: of the ModelService itself (kube.ErrNotFound), or of
// an object the pass touched (the API's own) (W13).
func notFoundErr(err error) bool {
	return errors.Is(err, kube.ErrNotFound) || apierrors.IsNotFound(err)
}

// modelGone is how a pass ends for a model that is gone, or being deleted (step 1; W13): forget
// what this process remembers of it, tell the recorder it is Gone, take its label off the operator's pod
// (v0.4; a patch that failed is the error), and return Result{} — garbage collection removes its children.
func (r *Reconciler) modelGone(ctx context.Context, name string) (Result, error) {
	r.forget(name)
	r.recorder().Gone(name)
	if r.PodName == "" {
		return Result{}, nil
	}
	return Result{}, r.setLabel(ctx, name, false)
}

// pass is Reconcile's one pass, operator.md's steps in order.
func (r *Reconciler) pass(ctx context.Context, name string) (Result, error) {
	// 1. Read. Gone, or being deleted: forget what this process remembers of it, tell the recorder
	// it is Gone (v0.3), and return (garbage collection removes its children; D-021). Otherwise
	// tell the recorder the model's lastStart, as the status has it (Seen).
	ms, err := r.Kube.Get(ctx, name)
	if err != nil {
		if errors.Is(err, kube.ErrNotFound) {
			return r.modelGone(ctx, name)
		}
		return Result{}, err
	}
	if ms.DeletionTimestamp != nil {
		return r.modelGone(ctx, name)
	}
	r.recorder().Seen(name, ms.Status.LastStart)
	now := r.Clock.Now()

	// v0.4: a model that isn't Idle has no warm-node buffer; one this process doesn't know it lacks is deleted.
	// A delete that fails is logged (LogBufferFailed), and the pass goes on.
	if ms.Status.Phase != v1alpha1.PhaseIdle {
		if err := r.dropBuffer(ctx, ms); err != nil {
			slog.Warn(LogBufferFailed, "model", ms.Name, "err", err.Error())
		}
	}

	// 2. The attempt (D13, D14): a spec change (the generation) or a new restarted-at annotation
	// starts a new one, with a start record begun at now, at stage fetch — a restart when only the
	// restarted-at differs from the attempt before it, a deploy otherwise.
	restartedAt := ms.Annotations[v1alpha1.AnnotationRestartedAt]
	if ms.Status.Attempt == nil || ms.Status.Attempt.Generation != ms.Generation || ms.Status.Attempt.RestartedAt != restartedAt {
		kind := v1alpha1.StartDeploy
		if a := ms.Status.Attempt; a != nil && a.Generation == ms.Generation {
			kind = v1alpha1.StartRestart
		}
		st := v1alpha1.ModelServiceStatus{
			Attempt: &v1alpha1.Attempt{
				StartedAt:   metav1.NewTime(now),
				Generation:  ms.Generation,
				RestartedAt: restartedAt,
			},
			Phase: v1alpha1.PhasePending,
			Stage: v1alpha1.StageFetch,
		}
		beginStart(&st, kind, v1alpha1.StageFetch, now)
		st.ObservedGeneration = ms.Generation
		if err := r.writeStatus(ctx, ms, st); err != nil {
			return Result{}, err
		}
		r.forget(name) // its streaks, its idle clock and any recorded request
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

	// 3a and 3b (v0.3, P05), on the status as it was read: a model that is asleep, or going to
	// sleep, is never planned, validated or classified — the one exception is the wake's pass, which
	// writes the status here and goes on with step 4.
	switch {
	case st.Phase == v1alpha1.PhaseIdle:
		if !r.isRequested(name) {
			// 3a. An idle pass: it reads no pods and no events, and nothing is planned, validated
			// or classified.
			return r.asleep(ctx, ms, st)
		}
		// 3a. The wake's pass (P05 D7): a start of kind wake begins and is written; the pass then
		// goes on with step 4, and in the same pass step 7 applies the children with the route and
		// step 8 raises the count to the floor. A write that failed ends the pass with its error,
		// the request still recorded for the next pass to try again.
		if err := r.wake(ctx, ms, st, now); err != nil {
			return Result{}, err
		}
	case st.Phase == v1alpha1.PhaseReady && st.Reason == ReasonGoingIdle && r.isRequested(name):
		// 3b. A client's request keeps the model up: the drain is cancelled.
		return r.cancelRequested(ctx, ms, st)
	case st.Phase == v1alpha1.PhaseReady && st.Reason == ReasonGoingIdle:
		// 3b. A drain pass: it needs no plan, and no Hub after an operator restart, and nothing
		// applies or deletes the route (v0.4).
		return r.drain(ctx, ms, st, now)
	}
	// In any other phase, a recorded request is dropped: it was for a sleep that is over.
	r.dropRequest(name)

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
	// v0.4: a warm node needs a cluster that serves CapacityBuffers. The answer is kept for the process; a
	// discovery that failed is the pass's error.
	if v1alpha1.WarmNode(def) {
		served, err := r.serves(kube.CapacityBuffers)
		if err != nil {
			return Result{}, err
		}
		if !served {
			st.Failure = &v1alpha1.Failure{Kind: v1alpha1.FailureInvalid, Message: MsgNoCapacityBuffer}
			return r.failAndStop(ctx, ms, st)
		}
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
	// v0.4: a model that asks for Pod snapshots needs a snapshot bucket and a cluster that serves them (K35).
	if f, err := r.snapshotInvalid(def, plat); err != nil {
		return Result{}, err
	} else if f != nil {
		st.Failure = f
		return r.failAndStop(ctx, ms, st)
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
		if sr := modelservice.SnapshotsRefusal(def, res); sr != nil { // v0.4 (K35)
			st.Failure = &v1alpha1.Failure{Kind: v1alpha1.FailureRefused, Message: sr.Line(repo)}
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

	// status.profile is what the pods are rendered from (v0.5, P07 T9; step 5): a newer podserve can
	// plan the same revision differently, and v0.4 wrote no kind. Every pass that has the plan sets it
	// from it, so the pass's own status write carries it when it differs — no write is added, no
	// attempt begins, and a pass that fails after planning loses nothing. The pass that plans a first
	// revision has put it on st already, and returns before here.
	st.Profile = modelservice.ProfileStatus(p.result)

	// Everything later renders from the attempt's plan.
	in := render.Input{
		Service:           def,
		Repo:              repo,
		Revision:          ms.Status.ResolvedRevision,
		Profile:           p.result,
		Platform:          plat,
		FetchScratchBytes: hf.FetchScratchBytes(p.model),
		FetchExtraFiles:   hf.FetchExtraFiles(p.model),
		Version:           r.Version,
		Launcher:          launcher.Files(),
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
			// The fetch has its own limit of the same length, from startedAt (D14). It has no grace
			// and no start record but the one under way: the record's stage stays fetch.
			if now.Sub(st.Attempt.StartedAt.Time) >= timeout {
				st.Failure = &v1alpha1.Failure{Kind: v1alpha1.FailureTimeout,
					Message: fmt.Sprintf("not ready after %s (stage: %s)", timeout, v1alpha1.StageFetch)}
				return r.failAndStop(ctx, ms, st)
			}
			st.Phase, st.Stage = v1alpha1.PhaseCaching, v1alpha1.StageFetch
			noteStage(st, v1alpha1.StageFetch, now)
			if st.Fetch == nil {
				st.Fetch = &v1alpha1.FetchStatus{Outcome: v1alpha1.FetchRunning}
			}
			r.recordFetch(ctx, ms, st, state) // v0.4: the revision's ModelCache (T13)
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
			r.recordFetch(ctx, ms, st, state)       // v0.4: the revision's ModelCache (T13)
			noteStage(st, v1alpha1.StageFetch, now) // the record ends where it failed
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
		r.recordFetch(ctx, ms, st, state) // v0.4: the revision's ModelCache and fetch.bytes (T13)
	}

	// 7. Children (D11, D-021): the serving objects, the model's gateway objects and, for a model
	// that scales out, its AutoscalingMetric and HPA — owned by the ModelService, applied with
	// server-side apply. Unconditional and idempotent.
	owner := ownerOf(ms)
	objs, err := children(in, owner)
	if err != nil {
		return Result{}, err
	}
	// v0.4: the model's PodSnapshotPolicy goes first, so no pod is created before it (K35, K38).
	policy, err := r.snapshotPolicy(ctx, ms, in, owner)
	if err != nil {
		return Result{}, err
	}
	objs = append(policy, objs...)
	if err := r.Kube.ApplyChildren(ctx, objs...); err != nil {
		return Result{}, err
	}
	// A model that doesn't scale out has neither autoscaling object — render.Autoscaling gave none —
	// so any that an earlier spec left are deleted: autoscaling was removed from the spec, or its
	// maximum fell to the floor. Once per attempt, as step 3's deletes are, and the attempt is noted
	// only once the delete has gone through.
	if !v1alpha1.ScalesOut(def) && !r.hasUnscaled(ms) {
		if err := r.Kube.DeleteOwned(ctx, ms.UID, render.AutoscalingRefs(ms.Name)...); err != nil {
			return Result{}, err
		}
		r.noteUnscaled(ms)
	}

	// 8. Classify (D15; v0.3, P05 D16): where the pods are, and the Deployment's counts as this pass
	// read them. Ready is the floor's pods of the newest template (cli.md, "Which reason counts"),
	// so the diagnosis runs with the floor set.
	serving, err := r.Kube.Serving(ctx, name)
	if err != nil {
		return Result{}, err
	}
	serving.Floor = v1alpha1.Floor(def)
	// v0.4: with the model's snapshots on, its PodSnapshots say which pods are frozen (K38). snapshotInvalid
	// has made sure the cluster serves them. A list that fails is logged and the pass goes on without them:
	// no pod is frozen, and this pass gives nothing up and records no snapshot item.
	snapshotsRead := false
	if serving.Snapshots = render.SnapshotsOn(in); serving.Snapshots {
		if serving.PodSnapshots, err = r.Kube.ListPodSnapshots(ctx, name); err != nil {
			slog.Warn(LogSnapshotStepFailed, "model", name, "err", err.Error())
		} else {
			snapshotsRead = true
		}
	}
	d := kube.Diagnose(serving, now)
	// Without the PodSnapshot list a refused restore's StartError can't be told from a start failure, so
	// on such a pass a failure whose last termination is StartError doesn't fail the model: the next pass
	// that reads the list decides (K42).
	if serving.Snapshots && !snapshotsRead && d.Failed && d.Last != nil && d.Last.Reason == kube.TerminationStartError {
		d.Failed = false
	}
	copyCounts(st, serving.Deployment)
	r.recordCaches(ctx, ms, st, in, serving) // v0.4: status.cacheKey and the launchers' reports (T13)
	if snapshotsRead {
		r.snapshots(ctx, ms, st, in, serving, d, now) // v0.4: the give-ups and the snapshot item (T19)
	}
	r.undrainLeft(ctx, name, serving) // v0.4: a pod a cancelled sleep or a restart left drained
	// v0.4: the label, from this pass's count of Ready pods of the newest template ("The label pool").
	streaking := r.labelBegins(name, kube.NewestReady(serving))

	// The count (v0.3, P05 D15): a model with spec.autoscaling whose Deployment sits below its floor
	// is raised to it — how a restarted model leaves 0 and a floor of 2 is reached, the API server
	// having created the Deployment at 1 and an HPA without a Ready pod never raising a count. It is
	// never lowered here, and a model without spec.autoscaling is never scaled: its count is in the
	// apply. The new number is what the status shows.
	if def.Spec.Autoscaling != nil && serving.Deployment != nil {
		if n, _, _ := unstructured.NestedInt64(serving.Deployment.Object, "spec", "replicas"); n < int64(serving.Floor) {
			if err := r.Kube.Scale(ctx, name, serving.Floor); err != nil {
				return Result{}, err
			}
			st.Replicas = serving.Floor
		}
	}

	switch {
	case d.Failed:
		st.Stage = v1alpha1.Stage(d.Stage)
		noteStage(st, st.Stage, now) // the record ends where it failed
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
		r.snapshotStartEnds(ctx, ms, in, d, now)
		return r.failAndStop(ctx, ms, st)
	case !d.Ready:
		r.memoryOf(name).ready = streak{} // the streak is only of Ready pods
		st.Phase, st.Stage = v1alpha1.PhaseDeploying, v1alpha1.Stage(d.Stage)
		st.Reason, st.ReasonMessage = string(d.Reason), d.Message
		if d.Reason == kube.ReasonScaleUpFailed || d.Reason == kube.ReasonNoScaleUp {
			st.ReasonMessage += r.scaleUpCause(ctx, ms, plat, p.result, d, now)
		}
		noteStage(st, st.Stage, now)
		if streaking { // a pod serves while the floor isn't Ready: the label's streak has a probe of its own
			if _, err := r.labelProbes(ctx, name, string(p.result.Kind), def.Spec.ServedModelName, now); err != nil {
				return Result{}, err
			}
		}
		if message, failed := timedOut(def, st, now, timeout); failed {
			r.snapshotStartEnds(ctx, ms, in, d, now)
			return r.missedDeadline(ctx, ms, st, message)
		}
		if err := r.writeStatus(ctx, ms, *st); err != nil {
			return Result{}, err
		}
		return Result{RequeueAfter: RequeueFetch}, nil
	}

	// 9. Route (D11): the pods are Ready; the model is Ready only once requests through the Gateway
	// keep reaching it — ReadyStreak probes in a row, the last at least ReadyStreakSpan after the
	// first (D12, W11), for the load balancer's parts learn a route at different times. The streak
	// is this process' (memory.ready): a probe that doesn't reach the model, a missing address and
	// pods that aren't ready (step 8) start it again. A Ready model whose pods are still Ready isn't
	// probed, however busy it is (T1); its counts and its reason are written when they change. One
	// whose pods aren't goes back to Deploying in step 8 for as long as it takes, and a failure
	// (D15) still fails and stops it.
	if st.Phase == v1alpha1.PhaseReady && st.Stage == v1alpha1.StageReady && d.Ready {
		// The diagnosis may carry a reason all the same, about a pod above the floor — the HPA asked
		// for a second pod and no node came. It shows, with the autoscaler's cause, exactly as step 8
		// shows it, and goes when the diagnosis has none.
		st.Reason, st.ReasonMessage = string(d.Reason), d.Message
		if d.Reason == kube.ReasonScaleUpFailed || d.Reason == kube.ReasonNoScaleUp {
			st.ReasonMessage += r.scaleUpCause(ctx, ms, plat, p.result, d, now)
		}
		// The idle check (P05 D5): a model that sleeps and has had nothing to do for its idle period
		// gives its GPU back, and the pass ends in step 3b's drain. A model that never sleeps makes
		// no PodMetrics call. Going idle ends the pass here, with the reason GoingIdle in the status
		// (v0.4: the label on, the route kept; with an operator that has its pod's name and its launchers).
		if v1alpha1.Sleeps(def) && r.PodName != "" && r.Launchers != nil && r.idleFor(ctx, def, kube.ReadyPods(serving), now) {
			return r.goIdle(ctx, ms, st, now)
		}
		// The label's streak (v0.4): while the label is on or unknown, a probe of its own, every 5 s.
		wait := RequeueReady
		if streaking {
			running, err := r.labelProbes(ctx, name, string(p.result.Kind), def.Spec.ServedModelName, now)
			if err != nil {
				return Result{}, err
			}
			if running {
				wait = RequeueFetch
			}
		}
		r.recordKVCache(ctx, st, serving) // v0.5: each later Ready pass asks again while the status has none
		if err := r.writeStatus(ctx, ms, *st); err != nil {
			return Result{}, err
		}
		return Result{RequeueAfter: wait}, nil
	}
	mem := r.memoryOf(name)
	st.Phase, st.Stage = v1alpha1.PhaseDeploying, v1alpha1.StageRoute
	st.Reason = ReasonRouteNotReady
	noteStage(st, v1alpha1.StageRoute, now)
	address, err := r.Kube.GatewayAddress(ctx)
	if err != nil {
		return Result{}, err
	}
	switch {
	case address == "":
		mem.ready, mem.label = streak{}, streak{} // nothing to probe through
		st.ReasonMessage = MsgNoAddress
	default:
		probe := r.probe(ctx, address, name, string(p.result.Kind), def.Spec.ServedModelName)
		if streaking { // this probe counts for the label's streak too (v0.4): a timeout reached the model
			r.labelCounts(name, probe, now)
		}
		if !probe.Reached {
			mem.ready = streak{}
			st.ReasonMessage = probe.Message
			break
		}
		mem.ready.add(now)
		if mem.ready.done(ReadyStreak, ReadyStreakSpan) {
			st.Phase, st.Stage = v1alpha1.PhaseReady, v1alpha1.StageReady
			st.Reason, st.ReasonMessage = "", ""
			st.Endpoint = "http://" + address + "/v1"
			if st.Attempt.ReadyAt == nil { // the first time: from here on the deadline no longer applies (D14)
				at := metav1.NewTime(now)
				st.Attempt.ReadyAt = &at
			}
			endStart(st, now)                           // the start record ends with the model Ready
			recordEngine(st, d)                         // v0.4: cold or restored (T11)
			r.recordKVCache(ctx, st, serving)           // v0.5: the real KV cache, read by the pass that writes Ready
			mem.ready, mem.idle = streak{}, idleClock{} // the streak and the idle clock are forgotten
			if err := r.writeStatus(ctx, ms, *st); err != nil {
				return Result{}, err
			}
			return Result{RequeueAfter: RequeueReady}, nil
		}
		st.ReasonMessage = MsgSettling
	}
	if message, failed := timedOut(def, st, now, timeout); failed {
		r.snapshotStartEnds(ctx, ms, in, d, now)
		return r.missedDeadline(ctx, ms, st, message)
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
// Service and the PodMonitoring, from render.ModelGateway the InferencePool, the endpoint picker's
// Deployment and Service, the pool's HealthCheckPolicy and GCPBackendPolicy, and the HTTPRoute, and
// from render.Autoscaling the AutoscalingMetric and the HPA after the gateway's objects — each owned
// by owner. A model that doesn't scale out gets none of those last two.
func children(in render.Input, owner metav1.OwnerReference) ([]*unstructured.Unstructured, error) {
	dep, svc, pm, err := render.Serving(in, owner)
	if err != nil {
		return nil, err
	}
	gw, err := render.ModelGateway(in, owner)
	if err != nil {
		return nil, err
	}
	as, err := render.Autoscaling(in, owner)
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
	return append(append([]*unstructured.Unstructured{depU, svcU, pm}, gw...), as...), nil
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

// missedDeadline is what becomes of a start that ran past its deadline (D14's table): a wake, or a
// recover of a model that may sleep, goes back to Idle ("Wake"), with the deadline's message; any
// other start — a deploy, a restart, and a status without a lastStart — fails the attempt with kind
// Timeout, as step 10 has it, the message in it. timedOut gives a recover a deadline only when the
// model may sleep, so a recover that gets here is one that sleeps.
func (r *Reconciler) missedDeadline(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus, message string) (Result, error) {
	if st.LastStart != nil && (st.LastStart.Kind == v1alpha1.StartWake || st.LastStart.Kind == v1alpha1.StartRecover) {
		return r.backToIdle(ctx, ms, st, message)
	}
	st.Failure = &v1alpha1.Failure{Kind: v1alpha1.FailureTimeout, Message: message}
	return r.failAndStop(ctx, ms, st)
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
// cleared, the endpoint is forgotten — nothing answers there (v0.3) — and the counts are the
// Deployment's as the pass read them, with replicas 0 when it has just scaled it there; the stage becomes
// stopped, but only when the model has its own Deployment: one that failed before it had one keeps
// the stage it reached.
func (r *Reconciler) stop(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus) (Result, error) {
	r.decide(ms.Name, labelOff) // v0.4: a stopped model's label is off, after the pass's status write
	serving, err := r.Kube.Serving(ctx, ms.Name)
	if err != nil {
		return Result{}, err
	}
	own := serving.Deployment != nil && metav1.IsControlledBy(serving.Deployment, ms)
	var stopErr error
	scaled := false
	if own {
		replicas, _, _ := unstructured.NestedInt64(serving.Deployment.Object, "spec", "replicas")
		if replicas != 0 {
			stopErr = r.Kube.Stop(ctx, ms.Name)
			scaled = stopErr == nil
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
	st.Endpoint = ""
	if own {
		st.Stage = v1alpha1.StageStopped
		copyCounts(st, serving.Deployment)
		if scaled { // the count the pass itself has just set; the pod may still be there
			st.Replicas = 0
		}
	} else {
		copyCounts(st, nil)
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

// hasUnscaled says whether this process has already deleted an attempt's autoscaling objects (step
// 7), for a model that doesn't scale out.
func (r *Reconciler) hasUnscaled(ms *v1alpha1.ModelService) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.unscaled[attemptKey(ms)]
}

// noteUnscaled records an attempt whose autoscaling objects have gone through: a later pass of it
// sends no request about the two. Kept, and keyed, as cleaned is.
func (r *Reconciler) noteUnscaled(ms *v1alpha1.ModelService) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unscaled == nil {
		r.unscaled = make(map[string]bool)
	}
	r.unscaled[attemptKey(ms)] = true
}
