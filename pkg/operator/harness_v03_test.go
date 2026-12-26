package operator_test

// What P05's reconcile tests share (spine, P05 T3), on reconcile_test.go's harness: a recorder and the pods'
// metrics faked, a walk to Ready through the probes' streak, and one-line forms of a start and a recorder's
// calls. Not to be edited by a build task.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/profile"
)

const (
	qwen        = "qwen3-8b"
	qwenSource  = "hf://Qwen/Qwen3-8B"
	gatewayAddr = "10.10.0.5"
)

// The prober's three answers.
var (
	reached   = operator.ProbeResult{Reached: true, Status: 200}
	responder = operator.ProbeResult{Responder: true, Status: 503, Message: fmt.Sprintf(operator.MsgResponderHit, 503)}
	noAnswer  = operator.ProbeResult{Message: fmt.Sprintf(operator.MsgTransport, "timeout")}
)

// fakeRecorder keeps what the reconcile told it: the latest start it was given, and every other call in order.
type fakeRecorder struct {
	seen  int
	start *v1alpha1.LastStart
	calls []string // "woke qwen3-8b", "slept qwen3-8b", "gone qwen3-8b", "pool-silent qwen3-8b" (v0.4)
}

func (f *fakeRecorder) Seen(_ string, s *v1alpha1.LastStart) { f.seen, f.start = f.seen+1, s }
func (f *fakeRecorder) Woke(m string)                        { f.calls = append(f.calls, "woke "+m) }
func (f *fakeRecorder) Slept(m string)                       { f.calls = append(f.calls, "slept "+m) }
func (f *fakeRecorder) Gone(m string)                        { f.calls = append(f.calls, "gone "+m) }
func (f *fakeRecorder) PoolSilent(m string)                  { f.calls = append(f.calls, "pool-silent "+m) }

// fakeLoads is the pods' metrics: pod i has loads[i], or errs[i]; a pod past either list has nothing to do and
// has finished nothing.
type fakeLoads struct {
	loads []kube.Load
	errs  []error
	reads int
	asked int // the pods in the last read
	// kv is every page's KV cache; nil is the usual one, 43,424 tokens, so a model's is read once (v0.5, P07 T3).
	kv *kube.KVCache
}

func (f *fakeLoads) Read(_ context.Context, pods []unstructured.Unstructured) []kube.PodLoad {
	f.reads, f.asked = f.reads+1, len(pods)
	out := make([]kube.PodLoad, len(pods))
	for i, p := range pods {
		out[i].Pod = p.GetName()
		if i < len(f.errs) && f.errs[i] != nil {
			out[i].Err = f.errs[i]
		} else if i < len(f.loads) {
			out[i].Load = f.loads[i]
		}
		if out[i].Err == nil {
			out[i].Load.KVCache = kube.KVCache{Known: true, Tokens: 43424}
			if f.kv != nil {
				out[i].Load.KVCache = *f.kv
			}
		}
	}
	return out
}

// newStartHarness is newHarness with a recorder and the pods' metrics.
func newStartHarness(t *testing.T) (*harness, *fakeRecorder, *fakeLoads) {
	t.Helper()
	h, rec, loads := newHarness(t), &fakeRecorder{}, &fakeLoads{}
	h.r.Recorder, h.r.PodMetrics = rec, loads
	return h, rec, loads
}

func autoscaling(min, max int32, idleAfter string) func(*v1alpha1.ModelService) {
	return func(ms *v1alpha1.ModelService) {
		ms.Spec.Autoscaling = &v1alpha1.AutoscalingSpec{MinReplicas: &min, MaxReplicas: max, IdleAfter: idleAfter}
	}
}

func withTimeout(d string, also func(*v1alpha1.ModelService)) func(*v1alpha1.ModelService) {
	return func(ms *v1alpha1.ModelService) {
		ms.Annotations = map[string]string{v1alpha1.AnnotationStartTimeout: d}
		if also != nil {
			also(ms)
		}
	}
}

func (h *harness) advance(d time.Duration) { h.clock.now = h.clock.now.Add(d) }

// pass is d later, and one reconcile of the model.
func (h *harness) pass(d time.Duration) operator.Result {
	h.t.Helper()
	h.advance(d)
	return h.reconcile(qwen)
}

// pods puts one pod of the model at each stage.
func (h *harness) pods(stages ...fakekube.Stage) {
	h.t.Helper()
	if err := h.cluster.SetServingPodStages(ns, qwen, stages...); err != nil {
		h.t.Fatal(err)
	}
}

// settle runs the passes that make a model with Ready pods Ready: four probes, 5 s apart, of which the first is
// now.
func (h *harness) settle() {
	h.t.Helper()
	h.prober.result = reached
	h.pass(0)
	for i := 0; i < 3; i++ {
		h.pass(5 * time.Second)
	}
	if st := h.status(qwen); st.Phase != v1alpha1.PhaseReady {
		h.t.Fatalf("four probes over 15 s reached the model: want Ready, got %s/%s %s %q", st.Phase, st.Stage, st.Reason, st.ReasonMessage)
	}
}

// toReady deploys Qwen3-8B, changed by mutate, and walks it to Ready with every pod it asks for, 15 s after t0.
func (h *harness) toReady(mutate func(*v1alpha1.ModelService)) {
	h.t.Helper()
	h.toServing(qwen, qwenSource, mutate)
	h.reconcile(qwen) // the fetch done, the children applied
	if err := h.cluster.SetServingPods(ns, qwen, fakekube.StageReady); err != nil {
		h.t.Fatal(err)
	}
	if err := h.cluster.SetGatewayAddress(ns, platform.GatewayName, gatewayAddr); err != nil {
		h.t.Fatal(err)
	}
	h.settle()
	h.checkRole()
	h.cluster.ClearActions()
}

// event is a scale-up event about the model's pod number i, seen at at; the next one with the same reason about
// the same pod replaces it, as Kubernetes updates an event that repeats.
func (h *harness) event(i int, reason, message string, at time.Time) {
	h.t.Helper()
	pods, err := h.r.Kube.Serving(context.Background(), qwen)
	if err != nil || len(pods.Pods) <= i {
		h.t.Fatalf("no pod %d: %v", i, err)
	}
	pod := pods.Pods[i].GetName()
	name := pod + "." + strings.ToLower(reason)
	_ = h.cluster.Tracker().Delete(kube.Events, ns, name)
	if err := h.cluster.Add(kube.Events, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Event", "metadata": map[string]any{"name": name, "namespace": ns},
		"involvedObject": map[string]any{"kind": "Pod", "namespace": ns, "name": pod},
		"reason":         reason, "message": message,
		"firstTimestamp": at.UTC().Format(time.RFC3339), "lastTimestamp": at.UTC().Format(time.RFC3339),
	}}); err != nil {
		h.t.Fatal(err)
	}
	h.cluster.ClearActions()
}

// verbs are the recorded actions on one resource ("deployments/scale" for a subresource) that aren't reads, as
// "patch qwen3-8b"; with reads, those too.
func (h *harness) verbs(resource string, reads bool) []string {
	var out []string
	for _, a := range h.cluster.Actions() {
		res := a.GetResource().Resource
		if sub := a.GetSubresource(); sub != "" {
			res += "/" + sub
		}
		read := a.GetVerb() == "get" || a.GetVerb() == "list"
		if res != resource || read && !reads {
			continue
		}
		name := ""
		if n, ok := a.(interface{ GetName() string }); ok {
			name = " " + n.GetName()
		}
		out = append(out, a.GetVerb()+name)
	}
	return out
}

// newOperator puts a new operator process in place of the reconciler: the same cluster, the same pod (v0.4), and
// nothing remembered. Its Hub refuses to answer, so whatever still works needs no plan.
func (h *harness) newOperator() {
	old := h.r
	h.r = &operator.Reconciler{Kube: old.Kube, GCP: old.GCP, Prober: old.Prober, Clock: old.Clock, Version: old.Version,
		PodMetrics: old.PodMetrics, Recorder: old.Recorder, PodName: old.PodName, Launchers: old.Launchers,
		Hubs: func(string) modelservice.Hub { return noHub{} }}
}

// noHub is a Hugging Face Hub that can't be reached.
type noHub struct{}

func (noHub) Model(context.Context, string, string) (profile.Model, error) {
	return profile.Model{}, errors.New("the Hub can't be reached")
}

// logged collects what the test logs from here on; count is how many of the lines hold every one of parts.
type logged struct{ buf *bytes.Buffer }

func captureLogs(t *testing.T) logged {
	t.Helper()
	before, buf := slog.Default(), &bytes.Buffer{}
	slog.SetDefault(slog.New(slog.NewJSONHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	return logged{buf}
}

func (l logged) count(parts ...string) int {
	n := 0
line:
	for _, line := range strings.Split(l.buf.String(), "\n") {
		for _, p := range parts {
			if line == "" || !strings.Contains(line, p) {
				continue line
			}
		}
		n++
	}
	return n
}

// setStatus rewrites the stored status, as another operator (an older one, or the one before a restart) left it.
func (h *harness) setStatus(change func(*v1alpha1.ModelServiceStatus)) {
	h.t.Helper()
	st := h.status(qwen)
	change(&st)
	if err := h.r.Kube.UpdateStatus(context.Background(), qwen, st); err != nil {
		h.t.Fatal(err)
	}
	h.cluster.ClearActions()
}

// startLine is a start in one line, its times in seconds from t0: "deploy@0 fetch:420 node:30 loading:-" while
// it runs, and "... ready@620" once it has ended.
func startLine(s *v1alpha1.LastStart) string {
	if s == nil {
		return "none"
	}
	b := strings.Builder{}
	fmt.Fprintf(&b, "%s@%d", s.Kind, int(s.StartedAt.Sub(t0).Seconds()))
	for _, g := range s.Stages {
		if g.Seconds == nil {
			fmt.Fprintf(&b, " %s:-", g.Stage)
		} else {
			fmt.Fprintf(&b, " %s:%d", g.Stage, *g.Seconds)
		}
	}
	if s.ReadyAt != nil {
		fmt.Fprintf(&b, " ready@%d", int(s.ReadyAt.Sub(t0).Seconds()))
	}
	return b.String()
}

func (h *harness) wantStart(when, want string) {
	h.t.Helper()
	if got := startLine(h.status(qwen).LastStart); got != want {
		h.t.Errorf("%s: lastStart\n got %s\nwant %s", when, got, want)
	}
}

func (h *harness) wantCounts(when string, replicas, ready int32) {
	h.t.Helper()
	if st := h.status(qwen); st.Replicas != replicas || st.ReadyReplicas != ready {
		h.t.Errorf("%s: replicas %d, readyReplicas %d; want %d, %d", when, st.Replicas, st.ReadyReplicas, replicas, ready)
	}
}
