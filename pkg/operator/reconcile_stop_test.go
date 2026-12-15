package operator_test

// Parked spine test (P04 T1) for P04 T3: `git mv` it to pkg/operator/reconcile_stop_test.go,
// unchanged. Stopping a model takes its gateway objects down (docs/design/operator.md, step 3; AC1,
// D1, D2): the operator scales the model's Deployment to 0, then deletes the HTTPRoute, the two
// policies, the InferencePool and the endpoint picker, only when this ModelService controls them, and
// once per failed attempt per process. It uses the harness of reconcile_test.go; every action must be
// allowed by operator.Rules.

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
)

const stopModel = "qwen3-8b"

// gatewayObject is one of a model's six gateway objects.
type gatewayObject struct {
	gvr  schemaGVR
	kind string
	name string
}

// gatewayObjects are the model's six, in the order a stop deletes them.
func gatewayObjects(model string) []gatewayObject {
	return []gatewayObject{
		{kube.HTTPRoutes, "HTTPRoute", model},
		{kube.HealthCheckPolicies, "HealthCheckPolicy", model},
		{kube.GCPBackendPolicies, "GCPBackendPolicy", model},
		{kube.InferencePools, "InferencePool", model},
		{kube.Deployments, "Deployment", model + "-epp"},
		{kube.Services, "Service", model + "-epp"},
	}
}

func present(c *fakekube.Cluster, model string) []string {
	var out []string
	for _, o := range gatewayObjects(model) {
		if hasObject(c, o.gvr, o.name) {
			out = append(out, o.gvr.Resource+"/"+o.name)
		}
	}
	return out
}

func allSix(model string) []string {
	var out []string
	for _, o := range gatewayObjects(model) {
		out = append(out, o.gvr.Resource+"/"+o.name)
	}
	return out
}

// deletes lists the deletes the cluster saw, in order, as resource/name.
func deletes(c *fakekube.Cluster) []string {
	var out []string
	for _, a := range c.Actions() {
		if d, ok := a.(k8stesting.DeleteAction); ok {
			out = append(out, a.GetResource().Resource+"/"+d.GetName())
		}
	}
	return out
}

// toChildren walks the model to its children: the serving objects and all six gateway objects.
func (h *harness) toChildren(name string) {
	h.t.Helper()
	h.toServing(name, "hf://Qwen/Qwen3-8B", nil)
	h.reconcile(name)
	if got := present(h.cluster, name); len(got) != 6 {
		h.t.Fatalf("setup: want the six gateway objects, got %v", got)
	}
	h.cluster.ClearActions()
}

// restart is `podserve deploy` again on a stopped model, at the given time, up to its children.
func (h *harness) restart(name string, at time.Time) {
	h.t.Helper()
	h.clock.now = at
	if err := h.r.Kube.PatchAnnotations(context.Background(), name, map[string]string{v1alpha1.AnnotationRestartedAt: at.Format(time.RFC3339)}); err != nil {
		h.t.Fatal(err)
	}
	h.cluster.ClearActions() // the CLI's annotation patch is not the operator's action
	for i := 0; i < 3; i++ { // the attempt, the plan, then the fetch (reused) with the children
		h.reconcile(name)
	}
}

// newProcess replaces the Reconciler with a fresh one on the same cluster, as when the operator's pod
// is replaced: everything it kept in memory is gone.
func (h *harness) newProcess() {
	h.r = &operator.Reconciler{Kube: h.r.Kube, GCP: h.r.GCP, Hubs: h.r.Hubs, Prober: h.r.Prober, Clock: h.r.Clock, Version: h.r.Version}
}

// checkStopped checks what a finished stop leaves: the model at 0 replicas, its record, its Service
// and its PodMonitoring, no gateway object, and stage stopped with no stopError.
func (h *harness) checkStopped(name string, kind v1alpha1.FailureKind) {
	h.t.Helper()
	if got := present(h.cluster, name); len(got) != 0 {
		h.t.Errorf("a stopped model keeps no gateway object, got %v", got)
	}
	if n := replicasOf(h.t, h.cluster, name); n != 0 {
		h.t.Errorf("the model's Deployment has %d replicas, want 0", n)
	}
	if !hasObject(h.cluster, kube.Services, name) || !hasObject(h.cluster, kube.PodMonitorings, name) {
		h.t.Error("the model's Service and PodMonitoring stay")
	}
	st := h.status(name)
	if st.Phase != v1alpha1.PhaseFailed || st.Stage != v1alpha1.StageStopped || st.Failure == nil || st.Failure.Kind != kind || st.Failure.StopError != "" {
		h.t.Errorf("status: %s/%s failure %+v", st.Phase, st.Stage, st.Failure)
	}
}

func TestStopTakesTheGatewayObjectsDown(t *testing.T) {
	for _, c := range []struct {
		name string
		kind v1alpha1.FailureKind
		fail func(h *harness)
	}{
		{"a crash loop", v1alpha1.FailureStartFailed, func(h *harness) {
			if err := h.cluster.SetServingPodsFrom(ns, stopModel, "../../testdata/kube/failures/crashloop"); err != nil {
				t.Fatal(err)
			}
		}},
		{"a timeout", v1alpha1.FailureTimeout, func(h *harness) { h.clock.now = t0.Add(31 * time.Minute) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.toChildren(stopModel)
			c.fail(h)
			h.cluster.ClearActions()
			h.reconcile(stopModel)                                                   // the failure, then the stop
			if res := h.reconcile(stopModel); res.Requeue || res.RequeueAfter != 0 { // step 3
				t.Errorf("a stopped model isn't looked at again until something changes: %+v", res)
			}
			h.checkStopped(stopModel, c.kind)

			// In D2's order, each once, and after the scale-down that releases the GPU.
			if got := deletes(h.cluster); !reflect.DeepEqual(got, allSix(stopModel)) {
				t.Errorf("deletes:\n got %v\nwant %v", got, allSix(stopModel))
			}
			scaled, deleted := -1, -1
			for i, a := range h.cluster.Actions() {
				if p, ok := a.(k8stesting.PatchAction); ok && scaled < 0 && a.GetResource() == kube.Deployments && p.GetName() == stopModel && p.GetPatchType() == types.MergePatchType {
					scaled = i
				}
				if a.GetVerb() == "delete" && deleted < 0 {
					deleted = i
				}
			}
			if scaled < 0 || deleted < scaled {
				t.Errorf("the scale-down (action %d) comes before the deletes (first: action %d)", scaled, deleted)
			}
			h.checkRole()
		})
	}
}

// A later pass of the same attempt, such as each one a terminating pod triggers, sends no request at
// all about the six objects: not a delete, and not the reads before it (G4).
func TestStopCleansAnAttemptOnce(t *testing.T) {
	h := newHarness(t)
	h.toChildren(stopModel)
	h.clock.now = t0.Add(31 * time.Minute)
	h.reconcile(stopModel)
	h.reconcile(stopModel)
	h.checkStopped(stopModel, v1alpha1.FailureTimeout)
	h.cluster.ClearActions()
	for i := 0; i < 3; i++ {
		h.reconcile(stopModel)
	}
	for _, a := range h.cluster.Actions() {
		name := ""
		if n, ok := a.(interface{ GetName() string }); ok {
			name = n.GetName()
		}
		for _, o := range gatewayObjects(stopModel) {
			// A list or watch of the kind counts too, except of Deployments, where the model's own is.
			if a.GetResource() == o.gvr && (name == o.name || (name == "" && o.gvr != kube.Deployments)) {
				t.Errorf("a cleaned attempt sends no request about its gateway objects: %s %s/%s", a.GetVerb(), o.gvr.Resource, name)
			}
		}
	}
}

// v0.2.0's stop scaled the model to 0, set stage stopped and left the gateway objects. v0.2.1's first
// pass over it, in a new process, deletes them.
func TestStopCleansAModelV020Stopped(t *testing.T) {
	h := newHarness(t)
	h.toChildren(stopModel)
	ctx := context.Background()
	if err := h.r.Kube.Stop(ctx, stopModel); err != nil {
		t.Fatal(err)
	}
	st := h.status(stopModel)
	st.Phase, st.Stage, st.Reason, st.ReasonMessage = v1alpha1.PhaseFailed, v1alpha1.StageStopped, "", ""
	st.Failure = &v1alpha1.Failure{Kind: v1alpha1.FailureTimeout, Message: "not ready after 30m0s (stage: node)"}
	st.Message = st.Failure.Message
	if err := h.r.Kube.UpdateStatus(ctx, stopModel, st); err != nil {
		t.Fatal(err)
	}
	h.newProcess()
	h.cluster.ClearActions()

	h.reconcile(stopModel)
	h.checkStopped(stopModel, v1alpha1.FailureTimeout)
	if got := deletes(h.cluster); !reflect.DeepEqual(got, allSix(stopModel)) {
		t.Errorf("deletes:\n got %v\nwant %v", got, allSix(stopModel))
	}
	h.checkRole()
}

// A restart re-creates the gateway objects, and a restarted model that fails again loses them again:
// the memory is of the attempt, not of the model.
func TestStopAfterARestart(t *testing.T) {
	h := newHarness(t)
	h.toChildren(stopModel)
	h.clock.now = t0.Add(31 * time.Minute)
	h.reconcile(stopModel)
	h.reconcile(stopModel)
	h.checkStopped(stopModel, v1alpha1.FailureTimeout)

	again := t0.Add(time.Hour)
	h.restart(stopModel, again)
	if got := present(h.cluster, stopModel); !reflect.DeepEqual(got, allSix(stopModel)) {
		t.Fatalf("a restart re-applies the gateway objects, got %v", got)
	}
	if n := replicasOf(t, h.cluster, stopModel); n != 1 {
		t.Errorf("a restart scales the model up again, got %d replicas", n)
	}
	if st := h.status(stopModel); st.Phase != v1alpha1.PhaseDeploying || st.Failure != nil {
		t.Fatalf("restarted: %s, failure %+v", st.Phase, st.Failure)
	}

	h.clock.now = again.Add(31 * time.Minute)
	h.reconcile(stopModel)
	h.reconcile(stopModel)
	h.checkStopped(stopModel, v1alpha1.FailureTimeout)
	h.checkRole()
}

// A delete that fails is recorded and retried in 30 s, and the stage doesn't say stopped until every
// delete has gone through.
func TestStopRetriesAFailedDelete(t *testing.T) {
	h := newHarness(t)
	h.toChildren(stopModel)
	before := h.status(stopModel).Stage
	failing := true
	h.cluster.PrependReactor("delete", "inferencepools", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failing {
			return true, nil, errors.New("the API server timed out")
		}
		return false, nil, nil
	})
	h.clock.now = t0.Add(31 * time.Minute)
	h.reconcile(stopModel)
	for i := 0; i < 2; i++ { // it stays recorded for as long as the delete fails
		res := h.reconcile(stopModel)
		st := h.status(stopModel)
		if res.RequeueAfter != operator.RequeueReady || st.Phase != v1alpha1.PhaseFailed || st.Stage != before || st.Failure == nil ||
			st.Failure.StopError != "deleting InferencePool qwen3-8b: the API server timed out" {
			t.Fatalf("pass %d: result %+v, %s/%s (stage before: %s), failure %+v", i, res, st.Phase, st.Stage, before, st.Failure)
		}
	}
	if n := replicasOf(t, h.cluster, stopModel); n != 0 {
		t.Errorf("the GPU is released even when a delete fails: %d replicas", n)
	}

	failing = false
	if res := h.reconcile(stopModel); res.Requeue || res.RequeueAfter != 0 {
		t.Errorf("stopped: want Result{}, got %+v", res)
	}
	h.checkStopped(stopModel, v1alpha1.FailureTimeout)
	h.checkRole()
}

// A model without a Deployment, such as one removed by hand, still gives its gateway objects back,
// and keeps the stage it reached.
func TestStopWithoutADeployment(t *testing.T) {
	h := newHarness(t)
	h.toChildren(stopModel)
	if err := h.cluster.Tracker().Delete(kube.Deployments, ns, stopModel); err != nil {
		t.Fatal(err)
	}
	st := h.status(stopModel)
	st.Phase = v1alpha1.PhaseFailed
	st.Failure = &v1alpha1.Failure{Kind: v1alpha1.FailureTimeout, Message: "not ready after 30m0s (stage: node)"}
	if err := h.r.Kube.UpdateStatus(context.Background(), stopModel, st); err != nil {
		t.Fatal(err)
	}
	h.reconcile(stopModel)
	if got := present(h.cluster, stopModel); len(got) != 0 {
		t.Errorf("no Deployment: the gateway objects go all the same, got %v", got)
	}
	if got := h.status(stopModel); got.Stage != st.Stage || got.Failure == nil || got.Failure.StopError != "" {
		t.Errorf("no Deployment: the stage stays %s, got %s, failure %+v", st.Stage, got.Stage, got.Failure)
	}
}

// A model that fails under the name of an install object touches nothing it doesn't control: not the
// router's Deployment, whose scale-down would stop every model, and no object of the six kinds.
func TestStopLeavesWhatTheModelDoesNotControl(t *testing.T) {
	const name = "podserve-router"
	yes := true
	others := map[string][]metav1.OwnerReference{
		"no owner":             nil,
		"another ModelService": {{APIVersion: "podserve.dev/v1alpha1", Kind: "ModelService", Name: name, UID: "ffffffff-0000-0000-0000-000000000009", Controller: &yes}},
	}
	for who, owners := range others {
		t.Run(who, func(t *testing.T) {
			h := newHarness(t)
			seed := func(o gatewayObject, spec map[string]any) {
				u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": o.gvr.GroupVersion().String(), "kind": o.kind,
					"metadata": map[string]any{"name": o.name, "namespace": ns}, "spec": spec}}
				u.SetOwnerReferences(owners)
				if err := h.cluster.Add(o.gvr, u); err != nil {
					t.Fatal(err)
				}
			}
			for _, o := range gatewayObjects(name) {
				seed(o, map[string]any{})
			}
			seed(gatewayObject{kube.Deployments, "Deployment", name}, map[string]any{"replicas": int64(2)})

			h.apply(name, "hf://Qwen/Qwen3-8B", func(ms *v1alpha1.ModelService) { ms.Spec.Engine.ExtraArgs = []string{"--model=x"} })
			h.reconcile(name) // the attempt
			stage := h.status(name).Stage
			h.reconcile(name) // the spec is refused, before any child is applied
			res := h.reconcile(name)
			st := h.status(name)
			if st.Phase != v1alpha1.PhaseFailed || st.Failure == nil || st.Failure.Kind != v1alpha1.FailureInvalid || st.Failure.StopError != "" || res.RequeueAfter != 0 {
				t.Errorf("another's objects count as done: %+v failure %+v result %+v", st, st.Failure, res)
			}
			if st.Stage != stage {
				t.Errorf("a Deployment it doesn't control is not its own: the stage stays %s, got %s", stage, st.Stage)
			}
			if n := replicasOf(t, h.cluster, name); n != 2 {
				t.Errorf("the install's Deployment was scaled to %d, want 2", n)
			}
			if got := present(h.cluster, name); !reflect.DeepEqual(got, allSix(name)) {
				t.Errorf("another's objects stay, got %v", got)
			}
			for _, a := range h.cluster.Actions() {
				if v := a.GetVerb(); a.GetResource().Resource != "modelservices" && v != "get" && v != "list" {
					t.Errorf("it wrote to what it doesn't control: %s %s", v, a.GetResource().Resource)
				}
			}
			h.checkRole()
		})
	}
}

// A model that failed before step 7 has nothing to delete, and finding nothing is not an error. It
// keeps the stage it reached.
func TestStopBeforeTheChildren(t *testing.T) {
	h := newHarness(t)
	h.apply("big", "hf://Qwen/Qwen3-235B-A22B", nil)
	h.reconcile("big")
	stage := h.status("big").Stage
	h.reconcile("big")
	res := h.reconcile("big")
	st := h.status("big")
	if st.Phase != v1alpha1.PhaseFailed || st.Stage != stage || st.Failure == nil || st.Failure.StopError != "" || res.Requeue || res.RequeueAfter != 0 {
		t.Errorf("a refused model: %s/%s failure %+v result %+v", st.Phase, st.Stage, st.Failure, res)
	}
	if got := deletes(h.cluster); len(got) != 0 {
		t.Errorf("nothing was applied, so nothing is deleted: %v", strings.Join(got, ", "))
	}
	h.checkRole()
}
