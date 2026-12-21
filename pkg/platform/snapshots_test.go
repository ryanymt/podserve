package platform_test

// Spine test (P06 T20): the Pod snapshot keys of the platform ConfigMap (docs/design/platform.md; K34, K35).

import (
	"reflect"
	"testing"

	"github.com/ryanymt/podserve/pkg/platform"
)

func TestSnapshotKeys(t *testing.T) {
	d := v03Data()
	d["snapshotBucket"] = "podserve-snapshots-1c7cd944c28c"
	d["podSnapshots"] = "true"
	p, err := platform.FromData(d)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Levers.PodSnapshots || p.SnapshotBucket != "podserve-snapshots-1c7cd944c28c" {
		t.Errorf("FromData: got %+v", p)
	}
	if got := p.Data(); !reflect.DeepEqual(got, d) {
		t.Errorf("Data\n got: %v\nwant: %v", got, d)
	}

	// K34's default: the bucket, and the default off. Data writes no podSnapshots key for it.
	off := v03Data()
	off["snapshotBucket"] = "podserve-snapshots-1c7cd944c28c"
	off["podSnapshots"] = "false"
	p, err = platform.FromData(off)
	if err != nil || p.Levers.PodSnapshots || p.SnapshotBucket == "" {
		t.Errorf("podSnapshots false: got %+v, %v", p, err)
	}
	delete(off, "podSnapshots")
	if got := p.Data(); !reflect.DeepEqual(got, off) {
		t.Errorf("Data with the default off\n got: %v\nwant: %v", got, off)
	}

	bad := v03Data()
	bad["snapshotBucket"] = "b"
	bad["podSnapshots"] = "yes"
	want := `ConfigMap podserve/podserve-platform: podSnapshots is "yes", want true or false; re-run ` + "`podserve init`"
	if _, err := platform.FromData(bad); err == nil || err.Error() != want {
		t.Errorf("podSnapshots=yes: got %v, want %s", err, want)
	}
	none := v03Data()
	none["podSnapshots"] = "true"
	want = `ConfigMap podserve/podserve-platform: snapshotBucket is "", want a bucket name while podSnapshots is true; re-run ` + "`podserve init`"
	if _, err := platform.FromData(none); err == nil || err.Error() != want {
		t.Errorf("podSnapshots without a bucket: got %v, want %s", err, want)
	}
}

func TestSnapshotNames(t *testing.T) {
	if got := platform.SnapshotGroup("qwen3-8b", "k196986ea991c911c2824"); got != "qwen3-8b.k196986ea991c911c2824" {
		t.Errorf("SnapshotGroup = %q", got)
	}
	if platform.SnapshotGroupLabel != "podserve.dev/snapshot-group" || platform.SnapshotStorageConfig != "podserve" ||
		platform.RuntimeGVisor != "gvisor" {
		t.Errorf("names: %q %q %q", platform.SnapshotGroupLabel, platform.SnapshotStorageConfig, platform.RuntimeGVisor)
	}
}
