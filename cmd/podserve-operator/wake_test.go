package main

// Parked spine test (P05 T3) for T12: `git mv` it to cmd/podserve-operator/wake_test.go, unchanged. The whole
// way from a client's request to a wake, through the parts run() puts together (docs/design/operator.md, "Wake"):
// the responder's hook has to be the reconciler's. It uses store of wiring_test.go.

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

func TestAClientsRequestWakesTheModel(t *testing.T) {
	ctx := context.Background()
	kc, metrics := &kube.Client{Dynamic: fakekube.New()}, operator.NewMetrics()
	at := metav1.NewTime(time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC))
	store(t, kc, "my-qwen", "", v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseIdle, Stage: v1alpha1.StageIdle,
		Attempt: &v1alpha1.Attempt{StartedAt: at, ServingSince: &at, ReadyAt: &at, Generation: 1}, ObservedGeneration: 1})
	r := newReconciler(kc, metrics)
	phase := func() v1alpha1.Phase {
		t.Helper()
		// The cluster has no platform settings, so the pass ends right after the wake is recorded.
		if _, err := r.Reconcile(ctx, "my-qwen"); err != nil {
			t.Fatal(err)
		}
		ms, err := kc.Get(ctx, "my-qwen")
		if err != nil {
			t.Fatal(err)
		}
		return ms.Status.Phase
	}
	if p := phase(); p != v1alpha1.PhaseIdle {
		t.Fatalf("nobody has asked for it: %s", p)
	}
	h := newResponder(ctx, cached(t, kc), r, metrics)
	ask := func(probe bool) {
		req := httptest.NewRequest("POST", "/v1/completions", strings.NewReader(`{"model":"Qwen/Qwen3-8B"}`))
		if probe {
			req.Header.Set(platform.ProbeHeader, "true")
		}
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	if ask(true); phase() != v1alpha1.PhaseIdle {
		t.Error("the operator's own probe woke the model")
	}
	if ask(false); phase() != v1alpha1.PhaseDeploying {
		t.Error("a client's request didn't wake the model")
	}
	page := httptest.NewRecorder()
	operator.MetricsHandler(metrics).ServeHTTP(page, httptest.NewRequest("GET", platform.MetricsPath, nil))
	for _, want := range []string{`podserve_wakes_total{model="my-qwen"} 1`, `podserve_responder_answers_total{model="my-qwen",code="model_waking"} 1`} {
		if !strings.Contains(page.Body.String(), want+"\n") {
			t.Errorf("the page has no %s\n%s", want, page.Body)
		}
	}
}
