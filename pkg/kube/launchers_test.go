package kube_test

// Parked spine test (P06 T3) for T13: `git mv` it to pkg/kube/launchers_test.go, unchanged. kube.HTTPLaunchers
// against pods on 127.0.0.x (docs/design/platform.md "The launcher"; operator.md "The label pool", "ModelCache";
// P06 D13, D16): GET /report, POST /drain and POST /undrain at each pod's IP, all under one deadline; and the
// fetch Job's bytes from its done event. It uses podServers and servingPods of podmetrics_test.go, and newHarness and fetchJob of kube_test.go.

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

// A launcher's report as T7's launcher writes it.
const launcherReport = `{"envHash":"3f9a","cacheKey":"c-8b-l4-1","compileCache":{"state":"stored","bytes":734003200,"seconds":12.5,"error":""},` +
	`"readAhead":{"state":"done","files":5,"bytes":16400000000,"seconds":7.24},` +
	`"engine":{"starts":1,"pid":42,"started":true,"ready":true,"draining":false,"terminating":false}}`

func reportPage(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/report" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
}

func TestLaunchersReadEveryReport(t *testing.T) {
	port := podServers(t,
		reportPage(launcherReport),
		func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "starting", http.StatusServiceUnavailable) },
		reportPage("<html>not a report</html>"),
		nil,
	)
	pods := servingPods("127.0.0.1", "127.0.0.2", "127.0.0.3", "127.0.0.4", "")
	got := (&kube.HTTPLaunchers{Port: port}).Reports(context.Background(), pods)
	if len(got) != len(pods) {
		t.Fatalf("got %d reports for %d pods", len(got), len(pods))
	}
	want := kube.Report{EnvHash: "3f9a", CacheKey: "c-8b-l4-1",
		CompileCache: kube.ReportCompileCache{State: "stored", Bytes: 734003200, Seconds: 12.5},
		ReadAhead:    kube.ReportReadAhead{State: "done", Files: 5, Bytes: 16400000000, Seconds: 7.24},
		Engine:       kube.ReportEngine{Starts: 1, PID: 42, Started: true, Ready: true}}
	if got[0].Pod != "pod-1" || got[0].Err != nil || got[0].Report != want {
		t.Errorf("pod 1: got %+v\nwant %+v", got[0], want)
	}
	for i := 1; i < len(pods); i++ {
		if got[i].Pod != pods[i].GetName() || got[i].Err == nil || got[i].Report != (kube.Report{}) {
			t.Errorf("pod %d (a 503, a page that isn't a report, nothing listening, no IP): got %+v, want an error", i+1, got[i])
		}
	}
	if got := (&kube.HTTPLaunchers{Port: port}).Reports(context.Background(), nil); len(got) != 0 {
		t.Errorf("no pods: got %v", got)
	}
}

func TestLaunchersDrainEveryPod(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	record := func(ok bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seen = append(seen, r.Host[:strings.LastIndex(r.Host, ":")]+" "+r.Method+" "+r.URL.Path)
			mu.Unlock()
			if !ok {
				http.Error(w, "busy", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte("ok\n"))
		}
	}
	port := podServers(t, record(true), record(true), record(false))
	l := &kube.HTTPLaunchers{Port: port}
	sorted := func() string {
		mu.Lock()
		defer mu.Unlock()
		out := append([]string(nil), seen...)
		for i := range out {
			for j := i + 1; j < len(out); j++ {
				if out[j] < out[i] {
					out[i], out[j] = out[j], out[i]
				}
			}
		}
		seen = nil
		return strings.Join(out, ", ")
	}

	if err := l.Drain(context.Background(), servingPods("127.0.0.1", "127.0.0.2"), true); err != nil {
		t.Errorf("two pods that answer 200: %v", err)
	}
	if got := sorted(); got != "127.0.0.1 POST /drain, 127.0.0.2 POST /drain" {
		t.Errorf("drained: %s", got)
	}
	if err := l.Drain(context.Background(), servingPods("127.0.0.1", "127.0.0.2"), false); err != nil {
		t.Errorf("undrain: %v", err)
	}
	if got := sorted(); got != "127.0.0.1 POST /undrain, 127.0.0.2 POST /undrain" {
		t.Errorf("undrained: %s", got)
	}

	// A pod that fails is named, and every pod is asked all the same.
	pods := servingPods("127.0.0.3", "127.0.0.1", "")
	err := l.Drain(context.Background(), pods, true)
	if err == nil || !strings.Contains(err.Error(), "pod-1") {
		t.Errorf("a pod answering 500: want an error naming pod-1, got %v", err)
	}
	if got := sorted(); got != "127.0.0.1 POST /drain, 127.0.0.3 POST /drain" {
		t.Errorf("every pod is asked: %s", got)
	}
	if err := l.Drain(context.Background(), servingPods(""), true); err == nil || !strings.Contains(err.Error(), "pod-1") {
		t.Errorf("a pod with no IP: want an error naming it, got %v", err)
	}
	if err := l.Drain(context.Background(), nil, true); err != nil {
		t.Errorf("no pods: %v", err)
	}
}

// The pods are asked together, under one deadline: two that never answer cost LauncherDeadline, not twice it.
func TestLaunchersHaveOneDeadline(t *testing.T) {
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
	port := podServers(t, silent, silent, reportPage(launcherReport))
	pods := servingPods("127.0.0.1", "127.0.0.2", "127.0.0.3")
	l := &kube.HTTPLaunchers{Port: port}

	begun := time.Now()
	got := l.Reports(context.Background(), pods)
	if took := time.Since(begun); took > kube.LauncherDeadline+time.Second {
		t.Errorf("the reports took %s, want about %s", took, kube.LauncherDeadline)
	}
	if got[0].Err == nil || got[1].Err == nil || got[2].Err != nil || got[2].Report.CacheKey != "c-8b-l4-1" {
		t.Errorf("got %+v", got)
	}
	begun = time.Now()
	if err := l.Drain(context.Background(), pods[:2], true); err == nil {
		t.Error("two pods that don't answer: want an error")
	}
	if took := time.Since(begun); took > kube.LauncherDeadline+time.Second {
		t.Errorf("the drain took %s, want about %s", took, kube.LauncherDeadline)
	}
}

// Port 0 is the launcher's port.
func TestLaunchersDefaultPort(t *testing.T) {
	var asked string
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		asked = r.URL.Host
		return nil, context.Canceled
	})}
	(&kube.HTTPLaunchers{Client: client}).Reports(context.Background(), servingPods("10.0.0.9"))
	if want := "10.0.0.9:" + strconv.Itoa(platform.LauncherPort); asked != want {
		t.Errorf("asked %q, want %q", asked, want)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A copied fetch's bytes come from its done event (platform.md "The fetch Job interface").
func TestTheFetchJobsBytes(t *testing.T) {
	for msg, want := range map[string]int64{
		`{"event":"done","files":5,"bytes":16400000000,"seconds":41.5}`: 16400000000,
		`{"event":"done"}`:   0,
		`{"event":"cached"}`: 0,
		`not json`:           0,
	} {
		h := newHarness()
		job := fetchJob("Qwen/Qwen3-8B", sha)
		if err := h.client.CreateFetchJob(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		if err := h.cluster.CompleteJobWithMessage(ns, job.Name, msg); err != nil {
			t.Fatal(err)
		}
		st, err := h.client.FetchJobState(context.Background(), job.Name)
		if err != nil {
			t.Fatal(err)
		}
		if st.Bytes != want || st.Phase != kube.JobComplete {
			t.Errorf("%s: %+v, want bytes %d", msg, st, want)
		}
	}
}
