package operator

// idle.go is how a model with spec.autoscaling.minReplicas 0 goes to sleep and wakes
// (docs/design/operator.md "Sleep" and "Wake"; P05 D5-D8; v0.4, P06 D6, D16). The idle check and going
// idle come from step 9, the drain and its cancel from step 3b, and an idle model's pass from step 3a —
// reconcile.go calls them in the places operator.md names, and asks the wake of this file when a pass of
// an Idle model has a client's request to act on. In v0.4 a sleep never touches the route: the label
// pool's label goes on, the model pods' launchers are asked to drain, and the model sleeps once the
// operator's own answers come back through the pool.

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
	LogDrainGaveUp = "the drain didn't finish within its limit; the model stays up"
	LogWakeTimeout = "the model isn't ready in time and goes back to sleep" // also message, the timeout's
	// LogUndrainFailed is logged at WARN, also with err, when a cancelled sleep's undrain fails: step 8 asks
	// again.
	LogUndrainFailed = "a pod's launcher wouldn't take the undrain; the next pass asks again"
	// LogBufferFailed is logged at WARN, also with err, when a read, list, apply or delete of the warm node's
	// buffer fails: the pass goes on, and the next one tries again (operator.md "The warm node").
	LogBufferFailed = "the warm node's buffer couldn't be kept; the model is unaffected, and the next pass tries again"
)

// asleep is step 3a's pass of an Idle model nobody has asked for, every 30 s: its Deployment is at 0,
// put right if it isn't, its warm node's buffer is kept, the status has the Deployment's counts, and the
// operator's pod is in the model's pool (v0.4: the route stays, so nothing is deleted or applied). A buffer
// that can't be kept is logged (LogBufferFailed), and the pass goes on. The
// reason and the message stay: they say why the last wake failed, if it did. An idle model is never
// planned, validated or classified, and its pass reads no events and, but for the warm node's list, no
// pods, so it reads the Deployment alone, as kube.Deployment does, and scales and counts only what this
// ModelService controls, as step 3 does.
func (r *Reconciler) asleep(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus) (Result, error) {
	r.decide(ms.Name, labelOn)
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
	if v1alpha1.WarmNode(ms) {
		if err := r.keepBuffer(ctx, ms); err != nil {
			slog.Warn(LogBufferFailed, "model", ms.Name, "err", err.Error())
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
// pass tries again. The warm node's buffer is deleted last (v0.4), before step 7 raises the count; a delete
// that fails is logged (LogBufferFailed), and the wake goes on.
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
	if err := r.dropBuffer(ctx, ms); err != nil {
		slog.Warn(LogBufferFailed, "model", ms.Name, "err", err.Error())
	}
	return nil
}

// backToIdle is where a wake goes that missed its deadline, and a recover of a model that may sleep
// (P05 D8): the model's own Deployment is scaled to 0 — one it doesn't control counts as none, as in
// step 3 — and the status says Idle at stage idle, with the counts and the deadline's message, the
// label on (v0.4: the route stays; v0.3 deleted it). It is no stop: the reason and the reasonMessage
// stay as the pass left them — they say what was still wrong — and endpoint stays, since a request there
// wakes the model, and lastStart stays, so the start keeps no readyAt and its last stage no seconds. Nor
// is it a sleep for the recorder: clients were still getting the wake's 503s, so there is nothing to
// drain. Each thing is idempotent, and an idle pass puts right whichever didn't go through; only once
// the write has gone through does the WARN go out and this process forget what it remembers of the
// model — its streaks and its idle clock — but not a request that a client made in the meantime: that
// one must wake the model again.
func (r *Reconciler) backToIdle(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus, message string) (Result, error) {
	r.decide(ms.Name, labelPutOn)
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
// ReasonGoingIdle and MsgGoingIdle in the status, then the label on (v0.4), and nothing else — the
// route, the pool, its policies, the endpoint picker and the HPA stay. The status comes first because
// it is the only record of the drain: after a restart the operator goes on with it from the status
// alone. The drain begins with this pass, for this process.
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
	m := r.memoryOf(ms.Name)
	m.drain, m.drainAt, m.drainedAt, m.finished, m.finishedSet = streak{}, now, time.Time{}, 0, false
	r.decide(ms.Name, labelOn)
	return Result{RequeueAfter: RequeueFetch}, nil
}

// drain is step 3b's pass of a model that is going idle (P05 D6; v0.4, P06 D16), every 5 seconds: the
// pod must outlive the load balancer's learning to send the model's requests to the operator, so its
// launchers are asked to fail the pool's health check, and the model sleeps once the operator's own
// answers come back through the pool. Each pass reads the model's objects and the metrics of its running
// pods (Ready or not: a drained pod isn't Ready), then, in order: cancels for a request running or
// waiting and, before the drain, for finished requests that rise above the first reading (R11); cancels
// past DrainLimit; waits until the pool's wait is over, then drains the running pods of the pool; and
// after the drain probes through the gateway: the pass whose probe completes the streak, with every pod
// readable, is the sleep's last, and a streak not complete DrainAnswerLimit after the drain cancels the
// sleep. The counts are written when they change; the stage and lastStart stay as they are. A model with
// no running pod left goes on: nothing is running. The pass plans, applies and classifies nothing, and
// the label stays on.
func (r *Reconciler) drain(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus, now time.Time) (Result, error) {
	name := ms.Name
	r.decide(name, labelOn)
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
	running := kube.RunningPods(serving)
	readable, busy, total := r.readLoads(ctx, name, running, m)
	if busy {
		return r.cancelDrain(ctx, ms, st, running)
	}
	if readable && m.drainedAt.IsZero() {
		// Before the drain a finished request is the model's answer to a client: the sum rising above the
		// first reading cancels; one that falls (a pod went, a container restarted) answered nothing.
		switch {
		case !m.finishedSet || total < m.finished:
			m.finished, m.finishedSet = total, true
		case total > m.finished:
			return r.cancelDrain(ctx, ms, st, running)
		}
	}
	if now.Sub(m.drainAt) >= DrainLimit {
		res, err := r.cancelDrain(ctx, ms, st, running)
		if err == nil {
			slog.Warn(LogDrainGaveUp, "model", name)
		}
		return res, err
	}

	if m.drainedAt.IsZero() {
		// Wait, then drain.
		if on, known := r.labelKnown(name); now.Sub(m.drainAt) < r.poolWait(name, now) || !readable || !known || !on {
			return r.drainWrites(ctx, ms, st)
		}
		if pods := inPool(running, name); r.Launchers != nil && len(pods) > 0 {
			if err := r.Launchers.Drain(ctx, pods, true); err != nil {
				return Result{}, err
			}
		}
		m.drainedAt = now // the pass that drains ends here, and probes nothing
		return r.drainWrites(ctx, ms, st)
	}

	// Check, then sleep. The route is gone when the gateway has only the responder left to send to: an
	// answer of the responder, through the pool or the catch-all, counts; a missing address, a timeout and
	// any other answer start the streak again.
	address, err := r.Kube.GatewayAddress(ctx)
	if err != nil {
		return Result{}, err
	}
	if address == "" {
		m.drain = streak{}
	} else if probe := r.probe(ctx, address, name, profileKind(st), defaulted(ms).Spec.ServedModelName); probe.Responder {
		m.drain.add(now)
	} else {
		m.drain = streak{}
	}
	switch complete := m.drain.done(DrainStreak, DrainStreakSpan); {
	case complete && readable:
		return r.putToSleep(ctx, ms, st, own)
	case !complete && now.Sub(m.drainedAt) >= DrainAnswerLimit:
		res, err := r.cancelDrain(ctx, ms, st, running)
		if err == nil {
			slog.Warn(LogPoolSilent, "model", name)
			r.recorder().PoolSilent(name)
		}
		return res, err
	}
	return r.drainWrites(ctx, ms, st)
}

// drainWrites ends a drain pass that goes on: the counts are written when they changed, and the next pass is
// in 5 s.
func (r *Reconciler) drainWrites(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus) (Result, error) {
	if err := r.writeStatus(ctx, ms, *st); err != nil {
		return Result{}, err
	}
	return Result{RequeueAfter: RequeueFetch}, nil
}

// poolWait is the wait from going idle to the drain: PoolWait when this process has had an answer through the
// model's pool within PoolMemory of now, PoolWaitNew otherwise.
func (r *Reconciler) poolWait(name string, now time.Time) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if at, ok := r.pools[name]; ok && now.Sub(at) <= PoolMemory {
		return PoolWait
	}
	return PoolWaitNew
}

// inPool is the pods that carry the model's pool label: a v0.4 pod, with a launcher.
func inPool(pods []unstructured.Unstructured, name string) []unstructured.Unstructured {
	var out []unstructured.Unstructured
	for _, p := range pods {
		if kube.InPool(p, name) {
			out = append(out, p)
		}
	}
	return out
}

// cancelRequested is step 3b's cancel for a client's request recorded while the model was going idle: it reads
// the model's running pods for the undrain, then cancels.
func (r *Reconciler) cancelRequested(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus) (Result, error) {
	r.decide(ms.Name, labelOn)
	serving, err := r.Kube.Serving(ctx, ms.Name)
	if err != nil {
		return Result{}, err
	}
	return r.cancelDrain(ctx, ms, st, kube.RunningPods(serving))
}

// cancelDrain cancels a drain, for a client's request recorded while the model was going idle, and for a
// drain that found a request running or waiting, finished requests that rose, a drain past its limit, or the
// operator's answers not coming through the pool. It sends POST /undrain to each of running that carries the
// model's pool label (an error is logged at WARN: step 8 asks again), then writes the status with no reason —
// a failed write is tried again by the next pass, which still finds the model going idle — then forgets the
// drain, its streak and the idle clock, drops the recorded request, and has the next pass in 5 s. The label
// stays on until its streak takes it off. The next pass finds a Ready model, or one whose drained pod isn't
// Ready yet.
func (r *Reconciler) cancelDrain(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus, running []unstructured.Unstructured) (Result, error) {
	name := ms.Name
	r.decide(name, labelOn)
	if pods := inPool(running, name); r.Launchers != nil && len(pods) > 0 {
		if err := r.Launchers.Drain(ctx, pods, false); err != nil {
			slog.Warn(LogUndrainFailed, "model", name, "err", err.Error())
		}
	}
	st.Reason, st.ReasonMessage = "", ""
	if err := r.writeStatus(ctx, ms, *st); err != nil {
		return Result{}, err
	}
	m := r.memoryOf(name)
	m.drain, m.drainAt, m.drainedAt, m.finished, m.finishedSet, m.idle = streak{}, time.Time{}, time.Time{}, 0, false, idleClock{}
	r.dropRequest(name)
	return Result{RequeueAfter: RequeueFetch}, nil
}

// putToSleep is the drain's last pass (P05 D6): the model's own Deployment is scaled to 0 — one it
// doesn't control counts as none, as in step 3 — then the status says Idle at stage idle with no
// reason and the counts, and endpoint stays, since a request there wakes the model. The scale and
// the write come before the recorder is told the model Slept and the drain is forgotten, so that a
// write that fails records nothing and the next pass does it all again. Last, the warm node's buffer is
// applied at 0 (v0.4; an error is logged with LogBufferFailed, and the next idle pass applies it). A sleep is no start:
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
	m.drain, m.drainAt, m.drainedAt, m.finished, m.finishedSet = streak{}, time.Time{}, time.Time{}, 0, false
	if v1alpha1.WarmNode(ms) {
		if err := r.applyBuffer(ctx, ms, 0); err != nil {
			slog.Warn(LogBufferFailed, "model", ms.Name, "err", err.Error())
		}
	}
	return Result{RequeueAfter: RequeueReady}, nil
}

// undrainLeft is step 8's undrain: each of the model's running pods that carries its pool label, has started
// and isn't Ready is a pod a cancelled sleep, a new attempt or an operator restart left drained. An error is
// ignored; the next pass asks again. An operator without launchers asks nobody.
func (r *Reconciler) undrainLeft(ctx context.Context, name string, s kube.Serving) {
	if r.Launchers == nil {
		return
	}
	var left []unstructured.Unstructured
	for _, p := range inPool(kube.RunningPods(s), name) {
		if kube.PodStarted(p) && !kube.PodReady(p) {
			left = append(left, p)
		}
	}
	if len(left) > 0 {
		_ = r.Launchers.Drain(ctx, left, false)
	}
}

// dropBuffer deletes the model's warm-node buffer unless this process knows it has none (v0.4, "The warm node"):
// the wake's pass and step 1 for a model that isn't Idle. Only a buffer this ModelService controls goes
// (kube.DeleteOwned); a failed delete is the error, which its callers log (LogBufferFailed) and go on past.
func (r *Reconciler) dropBuffer(ctx context.Context, ms *v1alpha1.ModelService) error {
	r.mu.Lock()
	may, known := r.buffers[ms.Name]
	r.mu.Unlock()
	if known && !may {
		return nil
	}
	if err := r.Kube.DeleteOwned(ctx, ms.UID, render.WarmNodeBufferRef(ms.Name)); err != nil {
		return err
	}
	r.noteBuffer(ms.Name, false)
	return nil
}

// keepBuffer is an idle pass's care for the warm node's buffer: one that is missing is applied at 0; one at 0 is
// raised to 1 once the model has no pod that hasn't finished (the pod has gone and its node is free for the
// buffer's room); one at 1 costs the read.
func (r *Reconciler) keepBuffer(ctx context.Context, ms *v1alpha1.ModelService) error {
	b, err := r.Kube.CapacityBuffer(ctx, ms.Name)
	if err != nil {
		return err
	}
	if b == nil {
		return r.applyBuffer(ctx, ms, 0)
	}
	if n, _, _ := unstructured.NestedInt64(b.Object, "spec", "replicas"); n != 0 {
		return nil
	}
	pods, err := r.Kube.ModelPods(ctx, ms.Name)
	if err != nil {
		return err
	}
	if len(pods) > 0 {
		return nil
	}
	return r.applyBuffer(ctx, ms, 1)
}

// applyBuffer applies the model's warm-node buffer at replicas, owned by the ModelService, and notes that it
// may exist.
func (r *Reconciler) applyBuffer(ctx context.Context, ms *v1alpha1.ModelService, replicas int32) error {
	b, err := render.WarmNodeBuffer(ms.Name, replicas, ownerOf(ms))
	if err != nil {
		return err
	}
	if err := r.Kube.ApplyChildren(ctx, b); err != nil {
		return err
	}
	r.noteBuffer(ms.Name, true)
	return nil
}

// noteBuffer records whether the model's buffer may exist (Reconciler.buffers).
func (r *Reconciler) noteBuffer(name string, may bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.buffers == nil {
		r.buffers = make(map[string]bool)
	}
	r.buffers[name] = may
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

// profileKind is the kind the status's profile says (v0.5, P07 D9): the drain probes with it, having
// no plan. An empty one, in a status v0.4 wrote, is a text model's.
func profileKind(st *v1alpha1.ModelServiceStatus) string {
	if st.Profile != nil {
		return st.Profile.Kind
	}
	return ""
}

// recordKVCache is step 9's read of the real KV cache (v0.5, P07 D8, T9; operator.md "The real KV
// cache"): status.kvCache is what vLLM made, which the profile only estimates. The reconcile calls it
// in the pass that makes the model Ready, before its status write, and in each later pass of a Ready
// model while the status has none — once per attempt, since the status keeps the first, the smaller
// and so the safe one to compare the estimate with. It reads the metrics of the Ready pods of the
// newest template (kube.NewestReadyPods, the ones NewestReady counts) once, and records the first that
// says: none for a model with no KV cache (K8), otherwise the tokens and their size at the profile's
// bytes per token. With no profile, no reader or no such pod, nothing is read; a page that can't be
// read, or doesn't say, delays nothing and logs nothing — the next Ready pass asks again.
func (r *Reconciler) recordKVCache(ctx context.Context, st *v1alpha1.ModelServiceStatus, s kube.Serving) {
	if st.KVCache != nil || st.Profile == nil || r.PodMetrics == nil {
		return
	}
	pods := kube.NewestReadyPods(s)
	if len(pods) == 0 {
		return
	}
	for _, l := range r.PodMetrics.Read(ctx, pods) {
		if l.Err != nil || !l.Load.KVCache.Known {
			continue // never a reason to wait
		}
		if l.Load.KVCache.None {
			st.KVCache = &v1alpha1.KVCacheStatus{None: true}
		} else {
			st.KVCache = &v1alpha1.KVCacheStatus{Tokens: l.Load.KVCache.Tokens,
				Bytes: l.Load.KVCache.Tokens * st.Profile.KVBytesPerToken}
		}
		return
	}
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
