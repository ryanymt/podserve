package operator_test

// Parked spine test (P05 T3) for T10: `git mv` it to pkg/operator/count_test.go, unchanged. How many pods a
// model gets, and which of them make it Ready (docs/design/operator.md, steps 7 and 8; P05 D3, D15, D16): the two
// autoscaling objects, the count that the apply leaves alone and the operator raises to the floor, and a model
// that stays Ready while it scales. It uses harness_v03_test.go.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/gcp"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

// appliedReplicas are the spec.replicas of each apply of the model's Deployment; nil where it had none.
func appliedReplicas(t *testing.T, h *harness) []any {
	t.Helper()
	var out []any
	for _, a := range h.cluster.Actions() {
		p, ok := a.(k8stesting.PatchAction)
		if !ok || a.GetResource() != kube.Deployments || a.GetSubresource() != "" || p.GetName() != qwen {
			continue
		}
		var dep struct {
			Spec map[string]any `json:"spec"`
		}
		if err := json.Unmarshal(p.GetPatch(), &dep); err != nil {
			t.Fatal(err)
		}
		out = append(out, dep.Spec["replicas"])
	}
	return out
}

func hasAutoscaling(h *harness) (hpa, metric bool) {
	return hasObject(h.cluster, kube.HPAs, qwen), hasObject(h.cluster, kube.AutoscalingMetrics, qwen)
}

func (h *harness) wantReady(when string) v1alpha1.ModelServiceStatus {
	h.t.Helper()
	st := h.status(qwen)
	if st.Phase != v1alpha1.PhaseReady || st.Stage != v1alpha1.StageReady {
		h.t.Errorf("%s: %s/%s %s %q, want Ready", when, st.Phase, st.Stage, st.Reason, st.ReasonMessage)
	}
	return st
}

func TestAModelThatScalesOut(t *testing.T) {
	h, _, _ := newStartHarness(t)
	h.toServing(qwen, qwenSource, autoscaling(1, 3, ""))
	h.reconcile(qwen)
	if hpa, metric := hasAutoscaling(h); !hpa || !metric {
		t.Errorf("the HPA applied %v, its metric %v", hpa, metric)
	}
	hpa, _ := h.cluster.Get(kube.HPAs, ns, qwen)
	if hpa != nil && (len(hpa.GetOwnerReferences()) != 1 || hpa.GetOwnerReferences()[0].Kind != v1alpha1.Kind) {
		t.Errorf("the HPA's owner: %v", hpa.GetOwnerReferences())
	}
	h.reconcile(qwen)
	for i, n := range appliedReplicas(t, h) {
		if n != nil {
			t.Errorf("apply %d of the Deployment has replicas %v: they are the HPA's", i, n)
		}
	}
	if v := h.verbs("deployments/scale", false); len(v) != 0 || replicasOf(t, h.cluster, qwen) != 1 {
		t.Errorf("created at its floor of 1: replicas %d, scaled %v", replicasOf(t, h.cluster, qwen), v)
	}
	h.checkRole()
}

func TestAModelWithAFixedCount(t *testing.T) {
	h, _, _ := newStartHarness(t)
	two := int32(2)
	h.toReady(func(ms *v1alpha1.ModelService) { ms.Spec.Replicas = &two })
	h.wantCounts("a fixed count of 2", 2, 2)
	h.pass(30 * time.Second)
	if got := appliedReplicas(t, h); len(got) != 1 || got[0] != float64(2) {
		t.Errorf("the apply's replicas: %v, want 2", got)
	}
	if v := h.verbs("deployments/scale", true); len(v) != 0 {
		t.Errorf("a fixed count is never scaled: %v", v)
	}
	if hpa, metric := hasAutoscaling(h); hpa || metric {
		t.Error("a fixed model has autoscaling objects")
	}
	h.pods(fakekube.StageReady, fakekube.StageUnscheduled) // one of the two is gone
	h.pass(30 * time.Second)
	if st := h.status(qwen); st.Phase != v1alpha1.PhaseDeploying {
		t.Errorf("one Ready pod of 2: %s", st.Phase)
	}
}

// A model that no longer scales out loses its HPA and its metric: once per attempt, and only its own.
func TestAutoscalingObjectsGo(t *testing.T) {
	for name, next := range map[string]func(*v1alpha1.ModelService){
		"autoscaling removed":       nil,
		"the maximum at the floor":  autoscaling(1, 1, ""),
		"sleeps, with a most of 1":  autoscaling(0, 1, "10m"),
		"the floor up to the limit": autoscaling(3, 3, ""),
	} {
		t.Run(name, func(t *testing.T) {
			h, _, _ := newStartHarness(t)
			h.toReady(autoscaling(1, 3, ""))
			h.apply(qwen, qwenSource, next)
			for i := 0; i < 4; i++ { // the attempt, the plan, the children, and one more
				h.pass(5 * time.Second)
			}
			if hpa, metric := hasAutoscaling(h); hpa || metric {
				t.Fatalf("still there: the HPA %v, its metric %v", hpa, metric)
			}
			deletes := strings.Join(append(h.verbs("horizontalpodautoscalers", false), h.verbs("autoscalingmetrics", false)...), ", ")
			if deletes != "delete "+qwen+", delete "+qwen {
				t.Errorf("the HPA and its metric: %s", deletes)
			}
			h.checkRole()
			h.cluster.ClearActions()
			h.pass(5 * time.Second)
			if v := append(h.verbs("horizontalpodautoscalers", true), h.verbs("autoscalingmetrics", true)...); len(v) != 0 {
				t.Errorf("a later pass of the attempt asks for them again: %v", v)
			}
		})
	}
	t.Run("another owner's stays", func(t *testing.T) {
		h, _, _ := newStartHarness(t)
		if err := h.cluster.Add(kube.HPAs, &unstructured.Unstructured{Object: map[string]any{"apiVersion": "autoscaling/v2",
			"kind": "HorizontalPodAutoscaler", "metadata": map[string]any{"name": qwen, "namespace": ns}}}); err != nil {
			t.Fatal(err)
		}
		h.toServing(qwen, qwenSource, nil)
		h.reconcile(qwen)
		if hpa, _ := hasAutoscaling(h); !hpa {
			t.Error("the operator deleted an HPA the model doesn't control")
		}
	})
}

// A floor of 2 with a maximum of 2 has no HPA, and the API server creates the Deployment at 1.
func TestAFloorOfTwo(t *testing.T) {
	h, _, _ := newStartHarness(t)
	h.toServing(qwen, qwenSource, autoscaling(2, 2, ""))
	h.reconcile(qwen)
	if n := replicasOf(t, h.cluster, qwen); n != 2 {
		t.Fatalf("replicas %d after the children's pass, want the floor, 2", n)
	}
	h.wantCounts("raised in the same pass", 2, 0)
	if v := strings.Join(h.verbs("deployments/scale", false), ", "); v != "patch "+qwen {
		t.Errorf("raised through the scale subresource, once: %s", v)
	}
	if hpa, metric := hasAutoscaling(h); hpa || metric {
		t.Error("nothing to scale out to, but there are autoscaling objects")
	}
	_ = h.cluster.SetGatewayAddress(ns, platform.GatewayName, gatewayAddr)
	h.prober.result = reached
	h.pods(fakekube.StageReady)
	for i := 0; i < 5; i++ {
		h.pass(5 * time.Second)
	}
	if st := h.status(qwen); st.Phase != v1alpha1.PhaseDeploying || st.Stage != v1alpha1.StageNode || len(h.prober.calls) != 0 {
		t.Errorf("one Ready pod of a floor of 2: %s/%s after %d probes", st.Phase, st.Stage, len(h.prober.calls))
	}
	h.pods(fakekube.StageReady, fakekube.StageReady)
	h.settle()
	h.wantCounts("Ready", 2, 2)

	if err := h.cluster.SetReplicas(ns, qwen, 1); err != nil { // somebody's kubectl scale
		t.Fatal(err)
	}
	h.pass(30 * time.Second)
	if n := replicasOf(t, h.cluster, qwen); n != 2 {
		t.Errorf("scaled below the floor by hand: %d, want 2 again", n)
	}
	h.checkRole()
}

// A failed model is stopped at 0, where an HPA leaves it; a restart brings it back to the floor.
func TestARestartRaisesAStoppedModel(t *testing.T) {
	h, _, _ := newStartHarness(t)
	h.toReady(autoscaling(1, 3, ""))
	if err := h.cluster.SetServingPodsFrom(ns, qwen, "../../testdata/kube/failures/crashloop"); err != nil {
		t.Fatal(err)
	}
	h.pass(time.Minute)
	h.pass(time.Second)
	if st := h.status(qwen); st.Phase != v1alpha1.PhaseFailed || replicasOf(t, h.cluster, qwen) != 0 {
		t.Fatalf("setup: %s at %d replicas, want Failed at 0", st.Phase, replicasOf(t, h.cluster, qwen))
	}
	h.pass(time.Minute)
	if n := replicasOf(t, h.cluster, qwen); n != 0 {
		t.Fatalf("a stopped model is raised to %d", n)
	}
	if err := h.r.Kube.PatchAnnotations(context.Background(), qwen, map[string]string{v1alpha1.AnnotationRestartedAt: "2026-11-30T10:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	h.cluster.ClearActions()
	for i := 0; i < 3; i++ {
		h.pass(time.Second)
	}
	if n := replicasOf(t, h.cluster, qwen); n != 1 {
		t.Fatalf("restarted: %d replicas, want 1", n)
	}
	h.pods(fakekube.StageReady)
	h.settle()
	h.checkRole()
}

// The HPA scales a Ready model out and in. It stays Ready, with no new start and no stop, also in the moment
// before the Deployment's controller has seen the new count.
func TestAScaleOutKeepsTheModelReady(t *testing.T) {
	h, _, _ := newStartHarness(t)
	h.toReady(autoscaling(1, 3, ""))
	start := startLine(h.status(qwen).LastStart)
	calls := len(h.prober.calls)

	if err := h.cluster.SetReplicas(ns, qwen, 3); err != nil {
		t.Fatal(err)
	}
	dep, _ := h.cluster.Get(kube.Deployments, ns, qwen)
	if seen, _, _ := unstructured.NestedInt64(dep.Object, "status", "observedGeneration"); seen >= dep.GetGeneration() {
		t.Fatalf("setup: the Deployment's status is at generation %d of %d, want it behind", seen, dep.GetGeneration())
	}
	h.pass(30 * time.Second)
	h.wantReady("the controller hasn't seen the scale yet")
	h.wantCounts("the controller hasn't seen the scale yet", 3, 1)

	h.pods(fakekube.StageReady, fakekube.StageLoading, fakekube.StageUnscheduled)
	h.gcp.cause = gcp.Cause{Kind: gcp.CauseOutOfResources, MessageID: gcp.MsgOutOfResources, Zone: "us-central1-b", At: h.clock.now}
	h.event(2, "FailedScaleUp", "Node scale up in zones us-central1-b associated with this pod failed: GCE out of resources. Pod is at risk of not being scheduled.", h.clock.now)
	h.pass(30 * time.Second)
	st := h.wantReady("1 Ready pod of 3")
	h.wantCounts("1 Ready pod of 3", 3, 1)
	if st.Reason != "FailedScaleUp" || !strings.HasSuffix(st.ReasonMessage, " (autoscaler: no capacity for a scale-up in us-central1-b)") {
		t.Errorf("the pod that can't start shows: %s %q", st.Reason, st.ReasonMessage)
	}

	h.pods(fakekube.StageReady, fakekube.StageReady, fakekube.StageReady)
	h.pass(30 * time.Second)
	if st := h.wantReady("3 Ready pods"); st.Reason != "" || st.ReasonMessage != "" {
		t.Errorf("3 Ready pods: the reason stays: %s %q", st.Reason, st.ReasonMessage)
	}
	h.wantCounts("3 Ready pods", 3, 3)

	if err := h.cluster.SetReplicas(ns, qwen, 1); err != nil {
		t.Fatal(err)
	}
	h.pass(30 * time.Second)
	h.wantReady("just scaled in")
	h.pods(fakekube.StageReady)
	h.pass(30 * time.Second)
	h.wantReady("scaled in")
	h.wantCounts("scaled in", 1, 1)

	h.wantStart("after a scale-out and a scale-in", start)
	if len(h.prober.calls) != calls {
		t.Errorf("a Ready model was probed %d times", len(h.prober.calls)-calls)
	}
	if v := h.verbs("deployments/scale", false); len(v) != 0 {
		t.Errorf("the operator scaled a model that was above its floor: %v", v)
	}
	h.checkRole()
}

// A pod above the floor that can't start never stops the model.
func TestAFailingPodAboveTheFloor(t *testing.T) {
	h, _, _ := newStartHarness(t)
	h.toReady(autoscaling(1, 2, ""))
	_ = h.cluster.SetReplicas(ns, qwen, 2)
	h.pods(fakekube.StageReady, fakekube.StageLoading)
	s, err := h.r.Kube.Serving(context.Background(), qwen)
	if err != nil || len(s.Pods) != 2 {
		t.Fatalf("setup: %d pods, %v", len(s.Pods), err)
	}
	for i := range s.Pods {
		if len(kube.ReadyPods(kube.Serving{Pods: s.Pods[i : i+1]})) == 1 {
			continue
		}
		p := s.Pods[i].DeepCopy()
		p.Object["status"] = map[string]any{"phase": "Running", "conditions": []any{map[string]any{"type": "PodScheduled", "status": "True"}},
			"containerStatuses": []any{map[string]any{"name": "vllm", "ready": false, "restartCount": int64(4),
				"state": map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff", "message": "back-off 1m20s restarting failed container=vllm"}}}}}
		if err := h.cluster.Tracker().Update(kube.Pods, p, ns); err != nil {
			t.Fatal(err)
		}
	}
	h.pass(30 * time.Second)
	st := h.wantReady("one of 2 pods crash-loops")
	if st.Reason != "CrashLoopBackOff" || st.Failure != nil || replicasOf(t, h.cluster, qwen) != 2 {
		t.Errorf("reason %q, failure %+v, replicas %d", st.Reason, st.Failure, replicasOf(t, h.cluster, qwen))
	}
}
