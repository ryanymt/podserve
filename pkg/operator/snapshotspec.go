package operator

// snapshotspec.go is the operator's contract for Pod snapshots (v0.4, P06 D2, D8, D9, K6, K34–K39;
// docs/design/operator.md "Pod snapshots"). Spine (T20): the limits, the words and the hooks' places.
// T11 makes the Invalid failures (snapshotcheck.go) and the plan's refusal
// (modelservice.SnapshotsRefusal), records a start's engine (start.go), and has kube.Diagnose find the
// frozen pods and the refused restores; T19 keeps the policy, gives a snapshot up and records it on the
// ModelCache (snapshot.go).

import "time"

// The limits of a snapshot's give-up (K6, K38).
const (
	// SnapshotLimit: a pod this process has seen frozen (kube.Diagnosis.Frozen) for this long, counted
	// from the first pass that found it so, is a stuck save. The L4's save took 34.5 s (T1 part B).
	SnapshotLimit = 10 * time.Minute
	// RestoreRefusedLimit: a refused restore (kube.Diagnosis.Refused) is given up this long after the
	// earlier of the pod's first Failed event (RefusedRestore.Since) and GKE's warning that it falls
	// back to a cold start (RefusedRestore.WarnedAt). The race T1 saw healed in 20–60 s, and whether a
	// race warns too wasn't recorded with one container, so the warning gets no shorter limit (the T20
	// review's M3).
	RestoreRefusedLimit = 2 * time.Minute
	// ForceDeleteAfter: while the snapshot is given up, a pod of the model still there this long after
	// its metadata.deletionTimestamp (the delete's time plus the pod's own grace period) is deleted again
	// with no grace period. It needs no memory, so an operator restart doesn't lose it (T1's deadlocked
	// restore needed a forced delete; the T20 review's m1).
	ForceDeleteAfter = 90 * time.Second
)

// The Invalid failures after the platform is read (K35; T11's snapshotInvalid). The plan's refusal of
// a model on more than one GPU is modelservice.SnapshotsRefusal, which deploy shares.
const (
	// MsgNoSnapshotBucket is the Invalid failure's message for a model whose spec sets spec.snapshots to
	// true on a platform with no snapshot bucket: a v0.3 ConfigMap. (platform.FromData already refuses
	// podSnapshots true without one.)
	MsgNoSnapshotBucket = "spec.snapshots: the platform has no snapshot bucket; run terraform apply and podserve init from v0.4"
	// MsgNoPodSnapshots is the Invalid failure's message for a model with snapshots on
	// (render.SnapshotsOn) on a cluster that doesn't serve PodSnapshotPolicies: GKE's Pod snapshot
	// feature is off.
	MsgNoPodSnapshots = "spec.snapshots: this cluster doesn't serve PodSnapshotPolicies (podsnapshot.gke.io/v1), which Pod snapshots need; turn the cluster's Pod snapshot feature on (terraform apply from v0.4)"
)

// What a give-up records as the ModelCache snapshot item's message (T19), each cut at
// kube.MaxRefusedMessage characters with kube.Cut.
const (
	// GaveUpRefused, with the pod and kube.RefusedRestore.Message.
	GaveUpRefused = "GKE refused the restore of pod %s: %s"
	// GaveUpStuck, with the pod and SnapshotLimit as Go prints a duration.
	GaveUpStuck = "the save of pod %s didn't end within %s"
	// GaveUpFailed, with kube.SnapshotFailed's message.
	GaveUpFailed = "the save failed: %s"
	// GaveUpStartEnded, with the pod: a start that ended (its deadline, or a failure) while the pod was
	// frozen for its snapshot.
	GaveUpStartEnded = "the start ended while pod %s was saving its snapshot"
)

// The give-up's logs (T19), at WARN, each with the model and the cache key.
const (
	// LogSnapshotGaveUp is logged once per give-up, with the reason (one of the GaveUp messages).
	LogSnapshotGaveUp = "the model's Pod snapshot is given up for its cache key; its pods start cold until a new key or a new attempt"
	// LogSnapshotStepFailed is logged at WARN, with the model and the error, when a read of the model's
	// PodSnapshots, a step of a give-up (a delete, the record) or the snapshot item's write fails: the next
	// pass tries again. A snapshot error never ends a pass.
	LogSnapshotStepFailed = "the model's Pod snapshots couldn't be kept; the next pass tries again"
)
