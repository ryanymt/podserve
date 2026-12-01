package kube_test

// Parked spine test (P03 T10) for P03 T11: `git mv` it to pkg/kube/classify_recorded_test.go,
// unchanged. kube.Diagnose (D-025, D-026, D-036, and P03 D15's earlier crash-loop catch) on the
// states recorded live on GKE Autopilot in P02 T0 (testdata/kube/failures/<state>/). The contract
// is docs/design/cli.md, deploy "Which reason counts": a container of the newest template restarted
// twice or more, with a non-zero last exit and a BackOff event about its pod, fails the deploy as
// CrashLoopBackOff, with the latest BackOff event's message (whitespace collapsed) and the last
// termination, even while the container runs between crashes.

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/kube"
)

const backOffBetween = "Back-off restarting failed container vllm in pod qwen3-8b-745f4d9766-rtxmk_podserve(5d12aaf2-77a3-47c5-8aec-6845ee7f3f38)"

func TestDiagnoseRecordedStates(t *testing.T) {
	for state, want := range map[string]kube.Diagnosis{
		// a pod waiting for its node while Autopilot adds one; FailedScheduling is never reported
		"scaleup": {Stage: kube.StageNode, Reason: kube.ReasonScaleUp, Message: "Autopilot is adding a node",
			Pod: "qwen3-8b-68496b54d4-f2wt9"},
		"pulling": {Stage: kube.StageImage},
		"loading": {Stage: kube.StageLoading},
		// the spot node went away while vLLM loaded; the ReplicaSet's new pod waits for a node
		"reclaimed": {Stage: kube.StageNode, Reason: kube.ReasonReclaimed,
			Message: "Pod was terminated in response to imminent node shutdown.", Pod: "qwen3-8b-68496b54d4-f2wt9"},
		// a FailedScaleUp that arrived after the pod was scheduled: stale, not reported
		"stale-scaleup": {Stage: kube.StageLoading},
		"ready":         {Stage: kube.StageReady, Ready: true},
		"crashloop": {Stage: kube.StageLoading, Failed: true, Reason: kube.ReasonCrashLoop,
			Message: "back-off 20s restarting failed container=vllm pod=qwen3-8b-745f4d9766-rtxmk_podserve(5d12aaf2-77a3-47c5-8aec-6845ee7f3f38)",
			Pod:     "qwen3-8b-745f4d9766-rtxmk", Last: &kube.Termination{Reason: "Error", ExitCode: 2}},
		// between two crashes the container runs, restarted twice with exit 2 and BackOff events:
		// D15's earlier catch fails it now, not at the third back-off
		"crashloop-between": {Stage: kube.StageLoading, Failed: true, Reason: kube.ReasonCrashLoop,
			Message: backOffBetween, Pod: "qwen3-8b-745f4d9766-rtxmk", Last: &kube.Termination{Reason: "Error", ExitCode: 2}},
		// a missing image, 17 s after the first failed pull: still within ImagePullGrace
		"imagepull-early": {Stage: kube.StageImage, Reason: kube.ReasonPullRetry, Message: pullNotFound,
			Pod: "qwen3-8b-66c4d696c8-twg5q"},
		// the same, 2 min 7 s after the first failed pull
		"imagepull": {Stage: kube.StageImage, Failed: true, Reason: kube.ReasonImagePull, Message: pullNotFound,
			Pod: "qwen3-8b-66c4d696c8-twg5q"},
		"invalidimage": {Stage: kube.StageImage, Failed: true, Reason: kube.ReasonInvalidImage, Message: invalidImage,
			Pod: "qwen3-8b-65694ffb7f-x24mz"},
	} {
		s, now := recordedServing(t, state)
		if got := kube.Diagnose(s, now); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", state, got, want)
		}
	}
}

// The earlier catch needs all three: two restarts or more, a non-zero last exit, and a BackOff
// event about the pod. Each case takes the recorded crashloop-between state and removes one.
func TestDiagnoseEarlierCrashLoopNeedsAllThree(t *testing.T) {
	setStatus := func(s *kube.Serving, path []string, v any) {
		t.Helper()
		for i := range s.Pods {
			cs, _, _ := unstructured.NestedSlice(s.Pods[i].Object, "status", "containerStatuses")
			for j := range cs {
				m := cs[j].(map[string]any)
				if err := unstructured.SetNestedField(m, v, path...); err != nil {
					t.Fatal(err)
				}
			}
			if err := unstructured.SetNestedSlice(s.Pods[i].Object, cs, "status", "containerStatuses"); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, change := range map[string]func(s *kube.Serving){
		"one restart": func(s *kube.Serving) { setStatus(s, []string{"restartCount"}, int64(1)) },
		"last exit 0": func(s *kube.Serving) { setStatus(s, []string{"lastState", "terminated", "exitCode"}, int64(0)) },
		"no BackOff event": func(s *kube.Serving) {
			kept := s.Events[:0]
			for _, e := range s.Events {
				if e.Object["reason"] != "BackOff" {
					kept = append(kept, e)
				}
			}
			s.Events = kept
		},
	} {
		s, now := recordedServing(t, "crashloop-between")
		change(&s)
		if got := kube.Diagnose(s, now); got.Failed || got.Stage != kube.StageLoading {
			t.Errorf("%s: want loading, not failed; got %+v", name, got)
		}
	}
}
