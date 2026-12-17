package kube_test

// Parked spine test (P05 T2) for T6: `git mv` it to pkg/kube/scale_test.go, unchanged.
// kube.Client.Scale sets a Deployment's count through its scale subresource (P05 D15).

import (
	"context"
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

func TestScaleThroughTheSubresource(t *testing.T) {
	cluster := fakekube.New()
	dep := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "qwen3-8b", "namespace": platform.Namespace},
		"spec": map[string]any{"replicas": int64(1), "template": map[string]any{
			"metadata": map[string]any{"labels": map[string]any{platform.ModelLabel: "qwen3-8b"}}}}}}
	if err := cluster.Add(kube.Deployments, dep); err != nil {
		t.Fatal(err)
	}
	c := &kube.Client{Dynamic: cluster}
	for _, n := range []int32{3, 0, 1} {
		if err := c.Scale(context.Background(), "qwen3-8b", n); err != nil {
			t.Fatalf("scale to %d: %v", n, err)
		}
		got, err := cluster.Get(kube.Deployments, platform.Namespace, "qwen3-8b")
		if err != nil {
			t.Fatal(err)
		}
		if r, _, _ := unstructured.NestedInt64(got.Object, "spec", "replicas"); r != int64(n) {
			t.Errorf("scale to %d: spec.replicas is %d", n, r)
		}
		if _, ok, _ := unstructured.NestedMap(got.Object, "spec", "template"); !ok {
			t.Errorf("scale to %d: the pod template is gone", n)
		}
	}
	for _, a := range cluster.Actions() {
		if a.GetVerb() != "get" && a.GetResource().Resource == "deployments" && a.GetSubresource() != "scale" {
			t.Errorf("Scale wrote the Deployment itself (%s), not its scale subresource", a.GetVerb())
		}
		if p, ok := a.(k8stesting.PatchAction); ok && string(p.GetPatch()) == "" {
			t.Errorf("an empty patch")
		}
	}

	if err := c.Scale(context.Background(), "no-such-model", 1); !errors.Is(err, kube.ErrNotFound) {
		t.Errorf("a missing Deployment: got %v, want ErrNotFound", err)
	}
}
