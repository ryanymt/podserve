package render_test

// Spine test (P06 T20): which models have Pod snapshots, and their PodSnapshotPolicy
// (docs/design/operator.md "Pod snapshots"; P06 D8, K34, K35, K38).

import (
	"reflect"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/ryanymt/podserve/pkg/render"
)

const snapshotPolicyGolden = `apiVersion: podsnapshot.gke.io/v1
kind: PodSnapshotPolicy
metadata:
  labels:
    app.kubernetes.io/managed-by: podserve
    podserve.dev/model: qwen3-8b
  name: qwen3-8b
  namespace: podserve
  ownerReferences:
  - apiVersion: podserve.dev/v1alpha1
    blockOwnerDeletion: true
    controller: true
    kind: ModelService
    name: qwen3-8b
    uid: 11111111-2222-3333-4444-555555555555
spec:
  selector:
    matchLabels:
      podserve.dev/model: qwen3-8b
  snapshotGroupingRules:
    groupByLabelValue:
      groupRetentionPolicy:
        maxSnapshotCountPerGroup: 1
      labels:
      - podserve.dev/snapshot-group
  storageConfigName: podserve
  triggerConfig:
    postCheckpoint: resume
    type: workload
`

// snapshotCase is the one-GPU golden case with spec.snapshots and the platform's default set.
func snapshotCase(spec *bool, platformDefault bool) render.Input {
	in := cases()[0].in
	ms := in.Service.DeepCopy()
	ms.Spec.Snapshots = spec
	in.Service = ms
	in.Platform.Levers.PodSnapshots = platformDefault
	return in
}

func TestSnapshotsOn(t *testing.T) {
	yes, no := ptr(true), ptr(false)
	for _, c := range []struct {
		name            string
		spec            *bool
		platformDefault bool
		want            bool
	}{
		{"unset, platform off (K34's default)", nil, false, false},
		{"unset, platform on", nil, true, true},
		{"true, platform off", yes, false, true},
		{"false, platform on", no, true, false},
		{"false, platform off", no, false, false},
	} {
		if got := render.SnapshotsOn(snapshotCase(c.spec, c.platformDefault)); got != c.want {
			t.Errorf("%s: SnapshotsOn = %v, want %v", c.name, got, c.want)
		}
	}
	// Two GPUs, tensor parallel 2: never, whatever asks (Validate and the plan's refusal deal with true).
	two := cases()[1].in
	for _, platformDefault := range []bool{false, true} {
		for _, spec := range []*bool{nil, yes} {
			in := two
			ms := in.Service.DeepCopy()
			ms.Spec.Snapshots = spec
			in.Service = ms
			in.Platform.Levers.PodSnapshots = platformDefault
			if render.SnapshotsOn(in) {
				t.Errorf("two GPUs (spec %v, platform %v): SnapshotsOn true", spec, platformDefault)
			}
		}
	}
	if render.SnapshotsOn(render.Input{}) {
		t.Error("an Input with no Service: SnapshotsOn true")
	}
}

func TestSnapshotPolicy(t *testing.T) {
	c := cases()[0]
	got, err := render.SnapshotPolicy(snapshotCase(ptr(true), false), c.owner)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("snapshots on: no policy")
	}
	var want map[string]any
	if err := yaml.Unmarshal([]byte(snapshotPolicyGolden), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(prune(toGeneric(t, got)), prune(want)) {
		g, _ := yaml.Marshal(got.Object)
		t.Errorf("the policy differs\n--- got:\n%s\n--- want:\n%s", g, snapshotPolicyGolden)
	}
	_ = got.DeepCopy() // panics on values that aren't JSON-shaped

	off, err := render.SnapshotPolicy(snapshotCase(nil, false), c.owner)
	if err != nil || off != nil {
		t.Errorf("snapshots off: %v, %v; want no policy and no error", off, err)
	}
}

func TestSnapshotPolicyRef(t *testing.T) {
	ref := render.SnapshotPolicyRef("qwen3-8b")
	if ref.GetAPIVersion() != "podsnapshot.gke.io/v1" || ref.GetKind() != "PodSnapshotPolicy" ||
		ref.GetName() != "qwen3-8b" || ref.GetNamespace() != "podserve" {
		t.Errorf("SnapshotPolicyRef = %s %s %s/%s", ref.GetAPIVersion(), ref.GetKind(), ref.GetNamespace(), ref.GetName())
	}
}

func TestSnapshotStorageConfig(t *testing.T) {
	got := render.SnapshotStorageConfig("podserve-snapshots-1c7cd944c28c")
	const want = `
apiVersion: podsnapshot.gke.io/v1
kind: PodSnapshotStorageConfig
metadata:
  name: podserve
  labels: {app.kubernetes.io/managed-by: podserve}
spec:
  snapshotStorageConfig:
    gcs: {bucket: podserve-snapshots-1c7cd944c28c, tokenSource: federatedP4SA}
`
	var w map[string]any
	if err := yaml.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(prune(toGeneric(t, got)), prune(w)) {
		g, _ := yaml.Marshal(got.Object)
		t.Errorf("the storage config differs\n--- got:\n%s\n--- want:\n%s", g, want)
	}
	_ = got.DeepCopy()
}
