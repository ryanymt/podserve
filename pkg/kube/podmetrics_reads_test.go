package kube_test

// Two defects found in P05 T6's review that podmetrics_test.go doesn't cover: an empty label block, and
// connections left behind by each read.

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/kube"
)

func TestParseLoadEmptyLabelBlock(t *testing.T) {
	got, err := kube.ParseLoad(strings.NewReader(kube.MetricRunning + "{} 5\n" + kube.MetricWaiting + " 1\n"))
	if err != nil || got.Running != 5 || got.Waiting != 1 {
		t.Errorf("got %+v, %v; want 5 running, 1 waiting", got, err)
	}
}

// The operator reads the pods every few seconds for as long as it runs, so a read must leave nothing behind.
func TestReadLeavesNoConnections(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(kube.MetricRunning + " 0\n" + kube.MetricWaiting + " 0\n"))
	}))
	defer srv.Close()
	host, p, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, _ := strconv.Atoi(p)
	pods := []unstructured.Unstructured{{Object: map[string]any{
		"metadata": map[string]any{"name": "qwen3-8b-0"}, "status": map[string]any{"podIP": host}}}}

	before := runtime.NumGoroutine()
	reader := &kube.HTTPPodMetrics{Port: port}
	for range 50 {
		if got := reader.Read(context.Background(), pods); got[0].Err != nil {
			t.Fatal(got[0].Err)
		}
	}
	left := 0
	for range 40 { // the server's own goroutines take a moment to end
		if left = runtime.NumGoroutine() - before; left < 10 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("%d goroutines left after 50 reads", left)
}
