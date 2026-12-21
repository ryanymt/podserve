package render_test

// Parked spine test (P06 T2) for T6: `git mv` it to pkg/render/buffer_test.go, unchanged. The warm node's
// CapacityBuffer (docs/design/platform.md "The warm node"; P06 D6, K13), and the operator's Deployment
// with no zone (platform.md "The operator's install").

import (
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/render"
)

const bufferGolden = `apiVersion: autoscaling.x-k8s.io/v1beta1
kind: CapacityBuffer
metadata:
  labels:
    app.kubernetes.io/managed-by: podserve
    podserve.dev/model: qwen3-8b
  name: qwen3-8b
  namespace: podserve
  ownerReferences:
  - apiVersion: podserve.dev/v1alpha1
    blockOwnerDeletion: true
    controller: true
    kind: ModelService
    name: qwen3-8b
    uid: 11111111-2222-3333-4444-555555555555
spec:
  provisioningStrategy: buffer.x-k8s.io/active-capacity
  replicas: REPLICAS
  scalableRef:
    apiGroup: apps
    kind: Deployment
    name: qwen3-8b
`

func TestWarmNodeBuffer(t *testing.T) {
	c := cases()[0]
	for _, replicas := range []int32{0, 1} {
		got, err := render.WarmNodeBuffer("qwen3-8b", replicas, c.owner)
		if err != nil {
			t.Fatal(err)
		}
		var want map[string]any
		text := map[int32]string{0: "0", 1: "1"}[replicas]
		if err := yaml.Unmarshal([]byte(strings.ReplaceAll(bufferGolden, "REPLICAS", text)), &want); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(prune(toGeneric(t, got)), prune(want)) {
			g, _ := yaml.Marshal(got.Object)
			t.Errorf("replicas %d: the buffer differs\n--- got:\n%s\n--- want:\n%s", replicas, g, bufferGolden)
		}
		// unstructured.DeepCopy panics on values that aren't JSON-shaped.
		_ = got.DeepCopy()
	}
	for _, bad := range []int32{-1, 2} {
		if _, err := render.WarmNodeBuffer("qwen3-8b", bad, c.owner); err == nil {
			t.Errorf("replicas %d: want an error", bad)
		}
	}
	ref := render.WarmNodeBufferRef("qwen3-8b")
	want := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "autoscaling.x-k8s.io/v1beta1", "kind": "CapacityBuffer",
		"metadata": map[string]any{"name": "qwen3-8b", "namespace": "podserve"},
	}}
	if !reflect.DeepEqual(ref, want) {
		t.Errorf("WarmNodeBufferRef = %v, want %v", ref.Object, want.Object)
	}
}

// With no zone, the operator's Deployment prefers none; the rest is as the golden has it.
func TestInstallWithoutAZone(t *testing.T) {
	objs, err := render.Install("us-central1-docker.pkg.dev/my-project/podserve/operator@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", operator.Rules, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objs {
		if o.GetKind() != "Deployment" || o.GetName() != "podserve-operator" {
			continue
		}
		if _, found, _ := unstructured.NestedFieldNoCopy(o.Object, "spec", "template", "spec", "affinity"); found {
			t.Error("no zone: want no affinity")
		}
		ann, _, _ := unstructured.NestedStringMap(o.Object, "spec", "template", "metadata", "annotations")
		if ann["cluster-autoscaler.kubernetes.io/safe-to-evict"] != "false" {
			t.Errorf("annotations %v: want safe-to-evict false", ann)
		}
		return
	}
	t.Fatal("no operator Deployment")
}
