package main

// Parked spine test (P05 T3) for T13: `git mv` it to cmd/podserve-operator/wiring_test.go, unchanged. How run()
// puts the v0.3 parts together (docs/design/operator.md, "The responder", "The metrics page", "Sleep"): it calls
// the functions run() itself uses, newReconciler and newResponder, as setup_test.go does for the clients.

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

// store puts a ModelService with a status into the cluster.
func store(t *testing.T, kc *kube.Client, name, served string, st v1alpha1.ModelServiceStatus) {
	t.Helper()
	ms := &v1alpha1.ModelService{}
	ms.APIVersion, ms.Kind, ms.Name, ms.Namespace = v1alpha1.GroupVersion.String(), v1alpha1.Kind, name, platform.Namespace
	ms.Spec.Model.Source, ms.Spec.ServedModelName = "hf://Qwen/Qwen3-8B", served
	if _, err := kc.ApplyRecord(context.Background(), ms); err != nil {
		t.Fatal(err)
	}
	if err := kc.UpdateStatus(context.Background(), name, st); err != nil {
		t.Fatal(err)
	}
}

func TestTheReconcilerHasItsV03Parts(t *testing.T) {
	metrics := operator.NewMetrics()
	r := newReconciler(&kube.Client{Dynamic: fakekube.New()}, metrics)
	if _, ok := r.PodMetrics.(*kube.HTTPPodMetrics); !ok {
		t.Errorf("PodMetrics is %T: no model would ever sleep", r.PodMetrics)
	}
	if r.Recorder != operator.Recorder(metrics) {
		t.Errorf("Recorder is %v: the page would stay empty", r.Recorder)
	}
	if r.Kube == nil || r.GCP == nil || r.Hubs == nil || r.Prober == nil || r.Clock == nil || r.Version == "" {
		t.Errorf("a v0.2 part is missing: %+v", r)
	}
}

func TestWhatTheResponderKnows(t *testing.T) {
	kc := &kube.Client{Dynamic: fakekube.New()}
	at := metav1.NewTime(time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC))
	store(t, kc, "awake", "", v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseReady, Reason: operator.ReasonGoingIdle,
		LastStart: &v1alpha1.LastStart{Kind: v1alpha1.StartWake, StartedAt: at, ReadyAt: &at}})
	store(t, kc, "waking", "served/name", v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseDeploying,
		LastStart: &v1alpha1.LastStart{Kind: v1alpha1.StartWake, StartedAt: at}})
	store(t, kc, "new", "new/one", v1alpha1.ModelServiceStatus{})
	got := map[string]operator.Model{}
	for _, m := range models(context.Background(), cached(t, kc))() {
		m.Created = time.Time{}
		got[m.Name] = m
	}
	for _, want := range []operator.Model{
		{Name: "awake", ServedName: "Qwen/Qwen3-8B", Phase: v1alpha1.PhaseReady, Reason: operator.ReasonGoingIdle},
		{Name: "waking", ServedName: "served/name", Phase: v1alpha1.PhaseDeploying, Start: v1alpha1.StartWake},
		{Name: "new", ServedName: "new/one"},
	} {
		if got[want.Name] != want {
			t.Errorf("got  %+v\nwant %+v", got[want.Name], want)
		}
	}
}

// The responder's answers reach the page that the operator serves.
func TestTheResponderCountsOnThePage(t *testing.T) {
	kc, metrics := &kube.Client{Dynamic: fakekube.New()}, operator.NewMetrics()
	store(t, kc, "my-qwen", "", v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseIdle, Stage: v1alpha1.StageIdle})
	metrics.Seen("my-qwen", nil)
	h := newResponder(context.Background(), cached(t, kc), newReconciler(kc, metrics), metrics)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/completions", strings.NewReader(`{"model":"Qwen/Qwen3-8B"}`)))
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), `"code":"model_waking"`) {
		t.Errorf("an idle model: %d %s", rec.Code, rec.Body)
	}
	page := httptest.NewRecorder()
	operator.MetricsHandler(metrics).ServeHTTP(page, httptest.NewRequest("GET", platform.MetricsPath, nil))
	if want := `podserve_responder_answers_total{model="my-qwen",code="model_waking"} 1` + "\n"; !strings.Contains(page.Body.String(), want) {
		t.Errorf("the page has no %s\n%s", want, page.Body)
	}
}
