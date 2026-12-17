package operator_test

// Parked spine test (P03, after T19's finding 5) for T2b: `git mv` it to
// pkg/operator/reconcile_quota_test.go, unchanged. D16's quota message (docs/design/operator.md,
// "The autoscaler's cause"): a project without preemptible quota runs spot VMs on the standard
// quota (D3), and the operator can't read quota values, so for a spot model the message names both
// metrics (CauseQuotaSpot). An on-demand model's message is unchanged. TestReconcileNamesTheQuota
// moved here from reconcile_test.go with its spot expectation changed.

import (
	"strings"
	"testing"
	"time"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/gcp"
)

func TestReconcileNamesTheQuota(t *testing.T) {
	h := newHarness(t)
	h.gcp.cause = gcp.Cause{Kind: gcp.CauseQuota, MessageID: gcp.MsgQuotaExceeded, Zone: "us-central1-a", At: t0}
	h.toServing("qwen3-8b", "hf://Qwen/Qwen3-8B", nil)
	h.reconcile("qwen3-8b")
	if err := h.cluster.SetServingPodsFrom(ns, "qwen3-8b", "../../testdata/kube/failures/quota"); err != nil {
		t.Fatal(err)
	}
	h.reconcile("qwen3-8b")
	st := h.status("qwen3-8b")
	suffix := " (autoscaler: a scale-up in us-central1-a hit a quota; this model counts against PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, or NVIDIA_L4_GPUS if the project has no preemptible quota)"
	if st.Reason != "NotTriggerScaleUp" || !strings.HasSuffix(st.ReasonMessage, suffix) {
		t.Errorf("quota: %s %q, want the message to end %q", st.Reason, st.ReasonMessage, suffix)
	}
	// One query for one event, whose cause was found (P05 V5).
	h.reconcile("qwen3-8b")
	h.clock.now = h.clock.now.Add(30 * time.Second)
	h.reconcile("qwen3-8b")
	if h.gcp.causeCalls != 1 {
		t.Errorf("within a minute: want 1 Logging query, got %d", h.gcp.causeCalls)
	}
	h.clock.now = h.clock.now.Add(31 * time.Second)
	h.reconcile("qwen3-8b")
	if h.gcp.causeCalls != 1 {
		t.Errorf("after a minute, the same event: want 1 Logging query, got %d", h.gcp.causeCalls)
	}

	h.gcp.cause = gcp.Cause{Kind: gcp.CauseOutOfResources, MessageID: gcp.MsgOutOfResources, Zone: "us-central1-b", At: t0}
	h.clock.now = h.clock.now.Add(2 * time.Minute)
	h.event(0, "NotTriggerScaleUp", "Pod didn't trigger scale-up: 3 in backoff after failed scale-up", h.clock.now)
	h.reconcile("qwen3-8b")
	if st := h.status("qwen3-8b"); !strings.HasSuffix(st.ReasonMessage, " (autoscaler: no capacity for a scale-up in us-central1-b)") {
		t.Errorf("stockout: %q", st.ReasonMessage)
	}
}

func TestReconcileNamesTheQuotaOnDemand(t *testing.T) {
	h := newHarness(t)
	h.gcp.cause = gcp.Cause{Kind: gcp.CauseQuota, MessageID: gcp.MsgQuotaExceeded, Zone: "us-central1-a", At: t0}
	no := false
	h.toServing("qwen3-8b", "hf://Qwen/Qwen3-8B", func(ms *v1alpha1.ModelService) { ms.Spec.Accelerator.Spot = &no })
	h.reconcile("qwen3-8b")
	if err := h.cluster.SetServingPodsFrom(ns, "qwen3-8b", "../../testdata/kube/failures/quota"); err != nil {
		t.Fatal(err)
	}
	h.reconcile("qwen3-8b")
	st := h.status("qwen3-8b")
	suffix := " (autoscaler: a scale-up in us-central1-a hit a quota; this model counts against NVIDIA_L4_GPUS in us-central1)"
	if st.Reason != "NotTriggerScaleUp" || !strings.HasSuffix(st.ReasonMessage, suffix) {
		t.Errorf("quota, on-demand: %s %q, want the message to end %q", st.Reason, st.ReasonMessage, suffix)
	}
}
