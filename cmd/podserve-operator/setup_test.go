package main

// Parked spine test (P04 T1) for P04 T4: `git mv` it to cmd/podserve-operator/setup_test.go,
// unchanged. The operator's stderr is JSON lines only (docs/design/operator.md, "Logs"; D4). V6
// happened because no test looked at the wiring, so this one calls the functions run() itself uses:
// setupLogging, then newKube with a base rest.Config. A local server answers both clients with
// Warning headers, as GKE's API server does, and every line that comes out is checked.

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
)

// syncBuffer is a writer the loggers may share between goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

// take returns what was written since the last take, as parsed JSON lines.
func (s *syncBuffer) take(t *testing.T) []map[string]any {
	t.Helper()
	s.mu.Lock()
	text := s.b.String()
	s.b.Reset()
	s.mu.Unlock()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Errorf("a line that isn't JSON: %q", l)
			continue
		}
		for _, k := range []string{"ts", "level", "msg"} {
			if _, ok := m[k]; !ok {
				t.Errorf("a line without %q: %s", k, l)
			}
		}
		if _, ok := m["time"]; ok {
			t.Errorf(`the time is "ts", not "time": %s`, l)
		}
		out = append(out, m)
	}
	return out
}

// logTo runs setupLogging on a buffer and puts the process's loggers back after the test.
func logTo(t *testing.T) (*slog.Logger, *syncBuffer) {
	t.Helper()
	def, w, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(def)
		log.SetOutput(w)
		log.SetFlags(flags)
		klog.ClearLogger()
	})
	buf := &syncBuffer{}
	logger := setupLogging(buf)
	if logger == nil {
		t.Fatal("setupLogging returned no logger")
	}
	return logger, buf
}

func hasText(m map[string]any, text string) bool {
	b, _ := json.Marshal(m)
	return strings.Contains(string(b), text)
}

func TestEveryLineIsJSON(t *testing.T) {
	logger, buf := logTo(t)
	for _, c := range []struct {
		name  string
		write func()
	}{
		{"the returned logger", func() { logger.Info("from the operator", "model", "qwen3-8b") }},
		{"slog's default", func() { slog.Warn("from the operator") }},
		{"klog, as client-go's reflectors log a watch error", func() { klog.ErrorS(http.ErrServerClosed, "from the operator") }},
		{"klog, unstructured", func() { klog.Warningf("from the %s", "operator") }},
		{"the log package, as http.Server logs", func() { log.Printf("http: from the %s", "operator") }},
	} {
		c.write()
		klog.Flush()
		if lines := buf.take(t); len(lines) != 1 || !hasText(lines[0], "from the operator") {
			t.Errorf("%s: want one JSON line with the text, got %v", c.name, lines)
		}
	}
}

func TestTheClientsLogTheAPIsWarnings(t *testing.T) {
	logger, buf := logTo(t)
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		w.Header().Add("Warning", `299 - "autopilot-default-resources-mutator:Autopilot updated Deployment podserve/qwen3-8b"`)
		w.Header().Add("Warning", `299 - "gateway.networking.k8s.io/v1alpha2 is deprecated"`)
		if strings.HasSuffix(r.URL.Path, "/log") {
			_, _ = w.Write([]byte("last line\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"podserve.dev/v1alpha1","kind":"ModelService","metadata":{"name":"qwen3-8b","namespace":"podserve"}}`))
	}))
	defer srv.Close()

	kc, err := newKube(&rest.Config{Host: srv.URL}, logger)
	if err != nil {
		t.Fatal(err)
	}
	if kc.Dynamic == nil || kc.Logs == nil {
		t.Fatal("newKube builds both clients: the dynamic one and the pod-log reader")
	}
	for _, c := range []struct {
		name string
		call func() error
	}{
		{"the dynamic client", func() error { _, err := kc.Get(context.Background(), "qwen3-8b"); return err }},
		{"the pod-log reader", func() error {
			_, err := kc.Logs.PreviousLog(context.Background(), "qwen3-8b-0", "vllm", 20)
			return err
		}},
	} {
		requests = nil
		if err := c.call(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if len(requests) != 1 {
			t.Fatalf("%s: want one request to the server, got %v", c.name, requests)
		}
		lines := buf.take(t)
		if len(lines) != 1 || lines[0]["level"] != "WARN" || !hasText(lines[0], "gateway.networking.k8s.io/v1alpha2 is deprecated") {
			t.Errorf("%s: want one WARN line, the deprecation, and nothing about Autopilot, got %v", c.name, lines)
		}
	}
}
