package operator

// metrics.go is the operator's own metrics (docs/design/operator.md "The metrics page"; P05 D10): a page of
// Prometheus text, written by hand, on a port of its own. Never import prometheus/*, which go.sum lists only
// because others use it.
//
// Spine file (P05 T3): the interface, the codes and the contract of each function. T13 implements Metrics and
// MetricsHandler.

import (
	"bytes"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/platform"
)

// The codes of the responder's answers about a deployed model: the body's error.code, and the metric's
// label.
const (
	CodeNotReady = "model_not_ready" // being deployed, or going to sleep
	CodeStopped  = "model_stopped"   // Failed
	CodeWaking   = "model_waking"    // Idle, or woken and not Ready yet (P05 D7)
)

// Recorder is what the reconcile tells about a model; *Metrics is the real one. Every method takes the
// ModelService's name.
type Recorder interface {
	// Seen gives a model's latest start as its status has it, nil for none. Every pass that finds the model
	// calls it first, so the page is complete again soon after the operator restarts.
	Seen(model string, start *v1alpha1.LastStart)
	// Woke and Slept count one wake-up and one sleep.
	Woke(model string)
	Slept(model string)
	// PoolSilent counts one sleep cancelled because the operator's answers through the model's pool
	// didn't come within DrainAnswerLimit of the drain (v0.4, P06 D16; operator.md "Sleep", step 5).
	PoolSilent(model string)
	// Gone is called when the model is no longer there.
	Gone(model string)
}

// recorder is the reconciler's Recorder, or one that does nothing.
func (r *Reconciler) recorder() Recorder {
	if r.Recorder == nil {
		return noRecorder{}
	}
	return r.Recorder
}

type noRecorder struct{}

func (noRecorder) Seen(string, *v1alpha1.LastStart) {}
func (noRecorder) Woke(string)                      {}
func (noRecorder) Slept(string)                     {}
func (noRecorder) PoolSilent(string)                {}
func (noRecorder) Gone(string)                      {}

// Metrics is what the page shows: one entry per model it has seen, kept from its first Seen to its
// Gone. It is safe for concurrent use: the loop, the responder and the page's readers share one.
// Every method of a nil *Metrics does nothing.
type Metrics struct {
	mu     sync.Mutex
	models map[string]*modelMetrics
}

// modelMetrics is one model's numbers: the finished stages of its latest start, its wakes and its
// sleeps, and the responder's answers about it. Every counter is there from the model's first Seen,
// at 0, with all three codes: Managed Prometheus drops a counter's first point, so one that
// appeared at 1 would lose its first count (operator.md "The metrics page", T1).
type modelMetrics struct {
	kind    v1alpha1.StartKind
	stages  map[v1alpha1.Stage]int64
	wakes   int64
	sleeps  int64
	silent  int64 // sleeps cancelled because the pool didn't answer (v0.4)
	answers map[string]int64
}

// NewMetrics is a Metrics that knows no model yet.
func NewMetrics() *Metrics { return &Metrics{} }

// Seen implements Recorder: the model's counters are on the page from here on, at 0 if nothing has
// counted yet, and its start's finished stages replace the ones of the start before. It copies what
// it needs: the status is the reconcile's to change after it was shown.
func (m *Metrics) Seen(model string, start *v1alpha1.LastStart) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.models[model]
	if e == nil {
		e = &modelMetrics{
			stages:  map[v1alpha1.Stage]int64{},
			answers: map[string]int64{CodeNotReady: 0, CodeStopped: 0, CodeWaking: 0},
		}
		if m.models == nil {
			m.models = make(map[string]*modelMetrics)
		}
		m.models[model] = e
	}
	e.kind = ""
	e.stages = map[v1alpha1.Stage]int64{}
	if start != nil {
		e.kind = start.Kind
		// A stage the start went through twice is added up; one still under way has no seconds and
		// is not shown.
		for _, g := range start.Stages {
			if g.Seconds != nil {
				e.stages[g.Stage] += *g.Seconds
			}
		}
	}
}

// Woke implements Recorder. A count for a model that isn't known is dropped.
func (m *Metrics) Woke(model string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.models[model]; e != nil {
		e.wakes++
	}
}

// Slept implements Recorder. A count for a model that isn't known is dropped.
func (m *Metrics) Slept(model string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.models[model]; e != nil {
		e.sleeps++
	}
}

// PoolSilent implements Recorder. A count for a model that isn't known is dropped.
func (m *Metrics) PoolSilent(model string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.models[model]; e != nil {
		e.silent++
	}
}

// Gone implements Recorder: every series of the model leaves the page.
func (m *Metrics) Gone(model string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.models, model)
}

// Answered counts one answer of the responder about the deployed model, with its code (one of
// Code...). A count for a model that isn't known is dropped.
func (m *Metrics) Answered(model, code string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.models[model]; e != nil {
		e.answers[code]++
	}
}

// startStages is the order the page shows the stages in (operator.md "The metrics page"): the order a
// start goes through them, the snapshot's save between loading and route.
var startStages = []v1alpha1.Stage{
	v1alpha1.StageFetch, v1alpha1.StageNode, v1alpha1.StageImage, v1alpha1.StageLoading, v1alpha1.StageSnapshot, v1alpha1.StageRoute,
}

// metricsContentType is the page's Content-Type, the Prometheus text format's.
const metricsContentType = "text/plain; version=0.0.4; charset=utf-8"

// MetricsHandler serves m at GET platform.MetricsPath as Prometheus text (version 0.0.4), exactly as
// operator.md's example lays it out. Any other path is a 404, and any other method a 405.
func MetricsHandler(m *Metrics) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != platform.MetricsPath {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// Built under the mutex, written to the client after it is released.
		body := m.text()
		w.Header().Set("Content-Type", metricsContentType)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})
}

// text builds the whole page and returns it. It holds the mutex only while building.
func (m *Metrics) text() []byte {
	b := &bytes.Buffer{}
	if m != nil {
		m.mu.Lock()
		defer m.mu.Unlock()
	}
	m.render(b)
	return b.Bytes()
}

// render writes the page into b: the five metrics as operator.md lays them out, models by name,
// codes by name. It must run with m.mu held; a nil *Metrics has no models and needs none.
func (m *Metrics) render(b *bytes.Buffer) {
	var models map[string]*modelMetrics
	if m != nil {
		models = m.models
	}
	names := make([]string, 0, len(models))
	for name := range models {
		names = append(names, name)
	}
	sort.Strings(names)

	writeHelpType(b, platform.MetricStartStageSeconds,
		"Seconds each finished stage of the model's latest start took.", "gauge")
	for _, name := range names {
		e := models[name]
		for _, stage := range startStages {
			if s, ok := e.stages[stage]; ok {
				writeSample(b, platform.MetricStartStageSeconds, s,
					[2]string{"model", name}, [2]string{"kind", string(e.kind)}, [2]string{"stage", string(stage)})
			}
		}
	}

	writeHelpType(b, platform.MetricWakes, "Times a request woke the model, since the operator started.", "counter")
	for _, name := range names {
		writeSample(b, platform.MetricWakes, models[name].wakes, [2]string{"model", name})
	}

	writeHelpType(b, platform.MetricSleeps, "Times the model went to sleep, since the operator started.", "counter")
	for _, name := range names {
		writeSample(b, platform.MetricSleeps, models[name].sleeps, [2]string{"model", name})
	}

	writeHelpType(b, platform.MetricPoolSilent,
		"Times a sleep was cancelled because the operator's answers through the model's pool didn't come, since the operator started.", "counter")
	for _, name := range names {
		writeSample(b, platform.MetricPoolSilent, models[name].silent, [2]string{"model", name})
	}

	writeHelpType(b, platform.MetricAnswers,
		"Requests for the model that podserve's responder answered, since the operator started.", "counter")
	for _, name := range names {
		codes := make([]string, 0, len(models[name].answers))
		for code := range models[name].answers {
			codes = append(codes, code)
		}
		sort.Strings(codes)
		for _, code := range codes {
			writeSample(b, platform.MetricAnswers, models[name].answers[code],
				[2]string{"model", name}, [2]string{"code", code})
		}
	}
}

// writeHelpType is one metric's HELP and TYPE lines, which are on the page even with no models.
func writeHelpType(b *bytes.Buffer, name, help, typ string) {
	b.WriteString("# HELP " + name + " " + help + "\n")
	b.WriteString("# TYPE " + name + " " + typ + "\n")
}

// writeSample is one sample line: metric, labels, value, newline.
func writeSample(b *bytes.Buffer, name string, value int64, labels ...[2]string) {
	b.WriteString(name)
	b.WriteByte('{')
	for i, l := range labels {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(l[0])
		b.WriteString(`="`)
		b.WriteString(escapeLabel(l[1]))
		b.WriteByte('"')
	}
	b.WriteString("} ")
	b.WriteString(strconv.FormatInt(value, 10))
	b.WriteByte('\n')
}

// escapeLabel escapes a label value as the text format asks: the backslash first, then the quote
// and the newline.
func escapeLabel(s string) string {
	if !strings.ContainsAny(s, `"\`) && !strings.Contains(s, "\n") {
		return s
	}
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}
