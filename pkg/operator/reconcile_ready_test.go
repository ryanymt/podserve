package operator_test

// Parked spine test (P03 T10, found in T14's review) for P03 T14: `git mv` it to
// pkg/operator/reconcile_ready_test.go, unchanged. A model that has been Ready and loses its pods
// later (a spot reclaim, hours after its fetch Job expired) goes back to Deploying and waits: the
// start deadline stopped applying at attempt.readyAt, and the fetch step stopped at
// attempt.servingSince (docs/design/operator.md, steps 6 and 9, "The deadline"; D14). It uses the
// harness of reconcile_test.go.

import (
	"context"
	"testing"
	"time"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

func TestReconcileAReadyModelThatLosesItsPods(t *testing.T) {
	h := newHarness(t)
	h.toServing("qwen3-8b", "hf://Qwen/Qwen3-8B", func(ms *v1alpha1.ModelService) {
		ms.Annotations = map[string]string{v1alpha1.AnnotationStartTimeout: "10m"}
	})
	h.reconcile("qwen3-8b") // the fetch done at t0, the children applied
	_ = h.cluster.SetServingPods(ns, "qwen3-8b", fakekube.StageReady)
	_ = h.cluster.SetGatewayAddress(ns, platform.GatewayName, "10.10.0.5")
	h.prober.result = operator.ProbeResult{Reached: true, Status: 200}
	readyAt := t0.Add(5 * time.Minute)
	for i := 3; i >= 0; i-- { // four probes over 15 s (P05 D12)
		h.clock.now = readyAt.Add(-time.Duration(i) * 5 * time.Second)
		h.reconcile("qwen3-8b")
	}
	st := h.status("qwen3-8b")
	if st.Phase != v1alpha1.PhaseReady || st.Attempt.ReadyAt == nil || !st.Attempt.ReadyAt.Time.Equal(readyAt) {
		t.Fatalf("ready: phase %s, readyAt %v", st.Phase, st.Attempt.ReadyAt)
	}

	// Hours later: the fetch Job has expired (its 1-hour TTL), and the spot node is reclaimed.
	job := platform.FetchJobName("Qwen/Qwen3-8B", sha8)
	if err := h.r.Kube.DeleteFetchJob(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	h.clock.now = t0.Add(3 * time.Hour)
	if err := h.cluster.SetServingPods(ns, "qwen3-8b", fakekube.StageUnscheduled); err != nil {
		t.Fatal(err)
	}
	h.cluster.ClearActions()
	for i := 0; i < 3; i++ {
		h.reconcile("qwen3-8b")
		h.clock.now = h.clock.now.Add(10 * time.Minute)
	}
	st = h.status("qwen3-8b")
	if st.Phase != v1alpha1.PhaseDeploying || st.Stage != v1alpha1.StageNode || st.Failure != nil {
		t.Errorf("a reclaimed Ready model waits, past its start deadline: phase %s, stage %s, failure %+v", st.Phase, st.Stage, st.Failure)
	}
	for _, a := range h.cluster.Actions() {
		if a.GetResource().Resource == "jobs" && a.GetVerb() != "get" && a.GetVerb() != "list" {
			t.Errorf("a model whose fetch is done must not fetch again: %s jobs", a.GetVerb())
		}
	}
	if st.Fetch == nil || st.Fetch.Outcome != v1alpha1.FetchCopied {
		t.Errorf("the attempt's fetch outcome stays: %+v", st.Fetch)
	}

	// Its pods come back: Ready again through the probe, readyAt unchanged.
	_ = h.cluster.SetServingPods(ns, "qwen3-8b", fakekube.StageReady)
	for i := 0; i < 4; i++ {
		h.reconcile("qwen3-8b")
		h.clock.now = h.clock.now.Add(5 * time.Second)
	}
	st = h.status("qwen3-8b")
	if st.Phase != v1alpha1.PhaseReady || st.Stage != v1alpha1.StageReady || !st.Attempt.ReadyAt.Time.Equal(readyAt) {
		t.Errorf("back to Ready: phase %s, stage %s, readyAt %v (want %v)", st.Phase, st.Stage, st.Attempt.ReadyAt, readyAt)
	}
	h.checkRole()
}
