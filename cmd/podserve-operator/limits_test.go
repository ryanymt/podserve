package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/rest"
)

// The operator's limit on Kubernetes API requests (docs/design/operator.md, "Runtime"; the owner, 2026-12-17).
func TestTheAPILimit(t *testing.T) {
	logger, _ := logTo(t)
	base := &rest.Config{}
	if cfg := clientConfig(base, logger); cfg.QPS != 20 || cfg.Burst != 40 {
		t.Errorf("QPS %v and Burst %d, want 20 and 40", cfg.QPS, cfg.Burst)
	}
	if base.QPS != 0 || base.Burst != 0 || base.WarningHandler != nil {
		t.Errorf("the caller's config was changed: %+v", base)
	}

	// newKube's client has that limit: 40 requests go out at once. With client-go's default they take 6 s.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"podserve.dev/v1alpha1","kind":"ModelService","metadata":{"name":"qwen3-8b","namespace":"podserve"}}`))
	}))
	defer srv.Close()
	kc, err := newKube(&rest.Config{Host: srv.URL}, logger)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := kc.Get(context.Background(), "qwen3-8b"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("40 requests took %v: the client doesn't have the limit", took)
	}
}
