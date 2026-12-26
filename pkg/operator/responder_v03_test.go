package operator_test

// Parked spine test (P05 T3) for T13: `git mv` it to pkg/operator/responder_v03_test.go, unchanged. What the
// responder says of a model that sleeps, wakes or is going to sleep, whom it tells, and how it knows the
// operator's own probes (docs/design/operator.md, "The responder" and "The readiness probe"; P05 D6, D7, D10). It
// uses respond of serve_test.go.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

func TestTheResponderAndAModelThatSleeps(t *testing.T) {
	const (
		waking = `{"error":{"message":"The model 'Qwen/Qwen3-8B' was asleep and is starting, which takes minutes; retry in a moment.","type":"ServiceUnavailableError","param":"model","code":"model_waking"}}` + "\n"
		going  = `{"error":{"message":"The model 'Qwen/Qwen3-8B' was going to sleep and stays up for this request; retry in a moment.","type":"ServiceUnavailableError","param":"model","code":"model_not_ready"}}` + "\n"
		asIs   = `{"error":{"message":"The model 'Qwen/Qwen3-8B' isn't ready to answer yet (phase %); retry in a moment.","type":"ServiceUnavailableError","param":"model","code":"model_not_ready"}}` + "\n"
		over   = `{"error":{"message":"The model 'Qwen/Qwen3-8B' has stopped; deploy it again to serve it.","type":"ServiceUnavailableError","param":"model","code":"model_stopped"}}` + "\n"
	)
	for name, c := range map[string]struct {
		phase  v1alpha1.Phase
		reason string
		start  v1alpha1.StartKind
		body   string
		code   string
		wanted bool // the reconciler is told
	}{
		"asleep":                         {v1alpha1.PhaseIdle, "", "", waking, operator.CodeWaking, true},
		"asleep after a wake failed":     {v1alpha1.PhaseIdle, "FailedScaleUp", v1alpha1.StartWake, waking, operator.CodeWaking, true},
		"asleep after a recovery failed": {v1alpha1.PhaseIdle, "FailedScaleUp", v1alpha1.StartRecover, waking, operator.CodeWaking, true},
		"being woken":                    {v1alpha1.PhaseDeploying, "TriggeredScaleUp", v1alpha1.StartWake, waking, operator.CodeWaking, false},
		"being woken, its route settling": {v1alpha1.PhaseDeploying, operator.ReasonRouteNotReady, v1alpha1.StartWake, waking,
			operator.CodeWaking, false},
		"going to sleep":        {v1alpha1.PhaseReady, operator.ReasonGoingIdle, "", going, operator.CodeNotReady, true},
		"Ready, not routed":     {v1alpha1.PhaseReady, "", "", strings.Replace(asIs, "%", "Ready", 1), operator.CodeNotReady, false},
		"a pod can't scale out": {v1alpha1.PhaseReady, "FailedScaleUp", "", strings.Replace(asIs, "%", "Ready", 1), operator.CodeNotReady, false},
		"being deployed":        {v1alpha1.PhaseDeploying, "", v1alpha1.StartDeploy, strings.Replace(asIs, "%", "Deploying", 1), operator.CodeNotReady, false},
		"recovering":            {v1alpha1.PhaseDeploying, "", v1alpha1.StartRecover, strings.Replace(asIs, "%", "Deploying", 1), operator.CodeNotReady, false},
		"stopped in a wake":     {v1alpha1.PhaseFailed, "", v1alpha1.StartWake, over, operator.CodeStopped, false},
		"stopped":               {v1alpha1.PhaseFailed, "", "", over, operator.CodeStopped, false},
	} {
		t.Run(name, func(t *testing.T) {
			var requested, answered []string
			h := operator.Responder(func() []operator.Model {
				return []operator.Model{
					{Name: "another", ServedName: "another/model", Phase: v1alpha1.PhaseIdle},
					{Name: "my-qwen", ServedName: "Qwen/Qwen3-8B", Phase: c.phase, Reason: c.reason, Start: c.start, Created: created},
				}
			}, operator.OnRequest(func(n string) { requested = append(requested, n) }),
				operator.OnAnswer(func(n, code string) { answered = append(answered, n+" "+code) }))
			check := func(rec *httptest.ResponseRecorder) {
				t.Helper()
				if rec.Code != 503 || rec.Body.String() != c.body || rec.Header().Get("Content-Type") != "application/json" {
					t.Errorf("got %d %s\nwant 503 %s", rec.Code, rec.Body.String(), c.body)
				}
				if ra, want := rec.Header().Get("Retry-After"), map[bool]string{true: "", false: "30"}[c.code == operator.CodeStopped]; ra != want {
					t.Errorf("Retry-After %q, want %q", ra, want)
				}
			}
			check(respond(t, h, "POST", "/v1/chat/completions", "Qwen/Qwen3-8B", `{"model":"Qwen/Qwen3-8B"}`))
			check(respond(t, h, "POST", "/v1/completions", "", `{"model":"Qwen/Qwen3-8B"}`)) // no router in front
			want := ""
			if c.wanted {
				want = "my-qwen my-qwen"
			}
			if got := strings.Join(requested, " "); got != want {
				t.Errorf("requested %q, want %q: the ModelService's name, once for each request", got, want)
			}
			if got, want := strings.Join(answered, ", "), "my-qwen "+c.code+", my-qwen "+c.code; got != want {
				t.Errorf("counted %q, want %q", got, want)
			}

			// The operator's own probe gets the same answer, and wakes and counts nothing.
			requested, answered = nil, nil
			for _, value := range []string{"true", ""} {
				req := httptest.NewRequest("POST", "/v1/completions", strings.NewReader(`{"model":"Qwen/Qwen3-8B"}`))
				req.Header.Set(platform.ProbeHeader, value)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				check(rec)
			}
			if len(requested)+len(answered) != 0 {
				t.Errorf("a probe: requested %v, counted %v", requested, answered)
			}
		})
	}
}

// Requests that aren't about a deployed model wake nothing and are never counted: their names are the client's.
func TestTheResponderCountsOnlyDeployedModels(t *testing.T) {
	h := operator.Responder(func() []operator.Model {
		return []operator.Model{{Name: "my-qwen", ServedName: "Qwen/Qwen3-8B", Phase: v1alpha1.PhaseIdle, Created: created}}
	}, operator.OnRequest(func(n string) { t.Errorf("requested %q", n) }),
		operator.OnAnswer(func(n, code string) { t.Errorf("counted %q %s", n, code) }))
	respond(t, h, "GET", "/", "", "")
	respond(t, h, "GET", "/v1/models", "", "")
	respond(t, h, "GET", "/v1/models", "Qwen/Qwen3-8B", "")
	respond(t, h, "POST", "/v1/completions", "", `{"prompt":"x"}`)
	respond(t, h, "POST", "/v1/completions", "my-qwen", "") // the ModelService's name isn't the model's
	respond(t, h, "POST", "/v1/completions", "no/such-model", "")
}

// Without options the responder answers a sleeping model all the same.
func TestTheResponderWithoutItsOptions(t *testing.T) {
	h := operator.Responder(func() []operator.Model {
		return []operator.Model{{Name: "my-qwen", ServedName: "Qwen/Qwen3-8B", Phase: v1alpha1.PhaseIdle, Created: created}}
	})
	if rec := respond(t, h, "POST", "/v1/completions", "Qwen/Qwen3-8B", ""); rec.Code != 503 || !strings.Contains(rec.Body.String(), `"code":"model_waking"`) {
		t.Errorf("got %d %s", rec.Code, rec.Body.String())
	}
}

// The probe marks itself, and says when it was the responder that answered.
func TestTheProbeKnowsTheResponder(t *testing.T) {
	var marks []string
	status, fromResponder := 200, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		marks = append(marks, r.Header.Get(platform.ProbeHeader))
		if fromResponder {
			w.Header().Set(platform.ResponderHeader, "true")
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	p := operator.HTTPProber(srv.Client())
	address := strings.TrimPrefix(srv.URL, "http://")
	for _, c := range []struct {
		status             int
		fromResponder      bool
		reached, responder bool
	}{
		{200, false, true, false},
		{503, false, false, false}, // the load balancer's own
		{503, true, false, true},
		{200, true, false, true},
	} {
		status, fromResponder = c.status, c.fromResponder
		if r := p.Probe(context.Background(), address, "text", "Qwen/Qwen3-8B"); r.Reached != c.reached || r.Responder != c.responder {
			t.Errorf("%d (responder %v): got %+v", c.status, c.fromResponder, r)
		}
	}
	if strings.Join(marks, " ") != "true true true true" {
		t.Errorf("%s on the probes: %q, want true on each", platform.ProbeHeader, marks)
	}
	srv.Close()
	if r := p.Probe(context.Background(), address, "text", "Qwen/Qwen3-8B"); r.Reached || r.Responder {
		t.Errorf("no answer is neither: %+v", r)
	}
}
