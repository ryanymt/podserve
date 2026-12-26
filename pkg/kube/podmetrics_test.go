package kube_test

// Parked spine test (P05 T2) for T6: `git mv` it to pkg/kube/podmetrics_test.go, unchanged.
// kube.ParseLoad on vLLM v0.32.0's own pages, saved from a live pod in P05 T1 (testdata/vllm/), and
// kube.HTTPPodMetrics against pods on 127.0.0.x (P05 D5; docs/design/operator.md "Is it idle?").

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/internal/hffixture"
	"github.com/ryanymt/podserve/pkg/kube"
)

func vllmPage(t *testing.T, name string) string {
	t.Helper()
	root, err := hffixture.Root() // .../testdata/hf
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(root), "vllm", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The loaded page was taken under 64 concurrent requests: a full batch, and the rest waiting. Both gauges
// have a _by_reason or _created neighbour whose name starts the same.
func TestParseLoadOnLivePages(t *testing.T) {
	for name, want := range map[string]kube.Load{
		"metrics-idle.txt":   {},
		"metrics-loaded.txt": {Running: 36, Waiting: 28, Succeeded: 99},
	} {
		got, err := kube.ParseLoad(strings.NewReader(vllmPage(t, name)))
		got.KVCache = kube.KVCache{} // kvcache_test.go's (v0.5)
		if err != nil || got != want {
			t.Errorf("%s: got %+v, error %v; want %+v", name, got, err, want)
		}
	}
}

func TestParseLoad(t *testing.T) {
	const both = "vllm:num_requests_running 0\nvllm:num_requests_waiting 0\n"
	for name, c := range map[string]struct {
		page string
		want kube.Load
		err  bool
	}{
		"summed over the label sets": {
			page: `# HELP vllm:num_requests_running Number of requests in model execution batches.
# TYPE vllm:num_requests_running gauge
vllm:num_requests_running{engine="0",model_name="m"} 3.0
vllm:num_requests_running{engine="1",model_name="m"} 2.0
vllm:num_requests_waiting{engine="0",model_name="m"} 1.0
vllm:num_requests_waiting{engine="1",model_name="m"} 4.0
vllm:request_success_total{engine="0",finished_reason="stop",model_name="m"} 10.0
vllm:request_success_total{engine="0",finished_reason="length",model_name="m"} 5.0
`,
			want: kube.Load{Running: 5, Waiting: 5, Succeeded: 15},
		},
		"only the exact names": {
			page: both + `vllm:num_requests_waiting_by_reason{reason="capacity"} 7.0
vllm:num_requests_running_peak 9.0
vllm:request_success_created{finished_reason="stop"} 1.7e+09
x_vllm:num_requests_running 8.0
`,
		},
		"no request has finished yet":       {page: both},
		"a label value with spaces and a }": {page: "vllm:num_requests_running{model_name=\"a } b\"} 2\nvllm:num_requests_waiting{model_name=\"a } b\"} 1\n", want: kube.Load{Running: 2, Waiting: 1}},
		"an escaped quote in a label":       {page: "vllm:num_requests_running{model_name=\"a\\\" } 9\"} 2\nvllm:num_requests_waiting 0\n", want: kube.Load{Running: 2}},
		"a timestamp after the value":       {page: "vllm:num_requests_running 2 1765875600000\nvllm:num_requests_waiting 0 1765875600000\n", want: kube.Load{Running: 2}},
		"exponents, and Windows line ends":  {page: "vllm:num_requests_running 1.2e+01\r\nvllm:num_requests_waiting 0.0\r\n", want: kube.Load{Running: 12}},
		"no newline at the end":             {page: "vllm:num_requests_running 0\nvllm:num_requests_waiting 6", want: kube.Load{Waiting: 6}},
		"no running series":                 {page: "vllm:num_requests_waiting 0\n", err: true},
		"no waiting series":                 {page: "vllm:num_requests_running 0\n", err: true},
		"an empty page":                     {page: "", err: true},
		"an HTML page":                      {page: "<html><body>busy</body></html>", err: true},
		"a value that isn't a number":       {page: "vllm:num_requests_running many\nvllm:num_requests_waiting 0\n", err: true},
		"NaN says nothing":                  {page: "vllm:num_requests_running NaN\nvllm:num_requests_waiting 0\n", err: true},
		"nor does infinity":                 {page: both + "vllm:request_success_total +Inf\n", err: true},
		"a name with no value":              {page: "vllm:num_requests_running\nvllm:num_requests_waiting 0\n", err: true},
		"another series that doesn't parse": {page: both + "python_info{version=\"3\"\nsomething else entirely\n"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := kube.ParseLoad(strings.NewReader(c.page))
			if (err != nil) != c.err {
				t.Fatalf("error %v, want an error: %v", err, c.err)
			}
			if !c.err && got != c.want {
				t.Errorf("got %+v, want %+v", got, c.want)
			}
		})
	}
}

// podServers serves h on 127.0.0.1, .2, … , one per handler, all on one port, and returns the port. A
// nil handler gets no server: nothing listens at that pod's IP.
func podServers(t *testing.T, hs ...http.HandlerFunc) int {
	t.Helper()
	port := 0
	for i, h := range hs {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.%d:%d", i+1, port))
		if err != nil {
			t.Skipf("no second loopback address here: %v", err)
		}
		port = ln.Addr().(*net.TCPAddr).Port
		if h == nil {
			ln.Close()
			continue
		}
		srv := &http.Server{Handler: h}
		go srv.Serve(ln)
		t.Cleanup(func() { srv.Close() })
	}
	return port
}

func servingPods(ips ...string) []unstructured.Unstructured {
	pods := make([]unstructured.Unstructured, len(ips))
	for i, ip := range ips {
		pods[i].SetName(fmt.Sprintf("pod-%d", i+1))
		if ip != "" {
			_ = unstructured.SetNestedField(pods[i].Object, ip, "status", "podIP")
		}
	}
	return pods
}

func page(running, waiting int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, "vllm:num_requests_running %d\nvllm:num_requests_waiting %d\n", running, waiting)
	}
}

func TestPodMetricsReadsEveryPod(t *testing.T) {
	var _ kube.PodMetrics = (*kube.HTTPPodMetrics)(nil)

	redirected := make(chan struct{}, 1)
	port := podServers(t,
		page(3, 1),
		func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "starting", http.StatusServiceUnavailable) },
		page(0, 0),
		nil,
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/metrics" {
				redirected <- struct{}{}
			}
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		},
	)
	pods := servingPods("127.0.0.1", "127.0.0.2", "127.0.0.3", "127.0.0.4", "127.0.0.5", "")
	got := (&kube.HTTPPodMetrics{Port: port}).Read(context.Background(), pods)
	if len(got) != len(pods) {
		t.Fatalf("got %d loads for %d pods", len(got), len(pods))
	}
	for i, want := range []struct {
		load kube.Load
		err  bool
	}{{kube.Load{Running: 3, Waiting: 1}, false}, {err: true}, {}, {err: true}, {err: true}, {err: true}} {
		if got[i].Pod != pods[i].GetName() || (got[i].Err != nil) != want.err || got[i].Load != want.load {
			t.Errorf("pod %d: got %+v, want load %+v, an error: %v", i+1, got[i], want.load, want.err)
		}
	}
	if len(redirected) != 0 {
		t.Error("a redirect was followed")
	}
	if got := (&kube.HTTPPodMetrics{Port: port}).Read(context.Background(), nil); len(got) != 0 {
		t.Errorf("no pods: got %v", got)
	}
}

// The pods are read together, under one deadline: two that never answer cost 2 s, not 4, and the one
// that does still gives its load.
func TestPodMetricsHaveOneDeadline(t *testing.T) {
	stop := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(stop) }) }
	defer release()
	silent := func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	}
	// Headers at once, and then a page that never ends.
	stalled := func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "vllm:num_requests_running 0\n")
		w.(http.Flusher).Flush()
		silent(w, r)
	}
	port := podServers(t, silent, page(1, 0), stalled)
	start := time.Now()
	got := (&kube.HTTPPodMetrics{Port: port}).Read(context.Background(), servingPods("127.0.0.1", "127.0.0.2", "127.0.0.3"))
	took := time.Since(start)
	release()
	if len(got) != 3 || got[0].Err == nil || got[1].Err != nil || got[1].Load.Running != 1 || got[2].Err == nil {
		t.Errorf("got %+v, want only the second pod's load", got)
	}
	if took < kube.PodMetricsDeadline-200*time.Millisecond || took > kube.PodMetricsDeadline+time.Second {
		t.Errorf("took %s, want about %s", took, kube.PodMetricsDeadline)
	}

	// A caller that gives up sooner is obeyed.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	port = podServers(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	start = time.Now()
	got = (&kube.HTTPPodMetrics{Port: port}).Read(ctx, servingPods("127.0.0.1"))
	if took := time.Since(start); len(got) != 1 || got[0].Err == nil || took > time.Second {
		t.Errorf("a cancelled read: got %+v after %s", got, took)
	}
}
