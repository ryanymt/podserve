package main

// Parked spine test (P06 T3) for T12: `git mv` it to cmd/podserve-operator/pool_test.go, unchanged. The
// responder on the pool's port, as run() builds it (docs/design/operator.md "The responder"; P06 D16): the
// catch-all's answers marked "pool", which wake a model and count on the page. It uses store and cached of
// wiring_test.go and setup_test.go.

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

func TestThePoolsResponder(t *testing.T) {
	kc, metrics := &kube.Client{Dynamic: fakekube.New()}, operator.NewMetrics()
	store(t, kc, "my-qwen", "", v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseIdle, Stage: v1alpha1.StageIdle})
	metrics.Seen("my-qwen", nil)
	h := newPoolResponder(context.Background(), cached(t, kc), newReconciler(kc, metrics), metrics)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/completions", strings.NewReader(`{"model":"Qwen/Qwen3-8B"}`)))
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), `"code":"model_waking"`) || rec.Header().Get(platform.ResponderHeader) != platform.ResponderPool {
		t.Errorf("an idle model through its pool: %d %s, %s %q", rec.Code, rec.Body, platform.ResponderHeader, rec.Header().Get(platform.ResponderHeader))
	}
	page := httptest.NewRecorder()
	operator.MetricsHandler(metrics).ServeHTTP(page, httptest.NewRequest("GET", platform.MetricsPath, nil))
	if want := `podserve_responder_answers_total{model="my-qwen",code="model_waking"} 1` + "\n"; !strings.Contains(page.Body.String(), want) {
		t.Errorf("the page has no %s\n%s", want, page.Body)
	}
}
