package kube_test

// Parked spine test (P05 T2) for T7: `git mv` it to pkg/kube/floor_test.go, unchanged.
// kube.Diagnose with Serving.Floor set (P05 D16; docs/design/operator.md "Ready with a floor"): the
// model is Ready with its floor of Ready pods of the newest template, whatever the pods above the
// floor do. The pods come from the states recorded live in P02 T0. Floor 0 keeps D-036's rule, which
// classify_test.go and classify_recorded_test.go pin.

import (
	"fmt"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/kube"
)

// The pod states a test asks for, each a pod recorded live.
const (
	podReady   = "ready"     // serving
	podLoading = "loading"   // running, not yet Ready
	podPulling = "pulling"   // its image is being pulled
	podNoNode  = "quota"     // Pending, with a NotTriggerScaleUp event
	podCrash   = "crashloop" // CrashLoopBackOff
)

// scaled is a Serving whose Deployment asks for `desired` pods and has the given ones, all of the
// newest template, with the Deployment's status counting them as its controller does.
func scaled(t *testing.T, floor int32, desired int64, states ...string) (kube.Serving, time.Time) {
	t.Helper()
	s, _ := recordedServing(t, podReady)
	hash := s.Pods[0].GetLabels()["pod-template-hash"]
	s.Pods, s.Events, s.Floor = nil, nil, floor
	now := time.Date(2026, 11, 19, 4, 31, 43, 0, time.UTC) // the latest of the recordings

	ready := int64(0)
	for i, state := range states {
		from, _ := recordedServing(t, state)
		p := from.Pods[0].DeepCopy()
		old := p.GetName()
		p.SetName(fmt.Sprintf("qwen3-8b-%s-%d", hash, i))
		labels := p.GetLabels()
		labels["pod-template-hash"] = hash
		p.SetLabels(labels)
		s.Pods = append(s.Pods, *p)
		for _, e := range from.Events {
			if about, _, _ := unstructured.NestedString(e.Object, "involvedObject", "name"); about == old {
				e := e.DeepCopy()
				_ = unstructured.SetNestedField(e.Object, p.GetName(), "involvedObject", "name")
				s.Events = append(s.Events, *e)
			}
		}
		if state == podReady {
			ready++
		}
	}
	n := int64(len(states))
	_ = unstructured.SetNestedField(s.Deployment.Object, desired, "spec", "replicas")
	_ = unstructured.SetNestedMap(s.Deployment.Object, map[string]any{
		"observedGeneration": s.Deployment.GetGeneration(), "replicas": n, "updatedReplicas": n, "readyReplicas": ready,
	}, "status")
	return s, now
}

func TestDiagnoseReadyWithAFloor(t *testing.T) {
	for name, c := range map[string]struct {
		floor   int32
		desired int64
		pods    []string
		ready   bool
		stage   kube.Stage
		failed  bool
		reason  kube.Reason
	}{
		"one Ready pod, floor 1":                          {1, 1, []string{podReady}, true, kube.StageReady, false, ""},
		"a scale-out: 3 asked for, 1 Ready":               {1, 3, []string{podReady, podLoading, podPulling}, true, kube.StageReady, false, ""},
		"a scale-out whose pods don't exist yet":          {1, 3, []string{podReady}, true, kube.StageReady, false, ""},
		"more than the floor are Ready":                   {1, 3, []string{podReady, podReady, podReady}, true, kube.StageReady, false, ""},
		"an extra pod without a node gives the reason":    {1, 2, []string{podReady, podNoNode}, true, kube.StageReady, false, kube.ReasonNoScaleUp},
		"an extra pod that crash-loops gives the reason":  {1, 2, []string{podReady, podCrash}, true, kube.StageReady, false, kube.ReasonCrashLoop},
		"the same, in the other order":                    {1, 2, []string{podCrash, podReady}, true, kube.StageReady, false, kube.ReasonCrashLoop},
		"below the floor: 1 of 2":                         {2, 2, []string{podReady, podLoading}, false, kube.StageLoading, false, ""},
		"below the floor: the second isn't asked for yet": {2, 1, []string{podReady}, false, kube.StageNode, false, ""},
		"none Ready: the furthest pod counts":             {1, 3, []string{podNoNode, podLoading, podPulling}, false, kube.StageLoading, false, ""},
		"none Ready: an extra pod's crash loop waits":     {1, 2, []string{podCrash, podLoading}, false, kube.StageLoading, false, ""},
		"floor 2: a crash loop is in the floor":           {2, 3, []string{podReady, podCrash}, false, kube.StageLoading, true, kube.ReasonCrashLoop},
		"floor 2: two others can still make it":           {2, 3, []string{podCrash, podLoading, podReady}, false, kube.StageLoading, false, ""},
		"every pod crash-loops":                           {1, 2, []string{podCrash, podCrash}, false, kube.StageLoading, true, kube.ReasonCrashLoop},
		"the floor's pod has no node":                     {1, 1, []string{podNoNode}, false, kube.StageNode, false, kube.ReasonNoScaleUp},
		"no pods yet":                                     {1, 1, nil, false, kube.StageNode, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s, now := scaled(t, c.floor, c.desired, c.pods...)
			got := kube.Diagnose(s, now)
			if got.Ready != c.ready || got.Stage != c.stage || got.Failed != c.failed || got.Reason != c.reason {
				t.Errorf("got ready %v stage %s failed %v reason %q; want ready %v stage %s failed %v reason %q",
					got.Ready, got.Stage, got.Failed, got.Reason, c.ready, c.stage, c.failed, c.reason)
			}
		})
	}
}

// A scale changes the Deployment's generation and not its pod template. Until its controller has caught up,
// observedGeneration is behind, and the operator's pass often sees it so: the update that scaled the Deployment
// is also what starts the pass. A serving model stays Ready then.
func TestDiagnoseAScaleAloneKeepsTheModelReady(t *testing.T) {
	for name, c := range map[string]struct {
		floor   int32
		desired int64
		pods    []string
		ready   bool
		stage   kube.Stage
	}{
		"scaled out, 1 to 3":                  {1, 3, []string{podReady}, true, kube.StageReady},
		"scaled in, 3 to 1":                   {1, 1, []string{podReady, podReady, podReady}, true, kube.StageReady},
		"scaled out from a floor of 2":        {2, 3, []string{podReady, podReady}, true, kube.StageReady},
		"nothing Ready yet":                   {1, 3, []string{podLoading}, false, kube.StageLoading},
		"scaled to 0, its pod not yet told":   {1, 0, []string{podReady}, false, kube.StageNode},
		"scaled below the floor, pods linger": {2, 1, []string{podReady, podReady}, false, kube.StageNode},
	} {
		t.Run(name, func(t *testing.T) {
			s, now := scaled(t, c.floor, c.desired, c.pods...)
			s.Deployment.SetGeneration(s.Deployment.GetGeneration() + 1) // the status still has the one before
			if got := kube.Diagnose(s, now); got.Ready != c.ready || got.Stage != c.stage || got.Failed {
				t.Errorf("got %+v, want ready %v stage %s", got, c.ready, c.stage)
			}
		})
	}
}

// newTemplate gives the Deployment another pod template, as a changed spec or a restart does.
func newTemplate(t *testing.T, s *kube.Serving) {
	t.Helper()
	if err := unstructured.SetNestedField(s.Deployment.Object, "2026-11-19T04:31:00Z",
		"spec", "template", "metadata", "annotations", "podserve.dev/restarted-at"); err != nil {
		t.Fatal(err)
	}
	s.Deployment.SetGeneration(s.Deployment.GetGeneration() + 1)
}

// D-036's other half stays: pods of an older template, or on their way out, are never part of the floor. A new
// template has no Ready pod until its own ReplicaSet has one.
func TestDiagnoseAFloorCountsOnlyTheNewestPods(t *testing.T) {
	s, now := scaled(t, 1, 1, podReady)
	newTemplate(t, &s)
	if got := kube.Diagnose(s, now); got.Ready || got.Stage != kube.StageNode {
		t.Errorf("a new template its controller hasn't seen: got %+v, want not ready, stage node", got)
	}

	// With strategy Recreate the controller first scales the old ReplicaSet down and writes its status:
	// the new generation is observed, with no pod updated, before the new ReplicaSet exists. The old pod can
	// still be Ready then.
	status := s.Deployment.Object["status"].(map[string]any)
	status["observedGeneration"], status["updatedReplicas"] = s.Deployment.GetGeneration(), int64(0)
	if got := kube.Diagnose(s, now); got.Ready || got.Stage != kube.StageNode {
		t.Errorf("a new template without a ReplicaSet yet: got %+v, want not ready, stage node", got)
	}

	s, now = scaled(t, 1, 1, podReady)
	s.Deployment.SetGeneration(s.Deployment.GetGeneration() + 1)
	s.ReplicaSets = nil
	if got := kube.Diagnose(s, now); got.Ready || got.Stage != kube.StageNode {
		t.Errorf("an unobserved generation and no ReplicaSet to compare with: got %+v, want not ready, stage node", got)
	}

	s, now = scaled(t, 1, 1, podReady)
	gone := metav1.NewTime(now)
	s.Pods[0].SetDeletionTimestamp(&gone)
	if got := kube.Diagnose(s, now); got.Ready || got.Stage != kube.StageNode {
		t.Errorf("the only Ready pod is stopping: got %+v, want not ready, stage node", got)
	}

	s, now = scaled(t, 1, 1, podReady, podLoading)
	_ = unstructured.SetNestedField(s.Deployment.Object, int64(1), "status", "updatedReplicas")
	labels := s.Pods[0].GetLabels()
	labels["pod-template-hash"] = "0ldtemplate"
	s.Pods[0].SetLabels(labels)
	if got := kube.Diagnose(s, now); got.Ready || got.Stage != kube.StageLoading {
		t.Errorf("the only Ready pod is the old template's: got %+v, want not ready, stage loading", got)
	}
}

// A failed or refused scale-up's time and zones come with the reason (V5): the operator matches the autoscaler's
// log with them. Other reasons have neither.
func TestDiagnoseScaleUpEventTimeAndZones(t *testing.T) {
	at := time.Date(2026, 11, 19, 4, 31, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		reason, message string
		zones           []string
	}{
		"a failed scale-up names its zone": {"FailedScaleUp",
			"Node scale up in zones us-central1-a associated with this pod failed: GCE out of resources. Pod is at risk of not being scheduled.", []string{"us-central1-a"}},
		"it can name several": {"FailedScaleUp",
			"Node scale up in zones us-central1-b, us-central1-a associated with this pod failed: GCE out of resources. Pod is at risk of not being scheduled.", []string{"us-central1-b", "us-central1-a"}},
		"after many of them Kubernetes combines the events": {"FailedScaleUp",
			"(combined from similar events): Node scale up in zones us-central1-c associated with this pod failed: GCE out of resources. Pod is at risk of not being scheduled.", []string{"us-central1-c"}},
		"a message without a zone": {"FailedScaleUp", "Node scale up failed: GCE out of resources.", nil},
		"a refusal names none": {"NotTriggerScaleUp",
			"Pod didn't trigger scale-up: 4 node(s) didn't match Pod's node affinity/selector, 3 in backoff after failed scale-up", nil},
	} {
		t.Run(name, func(t *testing.T) {
			s, now := scaled(t, 1, 1, podNoNode)
			ev := s.Events[0].DeepCopy()
			ev.SetName("the-latest")
			ev.Object["reason"], ev.Object["message"] = c.reason, c.message
			ev.Object["lastTimestamp"] = at.Format(time.RFC3339)
			s.Events = []unstructured.Unstructured{*ev}
			got := kube.Diagnose(s, now)
			if string(got.Reason) != c.reason || !slices.Equal(got.Zones, c.zones) || !got.EventAt.Equal(at) {
				t.Errorf("got reason %q zones %q at %s; want %q, %q, %s", got.Reason, got.Zones, got.EventAt, c.reason, c.zones, at)
			}
		})
	}
	under, now := recordedServing(t, "scaleup") // a TriggeredScaleUp: nothing failed
	if got := kube.Diagnose(under, now); got.Reason != kube.ReasonScaleUp || got.Zones != nil || !got.EventAt.IsZero() {
		t.Errorf("a scale-up under way has no failure to match: got %+v", got)
	}
}
