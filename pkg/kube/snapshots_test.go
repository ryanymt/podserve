package kube_test

// GKE's Pod snapshot objects as T1 recorded them on CPU nodes, one container per pod, 2026-12-20
// (testdata/kube/snapshots/, README.md there): what a PodSnapshot says of its save, and the reads and
// deletes on the fake cluster. Spine (P06 T20).

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/config/crd"
	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/render"
)

const snapshotsDir = "../../testdata/kube/snapshots"

// recordedSnapshot is the one PodSnapshot of a fixture.
func recordedSnapshot(t *testing.T, state string) *unstructured.Unstructured {
	t.Helper()
	items := recordedObjects(t, filepath.Join(snapshotsDir, state+".snaps.json"))
	if len(items) != 1 {
		t.Fatalf("%s: %d PodSnapshots, want 1", state, len(items))
	}
	return &items[0]
}

func TestPodSnapshotStates(t *testing.T) {
	cases := []struct {
		state                 string
		saving, ready, failed bool
		origin                string
	}{
		// The pod is frozen: GKE made the object at the pod's creation, and the save hasn't ended.
		{state: "mid-snapshot", saving: true, origin: "f1-56c957ff8c-44mc7"},
		{state: "cold-saved", ready: true, origin: "f1-56c957ff8c-44mc7"},
		// A restored pod's snapshot is still the saved pod's: a restore makes none of its own.
		{state: "restored", ready: true, origin: "f1-56c957ff8c-44mc7"},
		// The storage config named a bucket GKE can't write: Checkpoint=False/Failed, kept for ever.
		{state: "snapshot-refused", failed: true, origin: "f2-6bc75b756d-kxspb"},
		{state: "restore-refused", ready: true, origin: "f3-7f8fcf464b-ggrnw"},
	}
	for _, c := range cases {
		t.Run(c.state, func(t *testing.T) {
			u := recordedSnapshot(t, c.state)
			if got := kube.SnapshotSaving(u); got != c.saving {
				t.Errorf("SnapshotSaving = %v, want %v", got, c.saving)
			}
			if got := kube.SnapshotReady(u); got != c.ready {
				t.Errorf("SnapshotReady = %v, want %v", got, c.ready)
			}
			failed, msg := kube.SnapshotFailed(u)
			if failed != c.failed {
				t.Errorf("SnapshotFailed = %v, want %v", failed, c.failed)
			}
			if failed && (msg == "" || len([]rune(msg)) > kube.MaxRefusedMessage || strings.ContainsAny(msg, "\n\t")) {
				t.Errorf("SnapshotFailed's message = %q: want one line of at most %d characters", msg, kube.MaxRefusedMessage)
			}
			if !failed && msg != "" {
				t.Errorf("SnapshotFailed's message = %q without a failure", msg)
			}
			if got := kube.SnapshotOrigin(u); got != c.origin {
				t.Errorf("SnapshotOrigin = %q, want %q", got, c.origin)
			}
		})
	}
}

// A PodSnapshot with no conditions yet is saving: GKE makes it before its controller writes any.
func TestPodSnapshotWithoutConditionsIsSaving(t *testing.T) {
	u := recordedSnapshot(t, "mid-snapshot").DeepCopy()
	unstructured.RemoveNestedField(u.Object, "status")
	if !kube.SnapshotSaving(u) || kube.SnapshotReady(u) {
		t.Errorf("no status: SnapshotSaving %v, SnapshotReady %v; want true, false", kube.SnapshotSaving(u), kube.SnapshotReady(u))
	}
	if failed, _ := kube.SnapshotFailed(u); failed {
		t.Error("no status: SnapshotFailed true")
	}
}

func TestCut(t *testing.T) {
	if got := kube.Cut("short", 10); got != "short" {
		t.Errorf("Cut(short) = %q", got)
	}
	long := strings.Repeat("é", 250)
	got := kube.Cut(long, 200)
	if n := len([]rune(got)); n != 200 || !strings.HasSuffix(got, "…") {
		t.Errorf("Cut(250 runes, 200) = %d runes, suffix %q; want 200 ending in …", n, string([]rune(got)[n-1:]))
	}
}

func snapshotObject(name, policy, origin string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(platform.PodSnapshotAPIVersion)
	u.SetKind(platform.PodSnapshotKind)
	u.SetNamespace(platform.Namespace)
	u.SetName(name)
	u.SetAnnotations(map[string]string{kube.AnnotationOriginPod: origin})
	_ = unstructured.SetNestedField(u.Object, policy, "spec", "policyName")
	return u
}

func TestListPodSnapshotsKeepsTheModelsPolicy(t *testing.T) {
	c := fakekube.New()
	for _, s := range []*unstructured.Unstructured{
		snapshotObject("a1", "qwen3-8b", "qwen3-8b-1"),
		snapshotObject("b1", "other", "other-1"),
		snapshotObject("a2", "qwen3-8b", "qwen3-8b-2"),
	} {
		if err := c.Add(kube.PodSnapshots, s); err != nil {
			t.Fatal(err)
		}
	}
	got, err := (&kube.Client{Dynamic: c}).ListPodSnapshots(context.Background(), "qwen3-8b")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, u := range got {
		names = append(names, u.GetName())
	}
	if strings.Join(names, ",") != "a1,a2" {
		t.Errorf("ListPodSnapshots(qwen3-8b) = %v, want [a1 a2]", names)
	}
	none, err := (&kube.Client{Dynamic: c}).ListPodSnapshots(context.Background(), "nothing")
	if err != nil || len(none) != 0 {
		t.Errorf("ListPodSnapshots(nothing) = %v, %v; want none, no error", none, err)
	}
}

func TestDeletePodSnapshotAndPod(t *testing.T) {
	c := fakekube.New()
	if err := c.Add(kube.PodSnapshots, snapshotObject("a1", "qwen3-8b", "p1")); err != nil {
		t.Fatal(err)
	}
	pod := &unstructured.Unstructured{}
	pod.SetAPIVersion("v1")
	pod.SetKind("Pod")
	pod.SetNamespace(platform.Namespace)
	pod.SetName("p1")
	if err := c.Add(kube.Pods, pod); err != nil {
		t.Fatal(err)
	}
	k := &kube.Client{Dynamic: c}
	ctx := context.Background()
	if err := k.DeletePodSnapshot(ctx, "a1"); err != nil {
		t.Fatal(err)
	}
	if err := k.DeletePodSnapshot(ctx, "a1"); err != nil {
		t.Errorf("a PodSnapshot already gone: %v, want no error", err)
	}
	if err := k.DeletePod(ctx, "p1", true); err != nil {
		t.Fatal(err)
	}
	if err := k.DeletePod(ctx, "p1", false); err != nil {
		t.Errorf("a pod already gone: %v, want no error", err)
	}
	if _, err := c.Get(kube.Pods, platform.Namespace, "p1"); !apierrors.IsNotFound(err) {
		t.Errorf("the pod is still there: %v", err)
	}
	var grace []string
	for _, a := range c.Actions() {
		d, ok := a.(interface {
			GetName() string
			GetDeleteOptions() metav1.DeleteOptions
		})
		if !ok || a.GetVerb() != "delete" || a.GetResource().Resource != "pods" {
			continue
		}
		g := "default"
		if p := d.GetDeleteOptions().GracePeriodSeconds; p != nil {
			g = "0"
			if *p != 0 {
				g = "other"
			}
		}
		grace = append(grace, g)
	}
	if strings.Join(grace, ",") != "0,default" {
		t.Errorf("the pod deletes' grace periods = %v, want [0 default]: force, then the pod's own", grace)
	}
}

// Install applies init's PodSnapshotStorageConfig cluster-scoped (K35), and the other objects in the
// podserve namespace as before.
func TestInstallAppliesTheStorageConfigClusterScoped(t *testing.T) {
	ctx := context.Background()
	h := newHarness()
	sc := render.SnapshotStorageConfig("podserve-snapshots-1c7cd944c28c")
	if err := h.client.Install(ctx, crd.ModelServicesYAML, map[string]string{"project": "p"}, sc); err != nil {
		t.Fatal(err)
	}
	got, err := h.cluster.Get(kube.PodSnapshotStorageConfigs, "", platform.SnapshotStorageConfig)
	if err != nil {
		t.Fatalf("the storage config, cluster-scoped: %v", err)
	}
	if b, _, _ := unstructured.NestedString(got.Object, "spec", "snapshotStorageConfig", "gcs", "bucket"); b != "podserve-snapshots-1c7cd944c28c" || got.GetNamespace() != "" {
		t.Errorf("storage config: bucket %q, namespace %q", b, got.GetNamespace())
	}
}
