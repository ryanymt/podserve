package operator

// snapshotcheck.go is the check that a model can have the Pod snapshots it asks for (v0.4, P06 K35;
// docs/design/operator.md "Pod snapshots").

import (
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

// snapshotInvalid is the Invalid failure of a model that asks for Pod snapshots it can't have, checked in
// step 4 once the platform is read; nil when it asks for none or can have them:
//   - its spec sets spec.snapshots to true (v1alpha1.SnapshotsRequested) and the platform has no snapshot
//     bucket (plat.SnapshotBucket ""): MsgNoSnapshotBucket;
//   - it asks for them (v1alpha1.SnapshotsAsked with plat.Levers.PodSnapshots) and the cluster doesn't
//     serve PodSnapshotPolicies (r.serves(kube.PodSnapshotPolicies), once per process):
//     MsgNoPodSnapshots.
//
// A discovery that fails is the error, which is the pass's. The plan's refusal of a model on more than
// one GPU is step 5's (modelservice.SnapshotsRefusal), not this.
func (r *Reconciler) snapshotInvalid(def *v1alpha1.ModelService, plat platform.Platform) (*v1alpha1.Failure, error) {
	if v1alpha1.SnapshotsRequested(def) && plat.SnapshotBucket == "" {
		return &v1alpha1.Failure{Kind: v1alpha1.FailureInvalid, Message: MsgNoSnapshotBucket}, nil
	}
	if v1alpha1.SnapshotsAsked(def, plat.Levers.PodSnapshots) {
		served, err := r.serves(kube.PodSnapshotPolicies)
		if err != nil {
			return nil, err
		}
		if !served {
			return &v1alpha1.Failure{Kind: v1alpha1.FailureInvalid, Message: MsgNoPodSnapshots}, nil
		}
	}
	return nil, nil
}
