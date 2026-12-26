package operator

// snapshot.go keeps a model's Pod snapshots (v0.4, P06 D2, D8, D9, K6, K35, K38, K39;
// docs/design/operator.md "Pod snapshots"): its PodSnapshotPolicy, the give-up of a snapshot that can't
// serve, and the ModelCache's snapshot item. Spine stubs (T20); T19 writes the bodies.

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/render"
)

// snapshotMemory is what this process keeps of a model's Pod snapshots between passes (memory.snap):
// what it has seen frozen and since when, what it gave up for which cache key and with which message,
// the snapshot item it last wrote for a key, what the ModelCache said when it looked for a give-up
// inherited from a failed item, and whether this attempt's delete of a policy no spec or give-up wants
// has gone through. A new attempt (a restart, a new spec) drops it with the model's other memory, and
// a new key tries again of itself: the give-up is per attempt and key. All of it may be lost: a
// restarted operator inherits a give-up from the ModelCache's failed item, and the force delete reads
// only the pod.
type snapshotMemory struct {
	// givenUp holds, by cache key, the message this process gave the model's snapshot up with, for this
	// attempt: its WARN was logged for it, and its deletes were asked for.
	givenUp map[string]string
	// frozen holds, by pod name, when this process first saw the pod frozen for its save (SnapshotLimit).
	// A pod no longer frozen is dropped, and starts its limit again when it freezes.
	frozen map[string]time.Time
	// wrote holds, by cache key, the snapshot item this process last wrote for the key, and that the
	// write went through: an item already as that is written again only when it changes, and once more
	// after a restart, when this process has written nothing for the key yet.
	wrote map[string]wroteItem
	// seenItem holds, by cache key, the snapshot item the ModelCache had for the key when this process
	// looked for a give-up inherited from a failed one (nil: it looked, and the item said nothing —
	// absent, or failed before the attempt began). The ModelCache is read for it once per key: only
	// this process's give-ups and its own item writes change the item, and both are remembered.
	seenItem map[string]*v1alpha1.CachedItem
	// policyDeleted says the delete of a policy no spec or give-up wants (step 7) went through this
	// attempt: it is asked for once per attempt, noted only once it has, as the autoscaling deletes are.
	policyDeleted bool
}

// wroteItem is what identifies a written snapshot item: its state and its message, the only things
// that change it. A snapshot item has no bytes.
type wroteItem struct {
	state   v1alpha1.CacheState
	message string
}

// gaveUp records a give-up of the key, with its message.
func (sm *snapshotMemory) gaveUp(key, message string) {
	if sm.givenUp == nil {
		sm.givenUp = make(map[string]string)
	}
	sm.givenUp[key] = message
}

// sawFrozen records when this process first saw the pod frozen, and drops the pods that aren't any
// more: a pod that freezes again starts its limit again.
func (sm *snapshotMemory) sawFrozen(frozen []string, now time.Time) {
	if len(frozen) == 0 && len(sm.frozen) == 0 {
		return
	}
	if sm.frozen == nil {
		sm.frozen = make(map[string]time.Time)
	}
	for _, name := range frozen {
		if _, ok := sm.frozen[name]; !ok {
			sm.frozen[name] = now
		}
	}
	for name := range sm.frozen {
		if !contains(frozen, name) {
			delete(sm.frozen, name)
		}
	}
}

// wroteSnapshot records the snapshot item as written for the key, once the write went through.
func (sm *snapshotMemory) wroteSnapshot(key string, item *v1alpha1.CachedItem) {
	if sm.wrote == nil {
		sm.wrote = make(map[string]wroteItem)
	}
	sm.wrote[key] = wroteItem{state: item.State, message: item.Message}
}

// sawItem records what the ModelCache had as the key's snapshot item when this process looked for an
// inherited give-up (nil for none).
func (sm *snapshotMemory) sawItem(key string, item *v1alpha1.CachedItem) {
	if sm.seenItem == nil {
		sm.seenItem = make(map[string]*v1alpha1.CachedItem)
	}
	sm.seenItem[key] = item
}

// snapshotPolicy is step 7's part. While the model's snapshots are on (render.SnapshotsOn(in)) and not
// given up for this attempt and in's cache key, it is the model's PodSnapshotPolicy
// (render.SnapshotPolicy), which step 7 applies before the Deployment, so a pod is never created before
// its policy. Otherwise it is nil, and a policy an earlier spec, attempt or give-up left is deleted
// (kube.DeleteOwned with render.SnapshotPolicyRef), once per attempt, noted only once the delete has
// gone through, as step 7's autoscaling deletes are. A failed delete is the error, the pass's.
func (r *Reconciler) snapshotPolicy(ctx context.Context, ms *v1alpha1.ModelService, in render.Input, owner metav1.OwnerReference) ([]*unstructured.Unstructured, error) {
	on := render.SnapshotsOn(in)
	if on {
		// Given up for this attempt and in's key: no policy — and one an earlier spec, attempt or
		// give-up left is deleted below, once per attempt.
		if _, up := r.snapshotGivenUp(ctx, ms, in, render.CacheKey(in), attemptStartedAt(ms)); up {
			on = false
		}
	}
	if on {
		r.memoryOf(ms.Name).snap.policyDeleted = false // applied again: a give-up's step 2 has a delete of its own to make
		pol, err := render.SnapshotPolicy(in, owner)
		if err != nil {
			return nil, err
		}
		return []*unstructured.Unstructured{pol}, nil
	}
	if err := r.deleteSnapshotPolicy(ctx, ms); err != nil {
		return nil, err
	}
	return nil, nil
}

// snapshots is step 8's part, on every pass while the model's snapshots are on and were read
// (serving.Snapshots), after recordCaches, whether a start is under way or the model is Ready: it gives up
// a snapshot that can't serve (a refused restore past RestoreRefusedLimit, a pod frozen past
// SnapshotLimit, a failed save whose origin pod is live), deletes a failed PodSnapshot whose origin pod is
// gone (no give-up: the pod went before its trigger), force-deletes a given-up pod past ForceDeleteAfter,
// and keeps the ModelCache's snapshot item for in's cache key. A step that fails is logged
// (LogSnapshotStepFailed), never the pass's error: the next pass tries again.
func (r *Reconciler) snapshots(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus, in render.Input, serving kube.Serving, d kube.Diagnosis, now time.Time) {
	if !serving.Snapshots {
		return
	}
	m := r.memoryOf(ms.Name)
	key := render.CacheKey(in)
	group := platform.SnapshotGroup(ms.Name, key)

	// The pods there are, by name; wherever a live one is asked for, a pod being deleted counts as gone,
	// and so does a finished one (status.phase Failed or Succeeded): a spot reclaim or an eviction leaves
	// the pod listed, in phase Failed with no deletionTimestamp, until it is garbage-collected — it is
	// gone, not live (K42).
	live := make(map[string]*unstructured.Unstructured, len(serving.Pods))
	for i := range serving.Pods {
		switch phase, _, _ := unstructured.NestedString(serving.Pods[i].Object, "status", "phase"); phase {
		case "Failed", "Succeeded":
			continue
		}
		live[serving.Pods[i].GetName()] = &serving.Pods[i]
	}

	// A failed PodSnapshot whose origin pod is gone gives nothing up: GKE marks a pod's object failed
	// when the pod goes before its trigger too (a spot reclaim or a scale-down during loading; K38), and
	// failed objects stay for ever. The pass deletes it and leaves the item as the rest says.
	r.deleteFailedSnapshotsOfGonePods(ctx, ms, group, serving, live)

	// Given up for this attempt and key: what this process gave up, or — after an operator restart —
	// what the ModelCache's failed item says of a give-up an earlier process made for it. Only a
	// give-up this pass detected itself is a fresh one: it records, and its WARN goes out, once.
	message, up := r.snapshotGivenUp(ctx, ms, in, key, attemptStartedAt(ms))
	fresh := false
	if !up {
		if up, message = r.snapshotGiveUpConditions(ms, m, serving, d, key, group, live, now); up {
			fresh = true
		}
	}
	item := snapshotItemState(up, message, group, serving, live)
	if fresh {
		// The give-up, in order (operator.md): the item failed with its message and the WARN, once;
		// the policy; the group's PodSnapshots; and, for a refused restore or a stuck save, the pod.
		// Each step that fails is tried again by the next pass, and none of them is the pass's error.
		m.snap.gaveUp(key, message)
		r.keepSnapshotItem(ctx, ms, in, m, key, item, now)
		slog.Warn(LogSnapshotGaveUp, "model", ms.Name, "key", key, "message", message)
		if err := r.deleteSnapshotPolicy(ctx, ms); err != nil { // step 7 tries a failed one again
			slog.Warn(LogSnapshotStepFailed, "model", ms.Name, "err", err.Error())
		}
	} else {
		// The item for the key's group as this pass sees it — while given up it stays failed with its
		// message — on every pass, a Ready model's too: an upload that ends after Ready shows, and one
		// that GKE removes goes. Written when it changes from what this process last wrote, and once
		// after a restart.
		r.keepSnapshotItem(ctx, ms, in, m, key, item, now)
	}
	if !up {
		return
	}
	// Step 3, asked for again by every pass while given up: the group's PodSnapshots the list still
	// shows go, so nothing is kept of a step that failed.
	r.deleteGroupSnapshots(ctx, ms, group, serving)
	// Step 4, and its retry when the delete failed: the pod goes with its own grace period, and the
	// force delete below follows on later passes.
	r.deleteGiveUpPod(ctx, ms, message, live)
	// While given up, a pod of the model still there ForceDeleteAfter after its deletionTimestamp is
	// deleted again with no grace period, once per pass: it reads only the pod, so an operator restart
	// doesn't lose it (T1's deadlocked restore needed --force).
	r.forceDeleteGivenUpPods(ctx, ms, serving, now)
}

// snapshotStartEnds gives the snapshot up when a start ends, its deadline missed or a failure, while a pod
// is frozen (d.Frozen): GaveUpStartEnded. Steps 8 and 9 call it right before missedDeadline and
// failAndStop. Nothing happens without frozen pods. Like snapshots, it never fails the pass.
func (r *Reconciler) snapshotStartEnds(ctx context.Context, ms *v1alpha1.ModelService, in render.Input, d kube.Diagnosis, now time.Time) {
	if len(d.Frozen) == 0 || !render.SnapshotsOn(in) {
		return
	}
	key := render.CacheKey(in)
	if _, up := r.snapshotGivenUp(ctx, ms, in, key, attemptStartedAt(ms)); up {
		return // given up for this attempt and key already: the give-up, and so its WARN, is once
	}
	m := r.memoryOf(ms.Name)
	message := kube.Cut(fmt.Sprintf(GaveUpStartEnded, d.Frozen[0]), kube.MaxRefusedMessage)
	m.snap.gaveUp(key, message)
	// The give-up's steps 1 to 3; no pod is deleted, the start ends anyway. A step that fails is logged:
	// the model is Failed after this, so the next pass that could try it again is a new attempt's.
	r.keepSnapshotItem(ctx, ms, in, m, key, &v1alpha1.CachedItem{State: v1alpha1.CacheFailed, Message: message}, now)
	slog.Warn(LogSnapshotGaveUp, "model", ms.Name, "key", key, "message", message)
	if err := r.deleteSnapshotPolicy(ctx, ms); err != nil {
		slog.Warn(LogSnapshotStepFailed, "model", ms.Name, "err", err.Error())
	}
	group := platform.SnapshotGroup(ms.Name, key)
	snaps, err := r.Kube.ListPodSnapshots(ctx, ms.Name)
	if err != nil {
		slog.Warn(LogSnapshotStepFailed, "model", ms.Name, "err", err.Error())
		return
	}
	for i := range snaps {
		if snaps[i].GetLabels()[platform.SnapshotGroupLabel] != group {
			continue
		}
		if err := r.Kube.DeletePodSnapshot(ctx, snaps[i].GetName()); err != nil {
			slog.Warn(LogSnapshotStepFailed, "model", ms.Name, "err", err.Error())
		}
	}
}

// attemptStartedAt is the attempt's beginning (status.attempt.startedAt): what a give-up, and one
// inherited from the ModelCache's failed item, are counted from (operator.md, "Given up means").
func attemptStartedAt(ms *v1alpha1.ModelService) time.Time {
	if a := ms.Status.Attempt; a != nil {
		return a.StartedAt.Time
	}
	return time.Time{}
}

// snapshotGivenUp says whether the model's Pod snapshot is given up for the attempt begun at startedAt
// and the cache key, with its message: what this process gave up, or — when this process gave nothing
// up yet — the key's ModelCache snapshot item failed with its updatedAt at or after startedAt, which is
// how a restarted operator goes on with a give-up (operator.md, "Given up means"). A failed item older
// than the attempt's began doesn't count: a new attempt tries again. The ModelCache is looked at once
// per key, since only this process's give-ups and its own item writes change the item; a look that
// can't be made is the next pass's, with LogModelCacheFailed, and is never the pass's error.
func (r *Reconciler) snapshotGivenUp(ctx context.Context, ms *v1alpha1.ModelService, in render.Input, key string, startedAt time.Time) (string, bool) {
	m := r.memoryOf(ms.Name)
	if message, ok := m.snap.givenUp[key]; ok {
		return message, true
	}
	if item, looked := m.snap.seenItem[key]; looked {
		if item != nil && item.State == v1alpha1.CacheFailed && !item.UpdatedAt.Time.Before(startedAt) {
			return item.Message, true
		}
		return "", false
	}
	name := platform.ModelCacheName(in.Repo, in.Revision)
	served, err := r.serves(kube.ModelCaches)
	if err != nil {
		r.cacheFailed(ms, name, err)
		return "", false
	}
	if !served {
		m.snap.sawItem(key, nil) // no ModelCaches, this process long: no item can ever say it
		return "", false
	}
	mc, err := r.Kube.GetModelCache(ctx, name)
	if err != nil {
		r.cacheFailed(ms, name, err)
		return "", false // looked again by the next pass
	}
	var item *v1alpha1.CachedItem
	if mc != nil {
		if e := mc.Status.FindEntry(key); e != nil {
			item = e.Snapshot
		}
	}
	m.snap.sawItem(key, item)
	if item != nil && item.State == v1alpha1.CacheFailed && !item.UpdatedAt.Time.Before(startedAt) {
		return item.Message, true
	}
	return "", false
}

// snapshotGiveUpConditions is the give-up's reasons, in order (operator.md "The give-up"): a refused
// restore past RestoreRefusedLimit from the earlier of its first Failed event and GKE's warning, a zero
// one of the two ignored and a warning given no shorter limit (K6); a pod frozen past SnapshotLimit
// from when this process first saw it; and a failed save of the key's group whose origin pod is live,
// at once. It also keeps the frozen pods' first-seen times. No pod is returned: step 4 reads it from
// the message.
func (r *Reconciler) snapshotGiveUpConditions(ms *v1alpha1.ModelService, m *memory, serving kube.Serving, d kube.Diagnosis, key, group string, live map[string]*unstructured.Unstructured, now time.Time) (up bool, message string) {
	for _, ref := range d.Refused {
		at := ref.Since
		if !ref.WarnedAt.IsZero() && (at.IsZero() || ref.WarnedAt.Before(at)) {
			at = ref.WarnedAt
		}
		if at.IsZero() || now.Before(at.Add(RestoreRefusedLimit)) {
			continue
		}
		return true, kube.Cut(fmt.Sprintf(GaveUpRefused, ref.Pod, ref.Message), kube.MaxRefusedMessage)
	}
	m.snap.sawFrozen(d.Frozen, now)
	for _, name := range d.Frozen {
		if now.Before(m.snap.frozen[name].Add(SnapshotLimit)) {
			continue
		}
		return true, kube.Cut(fmt.Sprintf(GaveUpStuck, name, SnapshotLimit), kube.MaxRefusedMessage)
	}
	for i := range serving.PodSnapshots {
		s := &serving.PodSnapshots[i]
		if s.GetLabels()[platform.SnapshotGroupLabel] != group {
			continue
		}
		failed, msg := kube.SnapshotFailed(s)
		if !failed {
			continue
		}
		if p := live[kube.SnapshotOrigin(s)]; p != nil && p.GetDeletionTimestamp() == nil {
			return true, kube.Cut(fmt.Sprintf(GaveUpFailed, msg), kube.MaxRefusedMessage)
		}
	}
	return false, ""
}

// snapshotItemState is the ModelCache's snapshot item for the key's group, the first that applies
// (operator.md): failed, given up; present, a PodSnapshot of the group is ready; pending, one is saving
// and its origin pod is live and not Ready; absent. It has no bytes: a PodSnapshot has no size.
func snapshotItemState(up bool, message, group string, serving kube.Serving, live map[string]*unstructured.Unstructured) *v1alpha1.CachedItem {
	if up {
		return &v1alpha1.CachedItem{State: v1alpha1.CacheFailed, Message: message}
	}
	state := v1alpha1.CacheAbsent
	for i := range serving.PodSnapshots {
		s := &serving.PodSnapshots[i]
		if s.GetLabels()[platform.SnapshotGroupLabel] != group {
			continue
		}
		if kube.SnapshotReady(s) {
			return &v1alpha1.CachedItem{State: v1alpha1.CachePresent}
		}
		if state != v1alpha1.CachePending && kube.SnapshotSaving(s) {
			if p := live[kube.SnapshotOrigin(s)]; p != nil && p.GetDeletionTimestamp() == nil && !kube.PodReady(*p) {
				state = v1alpha1.CachePending
			}
		}
	}
	return &v1alpha1.CachedItem{State: state}
}

// keepSnapshotItem writes the ModelCache's snapshot item for the key when it differs from what this
// process last wrote for it, and once after a restart, when this process has written nothing for the
// key yet (operator.md "The ModelCache's snapshot item"). A write that can't be made is
// LogModelCacheFailed, and the next pass writes it again; it is never the pass's error.
func (r *Reconciler) keepSnapshotItem(ctx context.Context, ms *v1alpha1.ModelService, in render.Input, m *memory, key string, item *v1alpha1.CachedItem, now time.Time) {
	w := wroteItem{state: item.State, message: item.Message}
	if last, ok := m.snap.wrote[key]; ok && last == w {
		return // already as this process last wrote it: not even a read of the ModelCache
	}
	if r.writeSnapshotItem(ctx, ms, in, key, item, now) {
		m.snap.wroteSnapshot(key, item)
	}
}

// writeSnapshotItem sets the key's entry's snapshot item through writeCache, which reads the ModelCache
// — creating it when there is none — and writes the status only when it changed. The item's updatedAt
// is now when its state or message changes, and stays as it was when it doesn't.
func (r *Reconciler) writeSnapshotItem(ctx context.Context, ms *v1alpha1.ModelService, in render.Input, key string, item *v1alpha1.CachedItem, now time.Time) bool {
	return r.writeCache(ctx, ms, in.Repo, in.Revision, func(s *v1alpha1.ModelCacheStatus) {
		e := s.FindEntry(key)
		if e == nil {
			// An entry the start's first pass of step 8 never made — a Ready model's, evicted — is made
			// here, as recordCaches makes one for the weights (operator.md "ModelCache").
			e = s.Entry(key, metav1.NewTime(now))
			e.GPUType = in.Profile.GPUType
		}
		if e.Snapshot != nil && e.Snapshot.State == item.State && e.Snapshot.Message == item.Message {
			return // already as recorded: no write, and updatedAt stays
		}
		it := *item
		it.UpdatedAt = metav1.NewTime(now)
		e.Snapshot = &it
	})
}

// deleteSnapshotPolicy deletes the model's PodSnapshotPolicy (kube.DeleteOwned with
// render.SnapshotPolicyRef): step 7's delete of one an earlier spec, attempt or give-up left, and the
// give-up's step 2. It is asked for once per attempt, noted only once the delete has gone through, as
// the autoscaling deletes are; a failed one is asked for again by the next pass that wants it gone.
func (r *Reconciler) deleteSnapshotPolicy(ctx context.Context, ms *v1alpha1.ModelService) error {
	m := r.memoryOf(ms.Name)
	if m.snap.policyDeleted {
		return nil
	}
	if err := r.Kube.DeleteOwned(ctx, ms.UID, render.SnapshotPolicyRef(ms.Name)); err != nil {
		return err
	}
	m.snap.policyDeleted = true
	return nil
}

// deleteFailedSnapshotsOfGonePods deletes the failed PodSnapshots of the key's group whose origin pod
// is gone — no pod of that name, or one being deleted. A delete that fails is logged, and the next pass
// tries it again.
func (r *Reconciler) deleteFailedSnapshotsOfGonePods(ctx context.Context, ms *v1alpha1.ModelService, group string, serving kube.Serving, live map[string]*unstructured.Unstructured) {
	for i := range serving.PodSnapshots {
		s := &serving.PodSnapshots[i]
		if s.GetLabels()[platform.SnapshotGroupLabel] != group {
			continue
		}
		if failed, _ := kube.SnapshotFailed(s); !failed {
			continue
		}
		if p := live[kube.SnapshotOrigin(s)]; p != nil && p.GetDeletionTimestamp() == nil {
			continue // its pod is live: a failed save, the give-up's to deal with
		}
		if err := r.Kube.DeletePodSnapshot(ctx, s.GetName()); err != nil {
			slog.Warn(LogSnapshotStepFailed, "model", ms.Name, "err", err.Error())
		}
	}
}

// deleteGroupSnapshots is the give-up's step 3: the PodSnapshots of the key's group go, by the label
// platform.SnapshotGroupLabel. Every pass while the snapshot is given up deletes the ones the list still
// shows, so a step that failed is tried again without anything kept of it, and none is asked for when
// they are all gone.
func (r *Reconciler) deleteGroupSnapshots(ctx context.Context, ms *v1alpha1.ModelService, group string, serving kube.Serving) {
	for i := range serving.PodSnapshots {
		s := &serving.PodSnapshots[i]
		if s.GetLabels()[platform.SnapshotGroupLabel] != group {
			continue
		}
		if err := r.Kube.DeletePodSnapshot(ctx, s.GetName()); err != nil {
			slog.Warn(LogSnapshotStepFailed, "model", ms.Name, "err", err.Error())
		}
	}
}

// deleteGiveUpPod is the give-up's step 4, and its retry when the delete failed: every pass while
// given up reads the pod the give-up's message names out of the message — a refused restore's or a
// stuck save's, from this process or from the ModelCache's failed item — and deletes it with its own
// grace period, so its ReplicaSet makes a new one, which starts cold with no policy to save it.
// Nothing of it is kept in memory, so an operator restart asks for the delete again. A failed save's
// message names no pod: GKE resumed it, and it serves. One that came up after all serves on too.
func (r *Reconciler) deleteGiveUpPod(ctx context.Context, ms *v1alpha1.ModelService, message string, live map[string]*unstructured.Unstructured) {
	pod := giveUpPod(message)
	if pod == "" {
		return
	}
	if p, there := live[pod]; !there || p.GetDeletionTimestamp() != nil || kube.PodReady(*p) {
		return // not live, already going, or Ready: it serves on
	}
	if err := r.Kube.DeletePod(ctx, pod, false); err != nil {
		slog.Warn(LogSnapshotStepFailed, "model", ms.Name, "err", err.Error())
	}
}

// giveUpPod is the pod a give-up's message names, "" for none: only GaveUpRefused's and GaveUpStuck's
// have the pod right after their first words, and any message that only looks alike (GaveUpFailed's,
// whatever text it carries) names none. The prefixes are the formats' own, cut at their first
// placeholder, and a pod's name is lowercase letters, digits, `-` and `.`.
func giveUpPod(message string) string {
	for _, format := range []string{GaveUpRefused, GaveUpStuck} {
		prefix, _, _ := strings.Cut(format, "%s")
		if !strings.HasPrefix(message, prefix) {
			continue
		}
		rest := message[len(prefix):]
		if i := strings.IndexFunc(rest, notPodName); i >= 0 {
			rest = rest[:i]
		}
		return rest
	}
	return ""
}

// notPodName says whether r is outside a pod's name: lowercase letters, digits, `-` and `.`.
func notPodName(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '.':
		return false
	}
	return true
}

// forceDeleteGivenUpPods is the rule that holds while the snapshot is given up: every pod of the model
// still there ForceDeleteAfter after its metadata.deletionTimestamp — the delete's time plus the pod's
// own grace period, which is all the pod says — is deleted again with no grace period, once per pass
// (K6). It reads only the pod, so it needs no memory, and an operator restart doesn't lose it.
func (r *Reconciler) forceDeleteGivenUpPods(ctx context.Context, ms *v1alpha1.ModelService, serving kube.Serving, now time.Time) {
	for i := range serving.Pods {
		p := &serving.Pods[i]
		if dt := p.GetDeletionTimestamp(); dt != nil && !now.Before(dt.Add(ForceDeleteAfter)) {
			if err := r.Kube.DeletePod(ctx, p.GetName(), true); err != nil {
				slog.Warn(LogSnapshotStepFailed, "model", ms.Name, "err", err.Error())
			}
		}
	}
}
