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
)

// revisionAnnotation is how a Deployment's ReplicaSets are ordered: the highest revision is the
// newest pod template.
const revisionAnnotation = "deployment.kubernetes.io/revision"

// pullEventPrefix marks the kubelet event carrying the registry's own pull error.
const pullEventPrefix = "Failed to pull image"

// stageRank orders the stages by how early in a pod's start-up they are.
var stageRank = map[Stage]int{StageNode: 0, StageImage: 1, StageLoading: 2, StageReady: 3}

// livePod is a live pod of the newest template, with the stage it is waiting at.
type livePod struct {
	pod   *unstructured.Unstructured
	stage Stage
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
	if want > 0 && updated == want && ready == want && total == want {
		return Diagnosis{Stage: StageReady, Ready: true}
	}

	live, ended := newestPods(s)
	at := liveStages(live)
	stage := earliestStage(at)
	fail, retry := firstFailure(at, stage, s.Events, now)
	if fail != nil {
		return *fail
	}
	return waitingReason(at, ended, stage, s.Events, now, retry)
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
	ordered := floorOrder(liveStages(live), s.Events, now)
	floor := ordered[:min(int(s.Floor), len(ordered))] // the floor's pods; the rest are above it
	above := ordered[len(floor):]

	asked := replicas(s.Deployment)
	updated, _, _ := unstructured.NestedInt64(s.Deployment.Object, "status", "updatedReplicas")

	// Ready with the floor's pods all Ready, while the Deployment asks for the floor's worth and its
	// status has that many pods of this template up ("a new template isn't Ready on an old pod"). A
	// pod above the floor gives the reason, if any; it never fails the model.
	if len(live) >= int(s.Floor) && floorReady(floor) && asked >= int64(s.Floor) && updated >= int64(s.Floor) {
		d := Diagnosis{Stage: StageReady, Ready: true}
		for _, lp := range above {
			if r, ok := podReason(lp, s.Events, now); ok {
				d.Reason, d.Message, d.Pod, d.EventAt, d.Zones = r.Reason, r.Message, r.Pod, r.EventAt, r.Zones
				break
			}
		}
		return d
	}

	// Not ready: today's rules on the floor's pods alone. While the Deployment asks for fewer pods
	// than the floor, or fewer live pods than the floor exist, the model isn't even making up its
	// floor: its stage is node then.
	stage := earliestStage(floor)
	if len(live) < int(s.Floor) || asked < int64(s.Floor) {
		stage = StageNode
	}
	fail, retry := firstFailure(floor, stage, s.Events, now)
	if fail != nil {
		return *fail
	}
	return waitingReason(floor, ended, stage, s.Events, now, retry)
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

// liveStages pairs the newest template's live pods with the stage each waits at.
func liveStages(live []*unstructured.Unstructured) []livePod {
	at := make([]livePod, 0, len(live))
	for _, p := range live {
		at = append(at, livePod{pod: p, stage: podStage(p)})
	}
	return at
}

// earliestStage is the earliest stage among the pods, node when there are none.
func earliestStage(at []livePod) Stage {
	stage, best := StageNode, stageRank[StageLoading]+1 // nothing live yet, so node wins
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
// when containerFailure says Failed.
func floorOrder(at []livePod, events []unstructured.Unstructured, now time.Time) []livePod {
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
		if d, done := containerFailure(lp.pod, lp.stage, events, now); done && d.Failed {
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
func firstFailure(at []livePod, stage Stage, events []unstructured.Unstructured, now time.Time) (fail, retry *Diagnosis) {
	for _, lp := range at {
		d, done := containerFailure(lp.pod, stage, events, now)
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
// was refused, then the image pull still inside the grace period, then a scale-up under way. A pod
// above the floor shows the first such reason it has while the model stays Ready
// (docs/design/cli.md, "Pods above the floor").
func podReason(lp livePod, events []unstructured.Unstructured, now time.Time) (Diagnosis, bool) {
	if d, done := containerFailure(lp.pod, lp.stage, events, now); done {
		return d, true
	}
	if d, ok := scaleUpReason([]livePod{lp}, events, []string{"FailedScaleUp", "NotTriggerScaleUp"}, ""); ok {
		return d, true
	}
	if d, ok := scaleUpReason([]livePod{lp}, events, []string{"TriggeredScaleUp"}, "Autopilot is adding a node"); ok {
		return d, true
	}
	return Diagnosis{}, false
}

// waitingReason is today's order of the waiting reasons, when nothing failed (D-026); the first
// rule that applies wins. Both readings of Ready share it — all of the newest template's pods, or
// the floor's alone — and the ended pods count as they always did.
func waitingReason(at []livePod, ended []*unstructured.Unstructured, stage Stage,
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
	// 3. An image pull that has been failing for less than ImagePullGrace.
	if retry != nil {
		return *retry
	}
	// 4. Autopilot is adding a node for a pod still waiting for one.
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
// else is not done.
func containerFailure(p *unstructured.Unstructured, stage Stage, events []unstructured.Unstructured,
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
