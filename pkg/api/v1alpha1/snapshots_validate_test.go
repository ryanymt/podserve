package v1alpha1_test

// Parked spine test (P06 T20) for T21: `git mv` it to pkg/api/v1alpha1/snapshots_validate_test.go, unchanged.
// spec.snapshots (docs/design/modelservice.md, "Validation beyond the schema" rule 7; P06 K35).

import (
	"fmt"
	"testing"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
)

func TestSnapshotsNeedOneGPU(t *testing.T) {
	for name, c := range map[string]struct {
		spec   string
		errors []string
	}{
		"true, auto":     {"  snapshots: true\n", nil},
		"true, one L4":   {"  snapshots: true\n  accelerator: {type: nvidia-l4, count: 1}\n", nil},
		"true, two L4s":  {"  snapshots: true\n  accelerator: {type: nvidia-l4, count: 2}\n", []string{"spec.snapshots: needs one GPU: GKE can't snapshot a model on more than one (spec.accelerator.count is 2)"}},
		"true, eight":    {"  snapshots: true\n  accelerator: {type: nvidia-h100-80gb, count: 8}\n", []string{"spec.snapshots: needs one GPU: GKE can't snapshot a model on more than one (spec.accelerator.count is 8)"}},
		"false, two L4s": {"  snapshots: false\n  accelerator: {type: nvidia-l4, count: 2}\n", nil},
		"unset, two L4s": {"  accelerator: {type: nvidia-l4, count: 2}\n", nil},
	} {
		ms := load(t, valid+c.spec)
		v1alpha1.Default(ms)
		var got []string
		for _, e := range v1alpha1.Validate(ms) {
			got = append(got, e.Error())
		}
		if fmt.Sprint(got) != fmt.Sprint(c.errors) {
			t.Errorf("%s: Validate = %q, want %q", name, got, c.errors)
		}
	}
}

func TestSnapshotsAsked(t *testing.T) {
	on, off := true, false
	for _, c := range []struct {
		spec            *bool
		platformDefault bool
		asked, request  bool
	}{
		{nil, false, false, false},
		{nil, true, true, false},
		{&on, false, true, true},
		{&off, true, false, false},
	} {
		ms := load(t, valid)
		ms.Spec.Snapshots = c.spec
		if got := v1alpha1.SnapshotsAsked(ms, c.platformDefault); got != c.asked {
			t.Errorf("spec %v, platform %v: SnapshotsAsked = %v, want %v", c.spec, c.platformDefault, got, c.asked)
		}
		if got := v1alpha1.SnapshotsRequested(ms); got != c.request {
			t.Errorf("spec %v: SnapshotsRequested = %v, want %v", c.spec, got, c.request)
		}
	}
	// The field round-trips: unset stays unset, so the platform's default applies.
	ms := load(t, valid)
	if ms.Spec.Snapshots != nil {
		t.Errorf("unset: %v", *ms.Spec.Snapshots)
	}
	ms = load(t, valid+"  snapshots: false\n")
	if ms.Spec.Snapshots == nil || *ms.Spec.Snapshots {
		t.Errorf("false: %v", ms.Spec.Snapshots)
	}
}
