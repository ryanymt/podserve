package main

// Spine test (P08 T3) for T11: `git mv` it to cmd/podserve-operator/adapters_test.go, unchanged. How run() puts v0.6's
// parts together (docs/design/operator.md "Adapters", "The responder"): the Adapters come from the informers' cache, and
// the reconciler has what sends the pods their lists. It uses cached and askFor of cached_test.go and store of its package.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

func storeAdapter(t *testing.T, kc *kube.Client, name, served string, st v1alpha1.AdapterStatus) {
	t.Helper()
	a := &v1alpha1.Adapter{}
	a.Name, a.Namespace = name, platform.Namespace
	a.Spec = v1alpha1.AdapterSpec{Source: "hf://org/" + name, Base: "my-qwen", ServedModelName: served}
	if _, err := kc.ApplyAdapter(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if err := kc.UpdateAdapterStatus(context.Background(), name, st); err != nil {
		t.Fatal(err)
	}
}

func TestTheReconcilerSendsTheAdapters(t *testing.T) {
	r := newReconciler(&kube.Client{Dynamic: fakekube.New()}, operator.NewMetrics())
	if _, ok := r.Syncer.(*kube.HTTPLaunchers); !ok {
		t.Errorf("Syncer is %T: no pod would get its adapters", r.Syncer)
	}
}

func TestTheRespondersKnowTheAdapters(t *testing.T) {
	ctx, cluster := context.Background(), fakekube.New()
	kc, metrics := &kube.Client{Dynamic: cluster}, operator.NewMetrics()
	store(t, kc, "my-qwen", "", v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseIdle, Stage: v1alpha1.StageIdle})
	storeAdapter(t, kc, "owl", "wise-owl", v1alpha1.AdapterStatus{Phase: v1alpha1.AdapterIdle})
	storeAdapter(t, kc, "fox", "", v1alpha1.AdapterStatus{Phase: v1alpha1.AdapterIdle})
	storeAdapter(t, kc, "zebra", "wise-owl", v1alpha1.AdapterStatus{Phase: v1alpha1.AdapterFailed, Reason: v1alpha1.AdapterNameTaken})
	informers, r := cached(t, kc), newReconciler(kc, metrics)
	before := len(cluster.Actions())
	for what, h := range map[string]http.Handler{"the catch-all's": newResponder(ctx, informers, r, metrics),
		"the pool's": newPoolResponder(ctx, informers, r, metrics)} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/models", nil))
		body := rec.Body.String()
		for _, want := range []string{`"id":"wise-owl"`, `"id":"org/fox"`, `"parent":"Qwen/Qwen3-8B"`} {
			if !strings.Contains(body, want) {
				t.Errorf("%s /v1/models lacks %s: %s", what, want, body)
			}
		}
		if n := strings.Count(body, "wise-owl"); n != 1 {
			t.Errorf("%s /v1/models has wise-owl %d times", what, n)
		}
		if rec := askFor(h, "wise-owl"); rec.Code != 503 || !strings.Contains(rec.Body.String(), `"code":"model_waking"`) {
			t.Errorf("%s answer for an adapter of a sleeping base: %d %s", what, rec.Code, rec.Body)
		}
	}
	if n := len(cluster.Actions()) - before; n != 0 {
		t.Errorf("%d API requests for the clients' requests", n)
	}
}
