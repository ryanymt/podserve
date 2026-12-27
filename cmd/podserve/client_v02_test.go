package main

// Parked spine test (P03 T10) for P03 T16: `git mv` it to cmd/podserve/client_v02_test.go,
// unchanged. `podserve deploy`, `status` and `list` as clients of the operator (docs/design/cli.md
// "deploy as a client", "podserve status"; D13, D14). No operator runs: a scripted one writes status
// sequences straight into the fake cluster's tracker between deploy's polls (so they are not the
// CLI's actions), and the test checks every line and exit code. It replaces v0.1's live
// deploy_failures_test.go, status_test.go, the status tests of fixes_test.go,
// TestDeployListDeleteLifecycle and TestDeployFailures.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

const (
	sha8        = "b968826d9c46dd6066d109eabc6255188de91218"
	plannedLine = "Planned: 1x nvidia-l4, tensor-parallel 1, context 18432 (Qwen/Qwen3-8B @ b968826d9c46)\n"
	recordLine  = "[0:00] record    applied podserve/qwen3-8b\n"
	fetchLine   = "[0:00] fetch     caching Qwen/Qwen3-8B@b968826d9c46 into gs://my-project-podserve-models/models/hf/Qwen/Qwen3-8B/" + sha8 + "...\n"
)

// step changes a ModelService's status as the operator would; attempt() fills in the attempt the
// current spec and annotations call for.
type step func(ms *v1alpha1.ModelService, attempt func() *v1alpha1.Attempt)

// operatorScript makes each of deploy's sleeps apply the next step to the ModelService name, through
// the tracker (never a client action). Steps run out: the status stays as it is.
func operatorScript(t *testing.T, e *env, name string, steps ...step) {
	t.Helper()
	e.onSleep = func(n int) {
		if n > len(steps) {
			return
		}
		u, err := e.cluster.Get(kube.ModelServices, platform.Namespace, name)
		if err != nil {
			t.Fatalf("script step %d: %v", n, err)
		}
		var ms v1alpha1.ModelService
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &ms); err != nil {
			t.Fatal(err)
		}
		steps[n-1](&ms, func() *v1alpha1.Attempt {
			return &v1alpha1.Attempt{StartedAt: metav1.NewTime(e.now), Generation: ms.Generation,
				RestartedAt: ms.Annotations[v1alpha1.AnnotationRestartedAt]}
		})
		ms.Status.ObservedGeneration = ms.Generation
		st, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&ms.Status)
		if err != nil {
			t.Fatal(err)
		}
		u.Object["status"] = st
		if err := e.cluster.Tracker().Update(kube.ModelServices, u, platform.Namespace); err != nil {
			t.Fatal(err)
		}
	}
}

var profile8 = &v1alpha1.ProfileStatus{GPUType: "nvidia-l4", GPUCount: 1, MachineType: "g2-standard-8",
	TensorParallelSize: 1, Dtype: "bfloat16", MaxModelLen: 18432, GPUMemoryPercent: 90}

func begin(phase v1alpha1.Phase, stage v1alpha1.Stage) step {
	return func(ms *v1alpha1.ModelService, attempt func() *v1alpha1.Attempt) {
		ms.Status = v1alpha1.ModelServiceStatus{Phase: phase, Stage: stage, Attempt: attempt(),
			ResolvedRevision: sha8, Profile: profile8}
	}
}

func set(f func(st *v1alpha1.ModelServiceStatus)) step {
	return func(ms *v1alpha1.ModelService, _ func() *v1alpha1.Attempt) { f(&ms.Status) }
}

func stage(phase v1alpha1.Phase, s v1alpha1.Stage, reason, message string) step {
	return set(func(st *v1alpha1.ModelServiceStatus) {
		st.Phase, st.Stage, st.Reason, st.ReasonMessage = phase, s, reason, message
	})
}

func fetched(outcome v1alpha1.FetchOutcome) step {
	return set(func(st *v1alpha1.ModelServiceStatus) { st.Fetch = &v1alpha1.FetchStatus{Outcome: outcome} })
}

func ready() step {
	return set(func(st *v1alpha1.ModelServiceStatus) {
		st.Phase, st.Stage, st.Reason, st.ReasonMessage = v1alpha1.PhaseReady, v1alpha1.StageReady, "", ""
		st.Endpoint = "http://10.10.0.5/v1"
	})
}

func failed(f v1alpha1.Failure, s v1alpha1.Stage) step {
	return set(func(st *v1alpha1.ModelServiceStatus) {
		st.Phase, st.Stage, st.Failure, st.Message = v1alpha1.PhaseFailed, s, &f, f.Message
	})
}

func statusWrites(e *env) int {
	n := 0
	for _, a := range e.cluster.Actions() {
		if a.GetResource().Resource == "modelservices" && a.GetSubresource() == "status" && a.GetVerb() != "get" {
			n++
		}
	}
	return n
}

func modelOf(t *testing.T, e *env, name string) *v1alpha1.ModelService {
	t.Helper()
	u, err := e.cluster.Get(kube.ModelServices, platform.Namespace, name)
	if err != nil {
		t.Fatal(err)
	}
	var ms v1alpha1.ModelService
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &ms); err != nil {
		t.Fatal(err)
	}
	return &ms
}

func TestDeployV02FollowsTheStatus(t *testing.T) {
	e := newEnv(t, false)
	operatorScript(t, e, "qwen3-8b",
		begin(v1alpha1.PhaseCaching, v1alpha1.StageFetch),
		fetched(v1alpha1.FetchRunning),
		fetched(v1alpha1.FetchCopied),
		stage(v1alpha1.PhaseDeploying, v1alpha1.StageNode, "", ""),
		stage(v1alpha1.PhaseDeploying, v1alpha1.StageNode, "TriggeredScaleUp", "Autopilot is adding a node"),
		stage(v1alpha1.PhaseDeploying, v1alpha1.StageImage, "", ""),
		stage(v1alpha1.PhaseDeploying, v1alpha1.StageLoading, "", ""),
		stage(v1alpha1.PhaseDeploying, v1alpha1.StageRoute, "RouteNotReady", "the gateway has no address yet"),
		stage(v1alpha1.PhaseDeploying, v1alpha1.StageRoute, "RouteNotReady", "the gateway has no address yet"),
		ready(),
	)
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	want := plannedLine + recordLine + fetchLine +
		"[0:00] fetch     done\n" +
		"[0:00] node      waiting for a GPU node (1x nvidia-l4, spot)\n" +
		"[0:00] node      TriggeredScaleUp: Autopilot is adding a node\n" +
		"[0:00] image     pulling the vLLM image\n" +
		"[0:00] loading   loading weights and warming up\n" +
		"[0:00] route     waiting for the gateway to route Qwen/Qwen3-8B\n" +
		"[0:00] route     RouteNotReady: the gateway has no address yet\n" +
		"[0:00] ready     qwen3-8b is ready\n" +
		"Endpoint (in the VPC): http://10.10.0.5/v1 (model \"Qwen/Qwen3-8B\")\n" +
		"Try it: podserve port-forward   then   curl localhost:8000/v1/models\n"
	if e.stdout.String() != want {
		t.Errorf("stdout\n got:\n%s\nwant:\n%s", e.stdout.String(), want)
	}
	if n := statusWrites(e); n != 0 {
		t.Errorf("the CLI wrote the status %d times; from v0.2 only the operator writes it", n)
	}
	ms := modelOf(t, e, "qwen3-8b")
	if ms.Annotations[v1alpha1.AnnotationStartTimeout] != "30m0s" {
		t.Errorf("start-timeout annotation: got %q, want 30m0s", ms.Annotations[v1alpha1.AnnotationStartTimeout])
	}
	if _, ok := ms.Annotations[v1alpha1.AnnotationRestartedAt]; ok {
		t.Errorf("a first deploy sets no restarted-at")
	}
	for _, gvr := range []string{"deployments", "jobs", "services", "inferencepools", "httproutes"} {
		for _, a := range e.cluster.Actions() {
			if a.GetResource().Resource == gvr && a.GetVerb() != "get" && a.GetVerb() != "list" && a.GetVerb() != "watch" {
				t.Errorf("the CLI touched %s (%s); in v0.2 the operator creates every child", gvr, a.GetVerb())
			}
		}
	}

	// list and status read the status.
	if code := e.run("list"); code != 0 {
		t.Fatalf("list exit %d", code)
	}
	wantList := "NAME      MODEL               KIND  REVISION      GPU           REPLICAS  PHASE  ENDPOINT\n" +
		"qwen3-8b  hf://Qwen/Qwen3-8B  text  b968826d9c46  1x nvidia-l4  0/0       Ready  http://10.10.0.5/v1\n"
	if e.stdout.String() != wantList {
		t.Errorf("list\n got:\n%q\nwant:\n%q", e.stdout.String(), wantList)
	}
}

func TestDeployV02CachedAndATimeoutFlag(t *testing.T) {
	e := newEnv(t, false)
	operatorScript(t, e, "qwen3-8b",
		begin(v1alpha1.PhaseCaching, v1alpha1.StageFetch),
		fetched(v1alpha1.FetchReused),
		ready(),
	)
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B", "--spot=false", "--timeout", "45m"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	if !strings.Contains(e.stdout.String(), fetchLine+"[0:00] fetch     cached\n[0:00] ready     qwen3-8b is ready\n") {
		t.Errorf("reused weights print 'fetch     cached':\n%s", e.stdout.String())
	}
	if got := modelOf(t, e, "qwen3-8b").Annotations[v1alpha1.AnnotationStartTimeout]; got != "45m0s" {
		t.Errorf("--timeout 45m: start-timeout %q", got)
	}
}

func TestDeployV02Failures(t *testing.T) {
	exit2 := int32(2)
	for _, c := range []struct {
		name    string
		failure v1alpha1.Failure
		stage   v1alpha1.Stage
		code    int
		stderr  string
	}{
		{"fetch failed, gated", v1alpha1.Failure{Kind: v1alpha1.FailureFetchFailed, Message: "fetching Qwen/Qwen3-8B failed: GATED_NO_TOKEN"},
			v1alpha1.StageFetch, 6,
			"podserve: fetching Qwen/Qwen3-8B failed: GATED_NO_TOKEN\npodserve: add a token with: gcloud secrets versions add projects/my-project/secrets/podserve-hf-token --data-file=-\n"},
		{"fetch failed, other code", v1alpha1.Failure{Kind: v1alpha1.FailureFetchFailed, Message: "fetching Qwen/Qwen3-8B failed: NO_SAFETENSORS"},
			v1alpha1.StageFetch, 6, "podserve: fetching Qwen/Qwen3-8B failed: NO_SAFETENSORS\n"},
		{"crash loop with its log", v1alpha1.Failure{Kind: v1alpha1.FailureStartFailed, Message: "CrashLoopBackOff: back-off 20s restarting failed container=vllm",
			LastExitCode: &exit2, LastTerminationReason: "Error", LogTail: []string{"vllm: error: unrecognized arguments: --no-such-flag"}},
			v1alpha1.StageStopped, 7,
			"podserve: qwen3-8b failed to start: CrashLoopBackOff: back-off 20s restarting failed container=vllm\n" +
				"  last run: exit code 2 (Error)\n" +
				"  last lines of the vllm container's log:\n" +
				"    vllm: error: unrecognized arguments: --no-such-flag\n" +
				"podserve: stopped qwen3-8b (replicas 0) so its GPU is released; fix it and run podserve deploy again, or podserve delete qwen3-8b\n"},
		{"crash loop without its log", v1alpha1.Failure{Kind: v1alpha1.FailureStartFailed, Message: "CrashLoopBackOff: back-off",
			LastExitCode: &exit2, LastTerminationReason: "Error", LogError: "pods \"x\" is forbidden"},
			v1alpha1.StageStopped, 7,
			"podserve: qwen3-8b failed to start: CrashLoopBackOff: back-off\n" +
				"  last run: exit code 2 (Error)\n" +
				"  vllm container's log unavailable: pods \"x\" is forbidden\n" +
				"podserve: stopped qwen3-8b (replicas 0) so its GPU is released; fix it and run podserve deploy again, or podserve delete qwen3-8b\n"},
		{"image pull, stop failed", v1alpha1.Failure{Kind: v1alpha1.FailureStartFailed, Message: "InvalidImageName: bad", StopError: "deployments.apps \"qwen3-8b\" is forbidden"},
			v1alpha1.StageImage, 7,
			"podserve: qwen3-8b failed to start: InvalidImageName: bad\n" +
				"podserve: could not stop qwen3-8b: deployments.apps \"qwen3-8b\" is forbidden; run podserve delete qwen3-8b\n"},
		{"timeout", v1alpha1.Failure{Kind: v1alpha1.FailureTimeout, Message: "not ready after 30m0s (stage: node); last reason: FailedScaleUp: GCE out of resources"},
			v1alpha1.StageStopped, 5,
			"podserve: qwen3-8b not ready after 30m0s (stage: node); last reason: FailedScaleUp: GCE out of resources\n" +
				"podserve: stopped qwen3-8b (replicas 0) so its GPU is released; see: podserve status qwen3-8b\n"},
		{"refused by the operator", v1alpha1.Failure{Kind: v1alpha1.FailureRefused, Message: "cannot serve Qwen/Qwen3-8B: it needs 1x nvidia-l4 (NOT_DEPLOYABLE)"},
			"", 3, "podserve: cannot serve Qwen/Qwen3-8B: it needs 1x nvidia-l4 (NOT_DEPLOYABLE)\n"},
		{"invalid", v1alpha1.Failure{Kind: v1alpha1.FailureInvalid, Message: "spec.replicas: must be between 1 and 8"},
			"", 2, "podserve: invalid spec: spec.replicas: must be between 1 and 8\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, false)
			e.advance = true
			operatorScript(t, e, "qwen3-8b",
				begin(v1alpha1.PhaseCaching, v1alpha1.StageFetch),
				failed(c.failure, c.stage),
			)
			code := e.run("deploy", "hf://Qwen/Qwen3-8B")
			if code != c.code || e.stderr.String() != c.stderr {
				t.Errorf("exit %d (want %d)\nstderr\n got:\n%s\nwant:\n%s", code, c.code, e.stderr.String(), c.stderr)
			}
		})
	}
}

func TestDeployV02WaitsForTheStopBeforeItsLastLine(t *testing.T) {
	e := newEnv(t, false)
	e.advance = true
	exit2 := int32(2)
	f := v1alpha1.Failure{Kind: v1alpha1.FailureStartFailed, Message: "CrashLoopBackOff: x", LastExitCode: &exit2, LastTerminationReason: "Error"}
	operatorScript(t, e, "qwen3-8b",
		begin(v1alpha1.PhaseDeploying, v1alpha1.StageLoading),
		failed(f, v1alpha1.StageLoading), // written before the stop (D13)
		set(func(st *v1alpha1.ModelServiceStatus) { st.Failure.StopError = "the API server timed out" }),
	)
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B"); code != 7 {
		t.Fatalf("exit %d", code)
	}
	if !strings.HasSuffix(e.stderr.String(), "podserve: could not stop qwen3-8b: the API server timed out; run podserve delete qwen3-8b\n") {
		t.Errorf("deploy must wait for the stop's outcome:\n%s", e.stderr.String())
	}
}

func TestDeployV02NoOperator(t *testing.T) {
	t.Run("no attempt in 60 s", func(t *testing.T) {
		e := newEnv(t, false)
		e.advance = true
		code := e.run("deploy", "hf://Qwen/Qwen3-8B")
		want := "podserve: no operator answered: qwen3-8b has no attempt for generation 1 after 60s; check the operator with: kubectl -n podserve get deploy podserve-operator\n"
		if code != 8 || e.stderr.String() != want {
			t.Errorf("exit %d stderr %q", code, e.stderr.String())
		}
	})
	t.Run("a status that stops changing", func(t *testing.T) {
		e := newEnv(t, false)
		e.advance = true
		operatorScript(t, e, "qwen3-8b", begin(v1alpha1.PhaseDeploying, v1alpha1.StageNode))
		code := e.run("deploy", "hf://Qwen/Qwen3-8B", "--timeout", "1m")
		want := "podserve: no operator answered: qwen3-8b's status hasn't changed for 3m0s; check the operator with: kubectl -n podserve logs deploy/podserve-operator\n"
		if code != 8 || e.stderr.String() != want {
			t.Errorf("exit %d stderr %q", code, e.stderr.String())
		}
	})
}

func TestDeployV02RestartsAStoppedModel(t *testing.T) {
	e := newEnv(t, false)
	e.advance = true
	operatorScript(t, e, "qwen3-8b", begin(v1alpha1.PhaseCaching, v1alpha1.StageFetch),
		failed(v1alpha1.Failure{Kind: v1alpha1.FailureTimeout, Message: "not ready after 30m0s (stage: node)"}, v1alpha1.StageStopped))
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B"); code != 5 {
		t.Fatalf("first deploy: exit %d", code)
	}
	gen := modelOf(t, e, "qwen3-8b").Generation

	// The same spec again: the model is stopped, so deploy bumps restarted-at, and waits for the
	// attempt with it, never reading the stopped attempt's status as its own.
	e.sleeps = 0
	operatorScript(t, e, "qwen3-8b", begin(v1alpha1.PhaseCaching, v1alpha1.StageFetch), fetched(v1alpha1.FetchReused), ready())
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B"); code != 0 {
		t.Fatalf("redeploy: exit %d\n%s", code, e.stderr.String())
	}
	ms := modelOf(t, e, "qwen3-8b")
	if ms.Generation != gen {
		t.Errorf("an unchanged spec keeps the generation: %d -> %d", gen, ms.Generation)
	}
	if ra := ms.Annotations[v1alpha1.AnnotationRestartedAt]; ra == "" {
		t.Errorf("redeploying a stopped model must set restarted-at")
	} else if _, err := time.Parse(time.RFC3339, ra); err != nil {
		t.Errorf("restarted-at %q is not RFC 3339", ra)
	}
	if !strings.HasSuffix(e.stdout.String(), "[0:00] ready     qwen3-8b is ready\nEndpoint (in the VPC): http://10.10.0.5/v1 (model \"Qwen/Qwen3-8B\")\nTry it: podserve port-forward   then   curl localhost:8000/v1/models\n") &&
		!strings.Contains(e.stdout.String(), "qwen3-8b is ready") {
		t.Errorf("redeploy stdout:\n%s", e.stdout.String())
	}
}

func seedStatus(t *testing.T, e *env, name string, st v1alpha1.ModelServiceStatus, spot bool) {
	t.Helper()
	ms := &v1alpha1.ModelService{}
	ms.APIVersion, ms.Kind = "podserve.dev/v1alpha1", "ModelService"
	ms.Name, ms.Namespace = name, platform.Namespace
	one := int32(1)
	ms.Spec = v1alpha1.ModelServiceSpec{Model: v1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-8B", Revision: "main"},
		Accelerator: v1alpha1.AcceleratorSpec{Type: "auto", Spot: &spot}, Replicas: &one}
	ms.Status = st
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(ms)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.cluster.Add(kube.ModelServices, &unstructured.Unstructured{Object: u}); err != nil {
		t.Fatal(err)
	}
}

func TestStatusV02ReadsTheStatus(t *testing.T) {
	for _, c := range []struct {
		name       string
		st         v1alpha1.ModelServiceStatus
		text, json string
	}{
		{"waiting", v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseDeploying, Stage: v1alpha1.StageNode, ResolvedRevision: sha8, Profile: profile8,
			Reason: "FailedScaleUp", ReasonMessage: "GCE out of resources (autoscaler: no capacity for a scale-up in us-central1-b)"},
			"Name:      m\nModel:     hf://Qwen/Qwen3-8B @ b968826d9c46\nKind:      text\nGPU:       1x nvidia-l4, spot\nKV cache:  none\nPhase:     Deploying\nStage:     node\nReason:    FailedScaleUp: GCE out of resources (autoscaler: no capacity for a scale-up in us-central1-b)\nEndpoint:  -\nReplicas:  0 ready of 0\nStart:     -\n",
			`{"name":"m","source":"hf://Qwen/Qwen3-8B","kind":"text","quantization":"","toolCallParser":"","revision":"b968826d9c46","gpuType":"nvidia-l4","gpuCount":1,"spot":true,"kvCache":null,"estimatedKVCacheBytes":0,"phase":"Deploying","stage":"node","reason":"FailedScaleUp","message":"GCE out of resources (autoscaler: no capacity for a scale-up in us-central1-b)","endpoint":"","replicas":0,"readyReplicas":0,"lastStart":null,"cache":null,"lora":null}`},
		{"routing", v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseDeploying, Stage: v1alpha1.StageRoute, ResolvedRevision: sha8, Profile: profile8,
			Reason: "RouteNotReady", ReasonMessage: "the gateway answered 500"},
			"Name:      m\nModel:     hf://Qwen/Qwen3-8B @ b968826d9c46\nKind:      text\nGPU:       1x nvidia-l4, spot\nKV cache:  none\nPhase:     Deploying\nStage:     route\nReason:    RouteNotReady: the gateway answered 500\nEndpoint:  -\nReplicas:  0 ready of 0\nStart:     -\n", ""},
		{"stopped", v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseFailed, Stage: v1alpha1.StageStopped, ResolvedRevision: sha8, Profile: profile8,
			Message: "CrashLoopBackOff: back-off"},
			"Name:      m\nModel:     hf://Qwen/Qwen3-8B @ b968826d9c46\nKind:      text\nGPU:       1x nvidia-l4, spot\nKV cache:  none\nPhase:     Failed\nStage:     stopped (replicas 0)\nReason:    CrashLoopBackOff: back-off\nEndpoint:  -\nReplicas:  0 ready of 0\nStart:     -\n",
			`{"name":"m","source":"hf://Qwen/Qwen3-8B","kind":"text","quantization":"","toolCallParser":"","revision":"b968826d9c46","gpuType":"nvidia-l4","gpuCount":1,"spot":true,"kvCache":null,"estimatedKVCacheBytes":0,"phase":"Failed","stage":"stopped","reason":"","message":"CrashLoopBackOff: back-off","endpoint":"","replicas":0,"readyReplicas":0,"lastStart":null,"cache":null,"lora":null}`},
		{"ready", v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseReady, Stage: v1alpha1.StageReady, ResolvedRevision: sha8, Profile: profile8,
			Endpoint: "http://10.10.0.5/v1"},
			"Name:      m\nModel:     hf://Qwen/Qwen3-8B @ b968826d9c46\nKind:      text\nGPU:       1x nvidia-l4, spot\nKV cache:  none\nPhase:     Ready\nStage:     ready\nReason:    -\nEndpoint:  http://10.10.0.5/v1\nReplicas:  0 ready of 0\nStart:     -\n", ""},
		{"no status yet", v1alpha1.ModelServiceStatus{},
			"Name:      m\nModel:     hf://Qwen/Qwen3-8B\nKind:      -\nGPU:       -\nKV cache:  -\nPhase:     -\nStage:     -\nReason:    -\nEndpoint:  -\nReplicas:  -\nStart:     -\n", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, false)
			seedStatus(t, e, "m", c.st, true)
			if code := e.run("status", "m"); code != 0 || e.stdout.String() != c.text {
				t.Errorf("text: exit %d\n got:\n%s\nwant:\n%s", code, e.stdout.String(), c.text)
			}
			if c.json != "" {
				code := e.run("status", "m", "-o", "json")
				var got, want any
				if err := json.Unmarshal(e.stdout.Bytes(), &got); err != nil || code != 0 {
					t.Fatalf("json: exit %d, %v:\n%s", code, err, e.stdout.String())
				}
				_ = json.Unmarshal([]byte(c.json), &want)
				if !reflect.DeepEqual(got, want) {
					t.Errorf("json:\n got: %s\nwant: %s", e.stdout.String(), c.json)
				}
			}
			for _, a := range e.cluster.Actions() {
				if a.GetResource().Resource == "pods" || a.GetResource().Resource == "events" {
					t.Errorf("status read %s; from v0.2 it reads only the status", a.GetResource().Resource)
				}
			}
		})
	}
}

// readyScript is an operator that takes the attempt straight to Ready.
func readyScript(t *testing.T, e *env, name string) {
	operatorScript(t, e, name, begin(v1alpha1.PhaseCaching, v1alpha1.StageFetch), fetched(v1alpha1.FetchCopied), ready())
}

// The quota preflight (D3) is unchanged in v0.2; the deploy after it is the operator's.
func TestDeployQuotaPreflightV02(t *testing.T) {
	t.Run("with room: no quota line", func(t *testing.T) {
		e := newEnv(t, false)
		readyScript(t, e, "qwen3-8b")
		if code := e.run("deploy", "hf://Qwen/Qwen3-8B"); code != 0 {
			t.Fatalf("exit %d\n%s", code, e.stderr.String())
		}
		if !strings.HasPrefix(e.stdout.String(), p03qPlanned+"[0:00] record ") || strings.Contains(e.stdout.String(), "quota") {
			t.Errorf("stdout:\n%s", e.stdout.String())
		}
		if want := [][]string{p03qDescribe("us-central1", "my-project")}; !reflect.DeepEqual(e.outputs, want) {
			t.Errorf("gcloud runs\n got: %v\nwant: %v", e.outputs, want)
		}
		p03qTimeouts(t, e)
	})
	t.Run("short: a warning, and the deploy goes on", func(t *testing.T) {
		e := newEnv(t, false)
		e.regionsFixture = "regions-short.json"
		readyScript(t, e, "qwen3-8b")
		if code := e.run("deploy", "hf://Qwen/Qwen3-8B", "--replicas", "2"); code != 0 {
			t.Fatalf("exit %d\n%s", code, e.stderr.String())
		}
		want := "warning: quota: spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-project: limit 16, in use 15, free 1, need 2 (short by 1)\n"
		if !strings.HasPrefix(e.stdout.String(), p03qPlanned+want+"[0:00] record ") {
			t.Errorf("stdout:\n%s", e.stdout.String())
		}
	})
	t.Run("the platform's project, never gcloud's", func(t *testing.T) {
		e := newEnv(t, true)
		p := testPlatform
		p.Project, p.Region = "cm-project", "europe-west4"
		cm := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": platform.ConfigMapName, "namespace": platform.Namespace}}}
		data := map[string]any{}
		for k, v := range p.Data() {
			data[k] = v
		}
		cm.Object["data"] = data
		if err := e.cluster.Add(kube.ConfigMaps, cm); err != nil {
			t.Fatal(err)
		}
		readyScript(t, e, "qwen3-8b")
		if code := e.run("deploy", "hf://Qwen/Qwen3-8B"); code != 0 {
			t.Fatalf("exit %d\n%s", code, e.stderr.String())
		}
		if want := [][]string{p03qDescribe("europe-west4", "cm-project")}; !reflect.DeepEqual(e.outputs, want) {
			t.Errorf("gcloud runs\n got: %v\nwant: %v", e.outputs, want)
		}
	})
}

func yamlDocs(t *testing.T, text string) []any {
	t.Helper()
	var out []any
	for _, d := range strings.Split(strings.TrimSuffix(text, "\n"), "\n---\n") {
		j, err := yaml.YAMLToJSON([]byte(d))
		if err != nil {
			t.Fatal(err)
		}
		var v any
		if err := json.Unmarshal(j, &v); err != nil {
			t.Fatal(err)
		}
		out = append(out, dropEmpty(v))
	}
	return out
}

func dropEmpty(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, val := range x {
			if p := dropEmpty(val); p != nil {
				out[k] = p
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case []any:
		var out []any
		for _, val := range x {
			if p := dropEmpty(val); p != nil {
				out = append(out, p)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case string:
		if x == "" {
			return nil
		}
	}
	return v
}

// --dry-run in v0.2 prints the serving objects and the model's gateway children, the same objects
// the operator renders, and the annotations deploy would set (docs/design/cli.md, --dry-run).
func TestDeployDryRunV02(t *testing.T) {
	e := newEnv(t, false)
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B", "--dry-run"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	for _, a := range e.cluster.Actions() {
		if v := a.GetVerb(); v != "get" && v != "list" {
			t.Errorf("dry run wrote to the cluster: %s %s", v, a.GetResource().Resource)
		}
	}
	out := e.stdout.String()
	got := yamlDocs(t, out[strings.Index(out, "apiVersion:"):])
	read := func(path string) string {
		b, err := os.ReadFile(filepath.Join(testdataDir(t), path))
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(b), "11111111-2222-3333-4444-555555555555", "00000000-0000-0000-0000-000000000000")
	}
	want := append(yamlDocs(t, read("render/qwen3-8b.golden.yaml")), yamlDocs(t, read("render/gateway/qwen3-8b.golden.yaml"))...)
	// The record carries the start-timeout annotation deploy would set.
	rec := want[0].(map[string]any)["metadata"].(map[string]any)
	rec["annotations"] = map[string]any{v1alpha1.AnnotationStartTimeout: "30m0s"}
	if len(got) != len(want) {
		t.Fatalf("dry run printed %d documents, want %d:\n%s", len(got), len(want), out)
	}
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			g, _ := yaml.Marshal(got[i])
			w, _ := yaml.Marshal(want[i])
			t.Errorf("document %d differs\n--- got:\n%s\n--- want:\n%s", i, g, w)
		}
	}
}

// P02's deploy cases, kept in v0.2 (master review of T10): a stage that falls back prints its line
// again; each change of reason prints, alternating ones included; a reason line is cut at 200
// characters (docs/design/cli.md, deploy "Steps" and "Waiting reasons").
func TestDeployV02PrintsAStageAgainWhenItFallsBack(t *testing.T) {
	e := newEnv(t, false)
	operatorScript(t, e, "qwen3-8b",
		begin(v1alpha1.PhaseDeploying, v1alpha1.StageLoading),
		stage(v1alpha1.PhaseDeploying, v1alpha1.StageNode, "TerminationByKubelet", "Pod was terminated in response to imminent node shutdown."),
		stage(v1alpha1.PhaseDeploying, v1alpha1.StageNode, "TriggeredScaleUp", "Autopilot is adding a node"),
		stage(v1alpha1.PhaseDeploying, v1alpha1.StageLoading, "", ""),
		ready(),
	)
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	want := plannedLine + recordLine +
		"[0:00] loading   loading weights and warming up\n" +
		"[0:00] node      waiting for a GPU node (1x nvidia-l4, spot)\n" +
		"[0:00] node      TerminationByKubelet: Pod was terminated in response to imminent node shutdown.\n" +
		"[0:00] node      TriggeredScaleUp: Autopilot is adding a node\n" +
		"[0:00] loading   loading weights and warming up\n" +
		"[0:00] ready     qwen3-8b is ready\n" +
		"Endpoint (in the VPC): http://10.10.0.5/v1 (model \"Qwen/Qwen3-8B\")\n" +
		"Try it: podserve port-forward   then   curl localhost:8000/v1/models\n"
	if e.stdout.String() != want {
		t.Errorf("stdout\n got:\n%s\nwant:\n%s", e.stdout.String(), want)
	}
}

func TestDeployV02PrintsEachChangeOfReason(t *testing.T) {
	e := newEnv(t, false)
	a := "Node scale up in zones us-central1-c associated with this pod failed: GCE out of resources."
	b := "Pod didn't trigger scale-up: 3 in backoff after failed scale-up"
	operatorScript(t, e, "qwen3-8b",
		begin(v1alpha1.PhaseDeploying, v1alpha1.StageNode),
		stage(v1alpha1.PhaseDeploying, v1alpha1.StageNode, "FailedScaleUp", a),
		stage(v1alpha1.PhaseDeploying, v1alpha1.StageNode, "NotTriggerScaleUp", b),
		stage(v1alpha1.PhaseDeploying, v1alpha1.StageNode, "NotTriggerScaleUp", b),
		stage(v1alpha1.PhaseDeploying, v1alpha1.StageNode, "FailedScaleUp", a),
		ready(),
	)
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	want := plannedLine + recordLine +
		"[0:00] node      waiting for a GPU node (1x nvidia-l4, spot)\n" +
		"[0:00] node      FailedScaleUp: " + a + "\n" +
		"[0:00] node      NotTriggerScaleUp: " + b + "\n" +
		"[0:00] node      FailedScaleUp: " + a + "\n" +
		"[0:00] ready     qwen3-8b is ready\n"
	if !strings.HasPrefix(e.stdout.String(), want) {
		t.Errorf("stdout\n got:\n%s\nwant it to start:\n%s", e.stdout.String(), want)
	}
}

func TestDeployV02CutsLongReasonLines(t *testing.T) {
	e := newEnv(t, false)
	long := "GCE out of resources " + strings.Repeat("x", 250)
	operatorScript(t, e, "qwen3-8b",
		begin(v1alpha1.PhaseDeploying, v1alpha1.StageNode),
		stage(v1alpha1.PhaseDeploying, v1alpha1.StageNode, "FailedScaleUp", long),
		ready(),
	)
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	want := "[0:00] node      FailedScaleUp: " + long[:199] + "…\n"
	if !strings.Contains(e.stdout.String(), want) {
		t.Errorf("a reason over 200 characters keeps its first 199 and ends with …:\n%s", e.stdout.String())
	}
}
