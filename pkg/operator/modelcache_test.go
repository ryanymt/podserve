package operator_test

// Parked spine test (P06 T3) for T13: `git mv` it to pkg/operator/modelcache_test.go, unchanged. What the operator
// records in each revision's ModelCache (docs/design/operator.md "ModelCache", steps 6 and 8; P06 D7, D13): the
// weights from the fetch, status.cacheKey, and the compile cache from the launchers' reports while a start is
// under way; never a reason for a model to wait. It uses harness_v03_test.go and harness_v04_test.go.

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

const copiedDone = `{"event":"done","files":5,"bytes":16400000000,"seconds":41.5}`

var cacheName = platform.ModelCacheName("Qwen/Qwen3-8B", sha8)

// cacheWrites are the ModelCache creates and status writes since the last ClearActions.
func (h *harness) cacheWrites() []string {
	var out []string
	for _, a := range h.cluster.Actions() {
		if a.GetResource().Resource != "modelcaches" {
			continue
		}
		if v := a.GetVerb(); v != "get" && v != "list" && v != "watch" {
			out = append(out, v+"/"+a.GetSubresource())
		}
	}
	return out
}

func (h *harness) weights() *v1alpha1.CachedWeights {
	h.t.Helper()
	mc := h.modelCache()
	if mc == nil {
		h.t.Fatal("no ModelCache")
	}
	return mc.Status.Weights
}

// toFetching applies Qwen3-8B and runs the passes up to its fetch Job, which runs.
func (p *poolHarness) toFetching() {
	p.t.Helper()
	p.apply(qwen, qwenSource, nil)
	p.reconcile(qwen) // the attempt
	p.reconcile(qwen) // the plan
	p.reconcile(qwen) // the fetch Job
	if st := p.status(qwen); st.Phase != v1alpha1.PhaseCaching {
		p.t.Fatalf("not fetching: %s", st.Phase)
	}
}

func TestTheWeightsFromTheFetch(t *testing.T) {
	p := newPoolHarness(t)
	p.toFetching()
	mc := p.modelCache()
	if mc == nil {
		t.Fatal("the fetch's first pass created no ModelCache")
	}
	if mc.Spec.Repo != "Qwen/Qwen3-8B" || mc.Spec.Revision != sha8 || len(mc.OwnerReferences) != 0 || mc.Namespace != ns {
		t.Errorf("the ModelCache: spec %+v, owners %v, namespace %s", mc.Spec, mc.OwnerReferences, mc.Namespace)
	}
	if w := mc.Status.Weights; w == nil || w.State != v1alpha1.CachePending || !w.UpdatedAt.Time.Equal(t0) || w.Bytes != 0 {
		t.Errorf("a running fetch: weights %+v", w)
	}

	// A fetch that runs for minutes writes once at its start and once at its end.
	p.cluster.ClearActions()
	for i := 0; i < 3; i++ {
		p.pass(5 * time.Second)
	}
	if w := p.cacheWrites(); len(w) != 0 {
		t.Errorf("the fetch still running: %v", w)
	}
	if err := p.cluster.CompleteJobWithMessage(ns, platform.FetchJobName("Qwen/Qwen3-8B", sha8), copiedDone); err != nil {
		t.Fatal(err)
	}
	p.pass(5 * time.Second)
	if w := p.weights(); w.State != v1alpha1.CachePresent || w.Bytes != 16400000000 || !w.UpdatedAt.Time.Equal(t0.Add(20*time.Second)) || w.Code != "" {
		t.Errorf("a copied fetch: weights %+v", w)
	}
	if st := p.status(qwen); st.Fetch == nil || st.Fetch.Outcome != v1alpha1.FetchCopied || st.Fetch.Bytes != 16400000000 {
		t.Errorf("status.fetch: %+v", st.Fetch)
	}
	// The pass that ends the fetch writes the weights (step 6), and as the start's first pass of step 8 it touches
	// the entry: two status writes, once per start.
	if got := strings.Join(p.cacheWrites(), ", "); got != "update/status, update/status" {
		t.Errorf("the end of the fetch: %s", got)
	}
	p.checkRole()
}

func TestTheWeightsOfEachOutcome(t *testing.T) {
	t.Run("failed", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toFetching()
		if err := p.cluster.FailJob(ns, platform.FetchJobName("Qwen/Qwen3-8B", sha8), `{"event":"error","code":"NO_SAFETENSORS"}`); err != nil {
			t.Fatal(err)
		}
		p.pass(5 * time.Second)
		if st := p.status(qwen); st.Phase != v1alpha1.PhaseFailed {
			t.Fatalf("a failed fetch: %s", st.Phase)
		}
		if w := p.weights(); w.State != v1alpha1.CacheFailed || w.Code != "NO_SAFETENSORS" || !w.UpdatedAt.Time.Equal(t0.Add(5*time.Second)) {
			t.Errorf("a failed fetch: weights %+v", w)
		}
	})
	t.Run("cached, after a failure", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toFetching()
		mc := p.modelCache()
		mc.Status.Weights = &v1alpha1.CachedWeights{State: v1alpha1.CacheFailed, Code: "NO_SAFETENSORS", Bytes: 99}
		if _, err := p.r.Kube.UpdateModelCacheStatus(context.Background(), mc); err != nil {
			t.Fatal(err)
		}
		if err := p.cluster.CompleteJobWithMessage(ns, platform.FetchJobName("Qwen/Qwen3-8B", sha8), `{"event":"cached"}`); err != nil {
			t.Fatal(err)
		}
		p.pass(5 * time.Second)
		if w := p.weights(); w.State != v1alpha1.CachePresent || w.Code != "" || w.Bytes != 99 {
			t.Errorf("a cached fetch: weights %+v; want present, no code, the bytes as they were", w)
		}
		if st := p.status(qwen); st.Fetch.Bytes != 0 {
			t.Errorf("only a copied fetch has bytes: %+v", st.Fetch)
		}
	})
	t.Run("reused", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toReady(nil)
		if err := p.cluster.Tracker().Delete(kube.ModelCaches, ns, cacheName); err != nil {
			t.Fatal(err)
		}
		p.restart(qwen, p.clock.now.Add(time.Hour))
		if st := p.status(qwen); st.Fetch == nil || st.Fetch.Outcome != v1alpha1.FetchReused {
			t.Fatalf("a restart: fetch %+v", st.Fetch)
		}
		if w := p.weights(); w.State != v1alpha1.CachePresent || w.Bytes != 0 {
			t.Errorf("a reused fetch: weights %+v", w)
		}
	})
}

// No ModelCache on a cluster that doesn't serve them, and nothing about it ever stops a model.
func TestAModelCacheIsNeverAReasonToWait(t *testing.T) {
	t.Run("not served", func(t *testing.T) {
		p := newPoolHarness(t)
		logs := captureLogs(t)
		delete(p.disco.served, kube.ModelCaches.GroupVersion().String())
		p.toReady(nil)
		for i := 0; i < 3; i++ {
			p.pass(30 * time.Second)
		}
		for _, a := range p.cluster.Actions() {
			if a.GetResource().Resource == "modelcaches" {
				t.Errorf("a cluster without ModelCaches: %s %s", a.GetVerb(), a.GetResource().Resource)
			}
		}
		if n := logs.count(`"WARN"`, operator.LogNoModelCache); n != 1 {
			t.Errorf("%s logged %d times, want once\n%s", operator.LogNoModelCache, n, logs.buf)
		}
		if st := p.status(qwen); st.CacheKey == "" {
			t.Error("status.cacheKey needs no ModelCache")
		}
	})
	t.Run("a write that fails", func(t *testing.T) {
		p := newPoolHarness(t)
		logs := captureLogs(t)
		p.cluster.PrependReactor("create", "modelcaches", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("the API server timed out")
		})
		p.toServing(qwen, qwenSource, nil)
		p.reconcile(qwen)
		if st := p.status(qwen); st.Phase != v1alpha1.PhaseDeploying {
			t.Errorf("the model waits for its ModelCache: %s", st.Phase)
		}
		if logs.count(`"WARN"`, operator.LogModelCacheFailed, `"model":"`+qwen+`"`, cacheName, "the API server timed out") == 0 {
			t.Errorf("the log has\n%s", logs.buf)
		}
	})
	t.Run("a conflict", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toFetching()
		conflicts := 1
		p.cluster.PrependReactor("update", "modelcaches", func(k8stesting.Action) (bool, runtime.Object, error) {
			if conflicts > 0 {
				conflicts--
				return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "podserve.dev", Resource: "modelcaches"}, cacheName, errors.New("the object has been modified"))
			}
			return false, nil, nil
		})
		if err := p.cluster.CompleteJobWithMessage(ns, platform.FetchJobName("Qwen/Qwen3-8B", sha8), copiedDone); err != nil {
			t.Fatal(err)
		}
		p.pass(5 * time.Second)
		if w := p.weights(); w.State != v1alpha1.CachePresent {
			t.Errorf("a conflict is read again in the same pass: weights %+v", w)
		}
	})
}

// report is a launcher's report for the compile cache.
func report(key, state string, bytes int64, msg string) kube.Report {
	return kube.Report{CacheKey: key, CompileCache: kube.ReportCompileCache{State: state, Bytes: bytes, Error: msg}}
}

// podCacheKey is the cache key on the model's pod template.
func (h *harness) podCacheKey() string {
	h.t.Helper()
	dep, err := h.cluster.Get(kube.Deployments, ns, qwen)
	if err != nil {
		h.t.Fatal(err)
	}
	labels, _, _ := unstructured.NestedStringMap(dep.Object, "spec", "template", "metadata", "labels")
	if labels[platform.CacheKeyLabel] == "" {
		h.t.Fatal("the pod template has no cache key")
	}
	return labels[platform.CacheKeyLabel]
}

func (h *harness) entry(key string) *v1alpha1.CacheEntry {
	h.t.Helper()
	mc := h.modelCache()
	if mc == nil {
		h.t.Fatal("no ModelCache")
	}
	return mc.Status.FindEntry(key)
}

func compile(e *v1alpha1.CacheEntry) string {
	if e == nil || e.CompileCache == nil {
		return "none"
	}
	s := string(e.CompileCache.State)
	if e.CompileCache.Bytes > 0 {
		s += " " + strconv.FormatInt(e.CompileCache.Bytes, 10)
	}
	if e.CompileCache.Message != "" {
		s += " " + e.CompileCache.Message
	}
	return s
}

func TestTheCompileCacheOfAStart(t *testing.T) {
	p := newPoolHarness(t)
	p.toServing(qwen, qwenSource, nil)
	p.reconcile(qwen) // the children; no pod yet
	key := p.podCacheKey()
	if st := p.status(qwen); st.CacheKey != key {
		t.Errorf("status.cacheKey %q, the pods' %q", st.CacheKey, key)
	}
	e := p.entry(key)
	if e == nil || e.GPUType != "nvidia-l4" || !e.LastUsedAt.Time.Equal(p.clock.now) || e.CompileCache != nil {
		t.Fatalf("the start's first pass of step 8: entry %+v", e)
	}
	touched := p.clock.now

	// A pod that runs but hasn't started isn't asked.
	p.pods(fakekube.StageLoading)
	p.pass(5 * time.Second)
	for _, r := range p.launchers.read {
		if len(r) != 0 {
			t.Errorf("a pod that hasn't started was asked for its report: %v", r)
		}
	}
	if e := p.entry(key); !e.LastUsedAt.Time.Equal(touched) {
		t.Errorf("touched again with nothing changed: %v", e.LastUsedAt)
	}

	pod := p.podNames()[0]
	p.pods(fakekube.StageStarted)
	var storedAt time.Time
	for _, c := range []struct {
		report kube.Report
		want   string
	}{
		{report(key, "off", 0, ""), "none"},
		{report(key, "pending", 0, ""), "none"},
		{report(key, "miss", 0, ""), "pending"},
		{report(key, "error", 0, "gsutil: 403"), "pending"},
		{report(key, "stored", 734003200, ""), "present 734003200"},
		{report("another-key", "rejected", 0, "bad archive"), "present 734003200"},
	} {
		p.launchers.reports = map[string]kube.Report{pod: c.report}
		p.pass(5 * time.Second)
		if got := compile(p.entry(key)); got != c.want {
			t.Errorf("%s %s: the entry's compile cache is %s, want %s", c.report.CacheKey, c.report.CompileCache.State, got, c.want)
		}
		if c.report.CompileCache.State == "stored" {
			storedAt = p.clock.now
		}
	}
	if e := p.entry(key); e.CompileCache == nil || !e.CompileCache.UpdatedAt.Time.Equal(storedAt) || !e.LastUsedAt.Time.Equal(storedAt) {
		t.Errorf("the entry: %+v; want updatedAt and lastUsedAt at the pass that stored it, %v", e, storedAt)
	}

	// The same report again writes nothing; a pod that can't be read changes nothing.
	p.launchers.reports = map[string]kube.Report{pod: report(key, "stored", 734003200, "")}
	p.cluster.ClearActions()
	p.pass(5 * time.Second)
	p.launchers.errs = map[string]error{pod: errors.New("connection refused")}
	p.pass(5 * time.Second)
	if w := p.cacheWrites(); len(w) != 0 {
		t.Errorf("nothing changed, but the ModelCache was written: %v", w)
	}
	p.launchers.errs = nil

	// Ready: the pass that writes Ready still reads; after it, nothing is read or written.
	p.launchers.reports = map[string]kube.Report{pod: report(key, "hit", 734003200, "")}
	if err := p.cluster.SetServingPods(ns, qwen, fakekube.StageReady); err != nil {
		t.Fatal(err)
	}
	if err := p.cluster.SetGatewayAddress(ns, platform.GatewayName, gatewayAddr); err != nil {
		t.Fatal(err)
	}
	p.settle()
	reads := len(p.launchers.read)
	p.cluster.ClearActions()
	for i := 0; i < 3; i++ {
		p.pass(30 * time.Second)
	}
	if len(p.launchers.read) != reads {
		t.Errorf("a Ready model's passes read %d reports", len(p.launchers.read)-reads)
	}
	for _, a := range p.cluster.Actions() {
		if a.GetResource().Resource == "modelcaches" {
			t.Errorf("a Ready model's pass: %s modelcaches", a.GetVerb())
		}
	}
	if st := p.status(qwen); st.CacheKey != key {
		t.Errorf("status.cacheKey %q", st.CacheKey)
	}

	// A new start touches the entry again, from the first pass that sees it under way (the pass that begins
	// it reads the status from before it).
	p.pods(fakekube.StageUnscheduled)
	p.pass(30 * time.Second)
	p.pass(5 * time.Second)
	if e := p.entry(key); !e.LastUsedAt.Time.Equal(p.clock.now) {
		t.Errorf("a recover: lastUsedAt %v, want %v", e.LastUsedAt, p.clock.now)
	}
	p.checkRole()
}

// With several pods, the strongest report wins; a rejected cache stays rejected.
func TestTheCompileCacheOfSeveralPods(t *testing.T) {
	p := newPoolHarness(t)
	p.toServing(qwen, qwenSource, autoscaling(2, 3, ""))
	p.reconcile(qwen)
	key := p.podCacheKey()
	p.pods(fakekube.StageStarted, fakekube.StageStarted)
	pods := p.podNames()
	for _, c := range []struct {
		a, b string
		want string
	}{
		{"not-stored", "miss", "pending"},
		{"not-stored", "not-stored", "absent"},
		{"hit", "not-stored", "present"},
		{"rejected", "hit", "rejected vLLM refused the archive"},
		{"hit", "hit", "rejected vLLM refused the archive"},
	} {
		p.launchers.reports = map[string]kube.Report{
			pods[0]: report(key, c.a, 0, "vLLM refused the archive"),
			pods[1]: report(key, c.b, 0, "vLLM refused the archive"),
		}
		p.pass(5 * time.Second)
		if got := compile(p.entry(key)); got != c.want {
			t.Errorf("%s and %s: %s, want %s", c.a, c.b, got, c.want)
		}
	}
	if got := strings.Join(p.launchers.read[len(p.launchers.read)-1], " "); got != strings.Join(pods, " ") {
		t.Errorf("the pods asked: %s", got)
	}
}

// With the compile cache off, the launchers report no key: the entry is touched, its compile cache never set.
func TestTheCompileCacheOff(t *testing.T) {
	p := newPoolHarness(t)
	p.toServing(qwen, qwenSource, nil)
	p.reconcile(qwen)
	key := p.podCacheKey()
	p.pods(fakekube.StageStarted)
	p.launchers.reports = map[string]kube.Report{p.podNames()[0]: report("", "off", 0, "")}
	p.pass(5 * time.Second)
	if e := p.entry(key); e == nil || e.CompileCache != nil {
		t.Errorf("the entry: %+v", e)
	}
	if st := p.status(qwen); st.CacheKey != key {
		t.Errorf("status.cacheKey %q, want the pods' %q", st.CacheKey, key)
	}
}

// A revision fetched before v0.4 has no ModelCache, and its attempt's step 6 doesn't run again. Step 8 runs only once
// the weights are in the bucket, so its first write records them present (the T3 review; P06 AC7).
func TestTheWeightsOfARevisionFromV03(t *testing.T) {
	p := newPoolHarness(t)
	p.toReady(nil)
	if err := p.cluster.Tracker().Delete(kube.ModelCaches, ns, cacheName); err != nil {
		t.Fatal(err)
	}
	p.pods(fakekube.StageUnscheduled) // the upgrade's restart, or a reclaimed node: a recover
	p.pass(30 * time.Second)
	p.pass(5 * time.Second)
	if w := p.weights(); w == nil || w.State != v1alpha1.CachePresent || w.Bytes != 0 || w.Code != "" || !w.UpdatedAt.Time.Equal(p.clock.now) {
		t.Errorf("the weights: %+v", w)
	}
	if e := p.entry(p.podCacheKey()); e == nil {
		t.Error("no entry for the start")
	}
}
