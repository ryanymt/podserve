package main

// Parked spine test (P06 T2) for T14: `git mv` it to cmd/podserve/cache_v04_test.go, unchanged. deploy's
// --warm-node, status's cache lines and `podserve caches` (docs/design/cli.md "The autoscaling flags",
// "podserve status", "podserve caches"; P06 AC5, AC7, D6, D7, D13).

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

// --warm-node is an autoscaling flag: it sets spec.autoscaling.warmNode, and only that.
func TestDeployWarmNodeFlag(t *testing.T) {
	for name, c := range map[string]struct {
		args []string
		want bool
	}{
		"asked for":        {[]string{"--min-replicas", "0", "--max-replicas", "1", "--warm-node"}, true},
		"turned off":       {[]string{"--min-replicas", "0", "--max-replicas", "1", "--warm-node=false"}, false},
		"not given":        {[]string{"--min-replicas", "0", "--max-replicas", "1"}, false},
		"with a time, too": {[]string{"--min-replicas", "0", "--max-replicas", "2", "--idle-after", "30m", "--warm-node=true"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, false)
			readyScript(t, e, "qwen3-8b")
			if code := e.run(append([]string{"deploy", "hf://Qwen/Qwen3-8B"}, c.args...)...); code != 0 {
				t.Fatalf("exit %d\n%s", code, e.stderr.String())
			}
			got := modelOf(t, e, "qwen3-8b").Spec.Autoscaling
			if got == nil || got.WarmNode != c.want || got.MinReplicas == nil || *got.MinReplicas != 0 {
				t.Errorf("spec.autoscaling is %+v, want warmNode %v with a minimum of 0", got, c.want)
			}
		})
	}
}

func TestDeployWarmNodeRefused(t *testing.T) {
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"with --replicas": {[]string{"hf://Qwen/Qwen3-8B", "--replicas", "1", "--warm-node"},
			"podserve: --replicas sets a fixed count; it cannot be combined with --min-replicas, --max-replicas, --idle-after or --warm-node\n"},
		"with -f": {[]string{"-f", "model.yaml", "--warm-node"}, "podserve: -f FILE cannot be combined with SOURCE or spec flags\n"},
		"a model that doesn't sleep": {[]string{"hf://Qwen/Qwen3-8B", "--min-replicas", "1", "--max-replicas", "2", "--warm-node"},
			"podserve: invalid spec: spec.autoscaling.warmNode: needs spec.autoscaling.minReplicas 0 (only a model that sleeps has a warm node)\n"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, false)
			if code := e.run(append([]string{"deploy"}, c.args...)...); code != 2 || e.stderr.String() != c.want {
				t.Errorf("exit %d stderr\n got: %q\nwant: %q", code, e.stderr.String(), c.want)
			}
			if len(e.outputs) != 0 {
				t.Errorf("refused before anything else runs, but it ran %v", e.outputs)
			}
		})
	}
}

// The --dry-run's ModelService carries the field.
func TestDeployWarmNodeDryRun(t *testing.T) {
	e := newEnv(t, false)
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B", "--min-replicas", "0", "--max-replicas", "1", "--warm-node", "--dry-run"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	first, _, _ := strings.Cut(e.stdout.String(), "\n---\n")
	if !strings.Contains(first, "kind: ModelService") || !strings.Contains(first, "\n    warmNode: true\n") {
		t.Errorf("the ModelService document has no warmNode: true\n%s", first)
	}
}

var cacheT0 = time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)

const (
	key8   = "k196986ea991c911c2824"
	key8b  = "k0123456789abcdef0123"
	sha14  = "40c069824f4fed3a6e8ab2a6ad1cbbf75eb2ba73"
	bytes8 = 16381747811 // Qwen3-8B's weights: 15.3 GiB
)

// seedCache adds a ModelCache for the revision, named as the operator names it.
func seedCache(t *testing.T, e *env, repo, sha string, st v1alpha1.ModelCacheStatus) string {
	t.Helper()
	mc := &v1alpha1.ModelCache{}
	mc.APIVersion, mc.Kind = "podserve.dev/v1alpha1", v1alpha1.ModelCacheKind
	mc.Name, mc.Namespace = platform.ModelCacheName(repo, sha), platform.Namespace
	mc.CreationTimestamp = metav1.NewTime(cacheT0)
	mc.Spec = v1alpha1.ModelCacheSpec{Repo: repo, Revision: sha}
	mc.Status = st
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(mc)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.cluster.Add(kube.ModelCaches, &unstructured.Unstructured{Object: u}); err != nil {
		t.Fatal(err)
	}
	return mc.Name
}

func item(state v1alpha1.CacheState, bytes int64, msg string) *v1alpha1.CachedItem {
	return &v1alpha1.CachedItem{State: state, Bytes: bytes, Message: msg, UpdatedAt: metav1.NewTime(cacheT0)}
}

func weights(state v1alpha1.CacheState, bytes int64, code string) *v1alpha1.CachedWeights {
	return &v1alpha1.CachedWeights{State: state, Bytes: bytes, Code: code, UpdatedAt: metav1.NewTime(cacheT0)}
}

// sleepingModel is a model seeded with a revision and, when key isn't empty, a cache key.
func sleepingModel(t *testing.T, e *env, name, key string) {
	t.Helper()
	zero := int32(0)
	seedScaling(t, e, name, &v1alpha1.AutoscalingSpec{MinReplicas: &zero, MaxReplicas: 1, IdleAfter: "15m", WarmNode: true},
		v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseIdle, Stage: v1alpha1.StageIdle, ResolvedRevision: sha8, Profile: profile8, CacheKey: key})
}

// status's cache lines follow Start when the model's ModelCache exists, and only then.
func TestStatusCacheLines(t *testing.T) {
	name8 := platform.ModelCacheName("Qwen/Qwen3-8B", sha8)
	for _, c := range []struct {
		name  string
		key   string // the model's status.cacheKey
		cache *v1alpha1.ModelCacheStatus
		want  string // the lines after Start; "" for none
	}{
		{"no ModelCache: v0.3's lines only", key8, nil, ""},
		{"everything there", key8, &v1alpha1.ModelCacheStatus{Weights: weights(v1alpha1.CachePresent, bytes8, ""),
			Entries: []v1alpha1.CacheEntry{
				{Key: key8b, LastUsedAt: metav1.NewTime(cacheT0), CompileCache: item(v1alpha1.CacheFailed, 0, "other")},
				{Key: key8, GPUType: "nvidia-l4", LastUsedAt: metav1.NewTime(cacheT0), CompileCache: item(v1alpha1.CachePresent, 47247360, ""),
					Snapshot: item(v1alpha1.CachePresent, 0, "")}}},
			"Cache:     " + name8 + " (key " + key8 + ")\nWeights:   present, 15.3 GiB\nCompile:   present, 45.1 MiB\nSnapshot:  present\n"},
		{"weights reused: no bytes; no entry for the key yet", key8, &v1alpha1.ModelCacheStatus{Weights: weights(v1alpha1.CachePresent, 0, ""),
			Entries: []v1alpha1.CacheEntry{{Key: key8b, LastUsedAt: metav1.NewTime(cacheT0), CompileCache: item(v1alpha1.CachePresent, 1, "")}}},
			"Cache:     " + name8 + " (key " + key8 + ")\nWeights:   present\nCompile:   -\nSnapshot:  -\n"},
		{"a rejected archive and a failed snapshot", key8, &v1alpha1.ModelCacheStatus{Weights: weights(v1alpha1.CachePresent, 1<<30, ""),
			Entries: []v1alpha1.CacheEntry{{Key: key8, LastUsedAt: metav1.NewTime(cacheT0),
				CompileCache: item(v1alpha1.CacheRejected, 512<<10, "the engine exited before it was healthy"),
				Snapshot:     item(v1alpha1.CacheFailed, 0, "no snapshot after 10m")}}},
			"Cache:     " + name8 + " (key " + key8 + ")\nWeights:   present, 1.0 GiB\nCompile:   rejected, 0.5 MiB (the engine exited before it was healthy)\nSnapshot:  failed (no snapshot after 10m)\n"},
		{"a failed fetch: no key before the first render", "", &v1alpha1.ModelCacheStatus{Weights: weights(v1alpha1.CacheFailed, 0, "GATED_NO_TOKEN")},
			"Cache:     " + name8 + "\nWeights:   failed (GATED_NO_TOKEN)\nCompile:   -\nSnapshot:  -\n"},
		{"a fetch still running", key8, &v1alpha1.ModelCacheStatus{Weights: weights(v1alpha1.CachePending, 0, "")},
			"Cache:     " + name8 + " (key " + key8 + ")\nWeights:   pending\nCompile:   -\nSnapshot:  -\n"},
		{"no status yet", key8, &v1alpha1.ModelCacheStatus{},
			"Cache:     " + name8 + " (key " + key8 + ")\nWeights:   -\nCompile:   -\nSnapshot:  -\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, false)
			sleepingModel(t, e, "m", c.key)
			if c.cache != nil {
				seedCache(t, e, "Qwen/Qwen3-8B", sha8, *c.cache)
			}
			if code := e.run("status", "m"); code != 0 {
				t.Fatalf("exit %d\n%s", code, e.stderr.String())
			}
			_, after, ok := strings.Cut(e.stdout.String(), "\nStart:")
			_, after, _ = strings.Cut(after, "\n")
			if !ok || after != c.want {
				t.Errorf("the lines after Start\n got: %q\nwant: %q\nin:\n%s", after, c.want, e.stdout.String())
			}

			if code := e.run("status", "m", "-o", "json"); code != 0 {
				t.Fatalf("json: exit %d", code)
			}
			var got struct {
				Cache *struct {
					Name         string                  `json:"name"`
					Key          string                  `json:"key"`
					Weights      *v1alpha1.CachedWeights `json:"weights"`
					CompileCache *v1alpha1.CachedItem    `json:"compileCache"`
					Snapshot     *v1alpha1.CachedItem    `json:"snapshot"`
				} `json:"cache"`
			}
			var keys map[string]json.RawMessage
			if err := json.Unmarshal(e.stdout.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			_ = json.Unmarshal(e.stdout.Bytes(), &keys)
			if _, ok := keys["cache"]; !ok {
				t.Fatalf("json: no cache key\n%s", e.stdout.String())
			}
			if c.cache == nil {
				if got.Cache != nil {
					t.Errorf("json cache is %+v with no ModelCache, want null", got.Cache)
				}
				return
			}
			if got.Cache == nil || got.Cache.Name != name8 || got.Cache.Key != c.key || !sameJSON(got.Cache.Weights, c.cache.Weights) {
				t.Fatalf("json cache\n%s", e.stdout.String())
			}
			var want *v1alpha1.CacheEntry
			for i := range c.cache.Entries {
				if c.key != "" && c.cache.Entries[i].Key == c.key {
					want = &c.cache.Entries[i]
				}
			}
			var wc, ws *v1alpha1.CachedItem
			if want != nil {
				wc, ws = want.CompileCache, want.Snapshot
			}
			if !sameJSON(got.Cache.CompileCache, wc) || !sameJSON(got.Cache.Snapshot, ws) {
				t.Errorf("json: the entry's items as stored, for the model's key\n%s", e.stdout.String())
			}
		})
	}
}

// sameJSON compares two values as JSON: a metav1.Time read back from JSON is in local time.
func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func TestCaches(t *testing.T) {
	e := newEnv(t, false)
	name8 := seedCache(t, e, "Qwen/Qwen3-8B", sha8, v1alpha1.ModelCacheStatus{Weights: weights(v1alpha1.CachePresent, bytes8, ""),
		Entries: []v1alpha1.CacheEntry{
			{Key: key8, LastUsedAt: metav1.NewTime(cacheT0), CompileCache: item(v1alpha1.CachePresent, 47247360, ""), Snapshot: item(v1alpha1.CachePresent, 0, "")},
			{Key: key8b, LastUsedAt: metav1.NewTime(cacheT0), CompileCache: item(v1alpha1.CachePresent, 47000000, ""), Snapshot: item(v1alpha1.CacheFailed, 0, "x")},
			{Key: "k9", LastUsedAt: metav1.NewTime(cacheT0), CompileCache: item(v1alpha1.CacheRejected, 1, "y")},
		}})
	name14 := seedCache(t, e, "Qwen/Qwen3-14B", sha14, v1alpha1.ModelCacheStatus{Weights: weights(v1alpha1.CacheFailed, 0, "FETCH_FAILED")})
	// Two models on the 8B revision, one on another revision of the same repo; none on the 14B's.
	sleepingModel(t, e, "qwen3-8b", key8)
	sleepingModel(t, e, "a-second-8b", key8b)
	zero := int32(0)
	seedScaling(t, e, "old-8b", &v1alpha1.AutoscalingSpec{MinReplicas: &zero, MaxReplicas: 1},
		v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseIdle, ResolvedRevision: "0000000000000000000000000000000000000000"})

	if code := e.run("caches"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	want := "NAME                MODEL                REVISION      WEIGHTS            KEYS  COMPILED  SNAPSHOTS  MODELS\n" +
		name14 + "  hf://Qwen/Qwen3-14B  40c069824f4f  failed             0     0         0          -\n" +
		name8 + "  hf://Qwen/Qwen3-8B   b968826d9c46  present, 15.3 GiB  3     2         1          a-second-8b,qwen3-8b\n"
	if e.stdout.String() != want {
		t.Errorf("caches\n got:\n%s\nwant:\n%s", e.stdout.String(), want)
	}

	if code := e.run("caches", "-o", "json"); code != 0 {
		t.Fatalf("json: exit %d", code)
	}
	var rows []struct {
		Name     string                  `json:"name"`
		Repo     string                  `json:"repo"`
		Revision string                  `json:"revision"`
		Weights  *v1alpha1.CachedWeights `json:"weights"`
		Entries  []v1alpha1.CacheEntry   `json:"entries"`
		Models   []string                `json:"models"`
	}
	if err := json.Unmarshal(e.stdout.Bytes(), &rows); err != nil {
		t.Fatalf("%v\n%s", err, e.stdout.String())
	}
	if len(rows) != 2 || rows[0].Name != name14 || rows[0].Repo != "Qwen/Qwen3-14B" || rows[0].Revision != sha14 ||
		rows[0].Models == nil || len(rows[0].Models) != 0 || rows[0].Weights == nil || rows[0].Weights.Code != "FETCH_FAILED" {
		t.Errorf("json, the 14B's row: models [] (never null), the full revision, weights as stored\n%s", e.stdout.String())
	}
	if len(rows) == 2 && (rows[1].Name != name8 || len(rows[1].Entries) != 3 || rows[1].Entries[0].Key != key8 ||
		!reflect.DeepEqual(rows[1].Models, []string{"a-second-8b", "qwen3-8b"})) {
		t.Errorf("json, the 8B's row: its entries as stored, its models sorted\n%s", e.stdout.String())
	}
}

func TestCachesEmpty(t *testing.T) {
	e := newEnv(t, false)
	if code := e.run("caches"); code != 0 || e.stdout.String() != "No caches.\n" {
		t.Errorf("exit %d, stdout %q", code, e.stdout.String())
	}
	if code := e.run("caches", "-o", "json"); code != 0 || e.stdout.String() != "[]\n" {
		t.Errorf("json: exit %d, stdout %q", code, e.stdout.String())
	}
}

// A cluster whose platform predates v0.4 doesn't serve ModelCaches: caches says to re-run init, and
// status leaves the cache lines out.
func TestCachesBeforeV04sInit(t *testing.T) {
	e := newEnv(t, false)
	notServed := func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.NewNotFound(schema.GroupResource{Group: "podserve.dev", Resource: "modelcaches"}, "")
	}
	e.cluster.PrependReactor("list", "modelcaches", notServed)
	e.cluster.PrependReactor("get", "modelcaches", notServed)
	want := "podserve: this cluster has no ModelCache resource; run `podserve init` from v0.4 to install it\n"
	if code := e.run("caches"); code != 4 || e.stderr.String() != want {
		t.Errorf("exit %d, stderr %q; want 4, %q", code, e.stderr.String(), want)
	}
	sleepingModel(t, e, "m", key8)
	if code := e.run("status", "m"); code != 0 || strings.Contains(e.stdout.String(), "Cache:") {
		t.Errorf("status: exit %d\n%s", code, e.stdout.String())
	}
}
