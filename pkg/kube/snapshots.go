package kube

// snapshots.go is GKE's Pod snapshot objects as podserve reads and deletes them (v0.4, P06 D2, D9, K6,
// K38, K39; docs/design/operator.md "Pod snapshots"). Spine (T20): the reads, the deletes and what a
// PodSnapshot says of its save, as T1 recorded them (testdata/kube/snapshots/, recorded by the T1 spike's fixtures1.sh).

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/ryanymt/podserve/pkg/platform"
)

// v0.4 (P06 T20): GKE's Pod snapshot kinds. A PodSnapshotStorageConfig is cluster-scoped.
var (
	PodSnapshots              = schema.GroupVersionResource{Group: "podsnapshot.gke.io", Version: "v1", Resource: "podsnapshots"}
	PodSnapshotPolicies       = schema.GroupVersionResource{Group: "podsnapshot.gke.io", Version: "v1", Resource: "podsnapshotpolicies"}
	PodSnapshotStorageConfigs = schema.GroupVersionResource{Group: "podsnapshot.gke.io", Version: "v1", Resource: "podsnapshotstorageconfigs"}
)

// AnnotationOriginPod is the annotation GKE puts on a PodSnapshot: the name of the pod it saves.
const AnnotationOriginPod = "podsnapshot.gke.io/origin-pod"

// ListPodSnapshots reads the namespace's PodSnapshots of one model's policy (spec.policyName, the
// model's name: render.SnapshotPolicy), in the API server's order. GKE copies only the grouping label
// onto a PodSnapshot, so the policy's name is what ties one to its model. A cluster that doesn't serve
// the kind answers NotFound, which is no error here: it has none.
func (c *Client) ListPodSnapshots(ctx context.Context, policy string) ([]unstructured.Unstructured, error) {
	list, err := c.Dynamic.Resource(PodSnapshots).Namespace(platform.Namespace).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("listing PodSnapshots: %w", err)
	}
	var out []unstructured.Unstructured
	for _, u := range list.Items {
		if name, _, _ := unstructured.NestedString(u.Object, "spec", "policyName"); name == policy {
			out = append(out, u)
		}
	}
	return out, nil
}

// DeletePodSnapshot deletes one PodSnapshot by name. One already gone is no error. GKE's finalizer
// deletes its files, though not always (K38).
func (c *Client) DeletePodSnapshot(ctx context.Context, name string) error {
	err := c.Dynamic.Resource(PodSnapshots).Namespace(platform.Namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting PodSnapshot %s: %w", name, err)
	}
	return nil
}

// DeletePod deletes one pod by name: with its own grace period, or with force none at all (a pod a
// snapshot's give-up still finds ForceDeleteAfter after its first delete, K6). One already gone is no
// error. It never waits for the pod to be gone.
func (c *Client) DeletePod(ctx context.Context, name string, force bool) error {
	opts := metav1.DeleteOptions{}
	if force {
		zero := int64(0)
		opts.GracePeriodSeconds = &zero
	}
	err := c.Dynamic.Resource(Pods).Namespace(platform.Namespace).Delete(ctx, name, opts)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting pod %s: %w", name, err)
	}
	return nil
}

// SnapshotOrigin is the pod a PodSnapshot saves (its AnnotationOriginPod), "" without one.
func SnapshotOrigin(u *unstructured.Unstructured) string {
	return u.GetAnnotations()[AnnotationOriginPod]
}

// SnapshotSaving says a PodSnapshot's save hasn't ended: its Checkpoint condition is missing or has the
// reason AwaitingCheckpoint. GKE makes the object when the pod is created (T1), so this holds from then
// until the save succeeds or fails; with the pod's vllm container started and the pod not Ready, the pod
// is frozen (Diagnosis.Frozen).
func SnapshotSaving(u *unstructured.Unstructured) bool {
	c, ok := snapshotCondition(u, "Checkpoint")
	return !ok || c["reason"] == "AwaitingCheckpoint"
}

// SnapshotReady says a PodSnapshot can be restored from: Ready=True (AllSnapshotsAvailable), the save
// done and its files uploaded.
func SnapshotReady(u *unstructured.Unstructured) bool {
	c, ok := snapshotCondition(u, "Ready")
	return ok && c["status"] == "True"
}

// SnapshotFailed says a PodSnapshot's save failed: Checkpoint=False with the reason Failed. The message
// is the condition's, with whitespace collapsed and cut at MaxRefusedMessage characters. GKE keeps a
// failed object for ever (T1).
func SnapshotFailed(u *unstructured.Unstructured) (bool, string) {
	c, ok := snapshotCondition(u, "Checkpoint")
	if !ok || c["status"] != "False" || c["reason"] != "Failed" {
		return false, ""
	}
	msg, _ := c["message"].(string)
	return true, Cut(collapse(msg), MaxRefusedMessage)
}

// snapshotCondition is the PodSnapshot's condition of type kind.
func snapshotCondition(u *unstructured.Unstructured, kind string) (map[string]any, bool) {
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, v := range conds {
		if c, ok := v.(map[string]any); ok && c["type"] == kind {
			return c, true
		}
	}
	return nil, false
}

// Cut shortens s to at most n characters (runes), ending in "…" when it cut anything.
func Cut(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
