package kube_test

// v0.2 additions to pkg/kube (P03 T10): the operator's one-shot fetch read, annotations by merge
// patch, the Gateway's address, Install's extra objects, and Delete waiting for the endpoint
// picker's pods.

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/config/crd"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

func TestFetchJobState(t *testing.T) {
	ctx := context.Background()
	h := newHarness()
	job := fetchJob("Qwen/Qwen3-8B", sha)

	st, err := h.client.FetchJobState(ctx, job.Name)
	if err != nil || st.Exists {
		t.Fatalf("no job: want Exists false, got %+v, %v", st, err)
	}
	if err := h.client.CreateFetchJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	_ = h.cluster.RunJob(ns, job.Name)
	if st, _ = h.client.FetchJobState(ctx, job.Name); !st.Exists || st.Phase != kube.JobRunning {
		t.Errorf("running job: got %+v", st)
	}
	_ = h.cluster.CompleteJobWithMessage(ns, job.Name, `{"event":"cached"}`)
	if st, _ = h.client.FetchJobState(ctx, job.Name); st.Phase != kube.JobComplete || st.Outcome != kube.FetchCached {
		t.Errorf("cached job: got %+v", st)
	}
	if len(actions(h, "create", "jobs")) > 1 || len(actions(h, "delete", "jobs")) != 0 {
		t.Errorf("FetchJobState must only read")
	}

	other := fetchJob("Qwen/Qwen3-1.7B", sha)
	_ = h.client.CreateFetchJob(ctx, other)
	_ = h.cluster.CompleteJob(ns, other.Name)
	if st, _ = h.client.FetchJobState(ctx, other.Name); st.Phase != kube.JobComplete || st.Outcome != kube.FetchCopied {
		t.Errorf("complete job without a message: want copied, got %+v", st)
	}

	failed := fetchJob("org/gated", sha)
	_ = h.client.CreateFetchJob(ctx, failed)
	_ = h.cluster.FailJob(ns, failed.Name, `{"event":"error","code":"GATED_NO_TOKEN"}`)
	if st, _ = h.client.FetchJobState(ctx, failed.Name); st.Phase != kube.JobFailed || st.Code != "GATED_NO_TOKEN" {
		t.Errorf("failed job: got %+v", st)
	}
	if err := h.client.DeleteFetchJob(ctx, failed.Name); err != nil {
		t.Fatal(err)
	}
	if err := h.client.DeleteFetchJob(ctx, failed.Name); err != nil {
		t.Errorf("deleting a job that is gone: want nil, got %v", err)
	}
	if st, _ = h.client.FetchJobState(ctx, failed.Name); st.Exists {
		t.Errorf("deleted job still there: %+v", st)
	}
}

func TestPatchAnnotations(t *testing.T) {
	ctx := context.Background()
	h := newHarness()
	ms := modelService("m", "hf://Qwen/Qwen3-8B")
	ms.Annotations = map[string]string{"keep": "me"}
	if _, err := h.client.ApplyRecord(ctx, ms); err != nil {
		t.Fatal(err)
	}
	if err := h.client.PatchAnnotations(ctx, "m", map[string]string{v1alpha1.AnnotationStartTimeout: "45m0s"}); err != nil {
		t.Fatal(err)
	}
	got, err := h.client.Get(ctx, "m")
	if err != nil {
		t.Fatal(err)
	}
	if got.Annotations["keep"] != "me" || got.Annotations[v1alpha1.AnnotationStartTimeout] != "45m0s" {
		t.Errorf("annotations: got %v", got.Annotations)
	}
	if err := h.client.PatchAnnotations(ctx, "nope", map[string]string{"a": "b"}); !errors.Is(err, kube.ErrNotFound) {
		t.Errorf("unknown model: want ErrNotFound, got %v", err)
	}
}

func TestGatewayAddress(t *testing.T) {
	ctx := context.Background()
	h := newHarness()
	if a, err := h.client.GatewayAddress(ctx); a != "" || err != nil {
		t.Errorf("no gateway: want \"\", got %q, %v", a, err)
	}
	_ = h.cluster.SetGatewayAddress(ns, platform.GatewayName, "")
	if a, err := h.client.GatewayAddress(ctx); a != "" || err != nil {
		t.Errorf("gateway without an address: want \"\", got %q, %v", a, err)
	}
	_ = h.cluster.SetGatewayAddress(ns, platform.GatewayName, "10.10.0.5")
	if a, err := h.client.GatewayAddress(ctx); a != "10.10.0.5" || err != nil {
		t.Errorf("gateway address: want 10.10.0.5, got %q, %v", a, err)
	}
}

func TestInstallAppliesExtraObjects(t *testing.T) {
	ctx := context.Background()
	h := newHarness()
	gw := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1", "kind": "Gateway",
		"metadata": map[string]any{"name": platform.GatewayName, "namespace": ns},
		"spec":     map[string]any{"gatewayClassName": platform.GatewayClass},
	}}
	role := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role",
		"metadata": map[string]any{"name": platform.OperatorName, "namespace": ns},
	}}
	if err := h.client.Install(ctx, crd.ModelServicesYAML, map[string]string{"project": "p"}, gw, role); err != nil {
		t.Fatal(err)
	}
	if _, err := h.cluster.Get(kube.Gateways, ns, platform.GatewayName); err != nil {
		t.Errorf("gateway not applied: %v", err)
	}
	if _, err := h.cluster.Get(kube.Roles, ns, platform.OperatorName); err != nil {
		t.Errorf("role not applied: %v", err)
	}
	bad := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{"name": "x", "namespace": ns}}}
	if err := h.client.Install(ctx, crd.ModelServicesYAML, nil, bad); err == nil {
		t.Errorf("a kind podserve doesn't install: want an error")
	}
}

func TestDeleteWaitsForTheEndpointPickersPods(t *testing.T) {
	ctx := context.Background()
	h := newHarness()
	if _, err := h.client.ApplyRecord(ctx, modelService("m", "hf://Qwen/Qwen3-8B")); err != nil {
		t.Fatal(err)
	}
	// A picker pod nothing deletes: Delete must keep waiting for it, and time out.
	pod := &corev1.Pod{}
	pod.APIVersion, pod.Kind = "v1", "Pod"
	pod.Name, pod.Namespace = "m-epp-1", ns
	pod.Labels = map[string]string{platform.EndpointPickerLabel: "m"}
	pod.CreationTimestamp = metav1.Now()
	if err := h.cluster.Add(kube.Pods, pod); err != nil {
		t.Fatal(err)
	}
	var te *kube.TimeoutError
	if err := h.client.Delete(ctx, "m"); !errors.As(err, &te) {
		t.Fatalf("picker pod left: want a TimeoutError, got %v", err)
	}
}
