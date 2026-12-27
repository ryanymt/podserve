package operator_test

// Spine test (P08 T3) for T11: `git mv` it to pkg/operator/responder_v06_test.go, unchanged. The responder's part of
// the adapters (docs/design/operator.md "The responder"): the endpoints closed before any lookup, an adapter's answers and
// its base woken for it, the two lists, and the base-model header never read.

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

func loraModels() []operator.Model {
	return []operator.Model{
		{Name: "up", ServedName: "org/up", Phase: v1alpha1.PhaseReady, Created: created},
		{Name: "asleep", ServedName: "org/asleep", Phase: v1alpha1.PhaseIdle, Created: created},
		{Name: "waking", ServedName: "org/waking", Phase: v1alpha1.PhaseDeploying, Start: v1alpha1.StartWake, Created: created},
		{Name: "going", ServedName: "org/going", Phase: v1alpha1.PhaseReady, Reason: operator.ReasonGoingIdle, Created: created},
		{Name: "stopped", ServedName: "org/stopped", Phase: v1alpha1.PhaseFailed, Created: created},
	}
}

func loraAdapters() []operator.Adapter {
	at := created.Add(time.Hour)
	return []operator.Adapter{
		{Name: "a1", ServedName: "a-loading", Base: "up", Phase: v1alpha1.AdapterLoading, Created: at},
		{Name: "a2", ServedName: "a-failed", Base: "asleep", Phase: v1alpha1.AdapterFailed, Reason: v1alpha1.AdapterLoadFailed, Created: at},
		{Name: "a3", ServedName: "a-asleep", Base: "asleep", Phase: v1alpha1.AdapterIdle, Created: at},
		{Name: "a4", ServedName: "a-waking", Base: "waking", Phase: v1alpha1.AdapterPending, Reason: v1alpha1.AdapterBaseNotReady, Created: at},
		{Name: "a5", ServedName: "a-going", Base: "going", Phase: v1alpha1.AdapterReady, Created: at},
		{Name: "a6", ServedName: "a-stopped", Base: "stopped", Phase: v1alpha1.AdapterPending, Reason: v1alpha1.AdapterBaseNotReady, Created: at},
		{Name: "a7", ServedName: "a-orphan", Base: "nobody", Phase: v1alpha1.AdapterPending, Reason: v1alpha1.AdapterBaseMissing, Created: at},
		{Name: "a8", ServedName: "org/up", Base: "asleep", Phase: v1alpha1.AdapterFailed, Reason: v1alpha1.AdapterNameTaken, Created: at},
		{Name: "a9", ServedName: "a-new", Base: "up", Created: at},
		{Name: "b1", ServedName: "a-asleep", Base: "up", Phase: v1alpha1.AdapterFailed, Reason: v1alpha1.AdapterNameTaken, Created: at},
	}
}

// told is a responder with every hook recorded: "woken NAME", "answered NAME CODE", "pooled NAME".
func told(pool bool) (http.Handler, *[]string) {
	var calls []string
	opts := []operator.ResponderOption{operator.WithAdapters(loraAdapters),
		operator.OnRequest(func(n string) { calls = append(calls, "woken "+n) }),
		operator.OnAnswer(func(n, code string) { calls = append(calls, "answered "+n+" "+code) }),
		operator.OnPool(func(n string) { calls = append(calls, "pooled "+n) })}
	if pool {
		opts = append(opts, operator.ForPool())
	}
	return operator.Responder(loraModels, opts...), &calls
}

func TestARequestNamingAnAdapter(t *testing.T) {
	body := func(message, code string) string {
		return `{"error":{"message":"` + message + `","type":"ServiceUnavailableError","param":"model","code":"` + code + `"}}` + "\n"
	}
	for name, c := range map[string]struct{ body, retry, calls string }{
		"a-loading": {body("The model 'a-loading' isn't ready to answer yet (phase Loading); retry in a moment.", "model_not_ready"), "30",
			"pooled up, answered up model_not_ready"},
		"a-new": {body("The model 'a-new' isn't ready to answer yet (phase Pending); retry in a moment.", "model_not_ready"), "30",
			"pooled up, answered up model_not_ready"},
		"a-failed": {body("The model 'a-failed' has stopped; deploy it again to serve it.", "model_stopped"), "",
			"pooled asleep, answered asleep model_stopped"},
		"a-asleep": {body("The model 'a-asleep' was asleep and is starting, which takes minutes; retry in a moment.", "model_waking"), "30",
			"pooled asleep, woken asleep, answered asleep model_waking"},
		"a-waking": {body("The model 'a-waking' was asleep and is starting, which takes minutes; retry in a moment.", "model_waking"), "30",
			"pooled waking, answered waking model_waking"},
		"a-going": {body("The model 'a-going' was going to sleep and stays up for this request; retry in a moment.", "model_not_ready"), "30",
			"pooled going, woken going, answered going model_not_ready"},
		"a-stopped": {body("The model 'a-stopped' has stopped; deploy it again to serve it.", "model_stopped"), "",
			"pooled stopped, answered stopped model_stopped"},
	} {
		h, calls := told(true)
		rec := poolRequest{method: "POST", path: "/v1/completions", model: name}.serve(h)
		if rec.Code != 503 || rec.Body.String() != c.body || rec.Header().Get("Retry-After") != c.retry {
			t.Errorf("%s: %d %q (Retry-After %q)", name, rec.Code, rec.Body, rec.Header().Get("Retry-After"))
		}
		if got := strings.Join(*calls, ", "); got != c.calls {
			t.Errorf("%s: %s, want %s", name, got, c.calls)
		}
		h, calls = told(true)
		poolRequest{method: "POST", path: "/v1/completions", model: name, probe: true}.serve(h)
		if got := strings.Join(*calls, ", "); strings.Contains(got, "woken") || strings.Contains(got, "answered") {
			t.Errorf("%s, a probe: %s", name, got)
		}
	}
	// A model's own name is the model's, whatever adapter wants it.
	h, calls := told(false)
	if rec := (poolRequest{method: "POST", path: "/v1/completions", model: "org/up"}).serve(h); !strings.Contains(rec.Body.String(), "(phase Ready)") {
		t.Errorf("a model whose name an adapter wants: %s", rec.Body)
	}
	if got := strings.Join(*calls, ", "); got != "answered up model_not_ready" {
		t.Errorf("a model whose name an adapter wants: %s", got)
	}
}

func TestTheListsWithAdapters(t *testing.T) {
	h, calls := told(false)
	unix := func(at time.Time) string { return strconv.FormatInt(at.Unix(), 10) }
	model := func(id string) string {
		return `{"id":"` + id + `","object":"model","created":` + unix(created) + `,"owned_by":"podserve"}`
	}
	lora := func(id, parent string) string {
		return `{"id":"` + id + `","object":"model","created":` + unix(created.Add(time.Hour)) + `,"owned_by":"podserve","parent":"` + parent + `"}`
	}
	want := `{"object":"list","data":[` + strings.Join([]string{lora("a-asleep", "org/asleep"), lora("a-failed", "org/asleep"), lora("a-going", "org/going"),
		lora("a-loading", "org/up"), lora("a-new", "org/up"), lora("a-stopped", "org/stopped"), lora("a-waking", "org/waking"),
		model("org/asleep"), model("org/going"), model("org/stopped"), model("org/up"), model("org/waking")}, ",") + "]}\n"
	if rec := (poolRequest{method: "GET", path: "/v1/models"}).serve(h); rec.Code != 200 || rec.Body.String() != want {
		t.Errorf("GET /v1/models: %d %s\nwant %s", rec.Code, rec.Body, want)
	}
	deployed := "Deployed models: a-asleep, a-failed, a-going, a-loading, a-new, a-stopped, a-waking, org/asleep, org/going, org/stopped, org/up, org/waking."
	for _, name := range []string{"nobody", "a-orphan"} {
		rec := poolRequest{method: "POST", path: "/v1/completions", model: name}.serve(h)
		if rec.Code != 404 || !strings.Contains(rec.Body.String(), "The model '"+name+"' does not exist. "+deployed) || !strings.Contains(rec.Body.String(), `"code":"model_not_found"`) {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if len(*calls) != 0 {
		t.Errorf("neither the list nor a 404 calls anything: %v", *calls)
	}
}

// The adapter endpoints are answered before anything is looked up, whatever the request says.
func TestTheAdapterEndpointsAreClosed(t *testing.T) {
	for _, path := range []string{"/v1/load_lora_adapter", "/v1/unload_lora_adapter", "/adapters", "/adapters/owl", "/v1/load_lora_adapter/",
		"//v1//load_lora_adapter", "/v1/LOAD_LORA_ADAPTER", "/v1/%6coad_lora_adapter", "/load_lora_adapter", "/v1/completions/adapters"} {
		for _, method := range []string{"POST", "GET", "DELETE"} {
			h, calls := told(true)
			req := httptest.NewRequest(method, path, strings.NewReader(`{"model":"org/asleep","lora_name":"x","lora_path":"/etc"}`))
			req.Header.Set(platform.ModelHeader, "org/asleep")
			req.Header.Set(platform.BaseModelHeader, "org/asleep")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			want := `{"error":{"message":"Unknown request: ` + method + " " + req.URL.Path + `.","type":"NotFoundError","param":null,"code":"not_found"}}` + "\n"
			if rec.Code != 404 || rec.Body.String() != want || rec.Header().Get(platform.ResponderHeader) != platform.ResponderPool {
				t.Errorf("%s %s: %d %s", method, path, rec.Code, rec.Body)
			}
			if len(*calls) != 0 {
				t.Errorf("%s %s: %v", method, path, *calls)
			}
		}
	}
	// Only a whole segment counts.
	h, _ := told(false)
	if rec := (poolRequest{method: "POST", path: "/v1/myadapters", model: "org/asleep"}).serve(h); rec.Code != 503 {
		t.Errorf("another path: %d %s", rec.Code, rec.Body)
	}
}

func TestTheBaseModelHeaderIsNeverRead(t *testing.T) {
	for body, want := range map[string]int{`{"model":"nobody"}`: 404, `{"prompt":"hi"}`: 400, ``: 404} {
		h, calls := told(true)
		req := httptest.NewRequest("POST", "/v1/completions", strings.NewReader(body))
		req.Header.Set(platform.BaseModelHeader, "org/asleep")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want || len(*calls) != 0 {
			t.Errorf("%q with a forged base-model header: %d %s, %v; want %d and nothing woken", body, rec.Code, rec.Body, *calls, want)
		}
	}
}

// Without WithAdapters it is v0.5's responder, its lists word for word.
func TestTheResponderWithoutAdapters(t *testing.T) {
	h := operator.Responder(loraModels)
	if rec := (poolRequest{method: "GET", path: "/v1/models"}).serve(h); strings.Contains(rec.Body.String(), "parent") || rec.Code != 200 {
		t.Errorf("GET /v1/models: %s", rec.Body)
	}
	if rec := (poolRequest{method: "POST", path: "/v1/completions", model: "a-asleep"}).serve(h); rec.Code != 404 {
		t.Errorf("an adapter: %d", rec.Code)
	}
}
