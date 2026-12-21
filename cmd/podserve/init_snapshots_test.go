package main

// P06 T20 (spine): init reads v0.4's two snapshot outputs (docs/design/platform.md, "Terraform outputs",
// "init and the snapshot bucket"; K34, K35). It writes snapshotBucket, and podSnapshots only when it is
// on, and applies the cluster-scoped PodSnapshotStorageConfig `podserve` for the bucket.

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/kube"
)

func TestInitWritesTheSnapshotKeys(t *testing.T) {
	for _, c := range []struct {
		on   string
		want string // podSnapshots in the ConfigMap; "" for no key
	}{{"false", ""}, {"true", "true"}} {
		t.Run("pod_snapshots="+c.on, func(t *testing.T) {
			e, code := initWithOutputs(t, map[string]string{"pod_snapshots": c.on})
			if code != 0 {
				t.Fatalf("exit %d\n%s", code, e.stderr.String())
			}
			data := configMapData(t, e)
			got, ok := data["podSnapshots"]
			if data["snapshotBucket"] != "podserve-snapshots-1c7cd944c28c" || got != c.want || ok != (c.want != "") {
				t.Errorf("snapshotBucket %q, podSnapshots %q (present %v); want the bucket and %q", data["snapshotBucket"], got, ok, c.want)
			}
			sc, err := e.cluster.Get(kube.PodSnapshotStorageConfigs, "", "podserve")
			if err != nil {
				t.Fatalf("the storage config: %v", err)
			}
			bucket, _, _ := unstructured.NestedString(sc.Object, "spec", "snapshotStorageConfig", "gcs", "bucket")
			token, _, _ := unstructured.NestedString(sc.Object, "spec", "snapshotStorageConfig", "gcs", "tokenSource")
			if bucket != "podserve-snapshots-1c7cd944c28c" || token != "federatedP4SA" {
				t.Errorf("storage config: bucket %q, tokenSource %q", bucket, token)
			}
		})
	}
}

func TestInitNeedsTheSnapshotOutputs(t *testing.T) {
	for _, name := range []string{"snapshot_bucket", "pod_snapshots"} {
		t.Run(name, func(t *testing.T) {
			e, code := initWithOutputs(t, nil, name)
			want := "podserve: terraform-output.json has no output \"" + name + "\"\n"
			if code != 2 || e.stderr.String() != want {
				t.Errorf("without %s: exit %d, stderr %q; want 2, %q", name, code, e.stderr.String(), want)
			}
		})
	}
}

// Pod snapshots on with no bucket is refused before anything is applied, naming the ConfigMap key.
func TestInitRefusesSnapshotsWithoutABucket(t *testing.T) {
	e, code := initWithOutputs(t, map[string]string{"pod_snapshots": "true", "snapshot_bucket": ""})
	want := "podserve: terraform-output.json: snapshotBucket is \"\", want a bucket name while podSnapshots is true\n"
	if code != 2 || e.stderr.String() != want {
		t.Errorf("exit %d, stderr %q; want 2, %q", code, e.stderr.String(), want)
	}
	if _, err := e.cluster.Get(kube.ConfigMaps, "podserve", "podserve-platform"); err == nil {
		t.Error("init wrote the ConfigMap anyway")
	}
}
