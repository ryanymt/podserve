package main

// Parked spine test (P02 T2) for T11: `git mv` it to cmd/podserve/status_test.go, unchanged.
// `podserve status NAME [-o text|json]` (docs/design/cli.md, AC4): the stored status for a stopped
// model, the live diagnosis (kube.Diagnose, D-025) otherwise. Records are seeded directly, so this
// doesn't depend on `deploy`. Helpers are prefixed p02s.

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
)

// p02sModel seeds a qwen3-8b record with phase and message, and its Deployment with replicas.
func p02sModel(t *testing.T, e *env, phase v1alpha1.Phase, message string, replicas int64) {
	t.Helper()
	one, yes := int32(1), true
	ms := &v1alpha1.ModelService{}
	ms.APIVersion, ms.Kind = "podserve.dev/v1alpha1", "ModelService"
	ms.Name, ms.Namespace = "qwen3-8b", "podserve"
	ms.Spec = v1alpha1.ModelServiceSpec{
		Model:           v1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-8B", Revision: "main"},
		ServedModelName: "Qwen/Qwen3-8B",
		Accelerator:     v1alpha1.AcceleratorSpec{Type: "auto", Spot: &yes},
		Engine:          v1alpha1.EngineSpec{GPUMemoryPercent: 90},
		Replicas:        &one,
	}
	kc := &kube.Client{Dynamic: e.cluster}
	ctx := context.Background()
	if _, err := kc.ApplyRecord(ctx, ms); err != nil {
		t.Fatal(err)
	}
	if err := kc.UpdateStatus(ctx, "qwen3-8b", v1alpha1.ModelServiceStatus{
		Phase:            phase,
		Message:          message,
		ResolvedRevision: "b968826d9c46dd6066d109eabc6255188de91218",
		Profile:          &v1alpha1.ProfileStatus{GPUType: "nvidia-l4", GPUCount: 1, MachineType: "g2-standard-8", TensorParallelSize: 1},
		Endpoint:         "http://qwen3-8b.podserve.svc:8000/v1",
	}); err != nil {
		t.Fatal(err)
	}
	dep := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "qwen3-8b", "namespace": "podserve"},
		"spec": map[string]any{"replicas": replicas,
			"template": map[string]any{"metadata": map[string]any{"labels": map[string]any{"podserve.dev/model": "qwen3-8b"}}}},
	}}
	if err := e.cluster.Add(kube.Deployments, dep); err != nil {
		t.Fatal(err)
	}
}

func TestStatusOfAnUnknownModel(t *testing.T) {
	e := newEnv(t, false)
	if code := e.run("status", "nope"); code != 4 || e.stderr.String() != "podserve: no model named nope\n" {
		t.Errorf("exit %d stderr %q", code, e.stderr.String())
	}
}
