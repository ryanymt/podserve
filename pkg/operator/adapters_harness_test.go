package operator_test

// What the tests of a base's adapters share (spine, P08 T3) for T10: `git mv` it to
// pkg/operator/adapters_harness_test.go, unchanged. LoRA bases with their status written by hand, their pods, the pods'
// launchers and metrics faked, and the recorded adapters behind a Hub. It uses newHarness of reconcile_test.go,
// newPoolHarness of harness_v04_test.go and the Hub's fixtures.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/internal/hffixture"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/hf"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/profile"
)

// The recorded adapters of Qwen3-8B, and their commits.
const (
	owlRepo    = "Sauers/Qwen3-8B-tawny-owl-128-neurons" // rank 32
	owlSHA     = "620d13b2ae1df84992c5074225d38d048fe68a07"
	sydneyRepo = "stlussea/sydney-qwen3-8b-lora" // rank 16
	sydneySHA  = "b747493463df0987ec411322d06c1122ff69c73f"
	npcRepo    = "NicoDeVargas/qwen3-8b-npc-dialogue-lora" // rank 16
	npcSHA     = "471f79f669d96521e1ad303884cb590c03e073dc"
	hipRepo    = "YixuanEvenXu/Qwen3-8B-HIP-adapter"        // rank 128
	newSHA     = "00000000000000000000000000000000000000aa" // the revision "v2" of any adapter
)

var deleteNow = metav1.DeleteOptions{}

func uriOf(repo, sha string) string {
	return platform.ModelURI("my-project-podserve-models", repo, sha)
}

// loraHub is the fixtures' Hub with their adapters, and the adapters it was asked for, "REPO@REVISION".
type loraHub struct {
	fixtureHub
	down  *bool
	asked *[]string
}

func (h loraHub) Model(ctx context.Context, repo, revision string) (profile.Model, error) {
	if *h.down {
		return noHub{}.Model(ctx, repo, revision)
	}
	return h.fixtureHub.Model(ctx, repo, revision)
}

func (h loraHub) Adapter(ctx context.Context, repo, revision string) (profile.Adapter, error) {
	*h.asked = append(*h.asked, repo+"@"+revision)
	if *h.down {
		_, err := noHub{}.Model(ctx, repo, revision)
		return profile.Adapter{}, err
	}
	fx, err := hffixture.Load(repo)
	if err != nil || revision != "main" && revision != "v2" && revision != newSHA && revision != fx.Info.SHA {
		return profile.Adapter{}, hf.ErrNotFound
	}
	a, err := fx.Adapter(h.token != "")
	if revision == "v2" || revision == newSHA {
		a.Revision = newSHA
	}
	return a, err
}

// loraPods is the launchers of the bases' pods: what each pod reports, and every list it was sent.
type loraPods struct {
	*fakeLaunchers
	held map[string][]kube.ReportAdapter // by pod name; a pod with no entry reports no adapters at all
	slow bool                            // a list sent is taken, and its new adapters stay pending
	bad  map[string]string               // by served name: why a pod can't load it
	err  error                           // what every sync answers
	sent []string                        // "POD LIST"
}

func (f *loraPods) Reports(ctx context.Context, pods []unstructured.Unstructured) []kube.PodReport {
	out := f.fakeLaunchers.Reports(ctx, pods)
	for i := range out {
		if out[i].Err == nil {
			out[i].Adapters = slices.Clone(f.held[out[i].Pod])
			if f.held[out[i].Pod] != nil && out[i].Adapters == nil {
				out[i].Adapters = []kube.ReportAdapter{}
			}
		}
	}
	return out
}

func (f *loraPods) SyncAdapters(_ context.Context, pods []unstructured.Unstructured, list []byte) error {
	for _, p := range pods {
		f.sent = append(f.sent, p.GetName()+" "+string(list))
		if f.err != nil {
			continue
		}
		f.load(p.GetName(), list)
	}
	return f.err
}

// load has the pod take the list, as its launcher does.
func (f *loraPods) load(pod string, list []byte) {
	var l struct{ Adapters []struct{ Name, URI string } }
	if err := json.Unmarshal(list, &l); err != nil {
		panic(err)
	}
	was, now := f.held[pod], []kube.ReportAdapter{}
	for _, a := range l.Adapters {
		r := kube.ReportAdapter{Name: a.Name, URI: a.URI, State: "loaded"}
		held := slices.ContainsFunc(was, func(h kube.ReportAdapter) bool {
			return h.Name == a.Name && h.URI == a.URI && h.State == "loaded"
		})
		if why, bad := f.bad[a.Name]; bad {
			r.State, r.Error = "failed", why
		} else if f.slow && !held {
			r.State = "pending"
		}
		now = append(now, r)
	}
	f.held[pod] = now
}

// loraLoads is the pods' metrics: the adapters each pod's requests use, by pod name.
type loraLoads struct {
	uses map[string][]string
	errs map[string]error
	read int
}

func (f *loraLoads) Read(_ context.Context, pods []unstructured.Unstructured) []kube.PodLoad {
	f.read++
	out := make([]kube.PodLoad, len(pods))
	for i, p := range pods {
		out[i].Pod, out[i].Err = p.GetName(), f.errs[p.GetName()]
		if out[i].Err == nil {
			out[i].Adapters = f.uses[p.GetName()]
			out[i].Load.Running = int64(len(out[i].Adapters))
		}
	}
	return out
}

type loraHarness struct {
	*harness
	pods  *loraPods
	loads *loraLoads
	asked []string // what the Hub was asked for
	down  bool     // the Hub doesn't answer
	made  int
}

func newLoRAHarness(t *testing.T) *loraHarness {
	t.Helper()
	l := &loraHarness{harness: newPoolHarness(t).harness,
		pods:  &loraPods{fakeLaunchers: &fakeLaunchers{errs: map[string]error{}}, held: map[string][]kube.ReportAdapter{}, bad: map[string]string{}},
		loads: &loraLoads{uses: map[string][]string{}, errs: map[string]error{}}}
	l.restart()
	return l
}

// restart puts a new operator process in the old one's place, which remembers nothing.
func (l *loraHarness) restart() {
	old := l.r
	l.r = &operator.Reconciler{Kube: old.Kube, GCP: old.GCP, Prober: old.Prober, Clock: old.Clock, Version: old.Version,
		PodName: old.PodName, PodMetrics: l.loads, Launchers: l.pods, Syncer: l.pods,
		Hubs: func(token string) modelservice.Hub { return loraHub{fixtureHub{token}, &l.down, &l.asked} }}
}

// base puts a ModelService of Qwen3-8B with spec.lora in the cluster, in a phase, as its own passes left it.
func (l *loraHarness) base(name string, phase v1alpha1.Phase, mutate func(*v1alpha1.ModelService)) {
	l.t.Helper()
	l.apply(name, qwenSource, func(ms *v1alpha1.ModelService) {
		ms.Spec.ServedModelName, ms.Spec.LoRA = name, &v1alpha1.LoRASpec{}
		if mutate != nil {
			mutate(ms)
		}
	})
	l.setPhase(name, phase)
}

func (l *loraHarness) setPhase(name string, phase v1alpha1.Phase) {
	l.t.Helper()
	if err := l.r.Kube.UpdateStatus(context.Background(), name, v1alpha1.ModelServiceStatus{Phase: phase, ResolvedRevision: sha8}); err != nil {
		l.t.Fatal(err)
	}
	l.cluster.ClearActions()
}

// pod puts a Ready pod of a base in the cluster, holding what its base's list names now.
func (l *loraHarness) pod(base, name string) {
	l.t.Helper()
	if err := l.cluster.Add(kube.Pods, &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": name, "namespace": ns, "labels": map[string]any{platform.ModelLabel: base}},
		"status": map[string]any{"phase": "Running", "podIP": "10.0.1.9",
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}}); err != nil {
		l.t.Fatal(err)
	}
	l.pods.held[name] = []kube.ReportAdapter{}
	for served, uri := range l.lists(base).Held {
		l.pods.held[name] = append(l.pods.held[name], kube.ReportAdapter{Name: served, URI: uri, State: "loaded"})
	}
}

// add creates an Adapter, each a second younger than the one before.
func (l *loraHarness) add(name, repo, base string, mutate func(*v1alpha1.Adapter)) {
	l.t.Helper()
	a := &v1alpha1.Adapter{}
	a.APIVersion, a.Kind, a.Name, a.Namespace = v1alpha1.GroupVersion.String(), v1alpha1.AdapterKind, name, ns
	a.CreationTimestamp = metav1.NewTime(t0.Add(time.Duration(l.made) * time.Second))
	l.made++
	a.Spec = v1alpha1.AdapterSpec{Source: "hf://" + repo, Revision: "main", Base: base, ServedModelName: name}
	if mutate != nil {
		mutate(a)
	}
	if err := l.cluster.Add(kube.Adapters, a); err != nil {
		l.t.Fatal(err)
	}
}

// change applies a new spec or annotations, as `kubectl apply` does.
func (l *loraHarness) change(name string, mutate func(*v1alpha1.Adapter)) {
	l.t.Helper()
	a := l.adapter(name)
	mutate(a)
	if _, err := l.r.Kube.ApplyAdapter(context.Background(), a); err != nil {
		l.t.Fatal(err)
	}
	l.cluster.ClearActions()
}

func (l *loraHarness) remove(name string) {
	l.t.Helper()
	if err := l.r.Kube.DeleteAdapter(context.Background(), name); err != nil {
		l.t.Fatal(err)
	}
	l.cluster.ClearActions()
}

func (l *loraHarness) adapter(name string) *v1alpha1.Adapter {
	l.t.Helper()
	a, err := l.r.Kube.GetAdapter(context.Background(), name)
	if err != nil {
		l.t.Fatal(err)
	}
	return a
}

func (l *loraHarness) lists(base string) kube.BaseAdapters {
	l.t.Helper()
	all, err := l.r.Kube.BaseAdapters(context.Background())
	if err != nil {
		l.t.Fatal(err)
	}
	return all[base]
}

// run is d later, and one pass of the base's adapters. What it did to the cluster must be the Role's, and nothing of
// the base's own: no write but of ConfigMaps, fetch Jobs and Adapters' statuses.
func (l *loraHarness) run(base string, d time.Duration) operator.Result {
	l.t.Helper()
	l.advance(d)
	l.cluster.ClearActions()
	res, err := l.r.ReconcileAdapters(context.Background(), base)
	if err != nil {
		l.t.Fatalf("ReconcileAdapters: %v", err)
	}
	l.checkRole()
	for _, a := range l.cluster.Actions() {
		write := a.GetVerb() != "get" && a.GetVerb() != "list"
		switch r := a.GetResource().Resource; {
		case write && r != "configmaps" && r != "jobs" && !(r == "adapters" && a.GetSubresource() == "status"):
			l.t.Errorf("an adapters' pass did a %s of %s", a.GetVerb(), r)
		}
	}
	return res
}

// until runs passes 5 s apart until the adapter is in the phase, 20 at most.
func (l *loraHarness) until(base, name string, phase v1alpha1.AdapterPhase) {
	l.t.Helper()
	for i := 0; i < 20; i++ {
		l.run(base, 5*time.Second)
		l.fetched()
		if l.adapter(name).Status.Phase == phase {
			return
		}
	}
	l.t.Fatalf("%s: %s, want %s", name, l.line(name), phase)
}

// fetched completes every fetch Job that runs.
func (l *loraHarness) fetched() {
	l.t.Helper()
	for _, r := range [][2]string{{owlRepo, owlSHA}, {sydneyRepo, sydneySHA}, {npcRepo, npcSHA}, {owlRepo, newSHA}} {
		job := platform.FetchJobName(r[0], r[1])
		if st, err := l.r.Kube.FetchJobState(context.Background(), job); err != nil {
			l.t.Fatal(err)
		} else if st.Exists && st.Phase == kube.JobRunning {
			if err := l.cluster.CompleteJobWithMessage(ns, job, `{"event":"done"}`); err != nil {
				l.t.Fatal(err)
			}
		}
	}
}

// serving is a Ready base "base" with one pod "p1", and these adapters served by it.
func serving(t *testing.T, adapters ...[2]string) *loraHarness {
	t.Helper()
	l := newLoRAHarness(t)
	l.base("base", v1alpha1.PhaseReady, nil)
	l.pod("base", "p1")
	for _, a := range adapters {
		l.add(a[0], a[1], "base", nil)
	}
	for _, a := range adapters {
		l.until("base", a[0], v1alpha1.AdapterReady)
	}
	l.pods.sent, l.asked = nil, nil
	return l
}

// line is an adapter's phase, reason and message in one line.
func (l *loraHarness) line(name string) string {
	st := l.adapter(name).Status
	return strings.TrimSpace(fmt.Sprintf("%s %s %s", st.Phase, st.Reason, st.Message))
}

func (l *loraHarness) want(when, name, line string) {
	l.t.Helper()
	if got := l.line(name); got != line {
		l.t.Errorf("%s: %s is %q, want %q", when, name, got, line)
	}
}

// wantLists checks a base's held list and routes, each as served names sorted and joined by a space.
func (l *loraHarness) wantLists(when, base, held, routed string) {
	l.t.Helper()
	b := l.lists(base)
	names := []string{}
	for n := range b.Held {
		names = append(names, n)
	}
	slices.Sort(names)
	if got := strings.Join(names, " "); got != held {
		l.t.Errorf("%s: %s holds %q, want %q", when, base, got, held)
	}
	if got := strings.Join(b.Routed, " "); got != routed {
		l.t.Errorf("%s: routed to %s: %q, want %q", when, base, got, routed)
	}
}

func (l *loraHarness) wantSent(when string, want ...string) {
	l.t.Helper()
	if !slices.Equal(l.pods.sent, want) {
		l.t.Errorf("%s: the pods were sent %q, want %q", when, l.pods.sent, want)
	}
	l.pods.sent = nil
}

// list is the pods' list as the launcher takes it, of served name and URI pairs.
func list(entries ...[2]string) string {
	out := []string{}
	for _, e := range entries {
		out = append(out, fmt.Sprintf(`{"name":%q,"uri":%q}`, e[0], e[1]))
	}
	return `{"adapters":[` + strings.Join(out, ",") + `]}`
}
