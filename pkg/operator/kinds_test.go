package operator_test

// Parked spine test (P07 T3) for T9: `git mv` it to pkg/operator/kinds_test.go, unchanged. Each kind of model is probed
// with its own request, at the start, for the label and in the drain, and the engine's real KV cache is written to the
// status once per attempt (docs/design/operator.md "The readiness probe", "The real KV cache", step 5; P07 D8, D9).

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/internal/hffixture"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

// Each kind's request, as docs/design/platform.md "The readiness request" has it.
func TestTheProbeOfEachKind(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + " " + r.Header.Get("Content-Type") + " " + r.Header.Get(platform.ProbeHeader) + " " + string(body)
	}))
	defer srv.Close()
	for kind, want := range map[string]string{
		"":       `/v1/completions application/json true {"model":"org/m","prompt":"ping","max_tokens":1}`,
		"text":   `/v1/completions application/json true {"model":"org/m","prompt":"ping","max_tokens":1}`,
		"vision": `/v1/completions application/json true {"model":"org/m","prompt":"ping","max_tokens":1}`,
		"embed":  `/v1/embeddings application/json true {"model":"org/m","input":"ping"}`,
		"rerank": `/v1/rerank application/json true {"model":"org/m","query":"ping","documents":["ping"]}`,
	} {
		p := operator.HTTPProber(srv.Client())
		if r := p.Probe(context.Background(), strings.TrimPrefix(srv.URL, "http://"), kind, "org/m"); !r.Reached || got != "POST "+want {
			t.Errorf("kind %q: %+v, sent\n %s\nwant\n POST %s", kind, r, got, want)
		}
	}
}

// toReadyAs is toReady for any recorded repository, under the name qwen.
func (p *poolHarness) toReadyAs(repo string, mutate func(*v1alpha1.ModelService)) {
	p.t.Helper()
	fx, err := hffixture.Load(repo)
	if err != nil {
		p.t.Fatal(err)
	}
	p.apply(qwen, "hf://"+repo, mutate)
	for i := 0; i < 3; i++ { // the attempt, the plan, the fetch Job
		p.reconcile(qwen)
	}
	if err := p.cluster.CompleteJobWithMessage(ns, platform.FetchJobName(repo, fx.Info.SHA), `{"event":"done"}`); err != nil {
		p.t.Fatal(err)
	}
	p.reconcile(qwen) // the children
	p.pods(fakekube.StageReady)
	if err := p.cluster.SetGatewayAddress(ns, platform.GatewayName, gatewayAddr); err != nil {
		p.t.Fatal(err)
	}
	p.settle()
	p.cluster.ClearActions()
}

// kindsProbed are the distinct kinds of the probes since the last call, in order.
func (p *poolHarness) kindsProbed() string {
	var out []string
	for _, k := range p.prober.kinds {
		if len(out) == 0 || out[len(out)-1] != k {
			out = append(out, k)
		}
	}
	p.prober.kinds = nil
	return strings.Join(out, " ")
}

var none = kube.KVCache{Known: true, None: true}

func TestEachKindBecomesReadyAndSaysItsKVCache(t *testing.T) {
	for _, c := range []struct {
		repo, kind string
		kv         *kube.KVCache
	}{
		{"Qwen/Qwen3-8B", "text", nil},
		{"Qwen/Qwen3-VL-4B-Instruct", "vision", nil},
		{"Qwen/Qwen3-Embedding-0.6B", "embed", nil},
		{"intfloat/e5-small-v2", "embed", &none},
		{"BAAI/bge-reranker-v2-m3", "rerank", &none},
	} {
		t.Run(c.repo, func(t *testing.T) {
			p := newPoolHarness(t)
			p.loads.kv = c.kv
			p.toReadyAs(c.repo, nil) // a model that never sleeps
			if got := p.kindsProbed(); got != c.kind {
				t.Errorf("probed as %q, want %q", got, c.kind)
			}
			st := p.status(qwen)
			if st.Profile.Kind != c.kind {
				t.Errorf("profile.kind %q, want %q", st.Profile.Kind, c.kind)
			}
			want := v1alpha1.KVCacheStatus{Tokens: 43424, Bytes: 43424 * st.Profile.KVBytesPerToken}
			if c.kv != nil {
				want = v1alpha1.KVCacheStatus{None: true}
			}
			if st.KVCache == nil || *st.KVCache != want {
				t.Errorf("kvCache %+v, want %+v", st.KVCache, want)
			}
			if want.Bytes == 0 && !want.None {
				t.Error("no kvBytesPerToken in the profile")
			}
		})
	}
}

// Read once per attempt: a later value changes nothing, and a new attempt reads again.
func TestTheKVCacheIsReadOncePerAttempt(t *testing.T) {
	p := newPoolHarness(t)
	p.toReady(nil)
	if n := p.loads.reads; n != 1 {
		t.Errorf("read %d times on the way to Ready, want once", n)
	}
	p.loads.kv = &kube.KVCache{Known: true, Tokens: 50000}
	for i := 0; i < 3; i++ {
		p.pass(30 * time.Second)
	}
	if n, st := p.loads.reads, p.status(qwen); n != 1 || st.KVCache.Tokens != 43424 {
		t.Errorf("Ready: read %d times, %+v; want the first value kept", n, st.KVCache)
	}
	p.restart(qwen, t0.Add(time.Hour))
	p.reconcile(qwen)
	if st := p.status(qwen); st.KVCache != nil {
		t.Errorf("a new attempt starts with %+v", st.KVCache)
	}
}

// A page that can't be read, or doesn't say, holds nothing up: the next Ready pass asks again.
func TestAKVCacheThatCantBeReadYet(t *testing.T) {
	p := newPoolHarness(t)
	p.loads.errs = []error{io.ErrUnexpectedEOF}
	logs := captureLogs(t)
	p.toReady(nil) // fatal unless Ready
	if st := p.status(qwen); st.KVCache != nil {
		t.Fatalf("unreadable: %+v", st.KVCache)
	}
	p.loads.errs, p.loads.kv = nil, &kube.KVCache{}
	p.pass(30 * time.Second)
	if st := p.status(qwen); st.KVCache != nil {
		t.Fatalf("a page that doesn't say: %+v", st.KVCache)
	}
	p.loads.kv = nil
	p.pass(30 * time.Second)
	if st := p.status(qwen); st.KVCache == nil || st.KVCache.Tokens != 43424 {
		t.Errorf("readable: %+v", st.KVCache)
	}
	if n := logs.count(operator.LogUnreadable); n != 0 {
		t.Errorf("%d LogUnreadable lines: that one is the idle check's", n)
	}
}

func TestNoMetricsReaderNoKVCache(t *testing.T) {
	p := newPoolHarness(t)
	p.r.PodMetrics = nil
	p.toReady(nil)
	p.pass(30 * time.Second)
	if st := p.wantReady("no reader"); st.KVCache != nil {
		t.Errorf("no reader: %+v", st.KVCache)
	}
}

// A model v0.4 made Ready: the new operator plans it again, so its profile says the kind and its KV cache is read.
func TestAV04StatusIsRefreshed(t *testing.T) {
	p := newPoolHarness(t)
	p.toReady(nil)
	fresh := *p.status(qwen).Profile
	p.setStatus(func(st *v1alpha1.ModelServiceStatus) {
		st.KVCache = nil
		st.Profile.Kind, st.Profile.ToolCallParser = "", ""
		st.Profile.TokenCapacity--
	})
	p.newOperatorKeepingTheHub()
	// Its first pass plans, then fails: the refresh isn't lost with it.
	away := true
	p.cluster.PrependReactor("patch", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return away, nil, io.ErrUnexpectedEOF
	})
	if _, err := p.r.Reconcile(context.Background(), qwen); err == nil {
		t.Fatal("the pass didn't fail")
	}
	away = false
	p.pass(30 * time.Second)
	st := p.wantReady("the new operator's next pass")
	if *st.Profile != fresh || st.Profile.Kind != "text" {
		t.Errorf("profile\n got %+v\nwant %+v", *st.Profile, fresh)
	}
	if st.KVCache == nil {
		t.Error("kvCache not read")
	}
	if st.Attempt.Generation != 1 || st.LastStart.Kind != v1alpha1.StartDeploy {
		t.Errorf("a refresh is no start: %+v", st.LastStart)
	}
	p.cluster.ClearActions()
	p.pass(30 * time.Second)
	if v := p.verbs("modelservices/status", false); len(v) != 0 {
		t.Errorf("nothing changed, yet the pass wrote the status: %v", v)
	}
}

// A sleeping embedding model: its drain is probed as an embedding model by an operator that has no plan of it; a
// request wakes it, and it is Ready after its own kind's probes.
func TestAnEmbeddingModelSleepsAndWakes(t *testing.T) {
	p := newPoolHarness(t)
	p.loads.loads = []kube.Load{{Succeeded: 5}}
	p.toReadyAs("Qwen/Qwen3-Embedding-0.6B", autoscaling(0, 1, "10m"))
	p.pass(30 * time.Second)
	p.pass(10 * time.Minute)
	if !p.goingIdle() {
		t.Fatalf("not going idle: %+v", p.status(qwen).Reason)
	}
	hubs := p.r.Hubs
	p.newOperator() // its Hub refuses to answer
	p.kindsProbed()
	p.toIdle()
	if got := p.kindsProbed(); got != "embed" {
		t.Errorf("the drain was probed as %q, want embed", got)
	}
	p.r.Hubs = hubs
	p.r.Requested(qwen)
	p.pass(5 * time.Second)
	if st := p.status(qwen); st.Phase != v1alpha1.PhaseDeploying || st.LastStart.Kind != v1alpha1.StartWake {
		t.Fatalf("after a request: %s, start %s", st.Phase, st.LastStart.Kind)
	}
	p.pods(fakekube.StageReady)
	p.settle()
	if got := p.kindsProbed(); got != "embed" {
		t.Errorf("the wake was probed as %q, want embed", got)
	}
}

func TestTheDrainOfAV04Status(t *testing.T) {
	p := draining(t)
	p.setStatus(func(st *v1alpha1.ModelServiceStatus) { st.Profile.Kind = "" })
	p.newOperator()
	p.kindsProbed()
	p.toIdle()
	if n, got := len(p.prober.kinds), p.kindsProbed(); n == 0 || got != "" {
		t.Errorf("%d probes, as %q; want a text model's request, the kind left empty", n, got)
	}
}
