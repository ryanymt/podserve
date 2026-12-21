package operator_test

// Parked spine test (P05 T3) for T13: `git mv` it to pkg/operator/metrics_test.go, unchanged. The operator's own
// metrics (docs/design/operator.md, "The metrics page"; P05 D10): the page word for word, every counter from 0, and
// what the reconcile, the responder and the page's reader do at once.

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/operator"
)

// aStart is a start of kind with a stage and its seconds for each pair; -1 is a stage under way.
func aStart(kind v1alpha1.StartKind, stages ...any) *v1alpha1.LastStart {
	s := &v1alpha1.LastStart{Kind: kind, StartedAt: metav1.NewTime(t0)}
	for i := 0; i < len(stages); i += 2 {
		g := v1alpha1.StartStage{Stage: stages[i].(v1alpha1.Stage), StartedAt: metav1.NewTime(t0)}
		if n := int64(stages[i+1].(int)); n >= 0 {
			g.Seconds = &n
		}
		s.Stages = append(s.Stages, g)
	}
	return s
}

func page(t *testing.T, m *operator.Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	operator.MetricsHandler(m).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if ct := rec.Header().Get("Content-Type"); rec.Code != 200 || ct != "text/plain; version=0.0.4; charset=utf-8" {
		t.Errorf("GET /metrics: %d, Content-Type %q", rec.Code, ct)
	}
	return rec.Body.String()
}

const emptyPage = `# HELP podserve_start_stage_seconds Seconds each finished stage of the model's latest start took.
# TYPE podserve_start_stage_seconds gauge
# HELP podserve_wakes_total Times a request woke the model, since the operator started.
# TYPE podserve_wakes_total counter
# HELP podserve_sleeps_total Times the model went to sleep, since the operator started.
# TYPE podserve_sleeps_total counter
# HELP podserve_pool_silent_total Times a sleep was cancelled because the operator's answers through the model's pool didn't come, since the operator started.
# TYPE podserve_pool_silent_total counter
# HELP podserve_responder_answers_total Requests for the model that podserve's responder answered, since the operator started.
# TYPE podserve_responder_answers_total counter
`

func TestTheMetricsPage(t *testing.T) {
	m := operator.NewMetrics()
	if got := page(t, m); got != emptyPage {
		t.Errorf("no models:\n%s\nwant\n%s", got, emptyPage)
	}

	m.Seen("qwen3-8b", aStart(v1alpha1.StartDeploy, v1alpha1.StageFetch, 420, v1alpha1.StageNode, -1))
	m.Seen("a-new-one", nil)
	m.Woke("qwen3-8b")
	m.Slept("qwen3-8b")
	m.PoolSilent("qwen3-8b")
	m.PoolSilent("never-seen")
	m.Woke("qwen3-8b")
	for i := 0; i < 15; i++ {
		m.Answered("qwen3-8b", operator.CodeWaking)
	}
	m.Answered("qwen3-8b", operator.CodeNotReady)
	// A wake that lost its node once: node and image twice, in the status's order, and now at route.
	m.Seen("qwen3-8b", aStart(v1alpha1.StartWake, v1alpha1.StageNode, 100, v1alpha1.StageImage, 3, v1alpha1.StageNode, 6,
		v1alpha1.StageImage, 0, v1alpha1.StageLoading, 260, v1alpha1.StageRoute, -1))
	want := `# HELP podserve_start_stage_seconds Seconds each finished stage of the model's latest start took.
# TYPE podserve_start_stage_seconds gauge
podserve_start_stage_seconds{model="qwen3-8b",kind="wake",stage="node"} 106
podserve_start_stage_seconds{model="qwen3-8b",kind="wake",stage="image"} 3
podserve_start_stage_seconds{model="qwen3-8b",kind="wake",stage="loading"} 260
# HELP podserve_wakes_total Times a request woke the model, since the operator started.
# TYPE podserve_wakes_total counter
podserve_wakes_total{model="a-new-one"} 0
podserve_wakes_total{model="qwen3-8b"} 2
# HELP podserve_sleeps_total Times the model went to sleep, since the operator started.
# TYPE podserve_sleeps_total counter
podserve_sleeps_total{model="a-new-one"} 0
podserve_sleeps_total{model="qwen3-8b"} 1
# HELP podserve_pool_silent_total Times a sleep was cancelled because the operator's answers through the model's pool didn't come, since the operator started.
# TYPE podserve_pool_silent_total counter
podserve_pool_silent_total{model="a-new-one"} 0
podserve_pool_silent_total{model="qwen3-8b"} 1
# HELP podserve_responder_answers_total Requests for the model that podserve's responder answered, since the operator started.
# TYPE podserve_responder_answers_total counter
podserve_responder_answers_total{model="a-new-one",code="model_not_ready"} 0
podserve_responder_answers_total{model="a-new-one",code="model_stopped"} 0
podserve_responder_answers_total{model="a-new-one",code="model_waking"} 0
podserve_responder_answers_total{model="qwen3-8b",code="model_not_ready"} 1
podserve_responder_answers_total{model="qwen3-8b",code="model_stopped"} 0
podserve_responder_answers_total{model="qwen3-8b",code="model_waking"} 15
`
	if got := page(t, m); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}

	// A model that is gone leaves the page; seen again, it starts from 0.
	m.Gone("a-new-one")
	m.Gone("qwen3-8b")
	m.Woke("qwen3-8b")
	m.Answered("qwen3-8b", operator.CodeWaking)
	m.Gone("never-there")
	if got := page(t, m); got != emptyPage {
		t.Errorf("every model gone:\n%s", got)
	}
	m.Seen("qwen3-8b", nil)
	if got := page(t, m); !strings.Contains(got, `podserve_wakes_total{model="qwen3-8b"} 0`+"\n") || strings.Contains(got, "podserve_start_stage_seconds{") {
		t.Errorf("back again:\n%s", got)
	}
}

// The status is the reconcile's to change after it was shown.
func TestTheMetricsKeepTheirOwnCopy(t *testing.T) {
	m, s := operator.NewMetrics(), aStart(v1alpha1.StartWake, v1alpha1.StageNode, 100)
	m.Seen("m", s)
	*s.Stages[0].Seconds, s.Kind = 1, v1alpha1.StartDeploy
	if got := page(t, m); !strings.Contains(got, `{model="m",kind="wake",stage="node"} 100`+"\n") {
		t.Errorf("got\n%s", got)
	}
}

func TestTheMetricsLabelsAreEscaped(t *testing.T) {
	m := operator.NewMetrics()
	m.Seen("a\\b\"c\nd", nil)
	if got := page(t, m); !strings.Contains(got, `podserve_wakes_total{model="a\\b\"c\nd"} 0`+"\n") {
		t.Errorf("got\n%s", got)
	}
}

func TestTheMetricsPagesOtherAnswers(t *testing.T) {
	h := operator.MetricsHandler(operator.NewMetrics())
	for _, c := range []struct {
		method, path string
		want         int
	}{{"GET", "/", 404}, {"GET", "/metrics/", 404}, {"POST", "/metrics", 405}, {"DELETE", "/metrics", 405}, {"POST", "/v1/completions", 404}} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if rec.Code != c.want {
			t.Errorf("%s %s: %d, want %d", c.method, c.path, rec.Code, c.want)
		}
	}
}

func TestNoMetrics(t *testing.T) {
	var m *operator.Metrics
	m.Seen("m", nil)
	m.Woke("m")
	m.Slept("m")
	m.Answered("m", operator.CodeWaking)
	m.Gone("m")
	if got := page(t, m); got != emptyPage {
		t.Errorf("a nil *Metrics has no models:\n%s", got)
	}
}

// The loop, the responder's requests and the page's reader share it.
func TestTheMetricsAreSharedSafely(t *testing.T) {
	m := operator.NewMetrics()
	m.Seen("m", nil)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				m.Answered("m", operator.CodeWaking)
				m.Woke("m")
				m.Seen("m", aStart(v1alpha1.StartWake, v1alpha1.StageNode, j))
				m.Seen("m"+strconv.Itoa(i), nil)
				m.Gone("m" + strconv.Itoa(i))
				operator.MetricsHandler(m).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/metrics", nil))
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("still going after 30 s")
	}
	got := page(t, m)
	if !strings.Contains(got, `podserve_responder_answers_total{model="m",code="model_waking"} 1600`) || !strings.Contains(got, `podserve_wakes_total{model="m"} 1600`) {
		t.Errorf("lost counts:\n%s", got)
	}
}
