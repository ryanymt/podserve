package kube_test

// Spine test (P08 T3) for T9: `git mv` it to pkg/kube/adapters_test.go, unchanged. The Adapter's reads and writes, a
// base's two ConfigMaps, the push to the launchers, and the adapters in the pods' reports and metrics
// (pkg/kube/types.go; docs/design/platform.md "A LoRA base's pod"; operator.md "Adapters"). It uses newHarness of
// kube_test.go, and podServers and servingPods of podmetrics_test.go.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

func loraAdapter(name string) *v1alpha1.Adapter {
	a := &v1alpha1.Adapter{}
	a.APIVersion, a.Kind, a.Name, a.Namespace = v1alpha1.GroupVersion.String(), v1alpha1.AdapterKind, name, ns
	a.Annotations = map[string]string{v1alpha1.AnnotationRestartedAt: "now"}
	a.Spec = v1alpha1.AdapterSpec{Source: "hf://org/" + name, Base: "qwen3-8b"}
	a.Status.Phase = v1alpha1.AdapterReady // never applied
	return a
}

func TestAdapterReadsAndWrites(t *testing.T) {
	ctx, h := context.Background(), newHarness()
	if _, err := h.client.GetAdapter(ctx, "owl"); !errors.Is(err, kube.ErrNotFound) {
		t.Errorf("none: %v", err)
	}
	if err := h.client.DeleteAdapter(ctx, "owl"); !errors.Is(err, kube.ErrNotFound) {
		t.Errorf("deleting none: %v", err)
	}
	for _, n := range []string{"owl", "fox"} {
		got, err := h.client.ApplyAdapter(ctx, loraAdapter(n))
		if err != nil {
			t.Fatal(err)
		}
		if got.Name != n || got.Generation != 1 || got.UID == "" || got.Status.Phase != "" || got.Annotations[v1alpha1.AnnotationRestartedAt] != "now" {
			t.Errorf("applied: %+v", got)
		}
	}
	for _, a := range h.cluster.Actions() {
		if p, ok := a.(k8stesting.PatchAction); ok && strings.Contains(string(p.GetPatch()), `"status"`) {
			t.Errorf("the status is applied: %s", p.GetPatch())
		}
	}
	st := v1alpha1.AdapterStatus{Phase: v1alpha1.AdapterLoading, ObservedGeneration: 1, ResolvedRevision: "abc", Rank: 32, SizeBytes: 7, Pods: []string{"p1"}}
	if err := h.client.UpdateAdapterStatus(ctx, "owl", st); err != nil {
		t.Fatal(err)
	}
	changed := loraAdapter("owl")
	changed.Spec.Revision = "v2"
	if got, err := h.client.ApplyAdapter(ctx, changed); err != nil || got.Generation != 2 || !reflect.DeepEqual(got.Status, st) {
		t.Errorf("applied again: %+v, %v", got, err)
	}
	list, err := h.client.ListAdapters(ctx)
	if err != nil || len(list) != 2 || list[0].Name != "fox" || list[1].Name != "owl" || !reflect.DeepEqual(list[1].Status, st) {
		t.Errorf("the list: %+v, %v", list, err)
	}
	if err := h.client.DeleteAdapter(ctx, "owl"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.GetAdapter(ctx, "owl"); !errors.Is(err, kube.ErrNotFound) {
		t.Errorf("deleted: %v", err)
	}
	if err := h.client.UpdateAdapterStatus(ctx, "owl", st); !errors.Is(err, kube.ErrNotFound) {
		t.Errorf("the status of one that is gone: %v", err)
	}
}

// A cluster whose init predates v0.6 has no such resource: the API server answers 404 for it.
func TestAdaptersOnAnOlderCluster(t *testing.T) {
	ctx, h := context.Background(), newHarness()
	h.cluster.PrependReactor("*", "adapters", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(kube.Adapters.GroupResource(), "")
	})
	if list, err := h.client.ListAdapters(ctx); err != nil || len(list) != 0 {
		t.Errorf("list: %v, %v", list, err)
	}
	if _, err := h.client.GetAdapter(ctx, "owl"); !errors.Is(err, kube.ErrNotFound) {
		t.Errorf("get: %v", err)
	}
}

func TestBaseAdapters(t *testing.T) {
	ctx, h := context.Background(), newHarness()
	add := func(name, model string, data map[string]any) {
		cm := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": name, "namespace": ns}, "data": data}}
		if model != "" {
			cm.SetLabels(map[string]string{platform.ModelLabel: model})
		}
		if err := h.cluster.Add(kube.ConfigMaps, cm); err != nil {
			t.Fatal(err)
		}
	}
	add("a-adapters", "a", map[string]any{"adapters.json": `{"adapters":[{"name":"owl","uri":"gs://b/owl/"},{"name":"fox","uri":"gs://b/fox/"}]}`})
	add("a-adapter-routes", "a", map[string]any{"baseModel": "org/a", "adapters": `["owl","fox"]`})
	add("b-adapters", "b", map[string]any{"adapters.json": `not json`})
	add("b-adapter-routes", "b", map[string]any{"baseModel": "org/b", "adapters": `not a list`})
	add("c-adapters", "c", map[string]any{"adapters.json": `{"adapters":[]}`})
	add("something-else", "d", map[string]any{"adapters": `["x"]`})
	add("e-adapters", "", map[string]any{"adapters.json": `{"adapters":[{"name":"x","uri":"y"}]}`})
	h.cluster.ClearActions()

	got, err := h.client.BaseAdapters(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Errorf("bases: %+v, want a, b and c", got)
	}
	if a := got["a"]; !a.HasList || !a.HasRoutes || a.BaseModel != "org/a" || !slices.Equal(a.Routed, []string{"fox", "owl"}) ||
		!reflect.DeepEqual(a.Held, map[string]string{"owl": "gs://b/owl/", "fox": "gs://b/fox/"}) {
		t.Errorf("a: %+v", a)
	}
	if b := got["b"]; !b.HasList || !b.HasRoutes || len(b.Held) != 0 || len(b.Routed) != 0 || b.Held == nil {
		t.Errorf("b, unreadable: %+v", b)
	}
	if c := got["c"]; !c.HasList || c.HasRoutes || len(c.Held) != 0 || c.Held == nil {
		t.Errorf("c, no routes yet: %+v", c)
	}
	if n := len(h.cluster.Actions()); n != 1 {
		t.Errorf("%d API requests, want one list", n)
	}
}

func TestSyncAdapters(t *testing.T) {
	const list = `{"adapters":[{"name":"owl","uri":"gs://b/models/hf/org/owl/abc/"}]}`
	var mu sync.Mutex
	var seen []string
	take := func(status int, answer string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			seen = append(seen, r.Method+" "+r.URL.Path+" "+string(b))
			mu.Unlock()
			if r.ContentLength != int64(len(list)) {
				t.Errorf("Content-Length %d: the launcher takes no list without one", r.ContentLength)
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(answer))
		}
	}
	port := podServers(t, take(200, "ok"), take(400, "bad name \"/x\""), take(200, "ok"))
	l := &kube.HTTPLaunchers{Port: port}
	if err := l.SyncAdapters(context.Background(), servingPods("127.0.0.1", "127.0.0.3"), []byte(list)); err != nil {
		t.Errorf("two pods that take it: %v", err)
	}
	if want := "POST /loras/sync " + list; len(seen) != 2 || seen[0] != want || seen[1] != want {
		t.Errorf("sent %q", seen)
	}
	seen = nil
	err := l.SyncAdapters(context.Background(), servingPods("127.0.0.1", "127.0.0.2", "127.0.0.3"), []byte(list))
	if err == nil || !strings.Contains(err.Error(), "pod-2") || !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "bad name") {
		t.Errorf("a pod that refuses it: %v; want its name, the status and its reason", err)
	}
	if len(seen) != 3 {
		t.Errorf("every pod is asked: %q", seen)
	}
	if err := l.SyncAdapters(context.Background(), servingPods(""), []byte(list)); err == nil {
		t.Error("a pod with no IP fails")
	}
	if err := l.SyncAdapters(context.Background(), nil, []byte(list)); err != nil {
		t.Errorf("no pods: %v", err)
	}
}

func TestSyncAdaptersHasTheLaunchersDeadline(t *testing.T) {
	stop := make(chan struct{})
	port := podServers(t, func(http.ResponseWriter, *http.Request) { <-stop })
	defer close(stop)
	begin := time.Now()
	if err := (&kube.HTTPLaunchers{Port: port}).SyncAdapters(context.Background(), servingPods("127.0.0.1"), []byte(`{"adapters":[]}`)); err == nil {
		t.Error("a pod that never answers fails")
	}
	if d := time.Since(begin); d > kube.LauncherDeadline+time.Second {
		t.Errorf("it took %s", d)
	}
}

func TestReportsHaveTheAdapters(t *testing.T) {
	engine := `"engine":{"starts":1,"started":true,"ready":true}`
	port := podServers(t,
		reportPage(`{"envHash":"3f9a",`+engine+`,"adapters":[{"name":"owl","uri":"gs://b/owl/","state":"loaded","bytes":226521064,"seconds":2.51,"error":""},`+
			`{"name":"zoo","uri":"gs://b/zoo/","state":"failed","bytes":0,"seconds":0,"error":"not fetched yet"}]}`),
		reportPage(`{"envHash":"3f9a",`+engine+`,"adapters":[]}`),
		reportPage(`{"envHash":"3f9a",`+engine+`}`))
	got := (&kube.HTTPLaunchers{Port: port}).Reports(context.Background(), servingPods("127.0.0.1", "127.0.0.2", "127.0.0.3"))
	want := []kube.ReportAdapter{{Name: "owl", URI: "gs://b/owl/", State: "loaded", Bytes: 226521064, Seconds: 2.51},
		{Name: "zoo", URI: "gs://b/zoo/", State: "failed", Error: "not fetched yet"}}
	if got[0].Err != nil || !reflect.DeepEqual(got[0].Adapters, want) || got[0].Report.EnvHash != "3f9a" {
		t.Errorf("a base's pod: %+v", got[0])
	}
	if got[1].Err != nil || got[1].Adapters == nil || len(got[1].Adapters) != 0 {
		t.Errorf("a base's pod with none: %+v; want an empty list, not nil", got[1])
	}
	if got[2].Err != nil || got[2].Adapters != nil {
		t.Errorf("another model's pod: %+v; want nil", got[2])
	}
}

func TestTheAdaptersInUse(t *testing.T) {
	const load = "vllm:num_requests_running{engine=\"0\"} 2.0\nvllm:num_requests_waiting{engine=\"0\"} 0.0\n"
	series := func(running, waiting, value string) string {
		return `vllm:lora_requests_info{max_lora="4",running_lora_adapters="` + running + `",waiting_lora_adapters="` + waiting + `"} ` + value + "\n"
	}
	for name, c := range map[string]struct {
		page string
		want []string
	}{
		"no series":                         {load, nil},
		"one running, one waiting":          {load + series("owl", "fox", "1.79831e+09"), []string{"fox", "owl"}},
		"several, one in both":              {load + series("owl,ant", "owl", "1.79831e+09"), []string{"ant", "owl"}},
		"none":                              {load + series("", "", "1.79831e+09"), nil},
		"the newest of three, in any place": {series("old", "", "1.798311e+09") + series("owl", "", "1.798313e+09") + load + series("older", "", "1.798312e+09"), []string{"owl"}},
		"a line that can't be read":         {load + "vllm:lora_requests_info{running_lora_adapters=\"owl 5\n" + series("fox", "", "1"), []string{"fox"}},
		"a value that isn't a number":       {load + series("owl", "", "soon"), nil},
	} {
		port := podServers(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(c.page)) })
		got := (&kube.HTTPPodMetrics{Port: port}).Read(context.Background(), servingPods("127.0.0.1"))[0]
		if got.Err != nil || got.Load.Running != 2 || !slices.Equal(got.Adapters, c.want) {
			t.Errorf("%s: %+v, want %v", name, got, c.want)
		}
	}
	busy := kube.PodLoad{Load: kube.Load{Waiting: 1}, Adapters: []string{"owl"}}
	if !busy.Uses("owl") || busy.Uses("fox") || (kube.PodLoad{Adapters: []string{"owl"}}).Uses("owl") {
		t.Error("Uses: a request that runs or waits, and the name in the series")
	}
}
