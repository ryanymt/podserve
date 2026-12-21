package operator_test

// Parked spine test (P06 T20) for T19: `git mv` it to pkg/operator/snapshot_test.go, unchanged. A model's
// Pod snapshots as the operator keeps them (docs/design/operator.md "Pod snapshots"; P06 D2, D9, K6, K35,
// K38, K39): its PodSnapshotPolicy, the give-up of a snapshot that can't serve, and the ModelCache's
// snapshot item. It needs T11's Diagnose (the frozen pods and the refused restores) and snapshotcheck_test.go's
// helpers (snapshotPlatform, snapshots, yes).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

// snapHarness is a v0.4 operator with a snapshot bucket, and Qwen3-8B with spec.snapshots true up to its
// children: the fetch done, the policy and the Deployment applied, no pod yet.
func snapHarness(t *testing.T, mutate func(*v1alpha1.ModelService)) *poolHarness {
	t.Helper()
	p := newPoolHarness(t)
	p.snapshotPlatform(snapshotBucket, false)
	p.toServing(qwen, qwenSource, func(ms *v1alpha1.ModelService) {
		ms.Spec.Snapshots = yes()
		if mutate != nil {
			mutate(ms)
		}
	})
	p.reconcile(qwen) // the fetch done, the children applied
	p.checkRole()
	return p
}

// policy is the model's PodSnapshotPolicy, nil when there is none.
func (h *harness) policy() *unstructured.Unstructured {
	h.t.Helper()
	u, err := h.cluster.Get(kube.PodSnapshotPolicies, ns, qwen)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return u
}

// group is the model's snapshot group for the cache key the status has now.
func (h *harness) group() string {
	h.t.Helper()
	key := h.status(qwen).CacheKey
	if key == "" {
		h.t.Fatal("no status.cacheKey")
	}
	return platform.SnapshotGroup(qwen, key)
}

// addSnapshot adds a PodSnapshot of the model's policy, as GKE makes one: of the group, for origin, with its
// Checkpoint and Ready conditions as state says ("saving", "ready" or "failed").
func (h *harness) addSnapshot(name, group, origin, state string) {
	h.t.Helper()
	cond := func(kind, status, reason, msg string) map[string]any {
		return map[string]any{"type": kind, "status": status, "reason": reason, "message": msg,
			"lastTransitionTime": h.clock.now.UTC().Format(time.RFC3339)}
	}
	var conds []any
	switch state {
	case "saving":
		conds = []any{cond("Checkpoint", "True", "AwaitingCheckpoint", "awaiting checkpoint"),
			cond("Ready", "False", "AwaitingCheckpoint", "awaiting checkpoint")}
	case "ready":
		conds = []any{cond("Checkpoint", "True", "Succeeded", "checkpoint succeeded"),
			cond("Ready", "True", "AllSnapshotsAvailable", "all snapshots available")}
	case "failed":
		conds = []any{cond("Checkpoint", "False", "Failed", "failed to upload the checkpoint:\n  storage   refused"),
			cond("Ready", "False", "AwaitingCheckpoint", "awaiting checkpoint")}
	default:
		h.t.Fatalf("state %q", state)
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": platform.PodSnapshotAPIVersion, "kind": platform.PodSnapshotKind,
		"metadata": map[string]any{"name": name, "namespace": ns,
			"labels":      map[string]any{platform.SnapshotGroupLabel: group},
			"annotations": map[string]any{kube.AnnotationOriginPod: origin},
			"finalizers":  []any{"podsnapshot.gke.io/podsnapshot-finalizer"}},
		"spec":   map[string]any{"policyName": qwen},
		"status": map[string]any{"conditions": conds},
	}}
	_ = h.cluster.Tracker().Delete(kube.PodSnapshots, ns, name)
	if err := h.cluster.Add(kube.PodSnapshots, u); err != nil {
		h.t.Fatal(err)
	}
	h.cluster.ClearActions()
}

func (h *harness) hasSnapshot(name string) bool {
	h.t.Helper()
	_, err := h.cluster.Get(kube.PodSnapshots, ns, name)
	if err != nil && !apierrors.IsNotFound(err) {
		h.t.Fatal(err)
	}
	return err == nil
}

// snapshotItem is the ModelCache entry's snapshot item for the status's cache key: nil without a
// ModelCache, an entry or an item.
func (h *harness) snapshotItem() *v1alpha1.CachedItem {
	h.t.Helper()
	mc := h.modelCache()
	if mc == nil {
		return nil
	}
	key := h.status(qwen).CacheKey
	for _, e := range mc.Status.Entries {
		if e.Key == key {
			return e.Snapshot
		}
	}
	return nil
}

// refusePod makes pod i's restore refused as T1 recorded one: vllm waiting with RunContainerError after
// three runs that ended StartError (128), with a Failed event at failedAt and, unless warnedAt is zero,
// GKE's GKEPodSnapshotting warning at warnedAt.
func (h *harness) refusePod(i int, failedAt, warnedAt time.Time) string {
	h.t.Helper()
	s, err := h.r.Kube.Serving(context.Background(), qwen)
	if err != nil || len(s.Pods) <= i {
		h.t.Fatalf("no pod %d: %v", i, err)
	}
	pod := s.Pods[i].DeepCopy()
	if err := unstructured.SetNestedSlice(pod.Object, []any{map[string]any{"name": "vllm", "ready": false, "started": false,
		"restartCount": int64(3),
		"state":        map[string]any{"waiting": map[string]any{"reason": "RunContainerError"}},
		"lastState": map[string]any{"terminated": map[string]any{"reason": kube.TerminationStartError, "exitCode": int64(128),
			"message": "OCI runtime restore failed"}},
	}}, "status", "containerStatuses"); err != nil {
		h.t.Fatal(err)
	}
	if err := unstructured.SetNestedSlice(pod.Object, []any{
		map[string]any{"type": "PodScheduled", "status": "True"}, map[string]any{"type": "Ready", "status": "False"},
	}, "status", "conditions"); err != nil {
		h.t.Fatal(err)
	}
	if err := h.cluster.Tracker().Update(kube.Pods, pod, ns); err != nil {
		h.t.Fatal(err)
	}
	add := func(reason, typ, msg string, at time.Time) {
		name := pod.GetName() + "." + strings.ToLower(reason)
		_ = h.cluster.Tracker().Delete(kube.Events, ns, name)
		if err := h.cluster.Add(kube.Events, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Event", "metadata": map[string]any{"name": name, "namespace": ns},
			"involvedObject": map[string]any{"kind": "Pod", "namespace": ns, "name": pod.GetName()},
			"reason":         reason, "type": typ, "message": msg, "count": int64(1),
			"firstTimestamp": at.UTC().Format(time.RFC3339), "lastTimestamp": at.UTC().Format(time.RFC3339),
		}}); err != nil {
			h.t.Fatal(err)
		}
	}
	add("Failed", "Warning", `Error: failed to start containerd task "vllm": OCI runtime restore failed`, failedAt)
	if !warnedAt.IsZero() {
		add(kube.EventPodSnapshotting, "Warning", "falling back to a cold start of pod: the storage backend may not be available", warnedAt)
	}
	h.cluster.ClearActions()
	return pod.GetName()
}

// snapDeletes are the deletes of one resource since the last ClearActions, as "NAME" or "NAME grace=0".
func (h *harness) snapDeletes(resource string) []string {
	h.t.Helper()
	var out []string
	for _, a := range h.cluster.Actions() {
		d, ok := a.(k8stesting.DeleteAction)
		if !ok || a.GetResource().Resource != resource {
			continue
		}
		s := d.GetName()
		if g := d.GetDeleteOptions().GracePeriodSeconds; g != nil {
			s += fmt.Sprintf(" grace=%d", *g)
		}
		out = append(out, s)
	}
	return out
}

// keepPods makes the fake keep a pod deleted with a grace period, as a pod that takes its time to go: it gets
// its deletionTimestamp as the API server sets it, the delete's time plus its grace period (the delete's, else
// the pod's own, else 30 s). A delete with no grace period removes it.
func (h *harness) keepPods() {
	h.cluster.PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		d := a.(k8stesting.DeleteAction)
		g := d.GetDeleteOptions().GracePeriodSeconds
		if g != nil && *g == 0 {
			return false, nil, nil
		}
		pod, err := h.cluster.Get(kube.Pods, ns, d.GetName())
		if err != nil {
			return true, nil, err
		}
		if pod.GetDeletionTimestamp() != nil {
			return true, nil, nil
		}
		grace := int64(30)
		if g != nil {
			grace = *g
		} else if v, ok, _ := unstructured.NestedInt64(pod.Object, "spec", "terminationGracePeriodSeconds"); ok {
			grace = v
		}
		dt := metav1.NewTime(h.clock.now.Add(time.Duration(grace) * time.Second))
		pod.SetDeletionTimestamp(&dt)
		pod.SetDeletionGracePeriodSeconds(&grace)
		return true, nil, h.cluster.Tracker().Update(kube.Pods, pod, ns)
	})
}

// newOperatorKeepingTheHub is newOperator with a Hub that answers, for a restart that plans again.
func (h *harness) newOperatorKeepingTheHub() {
	hubs := h.r.Hubs
	h.newOperator()
	h.r.Hubs = hubs
}

// deletionTimestamp is the pod's, which keepPods set.
func (h *harness) deletionTimestamp(name string) time.Time {
	h.t.Helper()
	u, err := h.cluster.Get(kube.Pods, ns, name)
	if err != nil {
		h.t.Fatal(err)
	}
	if u.GetDeletionTimestamp() == nil {
		h.t.Fatalf("pod %s has no deletionTimestamp", name)
	}
	return u.GetDeletionTimestamp().Time
}

// setPlatformKey sets one key of the platform ConfigMap, as `podserve init` does after a lever's change.
func (h *harness) setPlatformKey(key, value string) {
	h.t.Helper()
	cm, err := h.cluster.Get(kube.ConfigMaps, ns, platform.ConfigMapName)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := unstructured.SetNestedField(cm.Object, value, "data", key); err != nil {
		h.t.Fatal(err)
	}
	if err := h.cluster.Tracker().Update(kube.ConfigMaps, cm, ns); err != nil {
		h.t.Fatal(err)
	}
	h.cluster.ClearActions()
}

func TestSnapshotPolicyIsAppliedBeforeTheDeployment(t *testing.T) {
	p := newPoolHarness(t)
	p.snapshotPlatform(snapshotBucket, false)
	p.toServing(qwen, qwenSource, snapshots(yes()))
	p.cluster.ClearActions()
	p.reconcile(qwen) // the children
	pol := p.policy()
	if pol == nil {
		t.Fatal("no PodSnapshotPolicy")
	}
	ref := metav1.GetControllerOf(pol)
	if ref == nil || ref.Kind != v1alpha1.Kind || ref.Name != qwen {
		t.Errorf("the policy's controller is %+v, want the ModelService", ref)
	}
	if name, _, _ := unstructured.NestedString(pol.Object, "spec", "storageConfigName"); name != platform.SnapshotStorageConfig {
		t.Errorf("storageConfigName %q", name)
	}
	if pi, di := p.actionIndex("patch", "podsnapshotpolicies"), p.actionIndex("patch", "deployments"); pi < 0 || di < 0 || pi > di {
		t.Errorf("the policy's apply is action %d and the Deployment's %d: want the policy first", pi, di)
	}
	p.checkRole()
}

func TestNoSnapshotPolicyWithoutSnapshots(t *testing.T) {
	p := newPoolHarness(t)
	p.snapshotPlatform(snapshotBucket, false)
	p.toServing(qwen, qwenSource, nil)
	p.cluster.ClearActions()
	for i := 0; i < 4; i++ {
		p.pass(5 * time.Second)
	}
	if p.policy() != nil {
		t.Error("snapshots off: a PodSnapshotPolicy")
	}
	// The delete of a policy an earlier spec left is once per attempt, not every pass.
	n := 0
	for _, a := range p.cluster.Actions() {
		if a.GetResource().Resource == "podsnapshotpolicies" {
			n++
		}
	}
	if n > 2 {
		t.Errorf("snapshots off: %d actions on podsnapshotpolicies over 4 passes; want the delete once per attempt", n)
	}
	if n := len(p.snapDeletes("podsnapshots")); n != 0 {
		t.Errorf("snapshots off: %d deletes of PodSnapshots", n)
	}
	p.checkRole()
}

// A spec that turns snapshots off starts a new attempt, which deletes the policy.
func TestSnapshotPolicyGoesWithTheSpec(t *testing.T) {
	p := snapHarness(t, nil)
	if p.policy() == nil {
		t.Fatal("no policy")
	}
	p.apply(qwen, qwenSource, snapshots(no()))
	for i := 0; i < 5; i++ {
		p.pass(5 * time.Second)
	}
	if p.policy() != nil {
		t.Error("spec.snapshots false: the policy is still there")
	}
}

func TestFrozenPodIsAtStageSnapshot(t *testing.T) {
	p := snapHarness(t, nil)
	p.pods(fakekube.StageStarted)
	p.addSnapshot("s1", p.group(), p.podNames()[0], "saving")
	p.pass(5 * time.Second)
	st := p.status(qwen)
	if st.Phase != v1alpha1.PhaseDeploying || st.Stage != v1alpha1.StageSnapshot {
		t.Errorf("a frozen pod: %s/%s; want Deploying/snapshot", st.Phase, st.Stage)
	}
	if it := p.snapshotItem(); it == nil || it.State != v1alpha1.CachePending || it.Bytes != 0 {
		t.Errorf("a frozen pod: snapshot item %+v; want pending, no bytes", it)
	}
	// The save ends; the pod serves: Ready, and the item present.
	p.addSnapshot("s1", p.group(), p.podNames()[0], "ready")
	p.pods(fakekube.StageReady)
	if err := p.cluster.SetGatewayAddress(ns, platform.GatewayName, gatewayAddr); err != nil {
		t.Fatal(err)
	}
	p.settle()
	if it := p.snapshotItem(); it == nil || it.State != v1alpha1.CachePresent || it.Bytes != 0 {
		t.Errorf("saved: snapshot item %+v; want present, no bytes", it)
	}
	if st := p.status(qwen); st.LastStart == nil || st.LastStart.Engine != v1alpha1.EngineCold {
		t.Errorf("the saved pod's start: %+v; want engine cold", st.LastStart)
	}
	p.checkRole()
}

func TestStuckSaveIsGivenUp(t *testing.T) {
	logs := captureLogs(t)
	p := snapHarness(t, withTimeout("30m", nil))
	p.keepPods()
	p.pods(fakekube.StageStarted)
	pod := p.podNames()[0]
	group := p.group()
	p.addSnapshot("s1", group, pod, "saving")
	p.addSnapshot("other", platform.SnapshotGroup(qwen, "kother"), "old-pod", "ready") // another key's: kept
	p.pass(5 * time.Second)                                                            // first seen frozen
	p.pass(operator.SnapshotLimit - 5*time.Second)
	if p.policy() == nil || !p.hasSnapshot("s1") || len(p.snapDeletes("pods")) != 0 {
		t.Fatalf("frozen for less than SnapshotLimit: policy %v, s1 %v, pod deletes %v; want nothing given up", p.policy() != nil, p.hasSnapshot("s1"), p.snapDeletes("pods"))
	}
	p.cluster.ClearActions()
	p.pass(10 * time.Second)
	if p.policy() != nil || p.hasSnapshot("s1") {
		t.Errorf("frozen past SnapshotLimit: policy %v, s1 %v; want both deleted", p.policy() != nil, p.hasSnapshot("s1"))
	}
	if !p.hasSnapshot("other") {
		t.Error("another key's PodSnapshot was deleted")
	}
	if got := p.snapDeletes("pods"); len(got) != 1 || got[0] != pod {
		t.Errorf("pod deletes %v; want [%s] with its own grace period", got, pod)
	}
	want := kube.Cut(fmt.Sprintf(operator.GaveUpStuck, pod, operator.SnapshotLimit), kube.MaxRefusedMessage)
	if it := p.snapshotItem(); it == nil || it.State != v1alpha1.CacheFailed || it.Message != want {
		t.Errorf("snapshot item %+v; want failed, %q", it, want)
	}
	if n := logs.count(operator.LogSnapshotGaveUp); n != 1 {
		t.Errorf("%d LogSnapshotGaveUp lines, want 1", n)
	}
	// The pod is still there ForceDeleteAfter after its deletionTimestamp (the delete's time plus its grace
	// period): deleted again, with no grace period, once. It reads only the pod, so a restarted operator does
	// it too (the T20 review's m1).
	dt := p.deletionTimestamp(pod)
	p.newOperatorKeepingTheHub()
	p.cluster.ClearActions()
	p.pass(dt.Add(operator.ForceDeleteAfter - 10*time.Second).Sub(p.clock.now))
	if got := p.snapDeletes("pods"); len(got) != 0 {
		t.Errorf("before ForceDeleteAfter: pod deletes %v", got)
	}
	p.pass(15 * time.Second)
	p.pass(5 * time.Second)
	if got := p.snapDeletes("pods"); len(got) != 1 || got[0] != pod+" grace=0" {
		t.Errorf("after ForceDeleteAfter: pod deletes %v; want [%s grace=0]", got, pod)
	}
	// Given up: no policy again in this attempt, and the give-up isn't logged again.
	for i := 0; i < 3; i++ {
		p.pass(5 * time.Second)
	}
	if p.policy() != nil {
		t.Error("given up: the policy came back")
	}
	if n := logs.count(operator.LogSnapshotGaveUp); n != 1 {
		t.Errorf("%d LogSnapshotGaveUp lines after more passes, want 1", n)
	}
	p.checkRole()
}

// After an operator restart, the ModelCache's failed item says the snapshot is given up for the attempt.
func TestGiveUpSurvivesARestart(t *testing.T) {
	p := snapHarness(t, withTimeout("30m", nil))
	p.pods(fakekube.StageStarted)
	p.addSnapshot("s1", p.group(), p.podNames()[0], "saving")
	p.pass(5 * time.Second)
	p.pass(operator.SnapshotLimit + 5*time.Second)
	if p.policy() != nil {
		t.Fatal("not given up")
	}
	p.newOperator()
	p.pods(fakekube.StageLoading) // the new pod, cold
	for i := 0; i < 3; i++ {
		p.pass(5 * time.Second)
	}
	if p.policy() != nil {
		t.Error("a restarted operator applied the policy again in the same attempt")
	}
	if it := p.snapshotItem(); it == nil || it.State != v1alpha1.CacheFailed {
		t.Errorf("snapshot item %+v; want failed still", it)
	}
}

func TestRefusedRestoreIsGivenUp(t *testing.T) {
	for _, c := range []struct {
		name   string
		warned bool
		wait   time.Duration // from the Failed event (and the warning, 1 s later)
	}{
		// The warning gets no shorter limit: whether T1's restore race warns too wasn't recorded with one
		// container (the T20 review's M3).
		{"GKE's warning", true, operator.RestoreRefusedLimit},
		{"the StartError alone", false, operator.RestoreRefusedLimit},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := snapHarness(t, withTimeout("30m", nil))
			p.pods(fakekube.StageLoading)
			p.addSnapshot("s1", p.group(), "the-saved-pod", "ready")
			failedAt := p.clock.now
			warnedAt := time.Time{}
			if c.warned {
				warnedAt = failedAt.Add(time.Second)
			}
			pod := p.refusePod(0, failedAt, warnedAt)
			p.pass(c.wait - 10*time.Second)
			st := p.status(qwen)
			if st.Phase == v1alpha1.PhaseFailed || st.Reason != string(kube.ReasonRestoreRefused) {
				t.Errorf("a refused restore: %s, reason %s; want Deploying, %s", st.Phase, st.Reason, kube.ReasonRestoreRefused)
			}
			if p.policy() == nil || len(p.snapDeletes("pods")) != 0 {
				t.Fatalf("before the limit: policy %v, pod deletes %v; want nothing given up", p.policy() != nil, p.snapDeletes("pods"))
			}
			p.pass(10 * time.Second)
			if p.policy() != nil || p.hasSnapshot("s1") {
				t.Errorf("past the limit: policy %v, s1 %v; want both deleted", p.policy() != nil, p.hasSnapshot("s1"))
			}
			if got := p.snapDeletes("pods"); len(got) != 1 || got[0] != pod {
				t.Errorf("pod deletes %v; want [%s]", got, pod)
			}
			it := p.snapshotItem()
			if it == nil || it.State != v1alpha1.CacheFailed || !strings.HasPrefix(it.Message, fmt.Sprintf(operator.GaveUpRefused, pod, "")) ||
				len([]rune(it.Message)) > kube.MaxRefusedMessage {
				t.Errorf("snapshot item %+v; want failed, %q…", it, fmt.Sprintf(operator.GaveUpRefused, pod, ""))
			}
			p.checkRole()
		})
	}
}

func TestFailedSaveIsGivenUpAndThePodServes(t *testing.T) {
	p := snapHarness(t, nil)
	p.pods(fakekube.StageReady)
	pod := p.podNames()[0]
	p.addSnapshot("s1", p.group(), pod, "failed")
	p.pass(5 * time.Second)
	if p.policy() != nil || p.hasSnapshot("s1") {
		t.Errorf("a failed save: policy %v, s1 %v; want both deleted", p.policy() != nil, p.hasSnapshot("s1"))
	}
	if got := p.snapDeletes("pods"); len(got) != 0 {
		t.Errorf("a failed save: pod deletes %v; want none, GKE resumed it", got)
	}
	want := fmt.Sprintf(operator.GaveUpFailed, "failed to upload the checkpoint: storage refused")
	if it := p.snapshotItem(); it == nil || it.State != v1alpha1.CacheFailed || it.Message != want {
		t.Errorf("snapshot item %+v; want failed, %q", it, want)
	}
}

// The deadline is NodeGrace after the stage that followed node (D13): a pod that loads for 14 minutes and
// then freezes reaches it long before SnapshotLimit.
func TestStartThatEndsFrozenGivesUp(t *testing.T) {
	p := snapHarness(t, withTimeout("5m", nil))
	p.pods(fakekube.StageLoading)
	p.pass(5 * time.Second)
	p.pass(14 * time.Minute)
	p.pods(fakekube.StageStarted)
	pod := p.podNames()[0]
	p.addSnapshot("s1", p.group(), pod, "saving")
	p.pass(30 * time.Second)
	if st := p.status(qwen); st.Stage != v1alpha1.StageSnapshot || st.Phase != v1alpha1.PhaseDeploying {
		t.Fatalf("frozen: %s/%s; want Deploying/snapshot", st.Phase, st.Stage)
	}
	p.pass(time.Minute)
	st := p.status(qwen)
	if st.Phase != v1alpha1.PhaseFailed || st.Failure == nil || st.Failure.Kind != v1alpha1.FailureTimeout {
		t.Fatalf("past the deadline: %s %+v; want a Timeout", st.Phase, st.Failure)
	}
	want := fmt.Sprintf(operator.GaveUpStartEnded, pod)
	if it := p.snapshotItem(); it == nil || it.State != v1alpha1.CacheFailed || it.Message != want {
		t.Errorf("snapshot item %+v; want failed, %q", it, want)
	}
	if p.hasSnapshot("s1") {
		t.Error("the frozen pod's PodSnapshot is still there")
	}
}

// A new attempt tries again: the restart's attempt applies the policy again.
func TestNewAttemptTriesAgain(t *testing.T) {
	p := snapHarness(t, withTimeout("30m", nil))
	p.pods(fakekube.StageReady)
	p.addSnapshot("s1", p.group(), p.podNames()[0], "failed")
	p.pass(5 * time.Second)
	if p.policy() != nil {
		t.Fatal("not given up")
	}
	p.apply(qwen, qwenSource, func(ms *v1alpha1.ModelService) {
		ms.Spec.Snapshots = yes()
		ms.Spec.Engine.ExtraArgs = []string{"--enable-prefix-caching"} // a new spec: a new attempt and a new key
	})
	for i := 0; i < 6; i++ {
		p.pass(5 * time.Second)
	}
	if p.policy() == nil {
		t.Error("a new attempt: no policy")
	}
}

func TestSnapshotItemStates(t *testing.T) {
	p := snapHarness(t, nil)
	p.pods(fakekube.StageLoading)
	p.pass(5 * time.Second)
	if it := p.snapshotItem(); it == nil || it.State != v1alpha1.CacheAbsent {
		t.Errorf("no PodSnapshot: item %+v; want absent", it)
	}
	p.addSnapshot("s1", p.group(), p.podNames()[0], "saving")
	p.pass(5 * time.Second)
	if it := p.snapshotItem(); it == nil || it.State != v1alpha1.CachePending {
		t.Errorf("saving, its pod loading: item %+v; want pending", it)
	}
	// Unchanged: no write.
	p.cluster.ClearActions()
	p.pass(5 * time.Second)
	p.pass(5 * time.Second)
	for _, a := range p.cluster.Actions() {
		if a.GetResource().Resource == "modelcaches" && a.GetVerb() != "get" && a.GetVerb() != "list" && a.GetVerb() != "watch" {
			t.Errorf("an unchanged item was written: %s %s/%s", a.GetVerb(), a.GetResource().Resource, a.GetSubresource())
		}
	}
	// Another key's PodSnapshot says nothing of this key.
	p.addSnapshot("s1", platform.SnapshotGroup(qwen, "kother"), p.podNames()[0], "ready")
	p.pass(5 * time.Second)
	if it := p.snapshotItem(); it == nil || it.State != v1alpha1.CacheAbsent {
		t.Errorf("only another key's: item %+v; want absent", it)
	}

	// Without snapshots there is no item.
	q := newPoolHarness(t)
	q.snapshotPlatform(snapshotBucket, false)
	q.toReady(nil)
	if it := q.snapshotItem(); it != nil {
		t.Errorf("snapshots off: item %+v; want none", it)
	}
}

// A refused restore of a pod above a Ready model's floor (the HPA's second pod) is given up too.
func TestReadyModelGivesUpARefusedRestore(t *testing.T) {
	p := newPoolHarness(t)
	p.snapshotPlatform(snapshotBucket, false)
	p.toReady(func(ms *v1alpha1.ModelService) {
		ms.Spec.Snapshots = yes()
		autoscaling(1, 2, "")(ms)
	})
	p.addSnapshot("s1", p.group(), "the-saved-pod", "ready")
	if err := p.cluster.SetReplicas(ns, qwen, 2); err != nil {
		t.Fatal(err)
	}
	p.pods(fakekube.StageReady, fakekube.StageLoading)
	pod := p.refusePod(1, p.clock.now, p.clock.now)
	p.pass(5 * time.Second)
	p.pass(operator.RestoreRefusedLimit)
	if st := p.status(qwen); st.Phase != v1alpha1.PhaseReady {
		t.Errorf("a refused pod above the floor: %s; want Ready", st.Phase)
	}
	if got := p.snapDeletes("pods"); len(got) != 1 || got[0] != pod {
		t.Errorf("pod deletes %v; want [%s]", got, pod)
	}
	if p.policy() != nil {
		t.Error("the policy is still there")
	}
}

// A PodSnapshot list that fails never ends the pass.
func TestSnapshotListErrorDoesNotEndThePass(t *testing.T) {
	logs := captureLogs(t)
	p := snapHarness(t, nil)
	p.pods(fakekube.StageStarted)
	p.addSnapshot("s1", p.group(), p.podNames()[0], "saving")
	p.cluster.PrependReactor("list", "podsnapshots", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the API server is busy")
	})
	if _, err := p.r.Reconcile(context.Background(), qwen); err != nil {
		t.Fatalf("Reconcile: %v; want the pass to go on", err)
	}
	if logs.count(operator.LogSnapshotStepFailed) == 0 {
		t.Error("no LogSnapshotStepFailed")
	}
	p.pass(operator.SnapshotLimit + time.Minute)
	if p.policy() == nil {
		t.Error("given up with no PodSnapshot read")
	}
}

// A failed PodSnapshot whose origin pod is gone (it went before its trigger: a spot reclaim or a scale-down
// during loading, T1) gives nothing up: it is deleted, and the policy and the live pod's save stay (the T20
// review's M1).
func TestFailedSnapshotOfAGonePodGivesNothingUp(t *testing.T) {
	logs := captureLogs(t)
	p := snapHarness(t, withTimeout("30m", nil))
	p.pods(fakekube.StageLoading)
	p.addSnapshot("s0", p.group(), "a-reclaimed-pod", "failed")
	p.addSnapshot("s1", p.group(), p.podNames()[0], "saving")
	p.pass(5 * time.Second)
	p.pass(5 * time.Second)
	if p.policy() == nil {
		t.Error("the policy was deleted")
	}
	if p.hasSnapshot("s0") || !p.hasSnapshot("s1") {
		t.Errorf("s0 (failed, its pod gone) %v, s1 (the live pod's) %v; want s0 deleted, s1 kept", p.hasSnapshot("s0"), p.hasSnapshot("s1"))
	}
	if it := p.snapshotItem(); it == nil || it.State != v1alpha1.CachePending {
		t.Errorf("snapshot item %+v; want pending", it)
	}
	if n := logs.count(operator.LogSnapshotGaveUp); n != 0 {
		t.Errorf("%d LogSnapshotGaveUp lines, want none", n)
	}
}

// givenUpByAFailedSave gives the snapshot up on a Ready model with a failed save of its pod.
func givenUpByAFailedSave(t *testing.T) *poolHarness {
	t.Helper()
	p := snapHarness(t, withTimeout("30m", nil))
	p.pods(fakekube.StageReady)
	p.addSnapshot("s1", p.group(), p.podNames()[0], "failed")
	p.pass(5 * time.Second)
	if p.policy() != nil {
		t.Fatal("not given up")
	}
	return p
}

// The give-up's scope is the attempt and the key, one at a time (the T20 review's M4). A restart is a new
// attempt with the same key: it tries again.
func TestARestartTriesTheSameKeyAgain(t *testing.T) {
	p := givenUpByAFailedSave(t)
	key := p.status(qwen).CacheKey
	p.restart(qwen, p.clock.now.Add(time.Minute))
	for i := 0; i < 3; i++ {
		p.pass(5 * time.Second)
	}
	if st := p.status(qwen); st.CacheKey != key {
		t.Fatalf("the key changed: %s, was %s", st.CacheKey, key)
	}
	if p.policy() == nil {
		t.Error("a restart with the same key: no policy")
	}
	if it := p.snapshotItem(); it == nil || it.State == v1alpha1.CacheFailed {
		t.Errorf("snapshot item %+v; want it no longer failed", it)
	}
}

// A new key in the same attempt (init changed a lever) tries again.
func TestANewKeyTriesAgainInTheSameAttempt(t *testing.T) {
	p := givenUpByAFailedSave(t)
	before := p.status(qwen)
	p.setPlatformKey(platform.KeyCUDAGraphSizes, "1 2 4 8")
	for i := 0; i < 4; i++ {
		p.pass(5 * time.Second)
	}
	after := p.status(qwen)
	if after.CacheKey == before.CacheKey {
		t.Fatalf("the lever's change gave no new key")
	}
	if before.Attempt == nil || after.Attempt == nil || after.Attempt.Generation != before.Attempt.Generation ||
		after.Attempt.RestartedAt != before.Attempt.RestartedAt {
		t.Fatalf("attempt %+v, was %+v; want the same", after.Attempt, before.Attempt)
	}
	if p.policy() == nil {
		t.Error("a new key in the same attempt: no policy")
	}
}

// After an operator restart, a failed item older than the attempt's start doesn't count.
func TestAnOldFailedItemDoesntCountAfterARestart(t *testing.T) {
	p := givenUpByAFailedSave(t)
	p.newOperatorKeepingTheHub()
	p.restart(qwen, p.clock.now.Add(time.Minute))
	for i := 0; i < 3; i++ {
		p.pass(5 * time.Second)
	}
	if p.policy() == nil {
		t.Error("an item failed before the attempt began still counted")
	}
}

// The item is kept on every pass, a Ready model's too: a save that becomes ready after the pod is Ready
// shows, and so does one that GKE removes (the T20 review's M5).
func TestSnapshotItemOnAReadyModel(t *testing.T) {
	p := newPoolHarness(t)
	p.snapshotPlatform(snapshotBucket, false)
	p.toReady(func(ms *v1alpha1.ModelService) { ms.Spec.Snapshots = yes() })
	p.pass(5 * time.Second)
	if st := p.status(qwen); st.Phase != v1alpha1.PhaseReady {
		t.Fatalf("%s; want Ready", st.Phase)
	}
	if it := p.snapshotItem(); it == nil || it.State != v1alpha1.CacheAbsent {
		t.Errorf("no PodSnapshot: item %+v; want absent", it)
	}
	p.addSnapshot("s1", p.group(), p.podNames()[0], "ready")
	p.pass(5 * time.Second)
	if it := p.snapshotItem(); it == nil || it.State != v1alpha1.CachePresent {
		t.Errorf("the save ready after the pod: item %+v; want present", it)
	}
	if err := p.cluster.Tracker().Delete(kube.PodSnapshots, ns, "s1"); err != nil {
		t.Fatal(err)
	}
	p.pass(5 * time.Second)
	if it := p.snapshotItem(); it == nil || it.State != v1alpha1.CacheAbsent {
		t.Errorf("the save gone: item %+v; want absent", it)
	}
}
