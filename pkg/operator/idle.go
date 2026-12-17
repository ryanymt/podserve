package operator

// idle.go is how a model with spec.autoscaling.minReplicas 0 goes to sleep and wakes
// (docs/design/operator.md "Sleep" and "Wake"; P05 D5-D8). Both are written here (P05 T11, T12): the
// idle check and going idle from step 9, the drain and its cancel from step 3b, and an idle model's
// pass from step 3a — reconcile.go calls them in the places operator.md names, and asks the wake of
// this file when a pass of an Idle model has a client's request to act on.

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/render"
)

// What the sleep and the wake log at WARN, each with the field model (operator.md "Sleep", "Wake").
const (
	LogUnreadable  = "a pod's metrics can't be read, so the model counts as busy" // also pod, err; once per change
	LogDrainLimit  = "the route is still answering after the drain's limit; nothing is running, so the model goes to sleep"
	LogDrainGaveUp = "a pod's metrics can't be read and the drain is past its limit; the model stays up"
	LogWakeTimeout = "the model isn't ready in time and goes back to sleep" // also message, the timeout's
)

// asleep is step 3a's pass of an Idle model nobody has asked for, every 30 s: its route is gone and
// its Deployment is at 0, put right if they aren't, and the status has the Deployment's counts. The
// reason and the message stay: they say why the last wake failed, if it did. An idle model is never
// planned, validated or classified, and its pass reads no pods and no events, so it reads the
// Deployment alone, as kube.Deployment does, and scales, deletes and counts only what this
// ModelService controls, as step 3 does.
func (r *Reconciler) asleep(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus) (Result, error) {
	// The route goes first, so that a request arriving while the pass runs finds the responder and
	// not a pod that is on its way out; the delete is skipped when the object isn't there or isn't
	// this model's.
	if err := r.Kube.DeleteOwned(ctx, ms.UID, render.ModelRouteRef(ms.Name)); err != nil {
		return Result{}, err
	}
	dep, err := r.Kube.Deployment(ctx, ms.Name)
	if err != nil {
		return Result{}, err
	}
	if dep == nil || !metav1.IsControlledBy(dep, ms) {
		copyCounts(st, nil) // a Deployment it doesn't control counts as none
	} else {
		copyCounts(st, dep)
		if st.Replicas != 0 {
			if err := r.Kube.Scale(ctx, ms.Name, 0); err != nil {
				return Result{}, err
			}
			st.Replicas = 0 // the count the pass itself has just set
		}
	}
	return Result{RequeueAfter: RequeueReady}, r.writeStatus(ctx, ms, *st)
}

// wake is step 3a's pass of an Idle model a client has asked for (P05 D7): a start of kind wake
// begins at now, at stage node, and the status says Deploying there, with no reason and no message —
// the wake's own, and whatever the last one left, are gone. The pass then goes on with step 4, so
// ms.Status must come out of it saying what was just written, observedGeneration included: the rest
// of the pass compares with it, and writeStatus skips a write that equals it. Only once the write
// has gone through is the recorded request dropped and the recorder told the model Woke — in that
// order, so that a write that fails returns its error with the request still recorded, and the next
// pass tries again.
func (r *Reconciler) wake(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus, now time.Time) error {
	beginStart(st, v1alpha1.StartWake, v1alpha1.StageNode, now)
	st.Phase, st.Stage = v1alpha1.PhaseDeploying, v1alpha1.StageNode
	st.Reason, st.ReasonMessage, st.Message = "", "", ""
	st.ObservedGeneration = ms.Generation
	if err := r.writeStatus(ctx, ms, *st); err != nil {
		return err
	}
	ms.Status = *st.DeepCopy() // the rest of the pass changes st, and compares it with what was written
	r.dropRequest(ms.Name)
	r.recorder().Woke(ms.Name)
	return nil
}

// backToIdle is where a wake goes that missed its deadline, and a recover of a model that may sleep
// (P05 D8): the model's own Deployment is scaled to 0 — one it doesn't control counts as none, as in
// step 3 — then its HTTPRoute is deleted, and the status says Idle at stage idle, with the counts and
// the deadline's message. It is no stop: the reason and the reasonMessage stay as the pass left them
// — they say what was still wrong — and endpoint stays, since a request there wakes the model, and
// lastStart stays, so the start keeps no readyAt and its last stage no seconds. Nor is it a sleep for
// the recorder: clients were still getting the wake's 503s, so there is nothing to drain. Each of the
// three things is idempotent, and an idle pass puts right whichever didn't go through; only once the
// write has gone through does the WARN go out and this process forget what it remembers of the model
// — its streaks and its idle clock — but not a request that a client made in the meantime: that one
// must wake the model again.
func (r *Reconciler) backToIdle(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus, message string) (Result, error) {
	dep, err := r.Kube.Deployment(ctx, ms.Name)
	if err != nil {
		return Result{}, err
	}
	if dep == nil || !metav1.IsControlledBy(dep, ms) {
		copyCounts(st, nil) // a Deployment it doesn't control counts as none
	} else {
		copyCounts(st, dep)
		if st.Replicas != 0 {
			if err := r.Kube.Scale(ctx, ms.Name, 0); err != nil {
				return Result{}, err
			}
			st.Replicas = 0 // the count the pass itself has just set
		}
	}
	if err := r.Kube.DeleteOwned(ctx, ms.UID, render.ModelRouteRef(ms.Name)); err != nil {
		return Result{}, err
	}
	st.Phase, st.Stage = v1alpha1.PhaseIdle, v1alpha1.StageIdle
	st.Message = message
	if err := r.writeStatus(ctx, ms, *st); err != nil {
		return Result{}, err
	}
	slog.Warn(LogWakeTimeout, "model", ms.Name, "message", message)
	r.mu.Lock()
	delete(r.memories, ms.Name) // not requested: the next request must wake the model again
	r.mu.Unlock()
	return Result{RequeueAfter: RequeueReady}, nil
}

// idleFor says whether the model has had nothing to do for its idle period (P05 D5): one reading of
// its Ready pods, and the idle clock. The clock is set to now and the pods' finished requests,
// summed, when it is new, when a pod has a request running or waiting, when the sum differs from the
// last one (a pod coming or going counts), or when a pod can't be read — such a pod counts as busy.
// Otherwise the model goes idle once now is at least v1alpha1.IdleAfter past it.
func (r *Reconciler) idleFor(ctx context.Context, ms *v1alpha1.ModelService, pods []unstructured.Unstructured, now time.Time) bool {
	m := r.memoryOf(ms.Name)
	readable, busy, total := r.readLoads(ctx, ms.Name, pods, m)
	switch {
	case m.idle.since.IsZero(), busy, total != m.idle.total, !readable:
		m.idle = idleClock{since: now, total: total}
		return false
	}
	return now.Sub(m.idle.since) >= v1alpha1.IdleAfter(ms)
}

// goIdle starts the sleep of a Ready model whose idle period is over (P05 D6): the reason
// ReasonGoingIdle and MsgGoingIdle in the status first, then the model's HTTPRoute deleted, and
// nothing else — the pool, its policies, the endpoint picker and the HPA stay. The status comes
// first because it is the only record of the drain: after a restart the operator goes on with it
// from the status alone, and every drain pass starts by deleting the route if it is there, so a
// delete that failed is retried. The drain begins with this pass, for this process.
func (r *Reconciler) goIdle(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus, now time.Time) (Result, error) {
	// MsgGoingIdle names the idle period as the defaulted spec has it: spec.autoscaling.idleAfter's
	// own wording, "15m" where the spec left it out.
	idle := v1alpha1.DefaultIdleAfter
	if a := ms.Spec.Autoscaling; a != nil && a.IdleAfter != "" {
		idle = a.IdleAfter
	}
	st.Reason, st.ReasonMessage = ReasonGoingIdle, fmt.Sprintf(MsgGoingIdle, idle)
	if err := r.writeStatus(ctx, ms, *st); err != nil {
		return Result{}, err
	}
	r.memoryOf(ms.Name).drainAt = now
	if err := r.Kube.DeleteOwned(ctx, ms.UID, render.ModelRouteRef(ms.Name)); err != nil {
		return Result{}, err
	}
	return Result{RequeueAfter: RequeueFetch}, nil
}

// drain is step 3b's pass of a model that is going idle (P05 D6), every 5 seconds: the load
// balancer takes minutes to forget the route, and the pod must outlive that. Every pass deletes the
// route if it is there, then reads the model's objects and its Ready pods' metrics. A pod with a
// request running or waiting cancels the drain — the finished requests don't count here, because the
// drain's own probes add to them. With the route gone — the drain's streak of probes the responder
// answered complete — and every pod readable, this is the sleep's last pass; past DrainLimit it is
// one anyway when the pods could be read, and a cancel when one couldn't: a model nobody can see
// into is never put to sleep. Otherwise the pass probes through the gateway and asks again in 5 s,
// at once when its probe completed the streak. The counts are written when they change; the stage and
// lastStart stay as they are. A model with no Ready pod left goes on draining: nothing is running. The
// pass plans, applies and classifies nothing.
func (r *Reconciler) drain(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus, now time.Time) (Result, error) {
	name := ms.Name
	if err := r.Kube.DeleteOwned(ctx, ms.UID, render.ModelRouteRef(name)); err != nil {
		return Result{}, err
	}
	serving, err := r.Kube.Serving(ctx, name)
	if err != nil {
		return Result{}, err
	}
	m := r.memoryOf(name)
	if m.drainAt.IsZero() { // after an operator restart, the first drain pass of this process
		m.drainAt = now
	}
	own := serving.Deployment != nil && metav1.IsControlledBy(serving.Deployment, ms)
	if own {
		copyCounts(st, serving.Deployment)
	} else {
		copyCounts(st, nil)
	}
	readable, busy, _ := r.readLoads(ctx, name, kube.ReadyPods(serving), m)
	if busy {
		return r.cancelDrain(ctx, ms, st, name)
	}
	if readable && m.drain.done(DrainStreak, DrainStreakSpan) {
		return r.putToSleep(ctx, ms, st, own)
	}
	if now.Sub(m.drainAt) >= DrainLimit {
		if readable {
			slog.Warn(LogDrainLimit, "model", name)
			return r.putToSleep(ctx, ms, st, own)
		}
		slog.Warn(LogDrainGaveUp, "model", name)
		return r.cancelDrain(ctx, ms, st, name)
	}
	// The route is gone when the gateway has only the responder left to send to. A missing address,
	// a timeout and any other answer start the streak again; an unreadable pod neither completes it
	// nor lets the model sleep, until DrainLimit is past.
	completed := false
	address, err := r.Kube.GatewayAddress(ctx)
	if err != nil {
		return Result{}, err
	}
	if address == "" {
		m.drain = streak{}
	} else if probe := r.Prober.Probe(ctx, address, defaulted(ms).Spec.ServedModelName); probe.Responder {
		m.drain.add(now)
		completed = readable && m.drain.done(DrainStreak, DrainStreakSpan)
	} else {
		m.drain = streak{}
	}
	if err := r.writeStatus(ctx, ms, *st); err != nil { // the counts, when they changed
		return Result{}, err
	}
	if completed {
		return Result{Requeue: true}, nil // the next pass reads the pods again before it sleeps
	}
	return Result{RequeueAfter: RequeueFetch}, nil
}

// cancelDrain cancels a drain, for a client's request recorded while the model was going idle, and
// for a drain that found a request running or waiting, or a pod it can't see into past its limit:
// the status first, with no reason — a failed write is tried again by the next pass, which still
// finds the model going idle — then the drain, its streak and the idle clock are forgotten, the
// recorded request is dropped, and the pass is followed at once. The next pass finds a Ready model
// and applies its route again; the route takes minutes to come back, and the responder answers until
// then (P05 D6).
func (r *Reconciler) cancelDrain(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus, name string) (Result, error) {
	st.Reason, st.ReasonMessage = "", ""
	if err := r.writeStatus(ctx, ms, *st); err != nil {
		return Result{}, err
	}
	m := r.memoryOf(name)
	m.drain, m.drainAt, m.idle = streak{}, time.Time{}, idleClock{}
	r.dropRequest(name)
	return Result{Requeue: true}, nil
}

// putToSleep is the drain's last pass (P05 D6): the model's own Deployment is scaled to 0 — one it
// doesn't control counts as none, as in step 3 — then the status says Idle at stage idle with no
// reason and the counts, and endpoint stays, since a request there wakes the model. The scale and
// the write come before the recorder is told the model Slept and the drain is forgotten, so that a
// write that fails records nothing and the next pass does it all again. A sleep is no start:
// lastStart stays as it is.
func (r *Reconciler) putToSleep(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus, own bool) (Result, error) {
	if own {
		if err := r.Kube.Scale(ctx, ms.Name, 0); err != nil {
			return Result{}, err
		}
		st.Replicas = 0 // the count the pass itself has just set; the pods may still be there
	}
	st.Phase, st.Stage = v1alpha1.PhaseIdle, v1alpha1.StageIdle
	st.Reason, st.ReasonMessage = "", ""
	if err := r.writeStatus(ctx, ms, *st); err != nil {
		return Result{}, err
	}
	r.recorder().Slept(ms.Name)
	m := r.memoryOf(ms.Name)
	m.drain, m.drainAt = streak{}, time.Time{}
	return Result{RequeueAfter: RequeueReady}, nil
}

// readLoads reads the pods' metrics (P05 D5), and logs LogUnreadable at WARN once when a model's
// pods stop being readable, and again only once they can be read again (memory.unread). It says
// whether every pod could be read, whether any has a request running or waiting, and the finished
// requests, summed.
func (r *Reconciler) readLoads(ctx context.Context, name string, pods []unstructured.Unstructured, m *memory) (readable, busy bool, total int64) {
	readable = true
	if r.PodMetrics == nil { // nobody can see into the model, so it never sleeps
		return false, false, 0
	}
	var pod string
	var err error
	for _, l := range r.PodMetrics.Read(ctx, pods) {
		if l.Err != nil {
			readable = false
			if pod == "" {
				pod, err = l.Pod, l.Err
			}
			continue
		}
		if l.Load.Running > 0 || l.Load.Waiting > 0 {
			busy = true
		}
		total += l.Load.Succeeded
	}
	if pod != "" && !m.unread {
		slog.Warn(LogUnreadable, "model", name, "pod", pod, "err", err.Error())
	}
	m.unread = !readable
	return readable, busy, total
}

// defaulted is ms with every omitted field filled in, for the steps that run before step 4 defaults
// a copy: the drain probes the served name the defaulted spec has.
func defaulted(ms *v1alpha1.ModelService) *v1alpha1.ModelService {
	def := ms.DeepCopy()
	v1alpha1.Default(def)
	return def
}

// setEnqueue gives the reconciler the loop's queue.
func (r *Reconciler) setEnqueue(add func(name string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.enqueue = add
}

// Requested records that a client has asked for the model called name while it was idle or going idle, and
// has the loop look at it now (P05 D7). The responder calls it, from any goroutine. The model's next pass
// wakes it, or cancels its drain; a pass that finds the model doing neither drops the record. It is kept in
// memory only: one lost to a restart is sent again by the client's retry.
func (r *Reconciler) Requested(name string) {
	r.mu.Lock()
	if r.requested == nil {
		r.requested = make(map[string]time.Time)
	}
	r.requested[name] = r.Clock.Now()
	enqueue := r.enqueue
	r.mu.Unlock()
	if enqueue != nil {
		enqueue(name)
	}
}

// isRequested says whether a client's request for the model is recorded and not yet acted on.
func (r *Reconciler) isRequested(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.requested[name]
	return ok
}

// dropRequest forgets the model's recorded request, once a pass has acted on it.
func (r *Reconciler) dropRequest(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.requested, name)
}
