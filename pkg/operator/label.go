package operator

// label.go is the label pool on the operator's own pod (docs/design/operator.md "The label pool"; v0.4, P06
// D16): the model's InferencePool selects platform.PoolLabel(NAME), which the model's pods always carry and the
// operator's own pod carries while the model has no Ready pod of its newest template.
//
// Each step of a pass records the label it decides (decide); Reconcile patches it after the pass, once its status
// is written and only when the pass returned no error (applyLabel).

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/ryanymt/podserve/pkg/platform"
)

// labelWant is the label a pass decides for its model: leave it as it is, on, or off.
type labelWant int

const (
	labelKeep labelWant = iota
	labelOn
	labelOff
	// labelPutOn is labelOn for a pass that can't trust what this process knows of the key: a wake that ran out
	// of time ends a start whose label streak ran beside it, and a sweep may have read the pod in between. The
	// key is patched on whatever is known (a patch of a key that is already there changes nothing).
	labelPutOn
)

// PoolAnswered records that this process just answered a request for the model called name through the
// model's pool: the responder on the pool's port calls it (OnPool) for each request naming a deployed model.
// The sleep's wait reads it (PoolWait, PoolWaitNew). Safe for the responder's goroutines.
func (r *Reconciler) PoolAnswered(name string) {
	now := time.Now()
	if r.Clock != nil {
		now = r.Clock.Now()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pools == nil {
		r.pools = make(map[string]time.Time)
	}
	r.pools[name] = now
}

// decide records the label the running pass of the model called name has decided; a later step overrides an
// earlier one. Without PodName there is no label.
func (r *Reconciler) decide(name string, w labelWant) {
	if r.PodName == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.wants == nil {
		r.wants = make(map[string]labelWant)
	}
	r.wants[name] = w
}

// takeWant returns the label the pass decided, and forgets it.
func (r *Reconciler) takeWant(name string) labelWant {
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.wants[name]
	delete(r.wants, name)
	return w
}

// labelKnown says what this process knows of the model's key on its own pod: on, and whether it knows.
func (r *Reconciler) labelKnown(name string) (on, known bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	on, known = r.labels[name]
	return on, known
}

// applyLabel patches the label a pass decided, when it differs from what this process knows (unknown counts as
// differing). A patch that fails makes the key unknown and is the error.
func (r *Reconciler) applyLabel(ctx context.Context, name string, w labelWant) error {
	if r.PodName == "" || w == labelKeep {
		return nil
	}
	if w == labelPutOn {
		r.mu.Lock()
		delete(r.labels, name) // unknown counts as differing: the patch goes out
		r.mu.Unlock()
	}
	return r.setLabel(ctx, name, w != labelOff)
}

// setLabel puts the model's key on the operator's pod, or takes it off, unless it is known to be so already.
func (r *Reconciler) setLabel(ctx context.Context, name string, on bool) error {
	if cur, known := r.labelKnown(name); known && cur == on {
		return nil
	}
	if err := r.Kube.PatchPodLabel(ctx, r.PodName, platform.PoolLabel(name), on); err != nil {
		r.mu.Lock()
		delete(r.labels, name)
		r.mu.Unlock()
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.labels == nil {
		r.labels = make(map[string]bool)
	}
	r.labels[name] = on
	return nil
}

// labelBegins is steps 8 and 9's first decision, from the count n of Ready pods of the newest template: with none
// the label is on and its streak starts again; with some and the label known off, off. It says whether the label's
// streak runs: some Ready pods, and the label on or unknown.
func (r *Reconciler) labelBegins(name string, n int) bool {
	if r.PodName == "" {
		return false
	}
	m := r.memoryOf(name)
	if n == 0 {
		m.label = streak{}
		r.decide(name, labelOn)
		return false
	}
	if on, known := r.labelKnown(name); known && !on {
		m.label = streak{}
		r.decide(name, labelOff)
		return false
	}
	return true
}

// labelCounts adds one probe to the label's streak: it counts when it reached the model, or timed out after it
// went out (a busy model's), and starts again otherwise. A complete streak decides off, and is forgotten.
func (r *Reconciler) labelCounts(name string, p ProbeResult, now time.Time) (done bool) {
	m := r.memoryOf(name)
	if !p.Reached && !p.Timeout {
		m.label = streak{}
		return false
	}
	m.label.add(now)
	if m.label.done(LabelStreak, LabelStreakSpan) {
		m.label = streak{}
		r.decide(name, labelOff)
		return true
	}
	return false
}

// labelProbes is the pass's probe for the label's streak alone (the model isn't in step 9's route stage): one
// probe through the Gateway, of the model's kind, counted. It says whether the streak is still running
// afterwards.
func (r *Reconciler) labelProbes(ctx context.Context, name, kind, served string, now time.Time) (running bool, err error) {
	address, err := r.Kube.GatewayAddress(ctx)
	if err != nil {
		return false, err
	}
	m := r.memoryOf(name)
	if address == "" {
		m.label = streak{}
		return true, nil
	}
	return !r.labelCounts(name, r.probe(ctx, address, name, kind, served), now), nil
}

// probe sends the readiness probe through the Gateway — the request kind answers (v0.5), the plan's
// kind in steps 8 and 9, the status profile's in a drain — and notes an answer through the model's pool.
func (r *Reconciler) probe(ctx context.Context, address, name, kind, served string) ProbeResult {
	res := r.Prober.Probe(ctx, address, kind, served)
	if res.Pool {
		r.PoolAnswered(name)
	}
	return res
}

// SweepPoolLabels makes the operator's own pod (PodName) carry no pool label but its models': it reads the
// pod's labels, removes each platform.PoolLabelPrefix key whose model isn't in models (the ModelServices that
// exist and aren't being deleted, from the loop's cache), one merge patch per key, and sets what this process
// knows of every name in models from the pod as read: a key there is on, a key missing off. With no PodName it
// does nothing. The loop calls it once its caches have synced, before the first pass, and every
// PoolSweepInterval; an error is logged (LogSweepFailed) and the next sweep tries again (the route review's
// R4: a model deleted while the operator was down leaves a key nothing else removes).
//
// What it sets is only for the names whose key this process doesn't know yet, checked and set under one lock:
// the sweeps run beside the worker, and a pass may have learned a key between the read and the set.
func (r *Reconciler) SweepPoolLabels(ctx context.Context, models []string) error {
	if r.PodName == "" {
		return nil
	}
	labels, err := r.Kube.PodLabels(ctx, r.PodName)
	if err != nil {
		return err
	}
	keep := make(map[string]bool, len(models))
	for _, m := range models {
		keep[m] = true
	}
	var stray []string
	for key := range labels {
		if name, ok := strings.CutPrefix(key, platform.PoolLabelPrefix); ok && !keep[name] {
			stray = append(stray, name)
		}
	}
	sort.Strings(stray)
	var first error
	for _, name := range stray {
		if err := r.Kube.PatchPodLabel(ctx, r.PodName, platform.PoolLabel(name), false); err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		r.mu.Lock()
		delete(r.labels, name) // a model that isn't there: nothing to know
		r.mu.Unlock()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.labels == nil {
		r.labels = make(map[string]bool)
	}
	for _, m := range models {
		if _, known := r.labels[m]; !known {
			r.labels[m] = labels[platform.PoolLabel(m)] == platform.PoolLabelValue
		}
	}
	return first
}
