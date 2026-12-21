package kube_test

// Parked spine test (P06 T20) for T11: `git mv` it to pkg/kube/snapshots_classify_test.go, unchanged.
// Diagnose with a model's Pod snapshots on (docs/design/operator.md "Pod snapshots"; cli.md "Which
// reason counts"; P06 D9, K5, K6, K38): the frozen pods and the stage snapshot, the refused restores and
// their waiting reason, the StartError that is no failure, and the engine. On T1's fixtures
// (testdata/kube/snapshots/, recorded on CPU nodes under GKE Sandbox, 2026-12-20).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

// snapFixture is one recorded state: its pod, the events about it, and its policy's PodSnapshots.
type snapFixture struct {
	pod    unstructured.Unstructured
	events []unstructured.Unstructured
	snaps  []unstructured.Unstructured
}

func loadSnapFixture(t *testing.T, state string) snapFixture {
	t.Helper()
	b := filepath.Join(snapshotsDir, state)
	pods := recordedObjectOrList(t, b+".pod.json")
	f := snapFixture{pod: pods[0], events: recordedObjects(t, b+".events.json"), snaps: recordedObjects(t, b+".snaps.json")}
	// T1's policies grouped by podserve.dev/cache-key; podserve groups by platform.SnapshotGroupLabel
	// (README.md there), so each object gets that label with the same value.
	grouped(&f.pod)
	for i := range f.snaps {
		grouped(&f.snaps[i])
	}
	return f
}

func grouped(u *unstructured.Unstructured) {
	l := u.GetLabels()
	if l == nil {
		l = map[string]string{}
	}
	if k, ok := l["podserve.dev/cache-key"]; ok {
		l[platform.SnapshotGroupLabel] = "m." + k
	}
	u.SetLabels(l)
}

// recordedObjectOrList reads one `kubectl get -o json` object, or a list of them.
func recordedObjectOrList(t *testing.T, path string) []unstructured.Unstructured {
	t.Helper()
	if items := recordedObjects(t, path); len(items) > 0 {
		return items
	}
	var u unstructured.Unstructured
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := u.UnmarshalJSON(b); err != nil {
		t.Fatal(err)
	}
	return []unstructured.Unstructured{u}
}

// snapServing is a Serving of pods (one ReplicaSet, the pods' own, at revision 1) with the model's
// snapshots on, the given PodSnapshots and the floor. The Deployment asks for len(pods) and has observed
// its generation; its status counts the Ready pods.
func snapServing(floor int32, snaps []unstructured.Unstructured, events []unstructured.Unstructured, pods ...unstructured.Unstructured) kube.Serving {
	hash := pods[0].GetLabels()["pod-template-hash"]
	rsName := pods[0].GetOwnerReferences()[0].Name
	template := map[string]any{"metadata": map[string]any{"labels": map[string]any{"podserve.dev/model": "m"}}}
	ready := int64(0)
	for i := range pods {
		if kube.PodReady(pods[i]) {
			ready++
		}
	}
	n := int64(len(pods))
	dep := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "m", "namespace": "podserve", "generation": int64(1)},
		"spec":     map[string]any{"replicas": n, "template": template},
		"status": map[string]any{"observedGeneration": int64(1), "replicas": n, "updatedReplicas": n,
			"readyReplicas": ready},
	}}
	rs := unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "ReplicaSet",
		"metadata": map[string]any{"name": rsName, "namespace": "podserve",
			"labels":      map[string]any{"pod-template-hash": hash},
			"annotations": map[string]any{"deployment.kubernetes.io/revision": "1"}},
		"spec": map[string]any{"template": template},
	}}
	return kube.Serving{Deployment: dep, ReplicaSets: []unstructured.Unstructured{rs}, Pods: pods, Events: events,
		Floor: floor, Snapshots: true, PodSnapshots: snaps}
}

// latest is the time of the latest event, the moment a fixture was recorded about.
func latest(events []unstructured.Unstructured) time.Time {
	var at time.Time
	for _, e := range events {
		for _, k := range []string{"lastTimestamp", "firstTimestamp", "eventTime"} {
			if s, _, _ := unstructured.NestedString(e.Object, k); s != "" {
				if v, err := time.Parse(time.RFC3339, s); err == nil && v.After(at) {
					at = v
				}
			}
		}
	}
	return at
}

func TestDiagnoseFrozenPod(t *testing.T) {
	f := loadSnapFixture(t, "mid-snapshot")
	now := latest(f.events).Add(5 * time.Second)
	for _, floor := range []int32{0, 1} {
		d := kube.Diagnose(snapServing(floor, f.snaps, f.events, f.pod), now)
		if d.Stage != kube.StageSnapshot || d.Ready || d.Failed {
			t.Errorf("floor %d: stage %s, ready %v, failed %v; want snapshot, not ready, not failed", floor, d.Stage, d.Ready, d.Failed)
		}
		if strings.Join(d.Frozen, ",") != f.pod.GetName() || len(d.Refused) != 0 || d.Engine != "" {
			t.Errorf("floor %d: Frozen %v, Refused %v, Engine %q; want [%s], none, none", floor, d.Frozen, d.Refused, d.Engine, f.pod.GetName())
		}
		if d.Reason != "" {
			t.Errorf("floor %d: reason %s: %s; want none", floor, d.Reason, d.Message)
		}
	}
}

// Started and not Ready alone isn't frozen (K38, amended): without snapshots, with no PodSnapshot read,
// with the pod's PodSnapshot done or another pod's, the pod is at loading, as in v0.3.
func TestDiagnoseNotFrozen(t *testing.T) {
	f := loadSnapFixture(t, "mid-snapshot")
	now := latest(f.events).Add(5 * time.Second)
	done := loadSnapFixture(t, "cold-saved").snaps
	other := []unstructured.Unstructured{*f.snaps[0].DeepCopy()}
	other[0].SetAnnotations(map[string]string{kube.AnnotationOriginPod: "another-pod"})
	cases := map[string]kube.Serving{
		"snapshots off":             func() kube.Serving { s := snapServing(1, f.snaps, f.events, f.pod); s.Snapshots = false; return s }(),
		"no PodSnapshot read":       snapServing(1, nil, f.events, f.pod),
		"its PodSnapshot is saved":  snapServing(1, done, f.events, f.pod),
		"another pod's PodSnapshot": snapServing(1, other, f.events, f.pod),
	}
	for name, s := range cases {
		d := kube.Diagnose(s, now)
		if d.Stage != kube.StageLoading || d.Ready || d.Failed || len(d.Frozen) != 0 {
			t.Errorf("%s: stage %s, ready %v, failed %v, Frozen %v; want loading, none frozen", name, d.Stage, d.Ready, d.Failed, d.Frozen)
		}
	}
}

func TestDiagnoseEngine(t *testing.T) {
	cold := loadSnapFixture(t, "cold-saved")
	restored := loadSnapFixture(t, "restored")
	now := latest(restored.events).Add(5 * time.Second)
	events := append(append([]unstructured.Unstructured{}, cold.events...), restored.events...)
	cases := []struct {
		name  string
		s     kube.Serving
		ready bool
		want  kube.Engine
	}{
		{"the saved pod, floor 1", snapServing(1, cold.snaps, cold.events, cold.pod), true, kube.EngineCold},
		{"the saved pod, no floor", snapServing(0, cold.snaps, cold.events, cold.pod), true, kube.EngineCold},
		{"a restored pod, floor 1", snapServing(1, restored.snaps, restored.events, restored.pod), true, kube.EngineRestored},
		{"a restored pod, no floor", snapServing(0, restored.snaps, restored.events, restored.pod), true, kube.EngineRestored},
		// Every Ready pod of the floor must be restored: one cold pod makes the start cold.
		{"restored and cold, floor 2", snapServing(2, restored.snaps, events, restored.pod, cold.pod), true, kube.EngineCold},
		{"restored and cold, no floor", snapServing(0, restored.snaps, events, restored.pod, cold.pod), true, kube.EngineCold},
		// Above the floor doesn't count: the floor's one Ready pod is the first Ready one in the API's order.
		{"restored, then cold above a floor of 1", snapServing(1, restored.snaps, events, restored.pod, cold.pod), true, kube.EngineRestored},
		// A failed save says nothing of how the pod began: it began cold.
		{"a failed save", func() kube.Serving {
			f := loadSnapFixture(t, "snapshot-refused")
			return snapServing(1, f.snaps, f.events, f.pod)
		}(), true, kube.EngineCold},
	}
	for _, c := range cases {
		d := kube.Diagnose(c.s, now)
		if d.Ready != c.ready || d.Engine != c.want {
			t.Errorf("%s: ready %v, engine %q; want %v, %q", c.name, d.Ready, d.Engine, c.ready, c.want)
		}
		if len(d.Frozen) != 0 || len(d.Refused) != 0 {
			t.Errorf("%s: Frozen %v, Refused %v; want none", c.name, d.Frozen, d.Refused)
		}
	}
	// Without snapshots there is no engine: the operator records cold itself.
	s := snapServing(1, restored.snaps, restored.events, restored.pod)
	s.Snapshots = false
	if d := kube.Diagnose(s, now); !d.Ready || d.Engine != "" {
		t.Errorf("snapshots off: ready %v, engine %q; want ready, none", d.Ready, d.Engine)
	}
}

// eventsOf keeps the events with a reason (and, when typ isn't "", of that type).
func eventsOf(events []unstructured.Unstructured, reason, typ string) []unstructured.Unstructured {
	var out []unstructured.Unstructured
	for _, e := range events {
		r, _, _ := unstructured.NestedString(e.Object, "reason")
		ty, _, _ := unstructured.NestedString(e.Object, "type")
		if r == reason && (typ == "" || ty == typ) {
			out = append(out, e)
		}
	}
	return out
}

func eventTime(t *testing.T, e unstructured.Unstructured) time.Time {
	t.Helper()
	s, _, _ := unstructured.NestedString(e.Object, "firstTimestamp")
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func eventMessage(e unstructured.Unstructured) string {
	m, _, _ := unstructured.NestedString(e.Object, "message")
	return kube.Cut(strings.Join(strings.Fields(m), " "), kube.MaxRefusedMessage)
}

// earliest is the event of the list with the earliest firstTimestamp.
func earliest(t *testing.T, events []unstructured.Unstructured) unstructured.Unstructured {
	t.Helper()
	best := events[0]
	for _, e := range events[1:] {
		if eventTime(t, e).Before(eventTime(t, best)) {
			best = e
		}
	}
	return best
}

func TestDiagnoseRefusedRestore(t *testing.T) {
	f := loadSnapFixture(t, "restore-refused")
	now := latest(f.events).Add(5 * time.Second)
	warnings := eventsOf(f.events, kube.EventPodSnapshotting, "Warning")
	failed := eventsOf(f.events, "Failed", "")
	if len(warnings) != 1 || len(failed) < 2 {
		t.Fatalf("the fixture has %d warnings and %d Failed events; want 1 and 2 or more", len(warnings), len(failed))
	}
	first := earliest(t, failed)
	for _, floor := range []int32{0, 1} {
		d := kube.Diagnose(snapServing(floor, f.snaps, f.events, f.pod), now)
		// The early catch would make it a CrashLoopBackOff (3 restarts, exit 128, BackOff events); with
		// snapshots on, a StartError is no failure (K6).
		if d.Failed || d.Ready {
			t.Fatalf("floor %d: failed %v (%s: %s), ready %v; want neither", floor, d.Failed, d.Reason, d.Message, d.Ready)
		}
		if d.Reason != kube.ReasonRestoreRefused || d.Pod != f.pod.GetName() || d.Message != eventMessage(warnings[0]) {
			t.Errorf("floor %d: reason %s, pod %s, message %q; want %s, %s, the warning's", floor, d.Reason, d.Pod, d.Message,
				kube.ReasonRestoreRefused, f.pod.GetName())
		}
		if len(d.Refused) != 1 {
			t.Fatalf("floor %d: Refused %v, want one", floor, d.Refused)
		}
		r := d.Refused[0]
		if r.Pod != f.pod.GetName() || !r.Since.Equal(eventTime(t, first)) || !r.WarnedAt.Equal(eventTime(t, warnings[0])) || r.Message != eventMessage(warnings[0]) {
			t.Errorf("floor %d: %+v; want since %s, warned %s, the warning's message", floor, r, eventTime(t, first), eventTime(t, warnings[0]))
		}
		if len(d.Frozen) != 0 || d.Engine != "" {
			t.Errorf("floor %d: Frozen %v, Engine %q; want none", floor, d.Frozen, d.Engine)
		}
	}

	// Without snapshots it is v0.3's: the early catch's CrashLoopBackOff, a failure.
	s := snapServing(1, f.snaps, f.events, f.pod)
	s.Snapshots = false
	if d := kube.Diagnose(s, now); !d.Failed || d.Reason != kube.ReasonCrashLoop || d.Last == nil || d.Last.Reason != kube.TerminationStartError {
		t.Errorf("snapshots off: failed %v, reason %s, last %+v; want the CrashLoopBackOff with StartError", d.Failed, d.Reason, d.Last)
	}

	// Waiting with CrashLoopBackOff, as GKE shows at the third back-off: still no failure with snapshots.
	looping := f.pod.DeepCopy()
	setWaiting(t, looping, "CrashLoopBackOff")
	if d := kube.Diagnose(snapServing(1, f.snaps, f.events, *looping), now); d.Failed || len(d.Refused) != 1 {
		t.Errorf("CrashLoopBackOff with StartError: failed %v, Refused %v; want not failed, one refused", d.Failed, d.Refused)
	}

	// Without GKE's warning, the StartError alone, with a ready PodSnapshot of the pod's group (the
	// fixture's: there was something to restore): refused, with the first Failed event's message.
	var noWarning []unstructured.Unstructured
	for _, e := range f.events {
		if r, _, _ := unstructured.NestedString(e.Object, "reason"); r != kube.EventPodSnapshotting {
			noWarning = append(noWarning, e)
		}
	}
	if len(f.snaps) != 1 || !kube.SnapshotReady(&f.snaps[0]) {
		t.Fatalf("the fixture's PodSnapshot isn't the one ready save of the group")
	}
	d := kube.Diagnose(snapServing(1, f.snaps, noWarning, f.pod), now)
	if d.Failed || len(d.Refused) != 1 || !d.Refused[0].WarnedAt.IsZero() || d.Refused[0].Message != eventMessage(first) ||
		d.Message != eventMessage(first) {
		t.Errorf("no warning: failed %v, Refused %+v, message %q; want refused since the first Failed event, with its message", d.Failed, d.Refused, d.Message)
	}

	// The StartError with nothing to restore is a start failure, as in v0.3 (the T20 review's M2): no
	// PodSnapshot read, the group's save not ready, or only another group's.
	saving := []unstructured.Unstructured{*loadSnapFixture(t, "mid-snapshot").snaps[0].DeepCopy()}
	saving[0].SetLabels(f.snaps[0].GetLabels())
	otherGroup := []unstructured.Unstructured{*f.snaps[0].DeepCopy()}
	otherGroup[0].SetLabels(map[string]string{platform.SnapshotGroupLabel: "m.another-key"})
	for name, snaps := range map[string][]unstructured.Unstructured{
		"no PodSnapshot": nil, "the group's save not ready": saving, "another group's save": otherGroup,
	} {
		d := kube.Diagnose(snapServing(1, snaps, noWarning, f.pod), now)
		if !d.Failed || d.Reason != kube.ReasonCrashLoop || d.Last == nil || d.Last.Reason != kube.TerminationStartError || len(d.Refused) != 0 {
			t.Errorf("%s, no warning: failed %v, reason %s, last %+v, Refused %v; want v0.3's CrashLoopBackOff with StartError, none refused",
				name, d.Failed, d.Reason, d.Last, d.Refused)
		}
	}
	// GKE's warning makes it a refused restore whatever the PodSnapshots say.
	if d := kube.Diagnose(snapServing(1, nil, f.events, f.pod), now); d.Failed || len(d.Refused) != 1 {
		t.Errorf("the warning, no PodSnapshot: failed %v, Refused %v; want refused", d.Failed, d.Refused)
	}

	// An image pull's failures before the first Pulled event don't start the clock (the T20 review's m2).
	pulled := earliest(t, eventsOf(f.events, "Pulled", ""))
	pullFailed := unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Event", "metadata": map[string]any{"name": "pull-failed", "namespace": "podserve"},
		"involvedObject": map[string]any{"kind": "Pod", "namespace": "podserve", "name": f.pod.GetName()},
		"reason":         "Failed", "type": "Warning", "message": "Failed to pull image: rpc error: code = Unavailable",
		"firstTimestamp": eventTime(t, pulled).Add(-40 * time.Second).UTC().Format(time.RFC3339),
		"lastTimestamp":  eventTime(t, pulled).Add(-40 * time.Second).UTC().Format(time.RFC3339),
	}}
	withPull := append([]unstructured.Unstructured{pullFailed}, f.events...)
	if d := kube.Diagnose(snapServing(1, f.snaps, withPull, f.pod), now); len(d.Refused) != 1 || !d.Refused[0].Since.Equal(eventTime(t, first)) {
		t.Errorf("an image pull's failure first: Refused %+v; want since %s, the first Failed event after Pulled", d.Refused, eventTime(t, first))
	}

	// A pod that came up after such starts (T1's restore race) runs: no longer refused.
	healed := f.pod.DeepCopy()
	setRunning(t, healed)
	if d := kube.Diagnose(snapServing(1, f.snaps, f.events, *healed), now); d.Failed || len(d.Refused) != 0 || d.Reason == kube.ReasonRestoreRefused {
		t.Errorf("healed: failed %v, Refused %v, reason %s; want none", d.Failed, d.Refused, d.Reason)
	}
}

// A pod being restored has GKE's Normal GKEPodSnapshotting event and a container not yet running: that
// is no refusal.
func TestDiagnoseRestoringIsNotRefused(t *testing.T) {
	f := loadSnapFixture(t, "restored")
	now := latest(f.events)
	p := f.pod.DeepCopy()
	setWaiting(t, p, "ContainerCreating")
	if err := unstructured.SetNestedSlice(p.Object, []any{
		map[string]any{"type": "PodScheduled", "status": "True"},
		map[string]any{"type": "Ready", "status": "False"},
	}, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	if len(eventsOf(f.events, kube.EventPodSnapshotting, "Normal")) == 0 {
		t.Fatal("the fixture has no Normal GKEPodSnapshotting event")
	}
	d := kube.Diagnose(snapServing(1, f.snaps, f.events, *p), now)
	if d.Failed || d.Ready || len(d.Refused) != 0 || len(d.Frozen) != 0 || d.Reason == kube.ReasonRestoreRefused {
		t.Errorf("restoring: failed %v, ready %v, Refused %v, Frozen %v, reason %s; want none of them", d.Failed, d.Ready, d.Refused, d.Frozen, d.Reason)
	}
}

// setWaiting makes the pod's vllm container wait with reason, not started and not ready; its last
// termination stays.
func setWaiting(t *testing.T, p *unstructured.Unstructured, reason string) {
	t.Helper()
	cs, _, _ := unstructured.NestedSlice(p.Object, "status", "containerStatuses")
	c := cs[0].(map[string]any)
	c["state"] = map[string]any{"waiting": map[string]any{"reason": reason}}
	c["started"], c["ready"] = false, false
	if err := unstructured.SetNestedSlice(p.Object, cs, "status", "containerStatuses"); err != nil {
		t.Fatal(err)
	}
}

// setRunning makes the pod's vllm container run, started and not yet ready; its last termination stays.
func setRunning(t *testing.T, p *unstructured.Unstructured) {
	t.Helper()
	cs, _, _ := unstructured.NestedSlice(p.Object, "status", "containerStatuses")
	c := cs[0].(map[string]any)
	c["state"] = map[string]any{"running": map[string]any{"startedAt": "2026-12-20T07:03:30Z"}}
	c["started"], c["ready"] = true, false
	if err := unstructured.SetNestedSlice(p.Object, cs, "status", "containerStatuses"); err != nil {
		t.Fatal(err)
	}
}
