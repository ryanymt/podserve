package render

// snapshotpolicy.go is the spine's part of Pod snapshots in render (v0.4, P06 D2, D8, K35, K38; T20):
// which models have them, and their PodSnapshotPolicy. T21 renders the pod's side (gVisor, Guaranteed,
// the launcher's --snapshot, the group label) in render.go, against the goldens. Written in the spine
// because T19's operator and T21's render both use it.

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/profile"
)

// SnapshotsOn says whether the model's pods have Pod snapshots (docs/design/platform.md "Pod
// snapshots"): the spec asks for them, or leaves it to the platform's default and that is on
// (v1alpha1.SnapshotsAsked), the plan puts the model on one GPU, since GKE can't snapshot more,
// from v0.5 the kind is text (an empty Kind is text), and from v0.6 the model has no spec.lora —
// never the two together, whatever the spec or the platform says ("A LoRA base's pod").
func SnapshotsOn(in Input) bool {
	if in.Service == nil || in.Service.Spec.LoRA != nil || in.Profile.TensorParallelSize > 1 || in.Profile.GPUCount > 1 {
		return false
	}
	switch in.Profile.Kind {
	case "", profile.KindText:
	default:
		return false
	}
	return v1alpha1.SnapshotsAsked(in.Service, in.Platform.Levers.PodSnapshots)
}

// SnapshotPolicy renders the model's PodSnapshotPolicy, named as the model, owned by owner and labelled
// with the managed-by and model labels; nil, with no error, when the model's snapshots are off. It
// selects the model's pods, names the storage config `podserve init` applies, has the workload's own
// trigger (the launcher's write to /proc/gvisor/checkpoint) with the pod resumed after its save, and
// keeps one snapshot per group, the group being the pod label platform.SnapshotGroupLabel (K38).
func SnapshotPolicy(in Input, owner Owner) (*unstructured.Unstructured, error) {
	if !SnapshotsOn(in) {
		return nil, nil
	}
	name := in.Service.Name
	refs, err := ownerRefs(owner)
	if err != nil {
		return nil, fmt.Errorf("render: PodSnapshotPolicy %s: %w", name, err)
	}
	return newObject(platform.PodSnapshotAPIVersion, platform.PodSnapshotPolicyKind, metadata(name, modelLabels(name), refs), map[string]any{
		"spec": map[string]any{
			"storageConfigName": platform.SnapshotStorageConfig,
			"selector": map[string]any{
				"matchLabels": map[string]any{platform.ModelLabel: name},
			},
			"triggerConfig": map[string]any{
				"type":           "workload",
				"postCheckpoint": "resume",
			},
			"snapshotGroupingRules": map[string]any{
				"groupByLabelValue": map[string]any{
					"labels": []any{platform.SnapshotGroupLabel},
					"groupRetentionPolicy": map[string]any{
						"maxSnapshotCountPerGroup": int64(1),
					},
				},
			},
		},
	}), nil
}

// SnapshotPolicyRef names the model's PodSnapshotPolicy for a delete, as WarmNodeBufferRef names its
// buffer: apiVersion, kind, name and namespace only, from the model's name alone.
func SnapshotPolicyRef(name string) *unstructured.Unstructured {
	return gatewayRef(platform.PodSnapshotAPIVersion, platform.PodSnapshotPolicyKind, name)
}

// SnapshotStorageConfig renders the cluster's PodSnapshotStorageConfig, platform.SnapshotStorageConfig,
// that `podserve init` applies for the platform's snapshot bucket (docs/design/platform.md, "init and
// the snapshot bucket"; K35): cluster-scoped, so with no namespace, labelled managed-by podserve, and
// GKE's own identity (federatedP4SA) writing to the bucket, so model pods get no right on it.
func SnapshotStorageConfig(bucket string) *unstructured.Unstructured {
	return newObject(platform.PodSnapshotAPIVersion, platform.PodSnapshotStorageConfigKind, map[string]any{
		"name":   platform.SnapshotStorageConfig,
		"labels": map[string]any{platform.ManagedByLabel: platform.ManagedByValue},
	}, map[string]any{
		"spec": map[string]any{
			"snapshotStorageConfig": map[string]any{
				"gcs": map[string]any{"bucket": bucket, "tokenSource": "federatedP4SA"},
			},
		},
	})
}
