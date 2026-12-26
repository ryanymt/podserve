package operator_test

// Parked spine test (P03 T10) for P03 T15: `git mv` it to pkg/operator/serve_test.go, unchanged.
// The operator pod's servers and its readiness probe (docs/design/operator.md "The responder", "The
// forwarder", "The readiness probe"; D11, D12, D19): the responder's answers word for word, the TCP
// forwarder relaying to the target it reads per connection, and the probe telling the model's answer
// from the responder's.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

var created = time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

func models() []operator.Model {
	return []operator.Model{
		{ServedName: "Qwen/Qwen3-8B", Phase: v1alpha1.PhaseDeploying, Created: created},
		{ServedName: "Qwen/Qwen3-1.7B", Phase: "", Created: created.Add(time.Minute)},
	}
}

func respond(t *testing.T, h http.Handler, method, path, header, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if header != "" {
		req.Header.Set(platform.ModelHeader, header)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get(platform.ResponderHeader) != "true" {
		t.Errorf("%s %s: every answer carries %s: true", method, path, platform.ResponderHeader)
	}
	return rec
}

func TestResponderAnswers(t *testing.T) {
	h := operator.Responder(models)
	jsonType := "application/json"
	for _, c := range []struct {
		name, method, path, header, body string
		status                           int
		contentType, want, retryAfter    string
	}{
		{"health check", "GET", "/", "", "", 200, "text/plain", "ok", ""},
		{"model list", "GET", "/v1/models", "", "", 200, jsonType,
			`{"object":"list","data":[{"id":"Qwen/Qwen3-1.7B","object":"model","created":1796032860,"owned_by":"podserve"},{"id":"Qwen/Qwen3-8B","object":"model","created":1796032800,"owned_by":"podserve"}]}` + "\n", ""},
		{"deployed, not routed (header)", "POST", "/v1/chat/completions", "Qwen/Qwen3-8B", `{"model":"Qwen/Qwen3-8B"}`, 503, jsonType,
			`{"error":{"message":"The model 'Qwen/Qwen3-8B' isn't ready to answer yet (phase Deploying); retry in a moment.","type":"ServiceUnavailableError","param":"model","code":"model_not_ready"}}` + "\n", "30"},
		{"deployed, no phase yet (body)", "POST", "/v1/completions", "", `{"prompt":"x","model":"Qwen/Qwen3-1.7B"}`, 503, jsonType,
			`{"error":{"message":"The model 'Qwen/Qwen3-1.7B' isn't ready to answer yet (phase Pending); retry in a moment.","type":"ServiceUnavailableError","param":"model","code":"model_not_ready"}}` + "\n", "30"},
		{"the header wins over the body", "POST", "/v1/chat/completions", "no-such-model", `{"model":"Qwen/Qwen3-8B"}`, 404, jsonType,
			`{"error":{"message":"The model 'no-such-model' does not exist. Deployed models: Qwen/Qwen3-1.7B, Qwen/Qwen3-8B.","type":"NotFoundError","param":"model","code":"model_not_found"}}` + "\n", ""},
		{"no model", "POST", "/v1/chat/completions", "", `{"messages":[]}`, 400, jsonType,
			`{"error":{"message":"The request names no model.","type":"BadRequestError","param":"model","code":"model_required"}}` + "\n", ""},
		{"not JSON", "POST", "/v1/chat/completions", "", `not json`, 400, jsonType,
			`{"error":{"message":"The request names no model.","type":"BadRequestError","param":"model","code":"model_required"}}` + "\n", ""},
		{"anything else", "GET", "/metrics", "", "", 404, jsonType,
			`{"error":{"message":"Unknown request: GET /metrics.","type":"NotFoundError","param":null,"code":"not_found"}}` + "\n", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := respond(t, h, c.method, c.path, c.header, c.body)
			if rec.Code != c.status {
				t.Errorf("status: got %d, want %d", rec.Code, c.status)
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, c.contentType) {
				t.Errorf("Content-Type: got %q, want %s", ct, c.contentType)
			}
			if got := rec.Body.String(); got != c.want {
				t.Errorf("body:\n got %s\nwant %s", got, c.want)
			}
			if got := rec.Header().Get("Retry-After"); got != c.retryAfter {
				t.Errorf("Retry-After: got %q, want %q", got, c.retryAfter)
			}
		})
	}
}

// A stopped model (phase Failed) gets a 503 with no Retry-After: retrying won't help until it is
// deployed again. The answer never carries the status's message (master review of T10).
func TestResponderForAStoppedModel(t *testing.T) {
	h := operator.Responder(func() []operator.Model {
		return []operator.Model{{ServedName: "Qwen/Qwen3-8B", Phase: v1alpha1.PhaseFailed, Created: created}}
	})
	rec := respond(t, h, "POST", "/v1/chat/completions", "Qwen/Qwen3-8B", `{"model":"Qwen/Qwen3-8B"}`)
	want := `{"error":{"message":"The model 'Qwen/Qwen3-8B' has stopped; deploy it again to serve it.","type":"ServiceUnavailableError","param":"model","code":"model_stopped"}}` + "\n"
	if rec.Code != 503 || rec.Body.String() != want {
		t.Errorf("stopped model: got %d %s", rec.Code, rec.Body.String())
	}
	if ra := rec.Header().Get("Retry-After"); ra != "" {
		t.Errorf("stopped model: want no Retry-After, got %q", ra)
	}
}

func TestResponderWithNoModels(t *testing.T) {
	h := operator.Responder(func() []operator.Model { return nil })
	rec := respond(t, h, "POST", "/v1/chat/completions", "Qwen/Qwen3-8B", "")
	want := `{"error":{"message":"The model 'Qwen/Qwen3-8B' does not exist. No models are deployed.","type":"NotFoundError","param":"model","code":"model_not_found"}}` + "\n"
	if rec.Code != 404 || rec.Body.String() != want {
		t.Errorf("no models: got %d %s", rec.Code, rec.Body.String())
	}
	rec = respond(t, h, "GET", "/v1/models", "", "")
	if rec.Body.String() != `{"object":"list","data":[]}`+"\n" {
		t.Errorf("empty list: got %s", rec.Body.String())
	}
}

// syncBuffer is a log sink safe for the forwarder's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func TestForwardRelaysToTheTargetPerConnection(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	target := ""
	logs := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- operator.Forward(ctx, l, func() string { mu.Lock(); defer mu.Unlock(); return target },
			slog.New(slog.NewJSONHandler(logs, nil)))
	}()

	// No address yet: the connection closes at once, and the log says why.
	c, err := net.DialTimeout("tcp", l.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, err := c.Read(make([]byte, 1)); n != 0 || err == nil {
		t.Errorf("no address: want the connection closed, got %d bytes, %v", n, err)
	}
	c.Close()
	if !strings.Contains(logs.String(), operator.NoAddressLog) {
		t.Errorf("no address: want %q in the log, got %s", operator.NoAddressLog, logs.String())
	}

	// With an address, each new connection reads it and relays both ways.
	mu.Lock()
	target = echo.Addr().String()
	mu.Unlock()
	c, err = net.DialTimeout("tcp", l.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Write([]byte("hello gateway")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len("hello gateway"))
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "hello gateway" {
		t.Errorf("relay: got %q, %v", buf, err)
	}
	c.Close()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Forward after ctx ends: want nil, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Error("Forward didn't return after ctx ended")
	}
}

func TestHTTPProber(t *testing.T) {
	type seen struct {
		method, path, contentType, body string
	}
	var mu sync.Mutex
	var got []seen
	status, responder := 200, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, seen{r.Method, r.URL.Path, r.Header.Get("Content-Type"), string(b)})
		st, resp := status, responder
		mu.Unlock()
		if resp {
			w.Header().Set(platform.ResponderHeader, "true")
		}
		w.WriteHeader(st)
	}))
	defer srv.Close()
	address := strings.TrimPrefix(srv.URL, "http://")
	p := operator.HTTPProber(srv.Client())
	ctx := context.Background()

	if r := p.Probe(ctx, address, "text", "Qwen/Qwen3-8B"); !r.Reached || r.Status != 200 {
		t.Errorf("200 from the model: want Reached, got %+v", r)
	}
	if len(got) != 1 || got[0] != (seen{"POST", "/v1/completions", "application/json", `{"model":"Qwen/Qwen3-8B","prompt":"ping","max_tokens":1}`}) {
		t.Errorf("the probe request: got %+v", got)
	}

	for _, c := range []struct {
		status    int
		responder bool
		want      string
	}{
		{503, true, fmt.Sprintf(operator.MsgResponderHit, 503)},
		{200, true, fmt.Sprintf(operator.MsgResponderHit, 200)},
		{404, false, fmt.Sprintf(operator.MsgOtherStatus, 404)},
		{500, false, fmt.Sprintf(operator.MsgOtherStatus, 500)},
	} {
		mu.Lock()
		status, responder = c.status, c.responder
		mu.Unlock()
		r := p.Probe(ctx, address, "text", "Qwen/Qwen3-8B")
		if r.Reached || r.Status != c.status || r.Message != c.want {
			t.Errorf("%d (responder %v): got %+v, want not reached with %q", c.status, c.responder, r, c.want)
		}
	}

	dead, _ := net.Listen("tcp", "127.0.0.1:0")
	deadAddr := dead.Addr().String()
	dead.Close()
	r := p.Probe(ctx, deadAddr, "text", "Qwen/Qwen3-8B")
	if r.Reached || r.Status != 0 || !strings.HasPrefix(r.Message, "the gateway didn't answer: ") {
		t.Errorf("nothing listening: got %+v", r)
	}
}
