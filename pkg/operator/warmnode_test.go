package operator_test

// Parked spine test (P06 T3) for T12: `git mv` it to pkg/operator/warmnode_test.go, unchanged. The warm node's
// CapacityBuffer (docs/design/operator.md "The warm node", steps 1, 3a and 4, "Sleep", "Wake"; P06 D6): created at
// 0 by the sleep's last pass, raised to 1 once the pod has gone, kept by the idle passes, deleted by the wake and
// by any pass of a model that isn't Idle; and a cluster without CapacityBuffers refuses the field. It uses
// harness_v03_test.go, harness_v04_test.go and sleep_test.go.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/render"
)

// warmDraining is a model with a warm node, going idle.
func warmDraining(t *testing.T) *poolHarness {
	t.Helper()
	p := newPoolHarness(t)
	p.loads.loads = []kube.Load{{Succeeded: 5}}
	p.toReady(warmNode(0, 1, "10m"))
	p.pass(30 * time.Second)
	p.pass(10 * time.Minute)
	if !p.goingIdle() {
		t.Fatal("not going idle")
	}
	p.cluster.ClearActions()
	return p
}

func (h *harness) wantBuffer(when string, want int64) {
	h.t.Helper()
	n, ok := h.buffer(qwen)
	switch {
	case want < 0 && ok:
		h.t.Errorf("%s: the buffer is there, at %d", when, n)
	case want >= 0 && !ok:
		h.t.Errorf("%s: no buffer, want one at %d", when, want)
	case want >= 0 && n != want:
		h.t.Errorf("%s: the buffer is at %d, want %d", when, n, want)
	}
}

func TestTheWarmNodesBuffer(t *testing.T) {
	p := warmDraining(t)
	p.wantBuffer("going idle", -1)
	p.toDrained()
	p.answers(3, poolAnswer)
	p.cluster.ClearActions()
	p.answers(1, poolAnswer)
	p.wantIdle("the sleep's last pass")

	// Created at 0 by the sleep's last pass, after its status write: the pod still holds the node.
	p.wantBuffer("asleep", 0)
	write, apply := p.actionIndex("update", "modelservices/status"), p.actionIndex("patch", "capacitybuffers")
	if write < 0 || apply < write {
		t.Errorf("the status write is action %d, the buffer's apply %d: the buffer comes after", write, apply)
	}
	ms, _ := p.r.Kube.Get(context.Background(), qwen)
	want, err := render.WarmNodeBuffer(qwen, 0, modelOwner(p))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := p.cluster.Get(kube.CapacityBuffers, ns, platform.BufferName(qwen))
	if g, w := got.Object["spec"], want.Object["spec"]; !equalJSON(t, g, w) {
		t.Errorf("the buffer's spec\n got %v\nwant %v", g, w)
	}
	if ref := metav1.GetControllerOf(got); ref == nil || ref.UID != ms.UID {
		t.Errorf("the buffer's controller is %+v, want the ModelService", ref)
	}

	// The pod is still there: an idle pass leaves the buffer at 0. Once it has gone, the next raises it.
	p.pods(fakekube.StageReady)
	p.pass(30 * time.Second)
	p.wantBuffer("the pod still holds the node", 0)
	if err := p.cluster.DeleteServingPods(ns, qwen); err != nil {
		t.Fatal(err)
	}
	p.cluster.ClearActions()
	p.pass(30 * time.Second)
	p.wantBuffer("the pod has gone", 1)
	if v := strings.Join(p.verbs("pods", true), ", "); v != "list" {
		t.Errorf("the idle pass's pods: %s, want one list by the model's label", v)
	}

	// At 1, an idle pass reads the buffer and nothing more.
	p.cluster.ClearActions()
	p.pass(30 * time.Second)
	p.wantBuffer("kept", 1)
	if v := strings.Join(p.verbs("capacitybuffers", true), ", "); v != "get "+qwen {
		t.Errorf("an idle pass with its buffer at 1: %s", v)
	}
	if v := p.verbs("pods", true); len(v) != 0 {
		t.Errorf("an idle pass with its buffer at 1 reads pods: %v", v)
	}
	p.checkRole()

	// Deleted by hand: the next idle pass applies it at 0, a later one raises it.
	if err := p.cluster.Tracker().Delete(kube.CapacityBuffers, ns, platform.BufferName(qwen)); err != nil {
		t.Fatal(err)
	}
	p.pass(30 * time.Second)
	p.wantBuffer("missing", 0)
	p.pass(30 * time.Second)
	p.wantBuffer("raised", 1)
}

// The wake's pass deletes the buffer once its status is written, before it raises the count.
func TestTheWakeDeletesTheBuffer(t *testing.T) {
	p := warmDraining(t)
	p.toIdle()
	p.pass(30 * time.Second)
	p.wantBuffer("asleep", 1)
	p.r.Requested(qwen)
	p.cluster.ClearActions()
	p.pass(time.Minute)
	p.wantBuffer("woken", -1)
	write, del, scale := p.actionIndex("update", "modelservices/status"), p.actionIndex("delete", "capacitybuffers"), p.actionIndex("patch", "deployments/scale")
	if write < 0 || del < write || scale < del {
		t.Errorf("the status write is action %d, the buffer's delete %d, the count %d: in that order", write, del, scale)
	}
	p.cluster.ClearActions()
	p.pass(5 * time.Second)
	if v := p.verbs("capacitybuffers", true); len(v) != 0 {
		t.Errorf("known gone: a later pass asks again, %v", v)
	}
	p.checkRole()
}

// A model that isn't Idle has no buffer: one this process doesn't know it lacks is deleted, once.
func TestABufferOfAModelThatIsntIdle(t *testing.T) {
	stray := func(p *poolHarness, owned bool) {
		b, err := render.WarmNodeBuffer(qwen, 1, modelOwner(p))
		if err != nil {
			t.Fatal(err)
		}
		if !owned {
			b.SetOwnerReferences(nil)
		}
		if err := p.cluster.Add(kube.CapacityBuffers, b); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("its own", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toReady(warmNode(0, 1, "10m"))
		stray(p, true) // left by a wake whose delete was lost with its process
		p.newOperator()
		p.cluster.ClearActions()
		p.pass(30 * time.Second)
		p.wantBuffer("a Ready model's first pass in a new process", -1)
		p.cluster.ClearActions()
		p.pass(30 * time.Second)
		if v := p.verbs("capacitybuffers", true); len(v) != 0 {
			t.Errorf("once per process: %v", v)
		}
	})
	t.Run("another's", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toReady(nil)
		stray(p, false)
		p.newOperator()
		p.pass(30 * time.Second)
		p.wantBuffer("not the model's", 1)
	})
	t.Run("a delete that fails", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toReady(warmNode(0, 1, "10m"))
		stray(p, true)
		p.newOperator()
		failing := true
		p.cluster.PrependReactor("delete", "capacitybuffers", func(k8stesting.Action) (bool, runtime.Object, error) {
			return failing, nil, errors.New("the API server timed out")
		})
		logs := captureLogs(t)
		p.advance(30 * time.Second)
		if _, err := p.r.Reconcile(context.Background(), qwen); err != nil {
			t.Errorf("a delete that failed is logged, and the pass goes on: %v", err)
		}
		if n := logs.count(`"WARN"`, operator.LogBufferFailed, qwen, "the API server timed out"); n != 1 {
			t.Errorf("LogBufferFailed logged %d times, want once", n)
		}
		failing = false
		p.pass(time.Second)
		p.wantBuffer("the next pass", -1)
	})
	t.Run("a model without a warm node asks once", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toServing(qwen, qwenSource, nil)
		for i := 0; i < 5; i++ {
			p.pass(5 * time.Second)
		}
		if v := strings.Join(p.verbs("capacitybuffers", true), ", "); strings.Count(v, "get") > 1 || strings.Contains(v, "patch") {
			t.Errorf("a model without a warm node: %s", v)
		}
	})
}

// An idle model without a warm node never touches a buffer.
func TestNoBufferWithoutAWarmNode(t *testing.T) {
	p := draining(t)
	p.toIdle()
	for i := 0; i < 3; i++ {
		p.pass(30 * time.Second)
	}
	p.wantBuffer("no warm node", -1)
	if v := p.verbs("capacitybuffers", false); len(v) != 0 {
		t.Errorf("%v", v)
	}
}

// A buffer GKE refuses is logged, and the pass goes on: the model is asleep all the same, its label on, and the next
// idle pass applies it.
func TestABufferRefused(t *testing.T) {
	p := warmDraining(t)
	p.toDrained()
	p.answers(3, poolAnswer)
	failing := true
	p.cluster.PrependReactor("patch", "capacitybuffers", func(k8stesting.Action) (bool, runtime.Object, error) {
		return failing, nil, errors.New(`admission webhook denied the request`)
	})
	logs := captureLogs(t)
	p.prober.result = poolAnswer
	p.advance(5 * time.Second)
	if _, err := p.r.Reconcile(context.Background(), qwen); err != nil {
		t.Errorf("a refused buffer is logged, not the pass's error: %v", err)
	}
	if st := p.status(qwen); st.Phase != v1alpha1.PhaseIdle {
		t.Errorf("the status comes first: %s", st.Phase)
	}
	if !p.label(qwen) {
		t.Error("the sleep's last pass left the label off")
	}
	if n := logs.count(`"WARN"`, operator.LogBufferFailed, qwen, "admission webhook denied the request"); n != 1 {
		t.Errorf("LogBufferFailed logged %d times, want once", n)
	}
	failing = false
	p.pass(30 * time.Second)
	p.wantBuffer("the next idle pass", 0)
}

// A cluster that doesn't serve CapacityBuffers refuses a warm node at step 4.
func TestAWarmNodeNeedsCapacityBuffers(t *testing.T) {
	p := newPoolHarness(t)
	delete(p.disco.served, kube.CapacityBuffers.GroupVersion().String())
	p.apply(qwen, qwenSource, warmNode(0, 1, ""))
	for i := 0; i < 3; i++ {
		p.reconcile(qwen)
	}
	st := p.status(qwen)
	if st.Phase != v1alpha1.PhaseFailed || st.Failure == nil || st.Failure.Kind != v1alpha1.FailureInvalid || st.Failure.Message != operator.MsgNoCapacityBuffer {
		t.Fatalf("a warm node without CapacityBuffers: %s, failure %+v", st.Phase, st.Failure)
	}
	if v := p.verbs("jobs", false); len(v) != 0 {
		t.Errorf("refused before the fetch: %v", v)
	}

	t.Run("served", func(t *testing.T) {
		p := newPoolHarness(t)
		p.apply(qwen, qwenSource, warmNode(0, 1, ""))
		for i := 0; i < 3; i++ {
			p.reconcile(qwen)
		}
		if st := p.status(qwen); st.Phase == v1alpha1.PhaseFailed {
			t.Errorf("refused on a cluster that serves them: %+v", st.Failure)
		}
		n := 0
		for _, gv := range p.disco.asked {
			if gv == kube.CapacityBuffers.GroupVersion().String() {
				n++
			}
		}
		p.pass(5 * time.Second)
		p.pass(5 * time.Second)
		m := 0
		for _, gv := range p.disco.asked {
			if gv == kube.CapacityBuffers.GroupVersion().String() {
				m++
			}
		}
		if n != 1 || m != 1 {
			t.Errorf("discovery was asked %d times, then %d: once per process", n, m)
		}
	})
	t.Run("discovery fails", func(t *testing.T) {
		p := newPoolHarness(t)
		p.disco.err = errors.New("the API server timed out")
		p.apply(qwen, qwenSource, warmNode(0, 1, ""))
		p.reconcile(qwen) // the attempt
		if _, err := p.r.Reconcile(context.Background(), qwen); err == nil {
			t.Error("a discovery that failed is the pass's error")
		}
		p.disco.err = nil
		p.reconcile(qwen)
		if st := p.status(qwen); st.Phase == v1alpha1.PhaseFailed {
			t.Errorf("asked again, and served: %+v", st.Failure)
		}
	})
	t.Run("no warm node, no question", func(t *testing.T) {
		p := newPoolHarness(t)
		delete(p.disco.served, kube.CapacityBuffers.GroupVersion().String())
		p.toReady(autoscaling(0, 1, ""))
		for _, gv := range p.disco.asked {
			if gv == kube.CapacityBuffers.GroupVersion().String() {
				t.Errorf("discovery asked for CapacityBuffers for a model without a warm node")
			}
		}
	})
}

// modelOwner is the ModelService as its children's controller.
func modelOwner(p *poolHarness) render.Owner {
	p.t.Helper()
	ms, err := p.r.Kube.Get(context.Background(), qwen)
	if err != nil {
		p.t.Fatal(err)
	}
	yes := true
	return render.Owner{APIVersion: v1alpha1.GroupVersion.String(), Kind: v1alpha1.Kind, Name: qwen, UID: ms.UID, Controller: &yes, BlockOwnerDeletion: &yes}
}

func equalJSON(t *testing.T, a, b any) bool {
	t.Helper()
	ua, ub := &unstructured.Unstructured{Object: map[string]any{"x": a}}, &unstructured.Unstructured{Object: map[string]any{"x": b}}
	ja, err := ua.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	jb, err := ub.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	return string(ja) == string(jb)
}

// A pod that has finished (evicted, or stopped by a spot node's shutdown) is listed until it is garbage-collected,
// but holds no node: an idle pass raises the buffer all the same (the T3 review).
func TestAFinishedPodHoldsNoNode(t *testing.T) {
	p := warmDraining(t)
	p.toIdle()
	p.wantBuffer("asleep", 0)
	if err := p.cluster.DeleteServingPods(ns, qwen); err != nil {
		t.Fatal(err)
	}
	evicted := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": qwen + "-evicted", "namespace": ns, "labels": map[string]any{platform.ModelLabel: qwen}},
		"status":   map[string]any{"phase": "Failed", "reason": "Evicted"}}}
	if err := p.cluster.Add(kube.Pods, evicted); err != nil {
		t.Fatal(err)
	}
	p.pass(30 * time.Second)
	p.wantBuffer("only an evicted pod left", 1)
}
