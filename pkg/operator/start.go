package operator

// start.go is the record of a start and its deadline (docs/design/operator.md, "The deadline" and
// "The start record"; P05 D9, D13): plain functions on the status that the reconcile's steps 2, 6,
// 8 and 9 call. status.lastStart is the model's latest start; while it runs, each pass of steps 6,
// 8 and 9 notes the stage the model is at; it ends when the model is Ready. A start that misses its
// deadline fails the attempt — a wake or a minimum-0 recover included, for now (T12 sends those
// back to Idle). It also copies the Deployment's counts into the status (v0.3).

import (
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
)

// beginStart replaces st.LastStart with a start of kind begun at now, at stage, with that one open
// stage (operator.md, "A start begins").
func beginStart(st *v1alpha1.ModelServiceStatus, kind v1alpha1.StartKind, stage v1alpha1.Stage, now time.Time) {
	st.LastStart = &v1alpha1.LastStart{
		Kind:      kind,
		StartedAt: metav1.NewTime(now),
		Stages:    []v1alpha1.StartStage{{Stage: stage, StartedAt: metav1.NewTime(now)}},
	}
}

// noteStage records where a pass of steps 6, 8 or 9 found the start (operator.md, "While it runs").
// A status without lastStart that a mid-start attempt implies — v0.2.1's operator wrote such
// statuses — gets that record; a model whose start has finished, or whose attempt was Ready, is
// starting again: a recover at now. Otherwise the stage the start is already at is left as it is,
// and a new one gives the last entry its seconds and is added, the oldest going past
// MaxStartStages. A stage the start comes back to is added again.
func noteStage(st *v1alpha1.ModelServiceStatus, stage v1alpha1.Stage, now time.Time) {
	ls := st.LastStart
	switch {
	case ls == nil && st.Attempt.ReadyAt == nil:
		// Mid-start with no record: the attempt implies it — kind from its restarted-at, startedAt
		// the attempt's — and the stage the pass found begins now.
		kind := v1alpha1.StartDeploy
		if st.Attempt.RestartedAt != "" {
			kind = v1alpha1.StartRestart
		}
		st.LastStart = &v1alpha1.LastStart{
			Kind:      kind,
			StartedAt: st.Attempt.StartedAt,
			Stages:    []v1alpha1.StartStage{{Stage: stage, StartedAt: metav1.NewTime(now)}},
		}
		return
	case ls == nil || ls.ReadyAt != nil:
		beginStart(st, v1alpha1.StartRecover, stage, now)
		return
	}
	if n := len(ls.Stages); n > 0 {
		last := &ls.Stages[n-1]
		if last.Stage == stage {
			return
		}
		last.Seconds = stageSeconds(last.StartedAt.Time, now)
	}
	ls.Stages = append(ls.Stages, v1alpha1.StartStage{Stage: stage, StartedAt: metav1.NewTime(now)})
	if len(ls.Stages) > v1alpha1.MaxStartStages {
		ls.Stages = ls.Stages[len(ls.Stages)-v1alpha1.MaxStartStages:]
	}
}

// endStart ends the start the status records: the last stage gets its seconds and readyAt is now
// (operator.md, "It ends"). A start that fails or misses its deadline never gets here, so it keeps
// no readyAt and its last stage no seconds.
func endStart(st *v1alpha1.ModelServiceStatus, now time.Time) {
	ls := st.LastStart
	if ls == nil || ls.ReadyAt != nil {
		return
	}
	if n := len(ls.Stages); n > 0 {
		ls.Stages[n-1].Seconds = stageSeconds(ls.Stages[n-1].StartedAt.Time, now)
	}
	at := metav1.NewTime(now)
	ls.ReadyAt = &at
}

// recordEngine records how the start that has just ended Ready began (v0.4, P06 D9, K38):
// status.lastStart.engine is d.Engine, the diagnosis of the pass that ends the start, or cold when the
// diagnosis has none (the model's snapshots are off). Called right after endStart, in the pass that
// writes Ready; a status without lastStart, or whose lastStart already has an engine, is left as it is.
func recordEngine(st *v1alpha1.ModelServiceStatus, d kube.Diagnosis) {
	ls := st.LastStart
	if ls == nil || ls.ReadyAt == nil || ls.Engine != "" {
		return
	}
	ls.Engine = v1alpha1.StartEngine(d.Engine)
	if ls.Engine == "" {
		ls.Engine = v1alpha1.EngineCold
	}
}

// stageSeconds is how long a stage took, in whole Unix seconds — never a rounded duration, so a
// start's stages add up to readyAt minus startedAt exactly.
func stageSeconds(from, to time.Time) *int64 {
	s := to.Unix() - from.Unix()
	return &s
}

// copyCounts copies the Deployment's spec.replicas and status.readyReplicas into the status, as the
// pass read them (v0.3); both are 0 without a Deployment. After a stop has scaled it to 0,
// replicas is 0.
func copyCounts(st *v1alpha1.ModelServiceStatus, deployment *unstructured.Unstructured) {
	st.Replicas, st.ReadyReplicas = 0, 0
	if deployment == nil {
		return
	}
	replicas, _, _ := unstructured.NestedInt64(deployment.Object, "spec", "replicas")
	ready, _, _ := unstructured.NestedInt64(deployment.Object, "status", "readyReplicas")
	st.Replicas, st.ReadyReplicas = int32(replicas), int32(ready)
}

// timedOut says whether the start under way has run past its deadline (D14, D9, D13), and the
// failure's message. What the start counts from — and so what it was allowed — depends on its kind:
// a deploy or a restart (and a status that v0.2.1's operator wrote) from attempt.servingSince, the
// fetch's end, or from attempt.startedAt while the fetch runs; a wake, and a recover of a model
// that sleeps, from their own startedAt; any other recover has no deadline, it takes as long as it
// takes (D-056). Once the start has left the stage node, the deadline is no earlier than NodeGrace
// after that (D13). The message is v0.1's wording, with the time the start was given in whole
// seconds as Go prints a duration, plus the last reason when one is current, so `podserve deploy`
// prints the same lines. ms must be defaulted, for Sleeps.
func timedOut(ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus, now time.Time, timeout time.Duration) (string, bool) {
	ls := st.LastStart
	var from time.Time
	switch {
	case ls != nil && ls.Kind == v1alpha1.StartRecover && !v1alpha1.Sleeps(ms):
		return "", false
	case ls != nil && (ls.Kind == v1alpha1.StartWake || ls.Kind == v1alpha1.StartRecover):
		from = ls.StartedAt.Time
	case st.Attempt.ServingSince != nil:
		from = st.Attempt.ServingSince.Time
	default:
		from = st.Attempt.StartedAt.Time
	}
	deadline := from.Add(timeout)
	if grace := nodeGrace(ls); grace.After(deadline) {
		deadline = grace
	}
	if now.Before(deadline) {
		return "", false
	}
	given := time.Duration(deadline.Unix()-from.Unix()) * time.Second
	message := fmt.Sprintf("not ready after %s (stage: %s)", given, st.Stage)
	if st.Reason != "" {
		message += fmt.Sprintf("; last reason: %s: %s", st.Reason, st.ReasonMessage)
	}
	return message, true
}

// nodeGrace is when the start's deadline is at the earliest once its node has arrived (D13): 15
// minutes after the stage that follows the last node in the record. A start that is at node, again
// or still, and one that never got a node, has none.
func nodeGrace(ls *v1alpha1.LastStart) time.Time {
	if ls == nil {
		return time.Time{}
	}
	last := -1
	for i, s := range ls.Stages {
		if s.Stage == v1alpha1.StageNode {
			last = i
		}
	}
	if last < 0 || last == len(ls.Stages)-1 {
		return time.Time{}
	}
	return ls.Stages[last+1].StartedAt.Add(NodeGrace)
}
