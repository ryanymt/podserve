package operator_test

// Parked spine test (P06 K42, the pre-live review) for T23: `git mv` it to pkg/operator/snapshot_k42_test.go,
// unchanged. Two cases the snapshot give-up got wrong (docs/design/operator.md "Pod snapshots"): a finished pod
// (a spot reclaim or an eviction leaves it listed in phase Failed, with no deletionTimestamp, until it is
// garbage-collected) is gone, not live; and a pass whose PodSnapshot list failed doesn't fail the model on a
// StartError crash loop, which may be an excused one (K6). It uses snapshot_test.go's helpers.

import (
	"context"
	"errors"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

// A spot reclaim during loading: the pod is listed in phase Failed until it is garbage-collected, and GKE marks
// its PodSnapshot failed (it went before its trigger). It is gone: its failed object is deleted and nothing is
// given up, as for a pod no longer listed.
func TestFailedSnapshotOfAFinishedPodGivesNothingUp(t *testing.T) {
	for _, phase := range []string{"Failed", "Succeeded"} {
		t.Run(phase, func(t *testing.T) {
			logs := captureLogs(t)
			p := snapHarness(t, withTimeout("30m", nil))
			p.pods(fakekube.StageLoading)
			live := p.podNames()[0]
			finished := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Pod",
				"metadata": map[string]any{"name": qwen + "-reclaimed", "namespace": ns,
					"labels": map[string]any{platform.ModelLabel: qwen, platform.SnapshotGroupLabel: p.group()}},
				"status": map[string]any{"phase": phase, "reason": "Terminated",
					"message": "Pod was terminated in response to imminent node shutdown."}}}
			if err := p.cluster.Add(kube.Pods, finished); err != nil {
				t.Fatal(err)
			}
			p.addSnapshot("s0", p.group(), qwen+"-reclaimed", "failed")
			p.addSnapshot("s1", p.group(), live, "saving")
			p.pass(5 * time.Second)
			p.pass(5 * time.Second)
			if p.policy() == nil {
				t.Error("the policy was deleted: a finished pod's failed save gave the snapshot up")
			}
			if p.hasSnapshot("s0") || !p.hasSnapshot("s1") {
				t.Errorf("s0 (failed, its pod finished) %v, s1 (the live pod's) %v; want s0 deleted, s1 kept",
					p.hasSnapshot("s0"), p.hasSnapshot("s1"))
			}
			if it := p.snapshotItem(); it == nil || it.State != v1alpha1.CachePending {
				t.Errorf("snapshot item %+v; want pending", it)
			}
			if n := logs.count(operator.LogSnapshotGaveUp); n != 0 {
				t.Errorf("%d LogSnapshotGaveUp lines, want none", n)
			}
		})
	}
}

// A finished pod isn't a live origin for the item either: a saving PodSnapshot of a pod in phase Failed is no
// pending save.
func TestSavingSnapshotOfAFinishedPodIsNotPending(t *testing.T) {
	p := snapHarness(t, withTimeout("30m", nil))
	p.pods(fakekube.StageLoading)
	finished := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": qwen + "-evicted", "namespace": ns,
			"labels": map[string]any{platform.ModelLabel: qwen, platform.SnapshotGroupLabel: p.group()}},
		"status": map[string]any{"phase": "Failed", "reason": "Evicted"}}}
	if err := p.cluster.Add(kube.Pods, finished); err != nil {
		t.Fatal(err)
	}
	p.addSnapshot("s0", p.group(), qwen+"-evicted", "saving")
	p.pass(5 * time.Second)
	if it := p.snapshotItem(); it == nil || it.State != v1alpha1.CacheAbsent {
		t.Errorf("snapshot item %+v; want absent", it)
	}
}

// crashLooping turns pod i's refused restore (refusePod, no warning) into a crash loop as the kubelet shows one
// between attempts: CrashLoopBackOff, its last run StartError (128), with a BackOff event.
func crashLooping(t *testing.T, p *poolHarness, i int) string {
	t.Helper()
	now := p.clock.now
	name := p.refusePod(i, now.Add(-time.Minute), time.Time{})
	s, err := p.r.Kube.Serving(context.Background(), qwen)
	if err != nil {
		t.Fatal(err)
	}
	for _, pod := range s.Pods {
		if pod.GetName() != name {
			continue
		}
		pod := pod.DeepCopy()
		cs, _, _ := unstructured.NestedSlice(pod.Object, "status", "containerStatuses")
		c := cs[0].(map[string]any)
		c["state"] = map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff",
			"message": `back-off 40s restarting failed container=vllm pod=` + name}}
		if err := unstructured.SetNestedSlice(pod.Object, []any{c}, "status", "containerStatuses"); err != nil {
			t.Fatal(err)
		}
		if err := p.cluster.Tracker().Update(kube.Pods, pod, ns); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.cluster.Add(kube.Events, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Event", "metadata": map[string]any{"name": name + ".backoff", "namespace": ns},
		"involvedObject": map[string]any{"kind": "Pod", "namespace": ns, "name": name},
		"reason":         "BackOff", "type": "Warning", "message": "Back-off restarting failed container vllm in pod " + name,
		"count": int64(3), "firstTimestamp": now.Add(-50 * time.Second).UTC().Format(time.RFC3339),
		"lastTimestamp": now.UTC().Format(time.RFC3339),
	}}); err != nil {
		t.Fatal(err)
	}
	p.cluster.ClearActions()
	return name
}

// A restore of a pod whose group has a ready PodSnapshot ends StartError and crash-loops: excused (K6), the model
// waits. On a pass whose PodSnapshot list fails, Diagnose can't see the ready snapshot; the pass must not fail the
// model on that StartError loop, and once the list reads again the loop is excused as before.
func TestAListErrorDoesNotFailAnExcusedStartError(t *testing.T) {
	p := snapHarness(t, withTimeout("30m", nil))
	p.pods(fakekube.StageLoading)
	p.addSnapshot("s0", p.group(), "the-first-pod", "ready")
	crashLooping(t, p, 0)
	p.pass(5 * time.Second)
	if ph := p.status(qwen).Phase; ph == v1alpha1.PhaseFailed {
		t.Fatalf("phase %s with the list read; want the StartError loop excused", ph)
	}
	fail := true
	p.cluster.PrependReactor("list", "podsnapshots", func(k8stesting.Action) (bool, runtime.Object, error) {
		if fail {
			return true, nil, errors.New("the API server is busy")
		}
		return false, nil, nil
	})
	if _, err := p.r.Reconcile(context.Background(), qwen); err != nil {
		t.Fatalf("Reconcile: %v; want the pass to go on", err)
	}
	if ph := p.status(qwen).Phase; ph == v1alpha1.PhaseFailed {
		t.Errorf("phase %s after a pass whose PodSnapshot list failed; want the StartError loop not to fail the model", ph)
	}
	fail = false
	p.pass(5 * time.Second)
	if ph := p.status(qwen).Phase; ph == v1alpha1.PhaseFailed {
		t.Errorf("phase %s once the list reads again; want the loop excused", ph)
	}
}

// The other side: with the list failing, a crash loop that didn't end StartError fails the model as in v0.3.
func TestAListErrorStillFailsAnotherCrashLoop(t *testing.T) {
	p := snapHarness(t, withTimeout("30m", nil))
	p.pods(fakekube.StageLoading)
	name := crashLooping(t, p, 0)
	s, err := p.r.Kube.Serving(context.Background(), qwen)
	if err != nil {
		t.Fatal(err)
	}
	for _, pod := range s.Pods {
		if pod.GetName() != name {
			continue
		}
		pod := pod.DeepCopy()
		cs, _, _ := unstructured.NestedSlice(pod.Object, "status", "containerStatuses")
		c := cs[0].(map[string]any)
		c["lastState"] = map[string]any{"terminated": map[string]any{"reason": "Error", "exitCode": int64(1)}}
		if err := unstructured.SetNestedSlice(pod.Object, []any{c}, "status", "containerStatuses"); err != nil {
			t.Fatal(err)
		}
		if err := p.cluster.Tracker().Update(kube.Pods, pod, ns); err != nil {
			t.Fatal(err)
		}
	}
	p.cluster.PrependReactor("list", "podsnapshots", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the API server is busy")
	})
	if _, err := p.r.Reconcile(context.Background(), qwen); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if ph := p.status(qwen).Phase; ph != v1alpha1.PhaseFailed {
		t.Errorf("phase %s; want Failed: an Error crash loop fails the model whatever the list did", ph)
	}
}
