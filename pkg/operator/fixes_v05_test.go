package operator_test

// Parked spine test (P07 T3) for T11: `git mv` it to pkg/operator/fixes_v05_test.go, unchanged. A given-up snapshot's
// pod is deleted by whichever process finds it, a revision's weights keep their size through later fetches, and the
// metrics page shows the snapshot stage (docs/design/operator.md "Pod snapshots", "ModelCache", "The metrics page").

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

// failPodDeletes makes every pod delete fail while *on.
func (h *harness) failPodDeletes(on *bool) {
	h.cluster.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if *on {
			return true, nil, errors.New("the API server is away")
		}
		return false, nil, nil
	})
}

// givenUpButThere is a model whose refused restore is given up while the pod's delete fails. The PodSnapshot that
// showed the refusal is deleted, and there is no warning event: nothing on the pod says it was refused.
func givenUpButThere(t *testing.T) (p *poolHarness, pod string, failing *bool) {
	t.Helper()
	on := true
	p = snapHarness(t, withTimeout("60m", nil))
	p.failPodDeletes(&on)
	p.pods(fakekube.StageLoading)
	p.addSnapshot("s1", p.group(), "the-saved-pod", "ready")
	pod = p.refusePod(0, p.clock.now, time.Time{})
	p.pass(operator.RestoreRefusedLimit)
	if it := p.snapshotItem(); it == nil || it.State != v1alpha1.CacheFailed || !strings.Contains(it.Message, pod) {
		t.Fatalf("not given up: %+v", it)
	}
	if p.hasSnapshot("s1") {
		t.Fatal("the PodSnapshot is still there")
	}
	p.cluster.ClearActions()
	return p, pod, &on
}

func TestARefusedPodsDeleteSurvivesARestart(t *testing.T) {
	p, pod, failing := givenUpButThere(t)
	p.newOperatorKeepingTheHub()
	p.pass(5 * time.Second)
	if got := p.snapDeletes("pods"); len(got) != 1 {
		t.Fatalf("the restarted operator's first pass asked for the deletes %v, want one of %s", got, pod)
	}
	*failing = false
	p.keepPods()
	p.pass(5 * time.Second)
	if p.deletionTimestamp(pod).IsZero() {
		t.Error("not deleted")
	}
	p.cluster.ClearActions()
	p.pass(5 * time.Second)
	if got := p.snapDeletes("pods"); len(got) != 0 {
		t.Errorf("a pod being deleted is deleted again: %v", got)
	}
}

// Without a restart the delete is tried again as before, and a pod that serves after all is left alone.
func TestAGivenUpPodThatServesIsKept(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			p, pod, failing := givenUpButThere(t)
			*failing = false
			if restart {
				p.newOperatorKeepingTheHub()
			}
			u, err := p.cluster.Get(kube.Pods, ns, pod)
			if err != nil {
				t.Fatal(err)
			}
			_ = unstructured.SetNestedField(u.Object, map[string]any{"phase": "Running", "podIP": "10.0.1.9",
				"conditions": []any{map[string]any{"type": "PodScheduled", "status": "True"}, map[string]any{"type": "Ready", "status": "True"}},
				"containerStatuses": []any{map[string]any{"name": "vllm", "ready": true, "started": true, "restartCount": int64(3),
					"state": map[string]any{"running": map[string]any{"startedAt": p.clock.now.UTC().Format(time.RFC3339)}}}}}, "status")
			if err := p.cluster.Tracker().Update(kube.Pods, u, ns); err != nil {
				t.Fatal(err)
			}
			p.pass(5 * time.Second)
			if got := p.snapDeletes("pods"); len(got) != 0 {
				t.Errorf("a Ready pod was deleted: %v", got)
			}
		})
	}
}

// Only a refused restore's and a stuck save's message names a pod to delete: a failed save's pod serves on, whatever
// GKE's text says, and so does a pod with another name.
func TestWhichGivenUpPodIsDeleted(t *testing.T) {
	for _, c := range []struct {
		name, message string // %s is the pod
		deleted       bool
	}{
		{"refused", fmt.Sprintf(operator.GaveUpRefused, "%s", "it doesn't match"), true},
		{"stuck", fmt.Sprintf(operator.GaveUpStuck, "%s", operator.SnapshotLimit), true},
		{"a failed save", fmt.Sprintf(operator.GaveUpFailed, "the save of pod %s didn't end"), false},
		{"a start that ended", operator.GaveUpStartEnded, false},
		{"another pod", fmt.Sprintf(operator.GaveUpRefused, "%s0", "it doesn't match"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := snapHarness(t, withTimeout("60m", nil))
			p.pods(fakekube.StageLoading)
			p.pass(5 * time.Second)
			pod := p.podNames()[0]
			mc := p.modelCache()
			e := mc.Status.FindEntry(p.status(qwen).CacheKey)
			if e == nil {
				t.Fatal("no entry")
			}
			e.Snapshot = &v1alpha1.CachedItem{State: v1alpha1.CacheFailed, Message: strings.Replace(c.message, "%s", pod, 1), UpdatedAt: metav1.NewTime(p.clock.now)}
			if _, err := p.r.Kube.UpdateModelCacheStatus(t.Context(), mc); err != nil {
				t.Fatal(err)
			}
			p.newOperatorKeepingTheHub()
			p.cluster.ClearActions()
			p.pass(5 * time.Second)
			if got := len(p.snapDeletes("pods")) == 1; got != c.deleted {
				t.Errorf("deletes %v; want the pod deleted: %v", p.snapDeletes("pods"), c.deleted)
			}
		})
	}
}

// A second model of the same revision fetches again once the first one's Job has expired: its Job finds the files
// there, and the size the first one measured stays, all the way through.
func TestTheWeightsSizeSurvivesASecondModel(t *testing.T) {
	const second = "qwen-again"
	job := platform.FetchJobName("Qwen/Qwen3-8B", sha8)
	p := newPoolHarness(t)
	p.toFetching()
	if err := p.cluster.CompleteJobWithMessage(ns, job, copiedDone); err != nil {
		t.Fatal(err)
	}
	p.pass(5 * time.Second)
	want := p.weights().Bytes
	if want != 16400000000 {
		t.Fatalf("the first fetch: %+v", p.weights())
	}
	if err := p.r.Kube.DeleteFetchJob(t.Context(), job); err != nil { // expired, its pod with it
		t.Fatal(err)
	}
	p.apply(second, qwenSource, nil)
	for i := 0; i < 4; i++ {
		p.reconcile(second)
	}
	if w := p.weights(); w.State != v1alpha1.CachePending || w.Bytes != want {
		t.Errorf("while the second fetch runs: %+v; want pending, %d bytes", w, want)
	}
	if err := p.cluster.CompleteJobWithMessage(ns, job, `{"event":"cached"}`); err != nil {
		t.Fatal(err)
	}
	p.reconcile(second)
	if w := p.weights(); w.State != v1alpha1.CachePresent || w.Bytes != want {
		t.Errorf("after it: %+v; want present, %d bytes", w, want)
	}
}

func TestTheWeightsSizeThroughAFailedAndASilentFetch(t *testing.T) {
	for name, end := range map[string]string{
		"failed":                   `{"event":"error","code":"NO_SAFETENSORS"}`,
		"copied, but no size said": `{"event":"done"}`,
	} {
		t.Run(name, func(t *testing.T) {
			p := newPoolHarness(t)
			p.toFetching()
			mc := p.modelCache()
			mc.Status.Weights = &v1alpha1.CachedWeights{State: v1alpha1.CachePending, Bytes: 99}
			if _, err := p.r.Kube.UpdateModelCacheStatus(t.Context(), mc); err != nil {
				t.Fatal(err)
			}
			job, finish := platform.FetchJobName("Qwen/Qwen3-8B", sha8), p.cluster.CompleteJobWithMessage
			if name == "failed" {
				finish = p.cluster.FailJob
			}
			if err := finish(ns, job, end); err != nil {
				t.Fatal(err)
			}
			p.pass(5 * time.Second)
			if w := p.weights(); w.Bytes != 99 || w.State == v1alpha1.CachePending {
				t.Errorf("weights %+v; want the end's state and 99 bytes", w)
			}
		})
	}
}

// The stages are shown in the order a start goes through them, the snapshot's save between loading and route.
func TestTheMetricsPageShowsTheSnapshotStage(t *testing.T) {
	m := operator.NewMetrics()
	at := metav1.NewTime(t0)
	n := func(s int64) *int64 { return &s }
	m.Seen("m", &v1alpha1.LastStart{Kind: v1alpha1.StartDeploy, StartedAt: at, ReadyAt: &at, Stages: []v1alpha1.StartStage{
		{Stage: v1alpha1.StageLoading, StartedAt: at, Seconds: n(200)},
		{Stage: v1alpha1.StageSnapshot, StartedAt: at, Seconds: n(46)},
		{Stage: v1alpha1.StageRoute, StartedAt: at, Seconds: n(15)},
	}})
	var got []string
	for _, line := range strings.Split(page(t, m), "\n") {
		if strings.HasPrefix(line, platform.MetricStartStageSeconds+"{") {
			got = append(got, line[strings.Index(line, `stage="`):])
		}
	}
	if want := `stage="loading"} 200, stage="snapshot"} 46, stage="route"} 15`; strings.Join(got, ", ") != want {
		t.Errorf("got %s\nwant %s", strings.Join(got, ", "), want)
	}
}
