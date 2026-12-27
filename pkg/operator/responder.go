package operator

// responder.go is the HTTP responder behind the Gateway's catch-all route (D19,
// docs/design/operator.md "The responder"): every request that reaches the operator pod instead of a
// model is answered here, word for word as the table in operator.md says, so `podserve deploy`
// prints the same lines a client hitting the public Gateway sees before its model is routed.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strings"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/platform"
)

// responderRetryAfter is the Retry-After of a deployed model that isn't ready yet. A stopped model
// gets none: retrying won't help until it is deployed again.
const responderRetryAfter = "30"

// maxResponderBody bounds the request body the responder reads for its model field.
const maxResponderBody = 1 << 20

// The answers' JSON, keys in the order operator.md's table shows. param is null for the answers
// that aren't about a model.
type responderError struct {
	Error responderErrorDetail `json:"error"`
}

type responderErrorDetail struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Param   *string `json:"param"`
	Code    string  `json:"code"`
}

type responderModelList struct {
	Object string           `json:"object"`
	Data   []responderModel `json:"data"`
}

type responderModel struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
	// Parent is an adapter's base's served name (v0.6), the entry's last key. A model has none.
	Parent string `json:"parent,omitempty"`
}

// requestBody is the part of a request body the responder reads: the model the router didn't put in
// the header.
type requestBody struct {
	Model string `json:"model"`
}

// ResponderOption is an optional part of Responder (P05).
type ResponderOption func(*responderOptions)

type responderOptions struct {
	requested func(name string)
	answered  func(model, code string)
	pool      bool              // v0.4: the pool's responder (ForPool)
	pooled    func(name string) // v0.4: OnPool
	adapters  func() []Adapter  // v0.6: WithAdapters
}

// WithAdapters has the responder know the adapters (v0.6, D19): f lists them, and a request naming one
// is answered by its base's state. Without it, or with none listed, it is v0.5's responder.
func WithAdapters(adapters func() []Adapter) ResponderOption {
	return func(o *responderOptions) { o.adapters = adapters }
}

// ForPool makes the handler the pool's, served on the pool's port 8000 (v0.4, P06 D16): the same answers,
// with ResponderHeader platform.ResponderPool instead of platform.ResponderCatchAll, and OnPool's function
// called for each request naming a deployed model, the operator's own probes included.
func ForPool() ResponderOption {
	return func(o *responderOptions) { o.pool = true }
}

// OnPool has the pool's responder (ForPool) call f with the ModelService's name for each request naming a
// deployed model that it answers: Reconciler.PoolAnswered. Without ForPool it is never called.
func OnPool(f func(name string)) ResponderOption {
	return func(o *responderOptions) { o.pooled = f }
}

// OnRequest has the responder call f with the ModelService's name for each client request naming a model
// that is Idle or going idle (P05 D7): Reconciler.Requested. The operator's own probes, marked with
// platform.ProbeHeader, aren't client requests.
func OnRequest(f func(name string)) ResponderOption {
	return func(o *responderOptions) { o.requested = f }
}

// OnAnswer has the responder call f with the ModelService's name and the answer's code (CodeNotReady,
// CodeStopped or CodeWaking) for each client request naming a deployed model: Metrics.Answered. The
// operator's own probes aren't counted.
func OnAnswer(f func(model, code string)) ResponderOption {
	return func(o *responderOptions) { o.answered = f }
}

// Responder is the HTTP handler behind the catch-all route: its answers are operator.md's table,
// word for word, each with ResponderHeader. models() lists the ModelServices it knows and, with
// WithAdapters (v0.6), adapters() lists the Adapters: a request naming one is answered by its base's
// state, and the blocked paths are refused before anything else is read. A request naming an Idle
// model or one going idle calls OnRequest's function with the ModelService's name before it is
// answered, and every request naming a deployed model calls OnAnswer's with the name and the answer's
// code — unless it carries platform.ProbeHeader, the operator's own mark: that one is answered like
// any client's and calls neither. An adapter's answers call all three with its base's name: an
// adapter has no metrics of its own.
func Responder(models func() []Model, opts ...ResponderOption) http.Handler {
	var o responderOptions
	for _, apply := range opts {
		apply(&o)
	}
	requested, answered := o.requested, o.answered
	// Nil-safe: an option that wasn't given is not called.
	request := func(name string) {
		if requested != nil {
			requested(name)
		}
	}
	answer := func(model, code string) {
		if answered != nil {
			answered(model, code)
		}
	}
	// The adapters too (v0.6): without WithAdapters there are none, and every answer is as in v0.5.
	knownAdapters := func() []Adapter {
		if o.adapters == nil {
			return nil
		}
		return o.adapters()
	}
	// The pool's responder (v0.4) marks its answers "pool", the catch-all's "true", and tells OnPool's function
	// of each request naming a deployed model.
	mark, pooled := platform.ResponderCatchAll, func(string) {}
	if o.pool {
		mark = platform.ResponderPool
		if o.pooled != nil {
			pooled = o.pooled
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(platform.ResponderHeader, mark)

		// The adapter endpoints (v0.6, D-115), before anything else is read: no model is looked up,
		// nothing is woken, and nothing is counted, whatever the method, the body or the headers say.
		if onABlockedPath(r.URL.Path) {
			respondJSON(w, http.StatusNotFound, errorResponse(nil,
				"Unknown request: "+r.Method+" "+r.URL.Path+".", "NotFoundError", "not_found"))
			return
		}

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			// GKE's default health check (T9).
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
			return
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
			respondJSON(w, http.StatusOK, listResponse(models(), knownAdapters()))
			return
		case r.Method != http.MethodPost || r.URL.Path == "/metrics" || strings.HasPrefix(r.URL.Path, "/metrics/"):
			// Every request to a model is a POST. Anything else names one only by a header its client set, since the
			// router sets it from a body (v0.6, P08 T14): it wakes nothing, and isn't counted.
			respondJSON(w, http.StatusNotFound, errorResponse(nil,
				"Unknown request: "+r.Method+" "+r.URL.Path+".", "NotFoundError", "not_found"))
			return
		}

		// The model: the header the body-based router sets (it sets it even when no rule matched),
		// else the body's model field. Without either — a request that isn't from a client of a
		// model at all, empty body included — it is not one of the model answers.
		name := r.Header.Get(platform.ModelHeader)
		if name == "" {
			body, _ := io.ReadAll(io.LimitReader(r.Body, maxResponderBody))
			if len(bytes.TrimSpace(body)) == 0 {
				respondJSON(w, http.StatusNotFound, errorResponse(nil,
					"Unknown request: "+r.Method+" "+r.URL.Path+".", "NotFoundError", "not_found"))
				return
			}
			var req requestBody
			if json.Unmarshal(body, &req) != nil || req.Model == "" {
				respondJSON(w, http.StatusBadRequest, errorResponse(paramPtr("model"),
					"The request names no model.", "BadRequestError", "model_required"))
				return
			}
			name = req.Model
		}

		known := models()
		adapters := knownAdapters()
		probe := markedAsProbe(r)
		m, ok := findModel(known, name)
		if !ok {
			// Then the adapters (v0.6): a model of the name comes first, an adapter second.
			if a, base, found := findAdapter(known, adapters, name); found {
				m, ok = adapterModel(a, base), true
			}
		}
		if ok {
			pooled(m.Name)
		}
		switch {
		case !ok:
			// Not one of the model answers: the name is the client's, so neither hook is called.
			respondJSON(w, http.StatusNotFound, errorResponse(paramPtr("model"),
				notFoundMessage(name, known, adapters), "NotFoundError", "model_not_found"))
		case m.Phase == v1alpha1.PhaseFailed:
			// The answer never carries status.message (master review of T10), and has no
			// Retry-After: retrying won't help until it is deployed again.
			if !probe {
				answer(m.Name, CodeStopped)
			}
			respondJSON(w, http.StatusServiceUnavailable, errorResponse(paramPtr("model"),
				"The model '"+name+"' has stopped; deploy it again to serve it.",
				"ServiceUnavailableError", CodeStopped))
		case m.Phase == v1alpha1.PhaseIdle || m.Start == v1alpha1.StartWake:
			// Asleep, or woken and not Ready yet (P05 D7). A request for an asleep model wakes it;
			// one for a model already being woken has done its part, so OnRequest isn't called
			// again.
			if !probe {
				if m.Phase == v1alpha1.PhaseIdle {
					request(m.Name)
				}
				answer(m.Name, CodeWaking)
			}
			w.Header().Set("Retry-After", responderRetryAfter)
			respondJSON(w, http.StatusServiceUnavailable, errorResponse(paramPtr("model"),
				fmt.Sprintf(MsgModelWaking, name), "ServiceUnavailableError", CodeWaking))
		case m.Phase == v1alpha1.PhaseReady && m.Reason == ReasonGoingIdle:
			// Going idle (P05 D6): the request cancels the sleep, and the model stays up for it.
			if !probe {
				request(m.Name)
				answer(m.Name, CodeNotReady)
			}
			w.Header().Set("Retry-After", responderRetryAfter)
			respondJSON(w, http.StatusServiceUnavailable, errorResponse(paramPtr("model"),
				fmt.Sprintf(MsgModelGoingIdle, name), "ServiceUnavailableError", CodeNotReady))
		default:
			phase := string(m.Phase)
			if phase == "" {
				phase = string(v1alpha1.PhasePending)
			}
			if !probe {
				answer(m.Name, CodeNotReady)
			}
			w.Header().Set("Retry-After", responderRetryAfter)
			respondJSON(w, http.StatusServiceUnavailable, errorResponse(paramPtr("model"),
				fmt.Sprintf(MsgModelNotReady, name, phase), "ServiceUnavailableError", CodeNotReady))
		}
	})
}

// markedAsProbe says whether the request is the operator's own, by the presence of
// platform.ProbeHeader — whatever its value, an empty one included. Such a request gets the same
// answer as a client's, and calls neither OnRequest nor OnAnswer.
func markedAsProbe(r *http.Request) bool {
	_, ok := r.Header[http.CanonicalHeaderKey(platform.ProbeHeader)]
	return ok
}

// blockedSegments is one lower-cased segment of each of platform.BlockedPaths: vLLM's endpoints that
// change its adapters (D-115). The gateway refuses the paths by prefix; a caller that goes straight to
// a pod's port 8000 reaches them by any path, so the responder refuses those too, by the guard's rule
// (platform.md, "The guard").
var blockedSegments = func() []string {
	segments := make([]string, 0, len(platform.BlockedPaths))
	for _, p := range platform.BlockedPaths {
		segments = append(segments, strings.ToLower(path.Base(p)))
	}
	return segments
}()

// onABlockedPath says whether the path is one of the adapter endpoints (v0.6, D-115): any segment of
// it, percent-decoded (URL.Path already is), lower-cased and trimmed of blanks, equal to one of
// blockedSegments. Only a whole segment counts: /v1/myadapters is not one of them.
func onABlockedPath(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		seg = strings.ToLower(strings.TrimSpace(seg))
		for _, blocked := range blockedSegments {
			if seg == blocked {
				return true
			}
		}
	}
	return false
}

// listResponse is GET /v1/models: every ModelService and (v0.6) every deployed Adapter, sorted by
// served name, an adapter's entry carrying its base's served name as parent, last.
func listResponse(models []Model, adapters []Adapter) responderModelList {
	entries := make([]responderModel, 0, len(models)+len(adapters))
	for _, m := range models {
		entries = append(entries, responderModel{
			ID:      m.ServedName,
			Object:  "model",
			Created: m.Created.Unix(),
			OwnedBy: "podserve",
		})
	}
	served := servedNames(models)
	for _, a := range deployedAdapters(models, adapters) {
		entries = append(entries, responderModel{
			ID:      a.ServedName,
			Object:  "model",
			Created: a.Created.Unix(),
			OwnedBy: "podserve",
			Parent:  served[a.Base],
		})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	return responderModelList{Object: "list", Data: entries}
}

// findModel is the model whose served name equals name (the spec's, or its default).
func findModel(models []Model, name string) (Model, bool) {
	for _, m := range models {
		if m.ServedName == name {
			return m, true
		}
	}
	return Model{}, false
}

// findAdapter is the deployed adapter whose served name equals name, with its base's Model, whose
// state answers for it (v0.6, D19's second table). A model of the name comes first; the caller has
// looked. Among the adapters, the first whose name it is wins.
func findAdapter(models []Model, adapters []Adapter, name string) (Adapter, Model, bool) {
	for _, a := range deployedAdapters(models, adapters) {
		if a.ServedName == name {
			base, _ := findBase(models, a.Base)
			return a, base, true
		}
	}
	return Adapter{}, Model{}, false
}

// findBase is the model whose ModelService's name equals name: spec.base names it (v0.6), where
// findModel's is a served name, a client's.
func findBase(models []Model, name string) (Model, bool) {
	for _, m := range models {
		if m.Name == name {
			return m, true
		}
	}
	return Model{}, false
}

// deployedAdapters is the Adapters the responder answers and lists (v0.6): all of adapters but one
// that is Failed with NAME_TAKEN, or whose base isn't one of the models. Neither is deployed, so
// neither is in either list, and its name gets the 404.
func deployedAdapters(models []Model, adapters []Adapter) []Adapter {
	out := make([]Adapter, 0, len(adapters))
	for _, a := range adapters {
		if a.Phase == v1alpha1.AdapterFailed && a.Reason == v1alpha1.AdapterNameTaken {
			continue
		}
		if _, ok := findBase(models, a.Base); !ok {
			continue
		}
		out = append(out, a)
	}
	return out
}

// adapterModel is the Model a request for one adapter is answered by (v0.6, D19's second table): its
// base's, so the base's state answers and the hooks take the base's Name — the answer's <M> stays the
// name the client sent. Its phase is the adapter's own unless a state of the base's answers instead:
// a Failed adapter has stopped whatever its base is, and a Failed, Idle, waking or going-idle base is
// what isn't ready.
func adapterModel(a Adapter, base Model) Model {
	m := base
	switch {
	case a.Phase == v1alpha1.AdapterFailed:
		m.Phase = v1alpha1.PhaseFailed
	case base.Phase == v1alpha1.PhaseFailed || base.Phase == v1alpha1.PhaseIdle ||
		base.Start == v1alpha1.StartWake ||
		(base.Phase == v1alpha1.PhaseReady && base.Reason == ReasonGoingIdle):
		// The base's answer in that state: its phase and reason stand.
	default:
		m.Phase = v1alpha1.Phase(a.Phase)
		if m.Phase == "" {
			m.Phase = v1alpha1.PhasePending
		}
	}
	return m
}

// servedNames is every model's served name, by its name: an adapter's parent (v0.6) is the served
// name of the ModelService spec.base names.
func servedNames(models []Model) map[string]string {
	out := make(map[string]string, len(models))
	for _, m := range models {
		out[m.Name] = m.ServedName
	}
	return out
}

// notFoundMessage names the deployed models for a 404, sorted and joined by ", ". v0.6: the deployed
// adapters' served names are among them.
func notFoundMessage(name string, models []Model, adapters []Adapter) string {
	names := make([]string, 0, len(models)+len(adapters))
	for _, m := range models {
		names = append(names, m.ServedName)
	}
	for _, a := range deployedAdapters(models, adapters) {
		names = append(names, a.ServedName)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "The model '" + name + "' does not exist. No models are deployed."
	}
	return "The model '" + name + "' does not exist. Deployed models: " + strings.Join(names, ", ") + "."
}

// errorResponse is one of the error bodies; param is nil when it isn't about a model.
func errorResponse(param *string, message, typ, code string) responderError {
	return responderError{Error: responderErrorDetail{Message: message, Type: typ, Param: param, Code: code}}
}

func paramPtr(s string) *string { return &s }

// respondJSON writes one compact JSON answer with a trailing newline (encoding/json's encoder adds
// it), without HTML escaping.
func respondJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(body)
}
