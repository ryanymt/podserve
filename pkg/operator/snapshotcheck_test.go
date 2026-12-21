package operator_test

// Parked spine test (P06 T20) for T11: `git mv` it to pkg/operator/snapshotcheck_test.go, unchanged. What
// the operator refuses of a model's Pod snapshots, and the engine a start records
// (docs/design/operator.md "Pod snapshots", steps 4, 5 and 9; P06 D9, K35, K38).

import (
	"context"
	"fmt"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

const snapshotBucket = "podserve-snapshots-1c7cd944c28c"

// snapshotPlatform gives the platform ConfigMap a snapshot bucket ("" for none, a v0.3 ConfigMap) and the
// platform's default for spec.snapshots.
func (h *harness) snapshotPlatform(bucket string, platformDefault bool) {
	h.t.Helper()
	cm, err := h.cluster.Get(kube.ConfigMaps, ns, platform.ConfigMapName)
	if err != nil {
		h.t.Fatal(err)
	}
	data, _, _ := unstructured.NestedStringMap(cm.Object, "data")
	delete(data, platform.KeySnapshotBucket)
	delete(data, platform.KeyPodSnapshots)
	if bucket != "" {
		data[platform.KeySnapshotBucket] = bucket
	}
	if platformDefault {
		data[platform.KeyPodSnapshots] = "true"
	}
	if err := unstructured.SetNestedStringMap(cm.Object, data, "data"); err != nil {
		h.t.Fatal(err)
	}
	if err := h.cluster.Tracker().Update(kube.ConfigMaps, cm, ns); err != nil {
		h.t.Fatal(err)
	}
	h.cluster.ClearActions()
}

// snapshots sets spec.snapshots: nil leaves it unset.
func snapshots(v *bool) func(*v1alpha1.ModelService) {
	return func(ms *v1alpha1.ModelService) { ms.Spec.Snapshots = v }
}

func yes() *bool { v := true; return &v }
func no() *bool  { v := false; return &v }

// failure is the model's failure after two passes (the attempt, then the checks and the plan), nil when it
// has none.
func (h *harness) failureAfterTwo(name string) *v1alpha1.Failure {
	h.t.Helper()
	h.reconcile(name)
	h.reconcile(name)
	st := h.status(name)
	if st.Failure != nil && st.Phase != v1alpha1.PhaseFailed {
		h.t.Errorf("%s: a failure in phase %s", name, st.Phase)
	}
	return st.Failure
}

func TestSnapshotsWithoutABucketAreInvalid(t *testing.T) {
	p := newPoolHarness(t) // a v0.3 ConfigMap: no snapshot bucket
	p.apply(qwen, qwenSource, snapshots(yes()))
	f := p.failureAfterTwo(qwen)
	if f == nil || f.Kind != v1alpha1.FailureInvalid || f.Message != operator.MsgNoSnapshotBucket {
		t.Errorf("spec.snapshots true, no bucket: failure %+v; want Invalid, %q", f, operator.MsgNoSnapshotBucket)
	}
	if hasObject(p.cluster, kube.Jobs, platform.FetchJobName("Qwen/Qwen3-8B", sha8)) {
		t.Error("an invalid model fetches nothing")
	}
	for name, v := range map[string]*bool{"unset": nil, "false": no()} {
		q := newPoolHarness(t)
		q.apply(qwen, qwenSource, snapshots(v))
		if f := q.failureAfterTwo(qwen); f != nil {
			t.Errorf("spec.snapshots %s, no bucket: failure %+v; want none", name, f)
		}
	}
}

func TestSnapshotsNeedTheCluster(t *testing.T) {
	gv := kube.PodSnapshots.GroupVersion().String()
	cases := []struct {
		name            string
		spec            *bool
		platformDefault bool
		invalid         bool
	}{
		{"spec true", yes(), false, true},
		{"spec unset, the platform's default on", nil, true, true},
		{"spec unset, the platform's default off", nil, false, false},
		{"spec false, the platform's default on", no(), true, false},
	}
	for _, c := range cases {
		p := newPoolHarness(t)
		p.snapshotPlatform(snapshotBucket, c.platformDefault)
		delete(p.disco.served, gv)
		p.apply(qwen, qwenSource, snapshots(c.spec))
		f := p.failureAfterTwo(qwen)
		switch {
		case c.invalid && (f == nil || f.Kind != v1alpha1.FailureInvalid || f.Message != operator.MsgNoPodSnapshots):
			t.Errorf("%s, a cluster without Pod snapshots: failure %+v; want Invalid, %q", c.name, f, operator.MsgNoPodSnapshots)
		case !c.invalid && f != nil:
			t.Errorf("%s, a cluster without Pod snapshots: failure %+v; want none", c.name, f)
		}
		asked := false
		for _, a := range p.disco.asked {
			asked = asked || a == gv
		}
		if !c.invalid && asked {
			t.Errorf("%s: a model that asks for no snapshots asked discovery about %s", c.name, gv)
		}
	}
	// Served: no failure.
	p := newPoolHarness(t)
	p.snapshotPlatform(snapshotBucket, false)
	p.apply(qwen, qwenSource, snapshots(yes()))
	if f := p.failureAfterTwo(qwen); f != nil {
		t.Errorf("a cluster with Pod snapshots: failure %+v; want none", f)
	}
}

func TestSnapshotsOnTwoGPUsAreRefused(t *testing.T) {
	const name, source, repo = "qwen3-14b", "hf://Qwen/Qwen3-14B", "Qwen/Qwen3-14B"
	p := newPoolHarness(t)
	p.snapshotPlatform(snapshotBucket, false)
	p.apply(name, source, snapshots(yes()))
	f := p.failureAfterTwo(name)
	want := modelservice.Refusal{Code: modelservice.SnapshotsOneGPUCode, Message: fmt.Sprintf(modelservice.SnapshotsRefusalMessage, 2)}.Line(repo)
	if f == nil || f.Kind != v1alpha1.FailureRefused || f.Message != want {
		t.Errorf("spec.snapshots true on two GPUs: failure %+v; want Refused, %q", f, want)
	}
	if st := p.status(name); st.Profile != nil || st.ResolvedRevision != "" {
		t.Errorf("a refused plan is not recorded: profile %+v, revision %q", st.Profile, st.ResolvedRevision)
	}
	// The platform's default doesn't apply to it: no refusal, and no snapshots.
	q := newPoolHarness(t)
	q.snapshotPlatform(snapshotBucket, true)
	q.apply(name, source, nil)
	if f := q.failureAfterTwo(name); f != nil {
		t.Errorf("the platform's default on two GPUs: failure %+v; want none", f)
	}
}

// restorePods gives every pod of the model GKE's PodRestored=True condition.
func (h *harness) restorePods() {
	h.t.Helper()
	s, err := h.r.Kube.Serving(context.Background(), qwen)
	if err != nil {
		h.t.Fatal(err)
	}
	for i := range s.Pods {
		pod := s.Pods[i].DeepCopy()
		conds, _, _ := unstructured.NestedSlice(pod.Object, "status", "conditions")
		conds = append(conds, map[string]any{"type": "PodRestored", "status": "True"})
		if err := unstructured.SetNestedSlice(pod.Object, conds, "status", "conditions"); err != nil {
			h.t.Fatal(err)
		}
		if err := h.cluster.Tracker().Update(kube.Pods, pod, ns); err != nil {
			h.t.Fatal(err)
		}
	}
	h.cluster.ClearActions()
}

// toReadyWith is toReady, the pods given PodRestored=True when restored is true.
func (h *harness) toReadyWith(mutate func(*v1alpha1.ModelService), restored bool) {
	h.t.Helper()
	h.toServing(qwen, qwenSource, mutate)
	h.reconcile(qwen)
	if err := h.cluster.SetServingPods(ns, qwen, fakekube.StageReady); err != nil {
		h.t.Fatal(err)
	}
	if restored {
		h.restorePods()
	}
	if err := h.cluster.SetGatewayAddress(ns, platform.GatewayName, gatewayAddr); err != nil {
		h.t.Fatal(err)
	}
	h.settle()
	h.checkRole()
}

func TestStartRecordsItsEngine(t *testing.T) {
	cases := []struct {
		name     string
		bucket   string
		spec     *bool
		restored bool
		want     v1alpha1.StartEngine
	}{
		{"snapshots off", "", nil, false, v1alpha1.EngineCold},
		// Without snapshots, Diagnose reads no PodRestored: the start is cold whatever the pod says.
		{"snapshots off, a pod that says restored", "", nil, true, v1alpha1.EngineCold},
		{"snapshots on, a cold pod", snapshotBucket, yes(), false, v1alpha1.EngineCold},
		{"snapshots on, a restored pod", snapshotBucket, yes(), true, v1alpha1.EngineRestored},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newPoolHarness(t)
			p.snapshotPlatform(c.bucket, false)
			p.toReadyWith(snapshots(c.spec), c.restored)
			st := p.status(qwen)
			if st.LastStart == nil || st.LastStart.ReadyAt == nil || st.LastStart.Engine != c.want {
				t.Fatalf("lastStart %+v; want a finished start, engine %q", st.LastStart, c.want)
			}
			// A Ready model's later passes leave the record as it is.
			p.pass(30 * time.Second)
			if got := p.status(qwen).LastStart.Engine; got != c.want {
				t.Errorf("a later pass: engine %q, want %q", got, c.want)
			}
		})
	}
}

// A start still under way, or one that failed, has no engine.
func TestUnfinishedStartHasNoEngine(t *testing.T) {
	p := newPoolHarness(t)
	p.snapshotPlatform(snapshotBucket, false)
	p.toServing(qwen, qwenSource, snapshots(yes()))
	p.reconcile(qwen)
	p.pods(fakekube.StageLoading)
	p.pass(5 * time.Second)
	if st := p.status(qwen); st.LastStart == nil || st.LastStart.Engine != "" {
		t.Errorf("a start under way: lastStart %+v; want one with no engine", st.LastStart)
	}
}
