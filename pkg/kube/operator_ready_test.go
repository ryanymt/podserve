package kube_test

// Parked spine test (P03, after T19 window B) for T17c: `git mv` it to
// pkg/kube/operator_ready_test.go, unchanged. It pins the read `podserve init` waits on
// (docs/design/cli.md, "Waits for the operator"):
//
//	// OperatorReady reports whether the operator's Deployment (podserve/podserve-operator) runs a
//	// Ready pod of its current template: status.observedGeneration >= metadata.generation, and
//	// status.updatedReplicas and status.readyReplicas both >= 1. A missing Deployment is not ready
//	// (false, nil); any other read error is returned.
//	func (c *Client) OperatorReady(ctx context.Context) (bool, error)

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

func operatorDeployment(generation int64, status map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": platform.OperatorName, "namespace": platform.Namespace, "generation": generation},
		"spec":     map[string]any{"replicas": int64(1), "strategy": map[string]any{"type": "Recreate"}},
	}}
	if status != nil {
		u.Object["status"] = status
	}
	return u
}

func TestOperatorReady(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		dep  *unstructured.Unstructured // nil: no Deployment
		want bool
	}{
		{"no Deployment yet", nil, false},
		{"no status yet", operatorDeployment(1, nil), false},
		{"pod pending: no ready replica", operatorDeployment(1, map[string]any{
			"observedGeneration": int64(1), "replicas": int64(1), "updatedReplicas": int64(1)}), false},
		{"ready", operatorDeployment(1, map[string]any{
			"observedGeneration": int64(1), "replicas": int64(1), "updatedReplicas": int64(1), "readyReplicas": int64(1)}), true},
		{"a new template not yet observed: the old pod's readiness doesn't count", operatorDeployment(2, map[string]any{
			"observedGeneration": int64(1), "replicas": int64(1), "updatedReplicas": int64(1), "readyReplicas": int64(1)}), false},
		{"a new template observed, its pod not ready yet", operatorDeployment(2, map[string]any{
			"observedGeneration": int64(2), "replicas": int64(1), "updatedReplicas": int64(1)}), false},
		{"a new template observed and ready", operatorDeployment(2, map[string]any{
			"observedGeneration": int64(2), "replicas": int64(1), "updatedReplicas": int64(1), "readyReplicas": int64(1)}), true},
		{"ready replicas but none updated", operatorDeployment(2, map[string]any{
			"observedGeneration": int64(2), "replicas": int64(1), "readyReplicas": int64(1)}), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness()
			if c.dep != nil {
				if err := h.cluster.Add(kube.Deployments, c.dep); err != nil {
					t.Fatal(err)
				}
			}
			got, err := h.client.OperatorReady(ctx)
			if err != nil || got != c.want {
				t.Errorf("OperatorReady: got %v, %v; want %v, nil", got, err, c.want)
			}
		})
	}
}
