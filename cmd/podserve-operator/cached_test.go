package main

// Parked spine test for P05 T22: `git mv` it to cmd/podserve-operator/cached_test.go, unchanged. The responder
// and the forwarder read what the loop's informers hold, and ask the Kubernetes API for nothing themselves
// (docs/design/operator.md, "Runtime"). All of the operator's API requests share one client that sends 5 a second, so
// a read for each client's request would leave none for the reconcile, the wake of that client's model included.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/dynamic/dynamicinformer"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

// startInformers starts them as operator.Run does, until the test ends, and waits for their caches.
func startInformers(t *testing.T, informers dynamicinformer.DynamicSharedInformerFactory) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	informers.Start(ctx.Done())
	t.Cleanup(func() { cancel(); informers.Shutdown() }) // and waits for them: they log, as other tests do
	wait, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	for gvr, ok := range informers.WaitForCacheSync(wait.Done()) {
		if !ok {
			t.Fatalf("no cache of %s", gvr)
		}
	}
}

// cached is the binary's informers over kc, started.
func cached(t *testing.T, kc *kube.Client) dynamicinformer.DynamicSharedInformerFactory {
	t.Helper()
	informers := newInformers(kc)
	startInformers(t, informers)
	return informers
}

func askFor(h http.Handler, model string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/completions", strings.NewReader(`{"model":"`+model+`"}`)))
	return rec
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%s: not in 10 s", what)
		}
	}
}

func TestAClientsRequestCostsNoAPIRequest(t *testing.T) {
	ctx, cluster := context.Background(), fakekube.New()
	kc, metrics := &kube.Client{Dynamic: cluster}, operator.NewMetrics()
	store(t, kc, "my-qwen", "", v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseIdle, Stage: v1alpha1.StageIdle})
	if err := cluster.SetGatewayAddress(platform.Namespace, platform.GatewayName, "10.10.0.5"); err != nil {
		t.Fatal(err)
	}
	informers := newInformers(kc)
	h, target := newResponder(ctx, informers, newReconciler(kc, metrics), metrics), gatewayTarget(ctx, informers)
	startInformers(t, informers)

	before := len(cluster.Actions())
	for i := 0; i < 50; i++ {
		if rec := askFor(h, "Qwen/Qwen3-8B"); rec.Code != 503 || !strings.Contains(rec.Body.String(), `"code":"model_waking"`) {
			t.Fatalf("an idle model: %d %s", rec.Code, rec.Body)
		}
		if rec := askFor(h, "no/such-model"); rec.Code != 404 {
			t.Fatalf("a model that isn't deployed: %d %s", rec.Code, rec.Body)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/models", nil))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"id":"Qwen/Qwen3-8B"`) {
			t.Fatalf("the list: %d %s", rec.Code, rec.Body)
		}
		if got := target(); got != "10.10.0.5:80" {
			t.Fatalf("the forwarder's target is %q", got)
		}
	}
	for _, a := range cluster.Actions()[before:] {
		t.Errorf("a client's request made an API request: %s %s", a.GetVerb(), a.GetResource().Resource)
	}
}

func TestTheServersSeeChanges(t *testing.T) {
	ctx, cluster := context.Background(), fakekube.New()
	kc, metrics := &kube.Client{Dynamic: cluster}, operator.NewMetrics()
	store(t, kc, "my-qwen", "", v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseDeploying, Stage: v1alpha1.StageNode})
	informers := cached(t, kc)
	h, target := newResponder(ctx, informers, newReconciler(kc, metrics), metrics), gatewayTarget(ctx, informers)
	if got := target(); got != "" {
		t.Errorf("without a Gateway the target is %q, want none", got)
	}
	if err := cluster.SetGatewayAddress(platform.Namespace, platform.GatewayName, "10.10.0.5"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the gateway's address", func() bool { return target() == "10.10.0.5:80" })
	if err := kc.UpdateStatus(ctx, "my-qwen", v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseIdle, Stage: v1alpha1.StageIdle}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the model's sleep", func() bool {
		return strings.Contains(askFor(h, "Qwen/Qwen3-8B").Body.String(), `"code":"model_waking"`)
	})
}

// While the operator starts, its caches are empty. A client that asks then waits for them: a 404 would tell it that its
// model doesn't exist.
func TestTheServersWaitForTheCache(t *testing.T) {
	ctx, cluster := context.Background(), fakekube.New()
	kc, metrics := &kube.Client{Dynamic: cluster}, operator.NewMetrics()
	store(t, kc, "my-qwen", "", v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseIdle, Stage: v1alpha1.StageIdle})
	if err := cluster.SetGatewayAddress(platform.Namespace, platform.GatewayName, "10.10.0.5"); err != nil {
		t.Fatal(err)
	}
	informers := newInformers(kc)
	h, target := newResponder(ctx, informers, newReconciler(kc, metrics), metrics), gatewayTarget(ctx, informers)
	answer, address := make(chan *httptest.ResponseRecorder, 1), make(chan string, 1)
	go func() { answer <- askFor(h, "Qwen/Qwen3-8B") }()
	go func() { address <- target() }()
	select {
	case rec := <-answer:
		t.Fatalf("answered from an empty cache: %d %s", rec.Code, rec.Body)
	case got := <-address:
		t.Fatalf("a target from an empty cache: %q", got)
	case <-time.After(300 * time.Millisecond):
	}
	// The pod's own health check needs no model.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 200 {
		t.Errorf("GET / while the caches fill: %d", rec.Code)
	}
	startInformers(t, informers)
	if rec := <-answer; rec.Code != 503 || !strings.Contains(rec.Body.String(), `"code":"model_waking"`) {
		t.Errorf("once the cache is there: %d %s", rec.Code, rec.Body)
	}
	if got := <-address; got != "10.10.0.5:80" {
		t.Errorf("once the cache is there, the target is %q", got)
	}
}

// Nobody waits for a cache that can't come any more, nor longer than cacheWait for one that might.
func TestTheServersDontWaitForever(t *testing.T) {
	if cacheWait <= 0 || cacheWait > 10*time.Second {
		t.Errorf("cacheWait is %v", cacheWait)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	informers := newInformers(&kube.Client{Dynamic: fakekube.New()})
	done := make(chan struct{})
	go func() {
		defer close(done)
		if got := models(ctx, informers)(); len(got) != 0 {
			t.Errorf("models from a cache that never came: %v", got)
		}
		if got := gatewayTarget(ctx, informers)(); got != "" {
			t.Errorf("a target from a cache that never came: %q", got)
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("still waiting 2 s after the operator's end")
	}
}
