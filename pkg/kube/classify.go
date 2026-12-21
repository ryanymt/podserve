package kube

// classify.go holds Diagnose, the pure classifier from one model's serving objects and the time to
// a Diagnosis (D-025): where the pods are, whether they have failed, and why. WaitReady, `podserve
// status` and the v0.2 operator all read it; docs/design/cli.md ("Readiness", "Which reason counts",
// "Waiting reasons", "A model that can't start") is the contract, and the states in
// testdata/kube/failures/ are the examples.

import (
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/ryanymt/podserve/pkg/platform"
)

// revisionAnnotation is how a Deployment's ReplicaSets are ordered: the highest revision is the
// newest pod template.
const revisionAnnotation = "deployment.kubernetes.io/revision"

// pullEventPrefix marks the kubelet event carrying the registry's own pull error.
const pullEventPrefix = "Failed to pull image"

// vllmContainer is the name of the container that runs vLLM (render.Serving); a snapshot's frozen
// pod and a refused restore are read off it (v0.4, K5, K6).
const vllmContainer = "vllm"

// stageRank orders the stages by how early in a pod's start-up they are. StageSnapshot (v0.4, K5)
// sits between loading and ready: a pod frozen while GKE saves it has loaded its container but can't
// come Ready until the save ends.
var stageRank = map[Stage]int{StageNode: 0, StageImage: 1, StageLoading: 2, StageSnapshot: 3, StageReady: 4}

// livePod is a live pod of the newest template, with the stage it is waiting at.
type livePod struct {
	pod   *unstructured.Unstructured
	stage Stage
}

// snapState is what a model's PodSnapshots and its pods' events say of a start with Pod snapshots on
// (v0.4, P06 D9, K5, K6, K38; docs/design/operator.md "Pod snapshots"): the newest template's live
// pods that are frozen while GKE saves them (StageSnapshot, Diagnosis.Frozen), those whose restore
// GKE refused (Diagnosis.Refused), and those excused their StartError crash loops (K6) — GKE warned
// of a cold start, or the pod's group has a ready PodSnapshot, so there was something to restore;
// refused pods are excused too, and so is one that came up and runs again (the restore race). All
// three are in the API's order, whether the pods count toward the floor or not. Zero without
// Serving.Snapshots: Diagnose is then v0.3's.
type snapState struct {
	frozen  []string
	refused []RefusedRestore
	excused []string
}

// snapStateOf reads the newest template's live pods against s's PodSnapshots and events, in the
// API's order. Frozen and refused are exclusive — a frozen pod's vllm container runs, a refused
// pod's doesn't.
func snapStateOf(s Serving, live []*unstructured.Unstructured) snapState {
	if !s.Snapshots {
		return snapState{}
	}
	var st snapState
	for _, p := range live {
		if podFrozen(s.PodSnapshots, p) {
			st.frozen = append(st.frozen, p.GetName())
		}
		r, refused, excused := refusedRestore(s, p)
		if excused {
			st.excused = append(st.excused, p.GetName())
		}
		if refused {
			st.refused = append(st.refused, r)
		}
	}
	return st
}

// isFrozen says whether the named pod is frozen: its stage is StageSnapshot.
func (st snapState) isFrozen(name string) bool {
	for _, n := range st.frozen {
		if n == name {
			return true
		}
	}
	return false
}

// refusalOf is the named pod's RefusedRestore, ok when its restore GKE refused.
func (st snapState) refusalOf(name string) (RefusedRestore, bool) {
	for _, r := range st.refused {
		if r.Pod == name {
			return r, true
		}
	}
	return RefusedRestore{}, false
}

// excuses says whether a StartError crash loop of the named pod is no failure (K6): GKE warned that
// it falls back to a cold start, or its group has a ready PodSnapshot — there was something to
// restore. A pod that came up and runs after such starts (the restore race) is excused all the same,
// though it is no longer a refused restore.
func (st snapState) excuses(name string) bool {
	for _, n := range st.excused {
		if n == name {
			return true
		}
	}
	return false
}

// podFrozen says whether a live pod is frozen while GKE saves it (K38): the vllm container has
// started (the kubelet's startup probe passed), the pod isn't Ready and has no PodRestored=True, and
// the PodSnapshot that saves it (the one whose origin-pod annotation names it) hasn't ended yet
// (SnapshotSaving). Started and not Ready alone isn't enough: a drained pod and an unhealthy one
// look the same from the API.
func podFrozen(snaps []unstructured.Unstructured, p *unstructured.Unstructured) bool {
	if !PodStarted(*p) || conditionStatus(p.Object, "Ready") == "True" ||
		conditionStatus(p.Object, "PodRestored") == "True" {
		return false
	}
	for i := range snaps {
		if SnapshotOrigin(&snaps[i]) == p.GetName() && SnapshotSaving(&snaps[i]) {
			return true
		}
	}
	return false
}

// refusedRestore is what a live pod's events and PodSnapshots say of its restore (K6;
// RefusedRestore's doc is the rule). refused is true when the pod is a refused restore: its vllm
// container isn't running, and either the pod has GKE's warning that it falls back to a cold start
// (an event of type Warning with the reason GKEPodSnapshotting), or its last run ended StartError and
// its group has a ready PodSnapshot. excused is true — refused pods included — when there was
// something to restore or GKE warned, which excuses the pod's StartError crash loops. GKE's Normal
// events with that reason report a save or a restore that worked, and a pod that came up and runs
// (the restore race) is no refusal any more. A StartError with nothing to restore is a start failure,
// as in v0.3 (under gVisor a real one ends StartError too).
func refusedRestore(s Serving, p *unstructured.Unstructured) (r RefusedRestore, refused, excused bool) {
	events := eventsAbout(s.Events, p.GetName())
	warnedAt, warning, warned := snapshotWarning(events)
	excused = warned || groupSnapshotReady(s.PodSnapshots, p)
	if vllmRunning(p) {
		return RefusedRestore{}, false, excused
	}
	since, failedMsg, ok := firstRefusedFailure(events)
	if !warned {
		term, ran := vllmLastTermination(p)
		if !ran || firstString(term, "reason") != TerminationStartError || !groupSnapshotReady(s.PodSnapshots, p) {
			return RefusedRestore{}, false, excused
		}
		if ok {
			r.Message = failedMsg // the first counted Failed event's
		}
	} else {
		r.WarnedAt, r.Message = warnedAt, warning
	}
	r.Pod = p.GetName()
	if ok {
		r.Since = since
	}
	return r, true, excused
}

// snapshotWarning is the pod's first Warning event with the reason GKEPodSnapshotting (K6), with its
// time and its message collapsed and cut; ok is false without one.
func snapshotWarning(events []unstructured.Unstructured) (time.Time, string, bool) {
	var (
		at      time.Time
		message string
		found   bool
	)
	for i := range events {
		e := &events[i]
		if firstString(e.Object, "reason") != EventPodSnapshotting || firstString(e.Object, "type") != "Warning" {
			continue
		}
		when, _ := eventMoment(e)
		if !found || when.Before(at) {
			at, message, found = when, collapse(firstString(e.Object, "message")), true
		}
	}
	if !found {
		return time.Time{}, "", false
	}
	return at, Cut(message, MaxRefusedMessage), true
}

// firstRefusedFailure is the pod's first Failed event at or after its first Pulled one — an image
// pull's failures come before it and don't count — with its message collapsed and cut; of its first
// Failed event when it has no Pulled one, and nothing when it has neither.
func firstRefusedFailure(events []unstructured.Unstructured) (time.Time, string, bool) {
	var pulled time.Time
	hasPulled := false
	for i := range events {
		e := &events[i]
		if firstString(e.Object, "reason") != "Pulled" {
			continue
		}
		if at, ok := eventMoment(e); ok && (!hasPulled || at.Before(pulled)) {
			pulled, hasPulled = at, true
		}
	}
	var (
		at      time.Time
		message string
		found   bool
	)
	for i := range events {
		e := &events[i]
		if firstString(e.Object, "reason") != "Failed" {
			continue
		}
		when, ok := eventMoment(e)
		if !ok || (hasPulled && when.Before(pulled)) {
			continue
		}
		if !found || when.Before(at) {
			at, message, found = when, collapse(firstString(e.Object, "message")), true
		}
	}
	if !found {
		return time.Time{}, "", false
	}
	return at, Cut(message, MaxRefusedMessage), true
}

// eventMoment is an event's time: its firstTimestamp, or its eventTime when that is empty (K6). ok
// is false when neither parses.
func eventMoment(e *unstructured.Unstructured) (time.Time, bool) {
	if at, ok := timeAt(e, "firstTimestamp"); ok {
		return at, true
	}
	return timeAt(e, "eventTime")
}

// vllmStatus is the pod's vllm container's status, nil when it has none yet.
func vllmStatus(p *unstructured.Unstructured) map[string]any {
	for _, cs := range containerStatuses(p) {
		if firstString(cs, "name") == vllmContainer {
			return cs
		}
	}
	return nil
}

// vllmRunning says whether the pod's vllm container is running: a refused restore's is not (K6). A
// container that has no status yet isn't running either.
func vllmRunning(p *unstructured.Unstructured) bool {
	cs := vllmStatus(p)
	if cs == nil {
		return false
	}
	_, running, _ := unstructured.NestedMap(cs, "state", "running")
	return running
}

// vllmLastTermination is how the pod's vllm container's previous run ended, ok when it has one.
func vllmLastTermination(p *unstructured.Unstructured) (map[string]any, bool) {
	if cs := vllmStatus(p); cs != nil {
		term, ran, _ := unstructured.NestedMap(cs, "lastState", "terminated")
		return term, ran
	}
	return nil, false
}

// groupSnapshotReady says whether the pod's snapshot group has a ready PodSnapshot (K6): there was
// something to restore. The group is the pod's label platform.SnapshotGroupLabel, which GKE copies
// onto the PodSnapshot; a pod without it has none.
func groupSnapshotReady(snaps []unstructured.Unstructured, p *unstructured.Unstructured) bool {
	group := p.GetLabels()[platform.SnapshotGroupLabel]
	if group == "" {
		return false
	}
	for i := range snaps {
		if snaps[i].GetLabels()[platform.SnapshotGroupLabel] == group && SnapshotReady(&snaps[i]) {
			return true
		}
	}
	return false
}

// engineOf says how the pods that make the model Ready began (v0.4, D9): restored when every Ready
// pod among them has PodRestored=True, cold otherwise — one pod that loaded the model itself makes
// the start cold. Only Ready pods count, so a pod above the floor says nothing of it. Without the
// model's snapshots there is no engine: the operator records cold itself.
func engineOf(on bool, pods []livePod) Engine {
	if !on {
		return ""
	}
	for _, lp := range pods {
		if conditionStatus(lp.pod.Object, "Ready") != "True" {
			continue
		}
		if conditionStatus(lp.pod.Object, "PodRestored") != "True" {
			return EngineCold
		}
	}
	return EngineRestored
}

// withSnapshots attaches the frozen pods and the refused restores to a diagnosis (v0.4): every
// diagnosis carries them, whatever it decided of the model — the operator's give-up reads them from
// failed ones too.
func withSnapshots(d Diagnosis, snaps snapState) Diagnosis {
	d.Frozen, d.Refused = snaps.frozen, snaps.refused
	return d
}

// Diagnose says where a model's serving pods are, whether they have failed, and why (D-025). It is
// pure: it reads s and now, and touches nothing. Only the newest pod template's pods count (D-036).
// With a Floor, Ready is that many Ready pods of the newest template, whatever the pods above it do
// (P05 D16); without one, every replica of it.
func Diagnose(s Serving, now time.Time) Diagnosis {
	if s.Deployment == nil {
		return Diagnosis{Stage: StageNode}
	}
	if s.Floor > 0 {
		return diagnoseFloor(s, now)
	}
	return diagnoseAllReplicas(s, now)
}

// diagnoseAllReplicas is D-036's rule, which Floor 0 keeps: ready when every replica of the newest
// template is Ready.
func diagnoseAllReplicas(s Serving, now time.Time) Diagnosis {
	// D-036: until the controller has observed this generation, no status says anything about the
	// new template yet.
	observed, _, _ := unstructured.NestedInt64(s.Deployment.Object, "status", "observedGeneration")
	if observed < s.Deployment.GetGeneration() {
		return Diagnosis{Stage: StageNode}
	}
	want := replicas(s.Deployment)
	updated, _, _ := unstructured.NestedInt64(s.Deployment.Object, "status", "updatedReplicas")
	ready, _, _ := unstructured.NestedInt64(s.Deployment.Object, "status", "readyReplicas")
	total, _, _ := unstructured.NestedInt64(s.Deployment.Object, "status", "replicas")

	live, ended := newestPods(s)
	snaps := snapStateOf(s, live)
	at := liveStages(live, snaps)
	if want > 0 && updated == want && ready == want && total == want {
		// Every pod the Deployment asks for is up: the start's engine is how those pods began.
		d := Diagnosis{Stage: StageReady, Ready: true, Engine: engineOf(s.Snapshots, at)}
		return withSnapshots(d, snaps)
	}

	stage := earliestStage(at)
	fail, retry := firstFailure(at, stage, snaps, s.Events, now)
	if fail != nil {
		return withSnapshots(*fail, snaps)
	}
	return withSnapshots(waitingReason(at, ended, stage, snaps, s.Events, now, retry), snaps)
}

// diagnoseFloor is D16's rule (Serving.Floor > 0): Ready once the floor's pods of the newest
// template are all Ready, whatever the pods above the floor do (docs/design/cli.md, "Which reason
// counts": a scale alone never makes a Ready model not Ready, and a pod above the floor shows in the
// reason at most).
func diagnoseFloor(s Serving, now time.Time) Diagnosis {
	// The Deployment's template has no ReplicaSet of its own — none at all, or the newest one's is
	// another template's — so no pod is its yet: not Ready, stage node. This is where a generation
	// the controller hasn't observed counts: a scale alone changes the generation and not the
	// template, and must not stop a serving model.
	if newestTemplateDiffers(s) {
		return Diagnosis{Stage: StageNode}
	}

	live, ended := newestPods(s)
	snaps := snapStateOf(s, live)
	ordered := floorOrder(liveStages(live, snaps), snaps, s.Events, now)
	floor := ordered[:min(int(s.Floor), len(ordered))] // the floor's pods; the rest are above it
	above := ordered[len(floor):]

	asked := replicas(s.Deployment)
	updated, _, _ := unstructured.NestedInt64(s.Deployment.Object, "status", "updatedReplicas")

	// Ready with the floor's pods all Ready, while the Deployment asks for the floor's worth and its
	// status has that many pods of this template up ("a new template isn't Ready on an old pod"). The
	// engine is how the floor's pods began (v0.4). A pod above the floor gives the reason, if any; it
	// never fails the model.
	if len(live) >= int(s.Floor) && floorReady(floor) && asked >= int64(s.Floor) && updated >= int64(s.Floor) {
		d := Diagnosis{Stage: StageReady, Ready: true, Engine: engineOf(s.Snapshots, floor)}
		for _, lp := range above {
			if r, ok := podReason(lp, snaps, s.Events, now); ok {
				d.Reason, d.Message, d.Pod, d.EventAt, d.Zones = r.Reason, r.Message, r.Pod, r.EventAt, r.Zones
				break
			}
		}
		return withSnapshots(d, snaps)
	}

	// Not ready: today's rules on the floor's pods alone. While the Deployment asks for fewer pods
	// than the floor, or fewer live pods than the floor exist, the model isn't even making up its
	// floor: its stage is node then.
	stage := earliestStage(floor)
	if len(live) < int(s.Floor) || asked < int64(s.Floor) {
		stage = StageNode
	}
	fail, retry := firstFailure(floor, stage, snaps, s.Events, now)
	if fail != nil {
		return withSnapshots(*fail, snaps)
	}
	return withSnapshots(waitingReason(floor, ended, stage, snaps, s.Events, now, retry), snaps)
}

// newestTemplateDiffers says whether the newest ReplicaSet's pod template differs from the
// Deployment's, and true with no ReplicaSet: then no pod is the Deployment's template's yet
// (docs/design/cli.md, "Which reason counts"). The pod-template-hash label is left out of both, as
// the controller itself does when it finds the new ReplicaSet: it marks the template's pods, it
// isn't a difference in the template.
func newestTemplateDiffers(s Serving) bool {
	rs := newestReplicaSet(s.ReplicaSets)
	if rs == nil {
		return true
	}
	want, _, _ := unstructured.NestedMap(s.Deployment.Object, "spec", "template")
	have, _, _ := unstructured.NestedMap(rs.Object, "spec", "template")
	return !reflect.DeepEqual(templateWithoutHash(want), templateWithoutHash(have))
}

// templateWithoutHash copies a pod template without its pod-template-hash label; nothing of s is
// touched. The nested maps are read with plain type assertions: NestedMap hands out a copy, and the
// label has to come off the copy's own tree.
func templateWithoutHash(template map[string]any) map[string]any {
	out := runtime.DeepCopyJSON(template)
	md, _ := out["metadata"].(map[string]any)
	labels, _ := md["labels"].(map[string]any)
	delete(labels, "pod-template-hash")
	return out
}

// replicas is a Deployment's spec.replicas, 1 when it has none.
func replicas(d *unstructured.Unstructured) int64 {
	if n, ok, _ := unstructured.NestedInt64(d.Object, "spec", "replicas"); ok {
		return n
	}
	return 1
}

// newestPods splits the newest pod template's pods into the live and the ended ones (D-036): pods
// of other templates and terminating pods don't count, and a pod in phase Failed or Succeeded has
// ended. With no ReplicaSets, every non-deleted pod counts.
func newestPods(s Serving) (live, ended []*unstructured.Unstructured) {
	hash := ""
	if rs := newestReplicaSet(s.ReplicaSets); rs != nil {
		hash = rs.GetLabels()["pod-template-hash"]
	}
	for i := range s.Pods {
		p := &s.Pods[i]
		if p.GetDeletionTimestamp() != nil {
			continue
		}
		if len(s.ReplicaSets) > 0 && p.GetLabels()["pod-template-hash"] != hash {
			continue
		}
		phase, _, _ := unstructured.NestedString(p.Object, "status", "phase")
		if phase == "Failed" || phase == "Succeeded" {
			ended = append(ended, p)
		} else {
			live = append(live, p)
		}
	}
	return live, ended
}

// newestReplicaSet returns the ReplicaSet with the highest revision annotation, or nil when there
// are none.
func newestReplicaSet(rss []unstructured.Unstructured) *unstructured.Unstructured {
	var newest *unstructured.Unstructured
	for i := range rss {
		rs := &rss[i]
		if newest != nil && revision(rs) <= revision(newest) {
			continue
		}
		newest = rs
	}
	return newest
}

// revision reads a ReplicaSet's revision annotation (an integer string); an unparsable one counts
// as no revision.
func revision(rs *unstructured.Unstructured) int {
	n, err := strconv.Atoi(rs.GetAnnotations()[revisionAnnotation])
	if err != nil {
		return 0
	}
	return n
}

// liveStages pairs the newest template's live pods with the stage each waits at: snapshot for a pod
// frozen while GKE saves it (v0.4, K38), otherwise podStage.
func liveStages(live []*unstructured.Unstructured, snaps snapState) []livePod {
	at := make([]livePod, 0, len(live))
	for _, p := range live {
		stage := podStage(p)
		if snaps.isFrozen(p.GetName()) {
			stage = StageSnapshot
		}
		at = append(at, livePod{pod: p, stage: stage})
	}
	return at
}

// earliestStage is the earliest stage among the pods, node when there are none.
func earliestStage(at []livePod) Stage {
	stage, best := StageNode, stageRank[StageReady]+1 // nothing live yet, so node wins
	for _, lp := range at {
		if stageRank[lp.stage] < best {
			stage, best = lp.stage, stageRank[lp.stage]
		}
	}
	return stage
}

// floorOrder orders the newest template's live pods for the floor (docs/design/cli.md, "Pods above
// the floor"): Ready ones first, then the ones that aren't failing, the furthest along first, then
// the failing ones. The sort is stable: within a group, the API's order stands. A pod is failing
// when containerFailure says Failed — a refused pod's StartError loop doesn't (K6), so it stays
// among the waiting ones.
func floorOrder(at []livePod, snaps snapState, events []unstructured.Unstructured, now time.Time) []livePod {
	const (
		failing = iota // stopped the deploy, or about to
		waiting        // not failing: still getting there
		ready
	)
	type ranked struct {
		lp    livePod
		group int
	}
	keys := make([]ranked, len(at))
	for i, lp := range at {
		group := waiting
		if d, done := containerFailure(lp.pod, lp.stage, snaps, events, now); done && d.Failed {
			group = failing
		}
		if conditionStatus(lp.pod.Object, "Ready") == "True" {
			group = ready
		}
		keys[i] = ranked{lp, group}
	}
	sort.SliceStable(keys, func(i, j int) bool {
		if keys[i].group != keys[j].group {
			return keys[i].group > keys[j].group
		}
		// among the ones that aren't failing, the furthest along first
		return keys[i].group == waiting && stageRank[keys[i].lp.stage] > stageRank[keys[j].lp.stage]
	})
	out := make([]livePod, len(keys))
	for i, k := range keys {
		out[i] = k.lp
	}
	return out
}

// floorReady says whether every pod of the floor is Ready.
func floorReady(floor []livePod) bool {
	for _, lp := range floor {
		if conditionStatus(lp.pod.Object, "Ready") != "True" {
			return false
		}
	}
	return true
}

// firstFailure scans the pods in order for one whose containers stop the deploy (D-026): fail is
// the first failing pod's Diagnosis. An image pull still inside the grace period is no failure: the
// first of those comes back as retry, the ErrImagePull waiting reason, for waiting below. stage is
// the stage both carry.
func firstFailure(at []livePod, stage Stage, snaps snapState, events []unstructured.Unstructured, now time.Time) (fail, retry *Diagnosis) {
	for _, lp := range at {
		d, done := containerFailure(lp.pod, stage, snaps, events, now)
		if !done {
			continue
		}
		if d.Failed {
			return &d, retry
		}
		if retry == nil {
			retry = &d
		}
	}
	return nil, retry
}

// podReason is one live pod's reason, in today's order: a failure, then a scale-up that failed or
// was refused, then (v0.4, K6) a refused restore, then the image pull still inside the grace period,
// then a scale-up under way. A pod above the floor shows the first such reason it has while the
// model stays Ready (docs/design/cli.md, "Pods above the floor").
func podReason(lp livePod, snaps snapState, events []unstructured.Unstructured, now time.Time) (Diagnosis, bool) {
	if d, done := containerFailure(lp.pod, lp.stage, snaps, events, now); done {
		return d, true
	}
	if d, ok := scaleUpReason([]livePod{lp}, events, []string{"FailedScaleUp", "NotTriggerScaleUp"}, ""); ok {
		return d, true
	}
	if r, ok := snaps.refusalOf(lp.pod.GetName()); ok {
		return refusedReason(r, lp.stage), true
	}
	if d, ok := scaleUpReason([]livePod{lp}, events, []string{"TriggeredScaleUp"}, "Autopilot is adding a node"); ok {
		return d, true
	}
	return Diagnosis{}, false
}

// refusedReason is a refused restore as the model's waiting reason (K6): GKE's own name for it,
// never a failure — the operator gives the snapshot up while the deploy keeps waiting.
func refusedReason(r RefusedRestore, stage Stage) Diagnosis {
	return Diagnosis{Stage: stage, Reason: ReasonRestoreRefused, Message: r.Message, Pod: r.Pod}
}

// waitingReason is today's order of the waiting reasons, when nothing failed (D-026); the first
// rule that applies wins. Both readings of Ready share it — all of the newest template's pods, or
// the floor's alone — and the ended pods count as they always did. With the model's snapshots on, a
// refused restore ranks after TerminationByKubelet and before ErrImagePull (v0.4, K6; docs/design/
// cli.md, "Which reason counts").
func waitingReason(at []livePod, ended []*unstructured.Unstructured, stage Stage, snaps snapState,
	events []unstructured.Unstructured, now time.Time, retry *Diagnosis,
) Diagnosis {
	// 1. Autopilot could not or would not add a node for a pod still waiting for one.
	if d, ok := scaleUpReason(at, events, []string{"FailedScaleUp", "NotTriggerScaleUp"}, ""); ok {
		return d
	}
	// 2. A pod of the newest template ended before Ready (a spot reclaim); its ReplicaSet starts
	// another.
	if d, ok := reclaimed(ended, stage); ok {
		return d
	}
	// 3. A restore GKE refused (v0.4, K6): it fell back to a cold start of a pod that had something
	// to restore, or warned that it would. The first refused pod of at gives it.
	for _, lp := range at {
		if r, ok := snaps.refusalOf(lp.pod.GetName()); ok {
			return refusedReason(r, stage)
		}
	}
	// 4. An image pull that has been failing for less than ImagePullGrace.
	if retry != nil {
		return *retry
	}
	// 5. Autopilot is adding a node for a pod still waiting for one.
	if d, ok := scaleUpReason(at, events, []string{"TriggeredScaleUp"}, "Autopilot is adding a node"); ok {
		return d
	}
	return Diagnosis{Stage: stage}
}

// podStage says how far one live pod has got, the earliest stage among its containers: node while
// it has nowhere to run, image while a container is waiting to start for the first time, loading
// once one runs.
func podStage(p *unstructured.Unstructured) Stage {
	if conditionStatus(p.Object, "PodScheduled") != "True" {
		return StageNode
	}
	statuses := containerStatuses(p)
	if len(statuses) == 0 {
		return StageImage
	}
	stage := StageLoading
	for _, cs := range statuses {
		csStage := StageLoading
		if _, waiting, _ := unstructured.NestedMap(cs, "state", "waiting"); waiting {
			restarts, _, _ := unstructured.NestedInt64(cs, "restartCount")
			_, ran, _ := unstructured.NestedMap(cs, "lastState", "terminated")
			if restarts == 0 && !ran {
				csStage = StageImage // a container that has never run is still getting its image
			}
		}
		if stageRank[csStage] < stageRank[stage] {
			stage = csStage
		}
	}
	return stage
}

// containerStatuses lists a pod's container statuses.
func containerStatuses(p *unstructured.Unstructured) []map[string]any {
	statuses, found, _ := unstructured.NestedSlice(p.Object, "status", "containerStatuses")
	if !found {
		return nil
	}
	var out []map[string]any
	for _, s := range statuses {
		if cs, ok := s.(map[string]any); ok {
			out = append(out, cs)
		}
	}
	return out
}

// containerFailure reads one live pod's containers. A container waiting on a reason that fails the
// deploy gives its Diagnosis (done with Failed); an image pull still inside ImagePullGrace gives
// the ErrImagePull waiting reason (done without Failed); a container crashed twice or more with a
// non-zero last exit and a BackOff event fails even while running between crashes (D15); anything
// else is not done. With the model's snapshots on, a refused pod's crash loop whose last run ended
// StartError is not done either (K6): GKE refused its restore and is falling back to a cold start —
// the operator gives the snapshot up, and a StartError with nothing to restore still fails.
func containerFailure(p *unstructured.Unstructured, stage Stage, snaps snapState, events []unstructured.Unstructured,
	now time.Time,
) (d Diagnosis, done bool) {
	for _, cs := range containerStatuses(p) {
		waiting, found, _ := unstructured.NestedMap(cs, "state", "waiting")
		if !found {
			continue
		}
		msg := collapse(firstString(waiting, "message"))
		switch firstString(waiting, "reason") {
		case "CrashLoopBackOff":
			d = Diagnosis{Stage: stage, Failed: true, Reason: ReasonCrashLoop, Message: msg, Pod: p.GetName()}
			if term, ok, _ := unstructured.NestedMap(cs, "lastState", "terminated"); ok {
				t := Termination{Reason: firstString(term, "reason")}
				if code, ok := intValue(term["exitCode"]); ok {
					t.ExitCode = int32(code)
				}
				d.Last = &t
			}
			if startErrorLoop(snaps, p, d.Last) {
				continue // a refused restore's StartError is no failure (K6)
			}
			return d, true
		case "InvalidImageName":
			return Diagnosis{Stage: stage, Failed: true, Reason: ReasonInvalidImage, Message: msg, Pod: p.GetName()}, true
		case "CreateContainerConfigError":
			return Diagnosis{Stage: stage, Failed: true, Reason: ReasonCreateConfig, Message: msg, Pod: p.GetName()}, true
		case "CreateContainerError":
			return Diagnosis{Stage: stage, Failed: true, Reason: ReasonCreateContainer, Message: msg, Pod: p.GetName()}, true
		case "ErrImagePull", "ImagePullBackOff":
			return imagePull(p, msg, stage, eventsAbout(events, p.GetName()), now), true
		}
	}
	// D15's earlier catch: a container that has crashed twice or more, whose last run failed, and
	// whose pod has a BackOff event, is a CrashLoopBackOff even while it runs between crashes (GKE
	// first shows the waiting reason at the third back-off). A container already waiting above
	// keeps that result.
	for _, cs := range containerStatuses(p) {
		term, ran, _ := unstructured.NestedMap(cs, "lastState", "terminated")
		if !ran {
			continue
		}
		restarts, _, _ := unstructured.NestedInt64(cs, "restartCount")
		code, ok := intValue(term["exitCode"])
		if restarts < 2 || !ok || code == 0 {
			continue
		}
		if startErrorLoop(snaps, p, &Termination{Reason: firstString(term, "reason")}) {
			continue // a refused restore's StartError is no failure (K6)
		}
		ev := latestEvent(eventsAbout(events, p.GetName()), func(o map[string]any) bool {
			return o["reason"] == "BackOff"
		})
		if ev == nil {
			continue
		}
		d = Diagnosis{Stage: stage, Failed: true, Reason: ReasonCrashLoop,
			Message: collapse(firstString(ev.Object, "message")), Pod: p.GetName()}
		t := Termination{Reason: firstString(term, "reason")}
		if code, ok := intValue(term["exitCode"]); ok {
			t.ExitCode = int32(code)
		}
		d.Last = &t
		return d, true
	}
	return Diagnosis{}, false
}

// startErrorLoop says whether a crash loop's StartError is no failure (K6): only for a pod with
// something to restore or GKE's warning (snaps.excuses), and only when its last run ended
// StartError — a loop of another reason, or a pod with nothing to restore, fails as in v0.3.
func startErrorLoop(snaps snapState, p *unstructured.Unstructured, last *Termination) bool {
	if last == nil || last.Reason != TerminationStartError {
		return false
	}
	return snaps.excuses(p.GetName())
}

// imagePull classifies a pod whose image pull is failing. The message is the registry's own error:
// the latest Failed event that starts with "Failed to pull image", else the container's waiting
// message. The pull fails the deploy once it has been failing for ImagePullGrace, counted from the
// pod's first Failed event; before that it is the ErrImagePull waiting reason and deploy keeps
// waiting (D-026).
func imagePull(p *unstructured.Unstructured, waitingMsg string, stage Stage,
	events []unstructured.Unstructured, now time.Time,
) Diagnosis {
	msg := waitingMsg
	if ev := latestEvent(events, func(o map[string]any) bool {
		return o["reason"] == "Failed" && strings.HasPrefix(firstString(o, "message"), pullEventPrefix)
	}); ev != nil {
		msg = collapse(firstString(ev.Object, "message"))
	}
	if first, ok := earliestFailed(events); ok && now.Sub(first) >= ImagePullGrace {
		return Diagnosis{Stage: stage, Failed: true, Reason: ReasonImagePull, Message: msg, Pod: p.GetName()}
	}
	return Diagnosis{Stage: stage, Reason: ReasonPullRetry, Message: msg, Pod: p.GetName()}
}

// scaleUpReason reports a live pod that is still waiting for its node with an Autopilot scale-up
// event about it, the latest by lastTimestamp; a scheduled pod's scale-up events are stale, and
// FailedScheduling events never count. fixedMsg replaces the event's message when set
// (TriggeredScaleUp: Autopilot's own text is a list of instance groups). A scale-up that failed or
// was refused carries the event's time and, for a FailedScaleUp, the zones its message names (V5):
// the operator matches the autoscaler's log with them.
func scaleUpReason(live []livePod, events []unstructured.Unstructured, reasons []string, fixedMsg string) (Diagnosis, bool) {
	for _, lp := range live {
		if lp.stage != StageNode {
			continue
		}
		ev := latestEvent(eventsAbout(events, lp.pod.GetName()), func(o map[string]any) bool {
			for _, r := range reasons {
				if o["reason"] == r {
					return true
				}
			}
			return false
		})
		if ev == nil {
			continue
		}
		reason := firstString(ev.Object, "reason")
		msg := collapse(firstString(ev.Object, "message"))
		if fixedMsg != "" {
			msg = fixedMsg
		}
		d := Diagnosis{Stage: lp.stage, Reason: Reason(reason), Message: msg, Pod: lp.pod.GetName()}
		if d.Reason == ReasonScaleUpFailed || d.Reason == ReasonNoScaleUp {
			d.EventAt, _ = timeAt(ev, "lastTimestamp")
			if d.Reason == ReasonScaleUpFailed {
				d.Zones = scaleUpZones(firstString(ev.Object, "message"))
			}
		}
		return d, true
	}
	return Diagnosis{}, false
}

// scaleUpZones reads a FailedScaleUp message's zones, in its order: "Node scale up in zones
// us-central1-b, us-central1-a associated with this pod failed: …". No such text: nil.
func scaleUpZones(msg string) []string {
	const (
		mark   = "Node scale up in zones "
		ending = " associated with this pod failed"
	)
	at := strings.Index(msg, mark)
	if at < 0 {
		return nil
	}
	list := msg[at+len(mark):]
	end := strings.Index(list, ending)
	if end < 0 {
		return nil
	}
	var zones []string
	for _, zone := range strings.Split(list[:end], ",") {
		if zone = strings.TrimSpace(zone); zone != "" {
			zones = append(zones, zone)
		}
	}
	return zones
}

// reclaimed reports an ended pod the kubelet disrupted before it was Ready (its DisruptionTarget
// condition): a spot reclaim, whose GPU node is gone; the ReplicaSet starts another.
func reclaimed(ended []*unstructured.Unstructured, stage Stage) (Diagnosis, bool) {
	for _, p := range ended {
		conds, found, _ := unstructured.NestedSlice(p.Object, "status", "conditions")
		if !found {
			continue
		}
		for _, c := range conds {
			cond, ok := c.(map[string]any)
			if !ok || cond["type"] != "DisruptionTarget" || cond["status"] != "True" {
				continue
			}
			return Diagnosis{Stage: stage, Reason: ReasonReclaimed,
				Message: collapse(firstString(cond, "message")), Pod: p.GetName()}, true
		}
	}
	return Diagnosis{}, false
}

// eventsAbout keeps an object's events. The API server would filter by field selector; Serving
// reads the namespace's whole list (the fake ignores selectors), so Diagnose filters by
// involvedObject itself.
func eventsAbout(events []unstructured.Unstructured, name string) []unstructured.Unstructured {
	var out []unstructured.Unstructured
	for i := range events {
		if about, _, _ := unstructured.NestedString(events[i].Object, "involvedObject", "name"); about == name {
			out = append(out, events[i])
		}
	}
	return out
}

// latestEvent returns the event with the greatest lastTimestamp among those that match, nil when
// none does. An event without a parsable lastTimestamp counts as the oldest.
func latestEvent(events []unstructured.Unstructured, match func(map[string]any) bool) *unstructured.Unstructured {
	var latest *unstructured.Unstructured
	best := time.Time{}
	for i := range events {
		if !match(events[i].Object) {
			continue
		}
		at, _ := timeAt(&events[i], "lastTimestamp")
		if latest == nil || at.After(best) {
			latest, best = &events[i], at
		}
	}
	return latest
}

// earliestFailed returns the earliest firstTimestamp among the events with reason Failed: when an
// image pull has been failing since.
func earliestFailed(events []unstructured.Unstructured) (time.Time, bool) {
	var first time.Time
	found := false
	for i := range events {
		if events[i].Object["reason"] != "Failed" {
			continue
		}
		at, ok := timeAt(&events[i], "firstTimestamp")
		if !ok {
			continue
		}
		if !found || at.Before(first) {
			first, found = at, true
		}
	}
	return first, found
}

// timeAt parses an event's RFC3339 timestamp field (a metav1.Time as stored in an unstructured
// object); ok is false when it is absent or null.
func timeAt(u *unstructured.Unstructured, field string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339, firstString(u.Object, field))
	return t, err == nil
}

// collapse trims a Kubernetes message to one line without cutting it: the CLI cuts its one-line
// reason output, the diagnosis keeps the whole message (an image error's cause comes at its end).
func collapse(msg string) string {
	return strings.Join(strings.Fields(msg), " ")
}

// intValue reads an integer the API machinery decoded (int64 in unstructured objects, float64 in
// hand-built ones).
func intValue(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	}
	return 0, false
}
