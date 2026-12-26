package operator_test

// Parked spine test (P06 T3) for T12: `git mv` it to pkg/operator/responder_v04_test.go, unchanged. The
// responder on the pool's port (docs/design/operator.md "The responder", "The readiness probe"; P06 D16, the
// route review's R14): the catch-all's answers word for word, marked "pool", the pool's answers recorded for
// the sleep's wait, and the probe telling the pool's answer from the catch-all's.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

func poolModels() []operator.Model {
	return []operator.Model{
		{Name: "my-qwen", ServedName: "Qwen/Qwen3-8B", Phase: v1alpha1.PhaseIdle, Created: created},
		{Name: "going", ServedName: "going/model", Phase: v1alpha1.PhaseReady, Reason: operator.ReasonGoingIdle, Created: created},
		{Name: "loading", ServedName: "loading/model", Phase: v1alpha1.PhaseDeploying, Start: v1alpha1.StartDeploy, Created: created},
		{Name: "new", ServedName: "new/model", Created: created},
		{Name: "stopped", ServedName: "stopped/model", Phase: v1alpha1.PhaseFailed, Created: created},
	}
}

type poolRequest struct {
	name, method, path, model string
	probe                     bool
}

func (c poolRequest) serve(h http.Handler) *httptest.ResponseRecorder {
	body := ""
	if c.model != "" {
		body = `{"model":"` + c.model + `","prompt":"hi"}`
	}
	req := httptest.NewRequest(c.method, c.path, strings.NewReader(body))
	if c.probe {
		req.Header.Set(platform.ProbeHeader, "true")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

var poolRequests = []poolRequest{
	{"the health check", "GET", "/", "", false},
	{"the model list", "GET", "/v1/models", "", false},
	{"the endpoint picker's metrics", "GET", "/metrics", "", false},
	{"an idle model", "POST", "/v1/completions", "Qwen/Qwen3-8B", false},
	{"a probe of an idle model", "POST", "/v1/completions", "Qwen/Qwen3-8B", true},
	{"a model going idle", "POST", "/v1/chat/completions", "going/model", false},
	{"a model loading", "POST", "/v1/completions", "loading/model", false},
	{"a model with no phase yet", "POST", "/v1/completions", "new/model", false},
	{"a stopped model", "POST", "/v1/completions", "stopped/model", false},
	{"no such model", "POST", "/v1/completions", "nobody/model", false},
	{"no model", "POST", "/v1/completions", "", false},
}

// The pool's responder answers as the catch-all does, word for word, with the header's value "pool".
func TestThePoolsResponderAnswersAsTheCatchAll(t *testing.T) {
	catchAll, pool := operator.Responder(poolModels), operator.Responder(poolModels, operator.ForPool())
	for _, c := range poolRequests {
		a, b := c.serve(catchAll), c.serve(pool)
		if a.Code != b.Code || a.Body.String() != b.Body.String() || a.Header().Get("Retry-After") != b.Header().Get("Retry-After") ||
			a.Header().Get("Content-Type") != b.Header().Get("Content-Type") {
			t.Errorf("%s: the catch-all %d %q, the pool %d %q", c.name, a.Code, a.Body, b.Code, b.Body)
		}
		if got := a.Header().Get(platform.ResponderHeader); got != platform.ResponderCatchAll {
			t.Errorf("%s: the catch-all's %s is %q", c.name, platform.ResponderHeader, got)
		}
		if got := b.Header().Get(platform.ResponderHeader); got != platform.ResponderPool {
			t.Errorf("%s: the pool's %s is %q", c.name, platform.ResponderHeader, got)
		}
	}
}

// v0.4's words for a model that isn't ready: through the pool, a loading model is routed (R14).
func TestTheNotReadyWords(t *testing.T) {
	for _, h := range []http.Handler{operator.Responder(poolModels), operator.Responder(poolModels, operator.ForPool())} {
		for model, phase := range map[string]string{"loading/model": "Deploying", "new/model": "Pending"} {
			rec := poolRequest{method: "POST", path: "/v1/completions", model: model}.serve(h)
			want := `{"error":{"message":"` + fmt.Sprintf(operator.MsgModelNotReady, model, phase) +
				`","type":"ServiceUnavailableError","param":"model","code":"model_not_ready"}}` + "\n"
			if rec.Code != 503 || rec.Body.String() != want || rec.Header().Get("Retry-After") != "30" {
				t.Errorf("%s: %d %q", model, rec.Code, rec.Body)
			}
		}
	}
	if want := "The model 'Qwen/Qwen3-8B' isn't ready to answer yet (phase Deploying); retry in a moment."; fmt.Sprintf(operator.MsgModelNotReady, "Qwen/Qwen3-8B", "Deploying") != want {
		t.Errorf("MsgModelNotReady: %q", operator.MsgModelNotReady)
	}
}

// The pool's responder records each answer about a deployed model, probes included; it wakes and counts as the
// catch-all does.
func TestWhatThePoolsResponderTells(t *testing.T) {
	var pooled, requested, answered []string
	h := operator.Responder(poolModels, operator.ForPool(),
		operator.OnPool(func(n string) { pooled = append(pooled, n) }),
		operator.OnRequest(func(n string) { requested = append(requested, n) }),
		operator.OnAnswer(func(n, code string) { answered = append(answered, n+" "+code) }))
	for _, c := range poolRequests {
		c.serve(h)
	}
	if got := strings.Join(pooled, ", "); got != "my-qwen, my-qwen, going, loading, new, stopped" {
		t.Errorf("the pool answered for: %s", got)
	}
	if got := strings.Join(requested, ", "); got != "my-qwen, going" {
		t.Errorf("woken or kept up: %s", got)
	}
	if got := strings.Join(answered, ", "); got != "my-qwen model_waking, going model_not_ready, loading model_not_ready, new model_not_ready, stopped model_stopped" {
		t.Errorf("counted: %s", got)
	}

	// The catch-all never calls OnPool.
	pooled = nil
	catchAll := operator.Responder(poolModels, operator.OnPool(func(n string) { pooled = append(pooled, n) }))
	for _, c := range poolRequests {
		c.serve(catchAll)
	}
	if len(pooled) != 0 {
		t.Errorf("the catch-all called OnPool for %v", pooled)
	}
}

// The probe tells an answer through the pool from the catch-all's, by the header's value; any value is the
// responder's.
func TestTheProbeKnowsThePool(t *testing.T) {
	value := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if value != "" {
			w.Header().Set(platform.ResponderHeader, value)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	p := operator.HTTPProber(srv.Client())
	address := strings.TrimPrefix(srv.URL, "http://")
	hit := fmt.Sprintf(operator.MsgResponderHit, 503)
	for _, c := range []struct {
		value string
		want  operator.ProbeResult
	}{
		{platform.ResponderPool, operator.ProbeResult{Responder: true, Pool: true, Status: 503, Message: hit}},
		{platform.ResponderCatchAll, operator.ProbeResult{Responder: true, Status: 503, Message: hit}},
		{"something else", operator.ProbeResult{Responder: true, Status: 503, Message: hit}},
		{"", operator.ProbeResult{Status: 503, Message: fmt.Sprintf(operator.MsgOtherStatus, 503)}},
	} {
		value = c.value
		if got := p.Probe(context.Background(), address, "text", "Qwen/Qwen3-8B"); got != c.want {
			t.Errorf("%q: got %+v, want %+v", c.value, got, c.want)
		}
	}
}

// A probe that was sent and got no answer before its deadline is a timeout: a backend took it and kept it. A
// connection that fails isn't.
func TestAProbeThatTimesOut(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	p := operator.HTTPProber(srv.Client())
	transport := strings.TrimSuffix(operator.MsgTransport, "%s")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if got := p.Probe(ctx, strings.TrimPrefix(srv.URL, "http://"), "text", "Qwen/Qwen3-8B"); !got.Timeout || got.Reached || got.Responder ||
		got.Status != 0 || !strings.HasPrefix(got.Message, transport) {
		t.Errorf("a backend that keeps the probe: %+v", got)
	}

	closed := httptest.NewServer(http.NotFoundHandler())
	address := strings.TrimPrefix(closed.URL, "http://")
	closed.Close()
	if got := p.Probe(context.Background(), address, "text", "Qwen/Qwen3-8B"); got.Timeout || got.Reached || !strings.HasPrefix(got.Message, transport) {
		t.Errorf("a refused connection: %+v", got)
	}
}
