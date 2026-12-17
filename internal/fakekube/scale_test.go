package fakekube

// What P05 T2 added to the fake: the API server's handling of spec.replicas, the scale subresource,
// pods at different stages, and the two autoscaling kinds.

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// deployment is one without spec.replicas, or with it when n isn't negative.
func deployment(name string, n int64) *unstructured.Unstructured {
	spec := map[string]any{"template": map[string]any{"metadata": map[string]any{"labels": map[string]any{"podserve.dev/model": name}}}}
	if n >= 0 {
		spec["replicas"] = n
	}
	return obj("apps/v1", "Deployment", name, spec)
}

func replicasOf(t *testing.T, c *Cluster, name string) int64 {
	t.Helper()
	dep, err := c.Get(depGVR, "podserve", name)
	if err != nil {
		t.Fatal(err)
	}
	n, found, _ := unstructured.NestedInt64(dep.Object, "spec", "replicas")
	if !found {
		t.Fatalf("%s has no spec.replicas", name)
	}
	return n
}

func podCount(t *testing.T, c *Cluster) int {
	t.Helper()
	pods, err := c.Resource(gvrPods).Namespace("podserve").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return len(pods.Items)
}

func scaleTo(t *testing.T, c *Cluster, name, patch string) *unstructured.Unstructured {
	t.Helper()
	out, err := c.Resource(depGVR).Namespace("podserve").Patch(context.Background(), name, types.MergePatchType,
		[]byte(patch), metav1.PatchOptions{}, "scale")
	if err != nil {
		t.Fatalf("scale %s: %v", patch, err)
	}
	return out
}

func TestReplicasDefaultToOneAndSurviveAnApplyWithoutThem(t *testing.T) {
	c := New()
	apply(t, c, depGVR, deployment("m", -1))
	if n := replicasOf(t, c, "m"); n != 1 {
		t.Errorf("created without replicas: %d, want the API server's default 1", n)
	}
	if _, err := c.Resource(depGVR).Namespace("podserve").Create(context.Background(), deployment("created", -1), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := replicasOf(t, c, "created"); n != 1 {
		t.Errorf("a plain create without replicas: %d, want 1", n)
	}

	if err := c.SetReplicas("podserve", "m", 3); err != nil { // an HPA
		t.Fatal(err)
	}
	before, _ := c.Get(depGVR, "podserve", "m")
	after := apply(t, c, depGVR, deployment("m", -1))
	if n := replicasOf(t, c, "m"); n != 3 || after.GetGeneration() != before.GetGeneration() {
		t.Errorf("an apply without replicas: count %d generation %d->%d; want 3 and no change", n, before.GetGeneration(), after.GetGeneration())
	}
	apply(t, c, depGVR, deployment("m", 2))
	if n := replicasOf(t, c, "m"); n != 2 {
		t.Errorf("an apply with replicas 2: %d", n)
	}
	// Another kind's spec.replicas gets no default.
	if u := apply(t, c, msGVR, obj("podserve.dev/v1alpha1", "ModelService", "m", map[string]any{})); u.Object["spec"].(map[string]any)["replicas"] != nil {
		t.Errorf("a ModelService got replicas: %v", u.Object["spec"])
	}
}

func TestScaleSubresource(t *testing.T) {
	c := New()
	apply(t, c, depGVR, deployment("m", -1))
	if err := c.SetServingPods("podserve", "m", StageReady); err != nil {
		t.Fatal(err)
	}
	before, _ := c.Get(depGVR, "podserve", "m")

	got := scaleTo(t, c, "m", `{"spec":{"replicas":2}}`)
	if n, _, _ := unstructured.NestedInt64(got.Object, "spec", "replicas"); got.GetKind() != "Scale" || n != 2 {
		t.Errorf("the patch answered %v, want a Scale at 2", got.Object)
	}
	after, _ := c.Get(depGVR, "podserve", "m")
	if replicasOf(t, c, "m") != 2 || after.GetGeneration() != before.GetGeneration()+1 || podCount(t, c) != 1 {
		t.Errorf("scale to 2: replicas %d generation %d->%d pods %d; want 2, +1, and the one pod kept",
			replicasOf(t, c, "m"), before.GetGeneration(), after.GetGeneration(), podCount(t, c))
	}
	if _, found, _ := unstructured.NestedMap(after.Object, "spec", "template"); !found {
		t.Error("scaling dropped the pod template")
	}

	scale, err := c.Resource(depGVR).Namespace("podserve").Get(context.Background(), "m", metav1.GetOptions{}, "scale")
	if err != nil {
		t.Fatal(err)
	}
	want, _, _ := unstructured.NestedInt64(scale.Object, "spec", "replicas")
	have, _, _ := unstructured.NestedInt64(scale.Object, "status", "replicas")
	if scale.GetKind() != "Scale" || want != 2 || have != 1 {
		t.Errorf("get scale: %v, want spec 2 and status 1", scale.Object)
	}

	// An update of the Scale, as the HPA writes it; 0 removes the pods.
	_ = unstructured.SetNestedField(scale.Object, int64(0), "spec", "replicas")
	if _, err := c.Resource(depGVR).Namespace("podserve").Update(context.Background(), scale, metav1.UpdateOptions{}, "scale"); err != nil {
		t.Fatal(err)
	}
	if replicasOf(t, c, "m") != 0 || podCount(t, c) != 0 {
		t.Errorf("scale to 0: replicas %d pods %d", replicasOf(t, c, "m"), podCount(t, c))
	}

	for _, bad := range []string{`{"spec":{"paused":true}}`, `{"spec":{}}`} {
		if _, err := c.Resource(depGVR).Namespace("podserve").Patch(context.Background(), "m", types.MergePatchType,
			[]byte(bad), metav1.PatchOptions{}, "scale"); err == nil {
			t.Errorf("scale accepted %s", bad)
		}
	}
	if _, err := c.Resource(depGVR).Namespace("podserve").Patch(context.Background(), "missing", types.MergePatchType,
		[]byte(`{"spec":{"replicas":1}}`), metav1.PatchOptions{}, "scale"); err == nil {
		t.Error("scaling a missing Deployment worked")
	}
}

func TestServingPodStages(t *testing.T) {
	c := New()
	apply(t, c, depGVR, deployment("m", 3))
	if err := c.SetServingPodStages("podserve", "m", StageReady, StageUnscheduled); err != nil {
		t.Fatal(err)
	}
	dep, _ := c.Get(depGVR, "podserve", "m")
	ready, _, _ := unstructured.NestedInt64(dep.Object, "status", "readyReplicas")
	have, _, _ := unstructured.NestedInt64(dep.Object, "status", "replicas")
	if podCount(t, c) != 2 || ready != 1 || have != 2 || replicasOf(t, c, "m") != 3 {
		t.Errorf("pods %d, status %v, spec %d; want 2 pods, 1 ready, of 3 asked", podCount(t, c), dep.Object["status"], replicasOf(t, c, "m"))
	}
	if err := c.SetServingPodStages("podserve", "m", StageReady); err != nil { // a scale-in
		t.Fatal(err)
	}
	if podCount(t, c) != 1 {
		t.Errorf("pods after a scale-in: %d, want 1", podCount(t, c))
	}
}

func TestAutoscalingKinds(t *testing.T) {
	c := New()
	owner := apply(t, c, msGVR, obj("podserve.dev/v1alpha1", "ModelService", "m", map[string]any{}))
	for gvr, kind := range map[schema.GroupVersionResource]string{
		{Group: "autoscaling", Version: "v2", Resource: "horizontalpodautoscalers"}:       "HorizontalPodAutoscaler",
		{Group: "autoscaling.gke.io", Version: "v1beta1", Resource: "autoscalingmetrics"}: "AutoscalingMetric",
	} {
		u := obj(gvr.GroupVersion().String(), kind, "m", map[string]any{})
		u.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "podserve.dev/v1alpha1", Kind: "ModelService", Name: "m", UID: owner.GetUID()}})
		apply(t, c, gvr, u)
		if _, err := c.Get(gvr, "podserve", "m"); err != nil {
			t.Errorf("%s: %v", kind, err)
		}
	}
	if err := c.Resource(msGVR).Namespace("podserve").Delete(context.Background(), "m", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if list, _ := c.Resource(schema.GroupVersionResource{Group: "autoscaling", Version: "v2", Resource: "horizontalpodautoscalers"}).
		Namespace("podserve").List(context.Background(), metav1.ListOptions{}); len(list.Items) != 0 {
		t.Error("the HPA outlived its ModelService")
	}
}
