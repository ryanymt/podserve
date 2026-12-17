package operator_test

import (
	"testing"
	"time"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
)

// A reconciler that can't read any pod's metrics must not take a model for idle (found in the review of P05 T11).
func TestWithoutAMetricsReaderNoModelSleeps(t *testing.T) {
	h, _, _ := newStartHarness(t)
	h.toReady(autoscaling(0, 1, "10m"))
	h.r.PodMetrics = nil
	for i := 0; i < 3; i++ {
		h.pass(11 * time.Minute)
	}
	if st := h.status(qwen); st.Phase != v1alpha1.PhaseReady || st.Reason != "" {
		t.Errorf("after 33 minutes with no reader: %s %s, want Ready", st.Phase, st.Reason)
	}
}
