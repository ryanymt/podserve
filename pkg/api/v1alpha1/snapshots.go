package v1alpha1

// SnapshotsAsked says whether a model asks for Pod snapshots (v0.4, P06 D8, K35): spec.snapshots when
// set, otherwise the platform's default (platform.Levers.PodSnapshots, off unless Terraform's
// pod_snapshots is true). It doesn't look at the GPUs: render.SnapshotsOn adds that only a model on one
// GPU has them, so the platform's default never applies to a model planned at tensor parallelism above 1.
func SnapshotsAsked(ms *ModelService, platformDefault bool) bool {
	if ms.Spec.Snapshots != nil {
		return *ms.Spec.Snapshots
	}
	return platformDefault
}

// SnapshotsRequested says whether the spec itself sets spec.snapshots to true. The operator refuses such
// a model when its plan has tensor parallelism above 1 (K35), where the platform's default only doesn't
// apply.
func SnapshotsRequested(ms *ModelService) bool { return ms.Spec.Snapshots != nil && *ms.Spec.Snapshots }
