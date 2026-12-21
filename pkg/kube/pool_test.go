package kube_test

// pool.go's reads and writes (spine, P06 T3; docs/design/operator.md "The label pool", "The warm node",
// "ModelCache"): one label on the operator's pod by merge patch, discovery's answer, the newest template's Ready
// pods, the pods a sleep drains, the warm node's buffer and the ModelCache's create and status writes.

import (
	"context"
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

func operatorPodObject(labels map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": "op", "namespace": ns, "labels": labels}}}
}

func TestThePoolLabel(t *testing.T) {
	ctx := context.Background()
	h := newHarness()
	if err := h.cluster.Add(kube.Pods, operatorPodObject(map[string]any{"app": "podserve-operator"})); err != nil {
		t.Fatal(err)
	}
	key := platform.PoolLabel("qwen3-8b")
	if err := h.client.PatchPodLabel(ctx, "op", key, true); err != nil {
		t.Fatal(err)
	}
	if err := h.client.PatchPodLabel(ctx, "op", key, true); err != nil {
		t.Errorf("a label already on: %v", err)
	}
	labels, err := h.client.PodLabels(ctx, "op")
	if err != nil || labels[key] != "true" || labels["app"] != "podserve-operator" {
		t.Errorf("after the patch: %v, %v", labels, err)
	}
	var patches []string
	for _, a := range h.cluster.Actions() {
		if p, ok := a.(k8stesting.PatchAction); ok && a.GetResource().Resource == "pods" {
			if p.GetPatchType() != types.MergePatchType {
				t.Errorf("a %s patch", p.GetPatchType())
			}
			patches = append(patches, string(p.GetPatch()))
		}
	}
	if want := `{"metadata":{"labels":{"pool.podserve.dev/qwen3-8b":"true"}}}`; len(patches) != 2 || patches[0] != want {
		t.Errorf("the patches: %v, want %s", patches, want)
	}
	if err := h.client.PatchPodLabel(ctx, "op", key, false); err != nil {
		t.Fatal(err)
	}
	if err := h.client.PatchPodLabel(ctx, "op", key, false); err != nil {
		t.Errorf("removing a label that isn't there: %v", err)
	}
	if labels, _ := h.client.PodLabels(ctx, "op"); len(labels) != 1 || labels["app"] != "podserve-operator" {
		t.Errorf("after the removal: %v", labels)
	}
	if err := h.client.PatchPodLabel(ctx, "gone", key, true); err == nil || !strings.Contains(err.Error(), "gone") {
		t.Errorf("a pod that isn't there: %v", err)
	}
	if _, err := h.client.PodLabels(ctx, "gone"); err == nil {
		t.Error("reading a pod that isn't there: want an error")
	}
}

type discovery struct {
	lists map[string]*metav1.APIResourceList
	err   error
}

func (d discovery) ServerResourcesForGroupVersion(gv string) (*metav1.APIResourceList, error) {
	if d.err != nil {
		return nil, d.err
	}
	if l, ok := d.lists[gv]; ok {
		return l, nil
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{Group: gv}, "")
}

func TestServes(t *testing.T) {
	served := discovery{lists: map[string]*metav1.APIResourceList{
		"autoscaling.x-k8s.io/v1beta1": {APIResources: []metav1.APIResource{{Name: "capacitybuffers"}, {Name: "capacitybuffers/status"}}},
		"podserve.dev/v1alpha1":        {APIResources: []metav1.APIResource{{Name: "modelservices"}}},
	}}
	for name, c := range map[string]struct {
		d    kube.Discovery
		gvr  schema.GroupVersionResource
		want bool
		err  bool
	}{
		"served":                          {served, kube.CapacityBuffers, true, false},
		"a group version without it":      {served, kube.ModelCaches, false, false},
		"a group version it doesn't know": {discovery{}, kube.CapacityBuffers, false, false},
		"no discovery":                    {nil, kube.CapacityBuffers, false, false},
		"discovery fails":                 {discovery{err: errors.New("timeout")}, kube.CapacityBuffers, false, true},
	} {
		got, err := (&kube.Client{Discovery: c.d}).Serves(c.gvr)
		if got != c.want || (err != nil) != c.err {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
}

func podAt(name, phase, ip string, ready, started bool, labels map[string]any) unstructured.Unstructured {
	status := map[string]any{"phase": phase}
	if ip != "" {
		status["podIP"] = ip
	}
	r := "False"
	if ready {
		r = "True"
	}
	status["conditions"] = []any{map[string]any{"type": "Ready", "status": r}}
	status["containerStatuses"] = []any{map[string]any{"name": "vllm", "started": started}}
	return unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": name, "namespace": ns, "labels": labels}, "status": status}}
}

func TestThePodsASleepAsks(t *testing.T) {
	pool := map[string]any{platform.PoolLabel("m"): "true"}
	deleting := podAt("deleting", "Running", "10.0.0.4", true, true, pool)
	now := metav1.Now()
	deleting.SetDeletionTimestamp(&now)
	s := kube.Serving{Pods: []unstructured.Unstructured{
		podAt("ready", "Running", "10.0.0.1", true, true, pool),
		podAt("drained", "Running", "10.0.0.2", false, true, pool),
		podAt("pending", "Pending", "", false, false, pool),
		podAt("v03", "Running", "10.0.0.3", true, true, map[string]any{"podserve.dev/model": "m"}),
		deleting,
		podAt("no-ip", "Running", "", true, true, pool),
	}}
	var names []string
	for _, p := range kube.RunningPods(s) {
		names = append(names, p.GetName())
	}
	if strings.Join(names, " ") != "ready drained v03" {
		t.Errorf("RunningPods: %v", names)
	}
	for _, c := range []struct {
		pod                    unstructured.Unstructured
		inPool, ready, started bool
	}{
		{s.Pods[0], true, true, true},
		{s.Pods[1], true, false, true},
		{s.Pods[2], true, false, false},
		{s.Pods[3], false, true, true},
		{podAt("no-status", "Pending", "", false, false, nil), false, false, false},
	} {
		if kube.InPool(c.pod, "m") != c.inPool || kube.PodReady(c.pod) != c.ready || kube.PodStarted(c.pod) != c.started {
			t.Errorf("%s: in the pool %v, Ready %v, started %v", c.pod.GetName(), kube.InPool(c.pod, "m"), kube.PodReady(c.pod), kube.PodStarted(c.pod))
		}
	}
	bare := unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"phase": "Running"}}}
	if kube.PodStarted(bare) {
		t.Error("a pod with no container status hasn't started")
	}
}

func TestTheWarmNodesReads(t *testing.T) {
	ctx := context.Background()
	h := newHarness()
	if b, err := h.client.CapacityBuffer(ctx, "m"); b != nil || err != nil {
		t.Errorf("no buffer: %v, %v", b, err)
	}
	buf := &unstructured.Unstructured{Object: map[string]any{"apiVersion": platform.CapacityBufferAPIVersion, "kind": platform.CapacityBufferKind,
		"metadata": map[string]any{"name": platform.BufferName("m"), "namespace": ns}, "spec": map[string]any{"replicas": int64(1)}}}
	if err := h.cluster.Add(kube.CapacityBuffers, buf); err != nil {
		t.Fatal(err)
	}
	if b, err := h.client.CapacityBuffer(ctx, "m"); err != nil || b == nil || b.GetName() != "m" {
		t.Errorf("the buffer: %v, %v", b, err)
	}
	for _, p := range []unstructured.Unstructured{
		podAt("m-1", "Running", "10.0.0.1", true, true, map[string]any{platform.ModelLabel: "m"}),
		podAt("other-1", "Running", "10.0.0.2", true, true, map[string]any{platform.ModelLabel: "other"}),
		podAt("m-evicted", "Failed", "", false, false, map[string]any{platform.ModelLabel: "m"}),
		podAt("m-done", "Succeeded", "", false, false, map[string]any{platform.ModelLabel: "m"}),
	} {
		if err := h.cluster.Add(kube.Pods, &p); err != nil {
			t.Fatal(err)
		}
	}
	pods, err := h.client.ModelPods(ctx, "m")
	if err != nil || len(pods) != 1 || pods[0].GetName() != "m-1" {
		t.Errorf("the model's pods that haven't finished: %v, %v", pods, err)
	}
}

func TestModelCacheWrites(t *testing.T) {
	ctx := context.Background()
	h := newHarness()
	name := platform.ModelCacheName("Qwen/Qwen3-8B", sha)
	if mc, err := h.client.GetModelCache(ctx, name); mc != nil || err != nil {
		t.Errorf("none yet: %v, %v", mc, err)
	}
	mc := &v1alpha1.ModelCache{}
	mc.Name, mc.Spec = name, v1alpha1.ModelCacheSpec{Repo: "Qwen/Qwen3-8B", Revision: sha}
	got, err := h.client.CreateModelCache(ctx, mc)
	if err != nil || got.Namespace != ns || got.Spec != mc.Spec {
		t.Fatalf("created: %+v, %v", got, err)
	}
	if _, err := h.client.CreateModelCache(ctx, mc); !apierrors.IsAlreadyExists(errors.Unwrap(err)) && !apierrors.IsAlreadyExists(err) {
		t.Errorf("created twice: %v", err)
	}
	got.Status.Weights = &v1alpha1.CachedWeights{State: v1alpha1.CachePresent, Bytes: 16400000000}
	if _, err := h.client.UpdateModelCacheStatus(ctx, got); err != nil {
		t.Fatal(err)
	}
	read, err := h.client.GetModelCache(ctx, name)
	if err != nil || read.Status.Weights == nil || read.Status.Weights.Bytes != 16400000000 {
		t.Errorf("read back: %+v, %v", read, err)
	}
	all, err := h.client.ListModelCaches(ctx)
	if err != nil || len(all) != 1 || all[0].Name != name {
		t.Errorf("listed: %v, %v", all, err)
	}
}
