package main

// Parked spine test (P07 T3) for T10: `git mv` it to cmd/podserve/redeploy_v05_test.go, unchanged. One `podserve deploy`
// is one attempt, even when the operator runs a pass right after each write the CLI makes (docs/design/cli.md
// "Applying"; the P06 validation's Y1). The real operator runs here, against the CLI's fake cluster.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/gcp"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

// watched is the CLI's view of the cluster: every write of a ModelService is followed by after.
type watched struct {
	dynamic.Interface
	after  func()
	getErr error
	writes []string // "apply" with its JSON, or "patch" with its JSON
}

type watchedModels struct {
	dynamic.ResourceInterface
	w *watched
}

type watchedNamespaces struct {
	dynamic.NamespaceableResourceInterface
	w *watched
}

func (w *watched) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	r := w.Interface.Resource(gvr)
	if gvr != kube.ModelServices {
		return r
	}
	return watchedNamespaces{r, w}
}

func (n watchedNamespaces) Namespace(ns string) dynamic.ResourceInterface {
	return watchedModels{n.NamespaceableResourceInterface.Namespace(ns), n.w}
}

func (m watchedModels) Get(ctx context.Context, name string, o metav1.GetOptions, sub ...string) (*unstructured.Unstructured, error) {
	if m.w.getErr != nil {
		return nil, m.w.getErr
	}
	return m.ResourceInterface.Get(ctx, name, o, sub...)
}

func (m watchedModels) Apply(ctx context.Context, name string, u *unstructured.Unstructured, o metav1.ApplyOptions, sub ...string) (*unstructured.Unstructured, error) {
	b, _ := json.Marshal(u.Object)
	m.w.writes = append(m.w.writes, "apply "+string(b))
	out, err := m.ResourceInterface.Apply(ctx, name, u, o, sub...)
	m.w.after()
	return out, err
}

func (m watchedModels) Patch(ctx context.Context, name string, t types.PatchType, data []byte, o metav1.PatchOptions, sub ...string) (*unstructured.Unstructured, error) {
	m.w.writes = append(m.w.writes, "patch "+string(data))
	out, err := m.ResourceInterface.Patch(ctx, name, t, data, o, sub...)
	m.w.after()
	return out, err
}

type noSecret struct{}

func (noSecret) AccessSecret(context.Context, string) ([]byte, bool, error) { return nil, false, nil }
func (noSecret) ScaleUpCause(context.Context, string, gcp.ScaleUpEvent, time.Time, time.Time) (gcp.Cause, error) {
	return gcp.Cause{}, nil
}

type noProbe struct{}

func (noProbe) Probe(context.Context, string, string, string) operator.ProbeResult {
	return operator.ProbeResult{}
}

type envClock struct{ e *env }

func (c envClock) Now() time.Time { return c.e.now }

// redeploy is a record named qwen3-8b that an earlier deploy left, and the operator that runs after each write.
type redeploy struct {
	t      *testing.T
	e      *env
	w      *watched
	r      *operator.Reconciler
	starts []string // the kind of each attempt's start, in order
	last   v1alpha1.Attempt
}

func newRedeploy(t *testing.T, phase v1alpha1.Phase, reason, restartedAt string) *redeploy {
	t.Helper()
	d := &redeploy{t: t, e: newEnv(t, false)}
	d.w = &watched{Interface: d.e.cluster, after: d.pass}
	d.r = &operator.Reconciler{Kube: &kube.Client{Dynamic: d.e.cluster}, GCP: noSecret{}, Prober: noProbe{}, Clock: envClock{d.e},
		Hubs: func(token string) modelservice.Hub { return fakeHF{token: token} }, Version: "v0.5.0-test"}
	if code := d.deploy(); code != 0 {
		t.Fatalf("the first deploy: exit %d\n%s%s", code, d.e.stdout.String(), d.e.stderr.String())
	}
	d.change(func(ms *v1alpha1.ModelService) {
		if restartedAt != "" {
			ms.Annotations[v1alpha1.AnnotationRestartedAt] = restartedAt
			ms.Status.Attempt.RestartedAt = restartedAt
		}
		ms.Status.Phase, ms.Status.Reason = phase, reason
		if phase == v1alpha1.PhaseFailed {
			ms.Status.Failure = &v1alpha1.Failure{Kind: v1alpha1.FailureTimeout, Message: "not ready after 30m0s"}
		}
		d.last = *ms.Status.Attempt
	})
	d.starts, d.w.writes = nil, nil
	d.e.now = d.e.now.Add(time.Hour)
	return d
}

// change rewrites the record in the tracker, as someone else did.
func (d *redeploy) change(f func(*v1alpha1.ModelService)) {
	d.t.Helper()
	ms := modelOf(d.t, d.e, "qwen3-8b")
	f(ms)
	u, err := toUnstructuredModel(ms)
	if err != nil {
		d.t.Fatal(err)
	}
	if err := d.e.cluster.Tracker().Update(kube.ModelServices, u, platform.Namespace); err != nil {
		d.t.Fatal(err)
	}
}

func toUnstructuredModel(ms *v1alpha1.ModelService) (*unstructured.Unstructured, error) {
	b, err := json.Marshal(ms)
	if err != nil {
		return nil, err
	}
	u := &unstructured.Unstructured{}
	return u, u.UnmarshalJSON(b)
}

// pass is one pass of the operator; a new attempt's start is noted.
func (d *redeploy) pass() {
	if _, err := d.r.Reconcile(context.Background(), "qwen3-8b"); err != nil {
		d.t.Errorf("the operator's pass: %v", err)
	}
	st := modelOf(d.t, d.e, "qwen3-8b").Status
	if a := st.Attempt; a != nil && (a.Generation != d.last.Generation || a.RestartedAt != d.last.RestartedAt) {
		d.last = *a
		d.starts = append(d.starts, string(st.LastStart.Kind))
	}
}

// deploy runs the CLI. At each of its sleeps the operator has a pass, and the model is then Ready.
func (d *redeploy) deploy(args ...string) int {
	d.e.onSleep = func(int) {
		d.pass()
		d.change(func(ms *v1alpha1.ModelService) {
			ms.Status.Phase, ms.Status.Stage, ms.Status.Reason, ms.Status.Endpoint = v1alpha1.PhaseReady, v1alpha1.StageReady, "", "http://10.10.0.5/v1"
			ms.Status.Fetch = &v1alpha1.FetchStatus{Outcome: v1alpha1.FetchCached}
		})
	}
	d.e.stdout.Reset()
	d.e.stderr.Reset()
	deps := d.e.deps()
	deps.NewDynamic = func() (dynamic.Interface, error) { return d.w, nil }
	if len(args) == 0 || strings.HasPrefix(args[0], "--") {
		args = append([]string{"hf://Qwen/Qwen3-8B"}, args...)
	}
	return run(context.Background(), append([]string{"deploy"}, args...), deps)
}

func (d *redeploy) want(code int, starts ...string) {
	d.t.Helper()
	if code != 0 {
		d.t.Errorf("exit %d\n%s%s", code, d.e.stdout.String(), d.e.stderr.String())
	}
	if !reflect.DeepEqual(d.starts, starts) {
		d.t.Errorf("the operator made the starts %q, want %q", d.starts, starts)
	}
	if len(d.w.writes) != 1 || !strings.HasPrefix(d.w.writes[0], "apply ") {
		d.t.Errorf("want one write, an apply; got %d: %.300q", len(d.w.writes), d.w.writes)
	}
}

func TestADeployIsOneAttempt(t *testing.T) {
	const before = "2026-11-10T08:00:00Z"
	for _, c := range []struct {
		name        string
		phase       v1alpha1.Phase
		reason      string
		restartedAt string
		restarts    bool // whatever the spec
	}{
		{"Failed", v1alpha1.PhaseFailed, "", "", true},
		{"Failed, restarted before", v1alpha1.PhaseFailed, "", before, true},
		{"Idle", v1alpha1.PhaseIdle, "", before, true},
		{"going idle", v1alpha1.PhaseReady, v1alpha1.ReasonGoingIdle, "", true},
		{"Ready", v1alpha1.PhaseReady, "", "", false},
		{"Ready, restarted before", v1alpha1.PhaseReady, "", before, false},
	} {
		t.Run(c.name+", a new spec", func(t *testing.T) {
			d := newRedeploy(t, c.phase, c.reason, c.restartedAt)
			d.want(d.deploy("--max-model-len", "8192"), "deploy")
			d.wantRestartedAt(c.restartedAt, c.restarts)
		})
		t.Run(c.name+", the same spec", func(t *testing.T) {
			d := newRedeploy(t, c.phase, c.reason, c.restartedAt)
			code := d.deploy()
			if c.restarts {
				d.want(code, "restart")
			} else {
				d.want(code)
			}
			d.wantRestartedAt(c.restartedAt, c.restarts)
		})
	}
}

// wantRestartedAt checks the annotation in the apply itself: the API server drops one that the apply owned before and
// leaves out.
func (d *redeploy) wantRestartedAt(before string, restarts bool) {
	d.t.Helper()
	want := before
	if restarts {
		want = d.e.now.UTC().Format(time.RFC3339)
	}
	got := d.applied()
	if got[v1alpha1.AnnotationRestartedAt] != want {
		d.t.Errorf("applied restarted-at %q, want %q", got[v1alpha1.AnnotationRestartedAt], want)
	}
	if _, there := got[v1alpha1.AnnotationRestartedAt]; there && want == "" {
		d.t.Error("an empty restarted-at was applied")
	}
	if got[v1alpha1.AnnotationStartTimeout] != "30m0s" {
		d.t.Errorf("applied start-timeout %q", got[v1alpha1.AnnotationStartTimeout])
	}
}

func (d *redeploy) applied() map[string]string {
	d.t.Helper()
	var u struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	if len(d.w.writes) == 0 {
		d.t.Fatal("nothing was written")
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(d.w.writes[0], "apply ")), &u); err != nil {
		d.t.Fatal(err)
	}
	return u.Metadata.Annotations
}

// A file's own annotations go with it.
func TestADeployKeepsAFilesAnnotations(t *testing.T) {
	d := newRedeploy(t, v1alpha1.PhaseFailed, "", "")
	file := filepath.Join(t.TempDir(), "m.yaml")
	if err := os.WriteFile(file, []byte(`apiVersion: podserve.dev/v1alpha1
kind: ModelService
metadata:
  name: qwen3-8b
  annotations:
    example.com/team: search
spec:
  model:
    source: hf://Qwen/Qwen3-8B
`), 0o600); err != nil {
		t.Fatal(err)
	}
	d.want(d.deploy("-f", file), "restart")
	if got := d.applied(); got["example.com/team"] != "search" || got[v1alpha1.AnnotationRestartedAt] == "" {
		t.Errorf("applied annotations %v", got)
	}
}

// Without the record as it is, restarted-at would be lost: a read that fails ends the deploy before it writes.
func TestADeployThatCantReadTheRecordWritesNothing(t *testing.T) {
	d := newRedeploy(t, v1alpha1.PhaseReady, "", "2026-11-10T08:00:00Z")
	d.w.getErr = apierrors.NewInternalError(context.DeadlineExceeded)
	if code := d.deploy("--max-model-len", "8192"); code != exitUnexpected || len(d.w.writes) != 0 {
		t.Errorf("exit %d, writes %q; want exit %d and none", code, d.w.writes, exitUnexpected)
	}
}
