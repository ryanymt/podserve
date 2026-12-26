package operator_test

// Parked spine test (P03 T10) for P03 T14: `git mv` it to pkg/operator/reconcile_test.go,
// unchanged. The operator's level-triggered reconcile (docs/design/operator.md "The reconcile",
// steps 1-10; D8, D11, D13-D16) on internal/fakekube, with fakes for the Hub (the recorded HF
// fixtures), Google (gcp.API), the readiness probe and the clock. Pods come from fakekube's stages
// and from the states recorded live in P02 T0. Every action the reconcile performs must be allowed
// by operator.Rules, the operator's Role.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/internal/hffixture"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/gcp"
	"github.com/ryanymt/podserve/pkg/hf"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/profile"
)

const (
	ns   = platform.Namespace
	sha8 = "b968826d9c46dd6066d109eabc6255188de91218"
)

var t0 = time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)

type clock struct{ now time.Time }

func (c *clock) Now() time.Time { return c.now }

type fixtureHub struct{ token string }

func (h fixtureHub) Model(_ context.Context, repo, revision string) (profile.Model, error) {
	fx, err := hffixture.Load(repo)
	if err != nil {
		return profile.Model{}, hf.ErrNotFound
	}
	if revision != "main" && revision != fx.Info.SHA {
		return profile.Model{}, hf.ErrNotFound
	}
	return fx.Model(h.token != "")
}

type fakeGCP struct {
	secret     []byte
	cause      gcp.Cause
	causeCalls int
	tokens     []string // the tokens the Hubs were built with
}

func (f *fakeGCP) AccessSecret(context.Context, string) ([]byte, bool, error) {
	return f.secret, f.secret != nil, nil
}

func (f *fakeGCP) ScaleUpCause(context.Context, string, gcp.ScaleUpEvent, time.Time, time.Time) (gcp.Cause, error) {
	f.causeCalls++
	return f.cause, nil
}

type fakeProber struct {
	result operator.ProbeResult
	calls  []string // address|served
	kinds  []string // the kind of each call (v0.5)
}

func (p *fakeProber) Probe(_ context.Context, address, kind, served string) operator.ProbeResult {
	p.calls = append(p.calls, address+"|"+served)
	p.kinds = append(p.kinds, kind)
	return p.result
}

type fakeLogs struct {
	lines []string
	err   error
}

func (l fakeLogs) PreviousLog(context.Context, string, string, int64) ([]string, error) {
	return l.lines, l.err
}

type harness struct {
	t       *testing.T
	cluster *fakekube.Cluster
	clock   *clock
	gcp     *fakeGCP
	prober  *fakeProber
	r       *operator.Reconciler
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, cluster: fakekube.New(), clock: &clock{now: t0}, gcp: &fakeGCP{},
		prober: &fakeProber{result: operator.ProbeResult{Message: "the gateway answered 500", Status: 500}}}
	cm := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": platform.ConfigMapName, "namespace": ns}}}
	data := map[string]any{}
	for k, v := range (platform.Platform{Project: "my-project", Region: "us-central1", Bucket: "my-project-podserve-models",
		VLLMImage:     platform.VLLMImageRef("us-central1-docker.pkg.dev/my-project/podserve-dockerhub"),
		FetchImage:    "us-central1-docker.pkg.dev/my-project/podserve/fetch@sha256:0000000000000000000000000000000000000000000000000000000000000001",
		HFTokenSecret: "projects/my-project/secrets/podserve-hf-token"}).Data() {
		data[k] = v
	}
	cm.Object["data"] = data
	if err := h.cluster.Add(kube.ConfigMaps, cm); err != nil {
		t.Fatal(err)
	}
	h.r = &operator.Reconciler{
		Kube: &kube.Client{Dynamic: h.cluster},
		GCP:  h.gcp,
		Hubs: func(token string) modelservice.Hub {
			h.gcp.tokens = append(h.gcp.tokens, token)
			return fixtureHub{token: token}
		},
		Prober:  h.prober,
		Clock:   h.clock,
		Version: "v0.2.0-test",
	}
	return h
}

// apply creates or replaces the ModelService as `kubectl apply` would (no status).
func (h *harness) apply(name, source string, mutate func(ms *v1alpha1.ModelService)) {
	h.t.Helper()
	ms := &v1alpha1.ModelService{}
	ms.APIVersion, ms.Kind = "podserve.dev/v1alpha1", "ModelService"
	ms.Name, ms.Namespace = name, ns
	ms.Spec.Model.Source = source
	if mutate != nil {
		mutate(ms)
	}
	if _, err := (&kube.Client{Dynamic: h.cluster}).ApplyRecord(context.Background(), ms); err != nil {
		h.t.Fatal(err)
	}
	h.cluster.ClearActions() // the user's apply is not the operator's action
}

func (h *harness) reconcile(name string) operator.Result {
	h.t.Helper()
	res, err := h.r.Reconcile(context.Background(), name)
	if err != nil {
		h.t.Fatalf("Reconcile: %v", err)
	}
	return res
}

func (h *harness) status(name string) v1alpha1.ModelServiceStatus {
	h.t.Helper()
	ms, err := h.r.Kube.Get(context.Background(), name)
	if err != nil {
		h.t.Fatal(err)
	}
	return ms.Status
}

// checkRole fails the test for any action the fake saw that operator.Rules doesn't allow.
func (h *harness) checkRole() {
	h.t.Helper()
	for _, a := range h.cluster.Actions() {
		res := a.GetResource()
		resource := res.Resource
		if sub := a.GetSubresource(); sub != "" {
			resource += "/" + sub
		}
		if !operator.Allows(operator.Rules, res.Group, resource, a.GetVerb()) {
			h.t.Errorf("the operator's Role doesn't allow %s on %s (group %q)", a.GetVerb(), resource, res.Group)
		}
	}
}

func statusUpdates(c *fakekube.Cluster) int {
	n := 0
	for _, a := range c.Actions() {
		if a.GetResource().Resource == "modelservices" && a.GetSubresource() == "status" && a.GetVerb() != "get" {
			n++
		}
	}
	return n
}

func hasObject(c *fakekube.Cluster, gvr schemaGVR, name string) bool {
	_, err := c.Get(gvr, ns, name)
	return err == nil
}

type schemaGVR = schema.GroupVersionResource

func replicasOf(t *testing.T, c *fakekube.Cluster, name string) int64 {
	t.Helper()
	dep, err := c.Get(kube.Deployments, ns, name)
	if err != nil {
		t.Fatal(err)
	}
	n, _, _ := unstructured.NestedInt64(dep.Object, "spec", "replicas")
	return n
}

// toServing walks a fresh model through the attempt, the plan and a copied fetch, up to the
// children: the state every later case starts from.
func (h *harness) toServing(name, source string, mutate func(*v1alpha1.ModelService)) {
	h.t.Helper()
	h.apply(name, source, mutate)
	h.reconcile(name) // the attempt
	h.reconcile(name) // the plan
	h.reconcile(name) // the fetch Job
	job := platform.FetchJobName(strings.TrimPrefix(source, "hf://"), sha8)
	if err := h.cluster.CompleteJobWithMessage(ns, job, `{"event":"done"}`); err != nil {
		h.t.Fatal(err)
	}
}

func TestReconcileWalksAModelToReady(t *testing.T) {
	h := newHarness(t)
	h.apply("qwen3-8b", "hf://Qwen/Qwen3-8B", nil)

	// 2. A fresh attempt: Pending, stage fetch, and the next pass at once.
	if res := h.reconcile("qwen3-8b"); !res.Requeue || res.RequeueAfter != 0 {
		t.Errorf("new attempt: want Requeue at once, got %+v", res)
	}
	st := h.status("qwen3-8b")
	if st.Attempt == nil || st.Attempt.Generation != 1 || st.Attempt.RestartedAt != "" || !st.Attempt.StartedAt.Time.Equal(t0) ||
		st.Phase != v1alpha1.PhasePending || st.Stage != v1alpha1.StageFetch || st.ObservedGeneration != 1 {
		t.Fatalf("after the attempt: %+v (attempt %+v)", st, st.Attempt)
	}

	// 5. The plan: the revision and the profile, with no token (Secret Manager has no version).
	if res := h.reconcile("qwen3-8b"); !res.Requeue {
		t.Errorf("plan: want Requeue at once, got %+v", res)
	}
	st = h.status("qwen3-8b")
	if st.ResolvedRevision != sha8 || st.Profile == nil || st.Profile.GPUType != "nvidia-l4" || st.Profile.GPUCount != 1 || st.Profile.MaxModelLen != 18432 {
		t.Fatalf("after the plan: %+v profile %+v", st, st.Profile)
	}
	if len(h.gcp.tokens) == 0 || h.gcp.tokens[0] != "" {
		t.Errorf("no secret version: the Hub must be built with no token, got %q", h.gcp.tokens)
	}

	// 6. The fetch Job: created, polled every 5 s.
	if res := h.reconcile("qwen3-8b"); res.RequeueAfter != operator.RequeueFetch {
		t.Errorf("fetch: want RequeueAfter 5s, got %+v", res)
	}
	job := platform.FetchJobName("Qwen/Qwen3-8B", sha8)
	if !hasObject(h.cluster, kube.Jobs, job) {
		t.Fatalf("fetch Job %s not created", job)
	}
	st = h.status("qwen3-8b")
	if st.Phase != v1alpha1.PhaseCaching || st.Stage != v1alpha1.StageFetch || st.Fetch == nil || st.Fetch.Outcome != v1alpha1.FetchRunning {
		t.Errorf("while fetching: %+v fetch %+v", st, st.Fetch)
	}
	if h.reconcile("qwen3-8b").RequeueAfter != operator.RequeueFetch {
		t.Error("still fetching: want RequeueAfter 5s")
	}

	// 6-8. The fetch done: servingSince set, every child applied, the pods waiting for a node.
	if err := h.cluster.CompleteJobWithMessage(ns, job, `{"event":"done"}`); err != nil {
		t.Fatal(err)
	}
	h.clock.now = t0.Add(7 * time.Minute)
	if res := h.reconcile("qwen3-8b"); res.RequeueAfter != operator.RequeueFetch {
		t.Errorf("deploying: want RequeueAfter 5s, got %+v", res)
	}
	st = h.status("qwen3-8b")
	if st.Fetch == nil || st.Fetch.Outcome != v1alpha1.FetchCopied || st.Attempt.ServingSince == nil || !st.Attempt.ServingSince.Time.Equal(t0.Add(7*time.Minute)) {
		t.Errorf("after the fetch: fetch %+v attempt %+v", st.Fetch, st.Attempt)
	}
	for gvr, name := range map[schemaGVR]string{
		kube.Deployments: "qwen3-8b", kube.Services: "qwen3-8b", kube.PodMonitorings: "qwen3-8b",
		kube.InferencePools: "qwen3-8b", kube.HTTPRoutes: "qwen3-8b", kube.HealthCheckPolicies: "qwen3-8b",
		kube.GCPBackendPolicies: "qwen3-8b",
	} {
		if !hasObject(h.cluster, gvr, name) {
			t.Errorf("%s %s not applied", gvr.Resource, name)
		}
	}
	if !hasObject(h.cluster, kube.Deployments, "qwen3-8b-epp") || !hasObject(h.cluster, kube.Services, "qwen3-8b-epp") {
		t.Error("the endpoint picker's Deployment and Service not applied")
	}
	if st.Phase != v1alpha1.PhaseDeploying || st.Stage != v1alpha1.StageNode {
		t.Errorf("no pods yet: want Deploying/node, got %s/%s", st.Phase, st.Stage)
	}

	// 8. A waiting reason, as v0.1 diagnosed it.
	if err := h.cluster.SetServingPodsFrom(ns, "qwen3-8b", "../../testdata/kube/failures/scaleup"); err != nil {
		t.Fatal(err)
	}
	h.reconcile("qwen3-8b")
	st = h.status("qwen3-8b")
	if st.Stage != v1alpha1.StageNode || st.Reason != "TriggeredScaleUp" || st.ReasonMessage != "Autopilot is adding a node" {
		t.Errorf("scale-up: %s %s %q", st.Stage, st.Reason, st.ReasonMessage)
	}

	// 9. Ready pods, but no Gateway address: stage route.
	if err := h.cluster.SetServingPods(ns, "qwen3-8b", fakekube.StageReady); err != nil {
		t.Fatal(err)
	}
	h.reconcile("qwen3-8b")
	st = h.status("qwen3-8b")
	if st.Phase != v1alpha1.PhaseDeploying || st.Stage != v1alpha1.StageRoute || st.Reason != operator.ReasonRouteNotReady || st.ReasonMessage != operator.MsgNoAddress {
		t.Errorf("no address: %s %s %s %q", st.Phase, st.Stage, st.Reason, st.ReasonMessage)
	}
	if len(h.prober.calls) != 0 {
		t.Errorf("no address: nothing to probe, got %v", h.prober.calls)
	}

	// An address, and a probe that reached the responder: still route, with the probe's message.
	if err := h.cluster.SetGatewayAddress(ns, platform.GatewayName, "10.10.0.5"); err != nil {
		t.Fatal(err)
	}
	h.prober.result = operator.ProbeResult{Status: 503, Message: fmt.Sprintf(operator.MsgResponderHit, 503)}
	if res := h.reconcile("qwen3-8b"); res.RequeueAfter != operator.RequeueFetch {
		t.Errorf("routing: want RequeueAfter 5s, got %+v", res)
	}
	st = h.status("qwen3-8b")
	if st.Stage != v1alpha1.StageRoute || st.ReasonMessage != fmt.Sprintf(operator.MsgResponderHit, 503) || st.Phase == v1alpha1.PhaseReady {
		t.Errorf("responder hit: %s %q %s", st.Stage, st.ReasonMessage, st.Phase)
	}
	if len(h.prober.calls) != 1 || h.prober.calls[0] != "10.10.0.5|Qwen/Qwen3-8B" {
		t.Errorf("probe: got %v, want the Gateway's address and the served name", h.prober.calls)
	}

	// The probe reaches the model, four times over 15 s (P05 D12): Ready, with the gateway's endpoint.
	h.prober.result = operator.ProbeResult{Reached: true, Status: 200}
	for i := 0; i < 3; i++ {
		h.reconcile("qwen3-8b")
		h.clock.now = h.clock.now.Add(5 * time.Second)
	}
	if res := h.reconcile("qwen3-8b"); res.RequeueAfter != operator.RequeueReady {
		t.Errorf("ready: want RequeueAfter 30s, got %+v", res)
	}
	st = h.status("qwen3-8b")
	if st.Phase != v1alpha1.PhaseReady || st.Stage != v1alpha1.StageReady || st.Reason != "" || st.Endpoint != "http://10.10.0.5/v1" {
		t.Errorf("ready: %+v", st)
	}

	// Idempotent: another pass on the same state writes nothing.
	before := statusUpdates(h.cluster)
	h.reconcile("qwen3-8b")
	if after := statusUpdates(h.cluster); after != before {
		t.Errorf("a pass on an unchanged state wrote the status %d more time(s)", after-before)
	}
	h.checkRole()
}

func TestReconcileUsesTheSecretsToken(t *testing.T) {
	h := newHarness(t)
	h.gcp.secret = []byte("hf_token_value")
	h.apply("qwen3-8b", "hf://Qwen/Qwen3-8B", nil)
	h.reconcile("qwen3-8b")
	h.reconcile("qwen3-8b")
	if len(h.gcp.tokens) == 0 || h.gcp.tokens[0] != "hf_token_value" {
		t.Errorf("the Hub must be built with the secret's value, got %q", h.gcp.tokens)
	}
}

func TestReconcileFetchFailed(t *testing.T) {
	h := newHarness(t)
	h.apply("qwen3-8b", "hf://Qwen/Qwen3-8B", nil)
	h.reconcile("qwen3-8b")
	h.reconcile("qwen3-8b")
	h.reconcile("qwen3-8b")
	if err := h.cluster.FailJob(ns, platform.FetchJobName("Qwen/Qwen3-8B", sha8), `{"event":"error","code":"GATED_NO_TOKEN"}`); err != nil {
		t.Fatal(err)
	}
	if res := h.reconcile("qwen3-8b"); res.Requeue || res.RequeueAfter != 0 {
		t.Errorf("a failed attempt isn't retried: got %+v", res)
	}
	st := h.status("qwen3-8b")
	if st.Phase != v1alpha1.PhaseFailed || st.Failure == nil || st.Failure.Kind != v1alpha1.FailureFetchFailed ||
		st.Failure.Message != "fetching Qwen/Qwen3-8B failed: GATED_NO_TOKEN" || st.Message != st.Failure.Message ||
		st.Fetch == nil || st.Fetch.Outcome != v1alpha1.FetchFailed || st.Fetch.Code != "GATED_NO_TOKEN" || st.Stage != v1alpha1.StageFetch {
		t.Errorf("fetch failed: %+v failure %+v fetch %+v", st, st.Failure, st.Fetch)
	}
	if hasObject(h.cluster, kube.Deployments, "qwen3-8b") {
		t.Error("no children after a failed fetch")
	}
	h.checkRole()
}

func TestReconcileCrashLoopStopsTheModel(t *testing.T) {
	h := newHarness(t)
	h.r.Kube.Logs = fakeLogs{lines: []string{"vllm: error: unrecognized arguments: --no-such-flag"}}
	h.toServing("qwen3-8b", "hf://Qwen/Qwen3-8B", nil)
	h.reconcile("qwen3-8b") // children
	if err := h.cluster.SetServingPodsFrom(ns, "qwen3-8b", "../../testdata/kube/failures/crashloop"); err != nil {
		t.Fatal(err)
	}
	h.reconcile("qwen3-8b") // the failure, written before the stop
	h.reconcile("qwen3-8b") // the stop
	st := h.status("qwen3-8b")
	f := st.Failure
	if st.Phase != v1alpha1.PhaseFailed || f == nil || f.Kind != v1alpha1.FailureStartFailed ||
		!strings.HasPrefix(f.Message, "CrashLoopBackOff: back-off 20s restarting failed container=vllm") ||
		f.LastExitCode == nil || *f.LastExitCode != 2 || f.LastTerminationReason != "Error" ||
		len(f.LogTail) != 1 || f.LogTail[0] != "vllm: error: unrecognized arguments: --no-such-flag" {
		t.Fatalf("crash loop: %+v failure %+v", st, f)
	}
	if replicasOf(t, h.cluster, "qwen3-8b") != 0 || st.Stage != v1alpha1.StageStopped || f.StopError != "" {
		t.Errorf("a failed model is stopped: replicas %d, stage %s, stopError %q", replicasOf(t, h.cluster, "qwen3-8b"), st.Stage, f.StopError)
	}
	h.checkRole()
}

func TestReconcileCrashLoopWithoutItsLog(t *testing.T) {
	h := newHarness(t)
	h.r.Kube.Logs = fakeLogs{err: errors.New(`pods "x" is forbidden`)}
	h.toServing("qwen3-8b", "hf://Qwen/Qwen3-8B", nil)
	h.reconcile("qwen3-8b")
	_ = h.cluster.SetServingPodsFrom(ns, "qwen3-8b", "../../testdata/kube/failures/crashloop")
	h.reconcile("qwen3-8b")
	if f := h.status("qwen3-8b").Failure; f == nil || len(f.LogTail) != 0 || f.LogError != `pods "x" is forbidden` {
		t.Errorf("an unreadable log is reported, never fatal: %+v", f)
	}
}

func TestReconcileStopThatFails(t *testing.T) {
	h := newHarness(t)
	h.toServing("qwen3-8b", "hf://Qwen/Qwen3-8B", nil)
	h.reconcile("qwen3-8b")
	_ = h.cluster.SetServingPodsFrom(ns, "qwen3-8b", "../../testdata/kube/failures/invalidimage")
	h.cluster.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if pa, ok := a.(k8stesting.PatchAction); ok && string(pa.GetPatchType()) == "application/merge-patch+json" {
			return true, nil, errors.New("the API server timed out")
		}
		return false, nil, nil
	})
	h.reconcile("qwen3-8b")
	res := h.reconcile("qwen3-8b")
	st := h.status("qwen3-8b")
	if st.Failure == nil || st.Failure.Kind != v1alpha1.FailureStartFailed || !strings.Contains(st.Failure.StopError, "the API server timed out") || res.RequeueAfter != operator.RequeueReady {
		t.Errorf("a stop that fails is recorded and retried in 30 s: %+v failure %+v result %+v", st, st.Failure, res)
	}
}

func TestReconcileTimeout(t *testing.T) {
	h := newHarness(t)
	h.toServing("qwen3-8b", "hf://Qwen/Qwen3-8B", func(ms *v1alpha1.ModelService) {
		ms.Annotations = map[string]string{v1alpha1.AnnotationStartTimeout: "10m"}
	})
	h.reconcile("qwen3-8b") // servingSince = t0
	_ = h.cluster.SetServingPodsFrom(ns, "qwen3-8b", "../../testdata/kube/failures/scaleup")
	h.clock.now = t0.Add(9 * time.Minute)
	h.reconcile("qwen3-8b")
	if st := h.status("qwen3-8b"); st.Phase != v1alpha1.PhaseDeploying {
		t.Fatalf("within the timeout: %s", st.Phase)
	}
	h.clock.now = t0.Add(10 * time.Minute)
	h.reconcile("qwen3-8b")
	h.reconcile("qwen3-8b")
	st := h.status("qwen3-8b")
	want := "not ready after 10m0s (stage: node); last reason: TriggeredScaleUp: Autopilot is adding a node"
	if st.Phase != v1alpha1.PhaseFailed || st.Failure == nil || st.Failure.Kind != v1alpha1.FailureTimeout || st.Failure.Message != want {
		t.Errorf("timeout: %+v failure %+v", st, st.Failure)
	}
	if replicasOf(t, h.cluster, "qwen3-8b") != 0 {
		t.Error("a timed-out model is stopped")
	}
}

func TestReconcileInvalidAndRefused(t *testing.T) {
	h := newHarness(t)
	h.apply("bad", "hf://Qwen/Qwen3-8B", func(ms *v1alpha1.ModelService) {
		ms.Spec.Engine.ExtraArgs = []string{"--model=x"}
	})
	h.reconcile("bad")
	h.reconcile("bad")
	if st := h.status("bad"); st.Phase != v1alpha1.PhaseFailed || st.Failure == nil || st.Failure.Kind != v1alpha1.FailureInvalid ||
		st.Failure.Message != "spec.engine.extraArgs[0]: sets --model, which podserve owns" {
		t.Errorf("invalid: %+v failure %+v", st, st.Failure)
	}

	h.apply("big", "hf://Qwen/Qwen3-235B-A22B", nil)
	h.reconcile("big")
	h.reconcile("big")
	st := h.status("big")
	if st.Phase != v1alpha1.PhaseFailed || st.Failure == nil || st.Failure.Kind != v1alpha1.FailureRefused ||
		!strings.HasPrefix(st.Failure.Message, "cannot serve Qwen/Qwen3-235B-A22B: ") || !strings.HasSuffix(st.Failure.Message, "(NOT_DEPLOYABLE)") {
		t.Errorf("refused: %+v failure %+v", st, st.Failure)
	}
	if hasObject(h.cluster, kube.Jobs, platform.FetchJobName("Qwen/Qwen3-235B-A22B", "")) {
		t.Error("a refused model fetches nothing")
	}
}

func TestReconcileStartsANewAttempt(t *testing.T) {
	h := newHarness(t)
	h.apply("qwen3-8b", "hf://Qwen/Qwen3-8B", nil)
	h.reconcile("qwen3-8b")
	h.reconcile("qwen3-8b")
	h.reconcile("qwen3-8b")
	_ = h.cluster.FailJob(ns, platform.FetchJobName("Qwen/Qwen3-8B", sha8), `{"event":"error","code":"NO_SAFETENSORS"}`)
	h.reconcile("qwen3-8b")
	if h.status("qwen3-8b").Phase != v1alpha1.PhaseFailed {
		t.Fatal("setup: want Failed")
	}

	// A new restarted-at starts a new attempt with a clean status.
	h.clock.now = t0.Add(time.Hour)
	if err := h.r.Kube.PatchAnnotations(context.Background(), "qwen3-8b", map[string]string{v1alpha1.AnnotationRestartedAt: "2026-11-30T10:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	h.cluster.ClearActions() // the CLI's annotation patch is not the operator's action
	if res := h.reconcile("qwen3-8b"); !res.Requeue {
		t.Errorf("new attempt: want Requeue at once, got %+v", res)
	}
	st := h.status("qwen3-8b")
	if st.Attempt == nil || st.Attempt.RestartedAt != "2026-11-30T10:00:00Z" || !st.Attempt.StartedAt.Time.Equal(t0.Add(time.Hour)) ||
		st.Phase != v1alpha1.PhasePending || st.Failure != nil || st.Fetch != nil || st.Message != "" {
		t.Errorf("new attempt: %+v (attempt %+v, failure %+v)", st, st.Attempt, st.Failure)
	}

	// The old failed Job, from before the attempt, is deleted so the fetch runs again.
	h.reconcile("qwen3-8b") // plan
	h.reconcile("qwen3-8b") // the old failed Job: deleted
	if hasObject(h.cluster, kube.Jobs, platform.FetchJobName("Qwen/Qwen3-8B", sha8)) {
		h.reconcile("qwen3-8b")
	}
	st = h.status("qwen3-8b")
	if st.Phase == v1alpha1.PhaseFailed {
		t.Errorf("an earlier attempt's failed Job must not fail the new attempt: %+v", st.Failure)
	}
	h.checkRole()
}

func TestReconcileIgnoresWhatIsGone(t *testing.T) {
	h := newHarness(t)
	if res := h.reconcile("nope"); res.Requeue || res.RequeueAfter != 0 {
		t.Errorf("a ModelService that doesn't exist: want Result{}, got %+v", res)
	}
}

type deniedHub struct{}

func (deniedHub) Model(context.Context, string, string) (profile.Model, error) {
	return profile.Model{}, hf.ErrAccessDenied
}

// A gated model without a usable token fails as a fetch failure, GATED_NO_TOKEN, so deploy prints
// v0.1.2's lines with the gcloud secrets hint and exits 6 (AC7; master review of T10).
func TestReconcileGatedWithoutAToken(t *testing.T) {
	check := func(t *testing.T, h *harness, name string) {
		t.Helper()
		st := h.status(name)
		f := st.Failure
		if st.Phase != v1alpha1.PhaseFailed || f == nil || f.Kind != v1alpha1.FailureFetchFailed ||
			f.Message != "fetching meta-llama/Llama-3.1-8B-Instruct failed: GATED_NO_TOKEN" || st.Message != f.Message ||
			st.Fetch == nil || st.Fetch.Outcome != v1alpha1.FetchFailed || st.Fetch.Code != "GATED_NO_TOKEN" {
			t.Errorf("gated: %+v failure %+v fetch %+v", st, f, st.Fetch)
		}
		for _, a := range h.cluster.Actions() {
			if a.GetResource().Resource == "jobs" && a.GetVerb() != "get" && a.GetVerb() != "list" {
				t.Errorf("a gated model without a token creates no fetch Job: %s jobs", a.GetVerb())
			}
		}
	}
	t.Run("no secret version", func(t *testing.T) {
		h := newHarness(t)
		h.apply("llama", "hf://meta-llama/Llama-3.1-8B-Instruct", nil)
		h.reconcile("llama")
		h.reconcile("llama")
		check(t, h, "llama")
	})
	t.Run("a token without access", func(t *testing.T) {
		h := newHarness(t)
		h.gcp.secret = []byte("hf_no_licence")
		h.r.Hubs = func(string) modelservice.Hub { return deniedHub{} }
		h.apply("llama", "hf://meta-llama/Llama-3.1-8B-Instruct", nil)
		h.reconcile("llama")
		h.reconcile("llama")
		check(t, h, "llama")
	})
}
