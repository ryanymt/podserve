package modelservice_test

// Parked spine test (P06 T20) for T11: `git mv` it to pkg/modelservice/snapshots_test.go, unchanged. The
// plan's refusal of a model whose spec asks for Pod snapshots on more than one GPU (docs/design/operator.md
// "Pod snapshots"; cli.md "Refusals"; P06 K35).

import (
	"testing"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/profile"
)

func TestSnapshotsRefusal(t *testing.T) {
	on, off := true, false
	one := profile.Result{GPUType: "nvidia-l4", GPUCount: 1, TensorParallelSize: 1, Deployable: true}
	two := profile.Result{GPUType: "nvidia-l4", GPUCount: 2, TensorParallelSize: 2, Deployable: true}
	four := profile.Result{GPUType: "nvidia-l4", GPUCount: 4, TensorParallelSize: 4, Deployable: true}
	ms := func(v *bool) *v1alpha1.ModelService {
		m := &v1alpha1.ModelService{}
		m.Spec.Snapshots = v
		return m
	}
	for _, c := range []struct {
		name string
		ms   *v1alpha1.ModelService
		res  profile.Result
		want string // the refusal's line for Qwen/Qwen3-14B; "" for none
	}{
		{"true on one GPU", ms(&on), one, ""},
		{"unset on two", ms(nil), two, ""},
		{"false on two", ms(&off), two, ""},
		{"true on two", ms(&on), two, "cannot serve Qwen/Qwen3-14B: spec.snapshots: GKE can't snapshot a model on more than one GPU, and the plan puts this one on 2 (SNAPSHOTS_NEED_ONE_GPU)"},
		{"true on four", ms(&on), four, "cannot serve Qwen/Qwen3-14B: spec.snapshots: GKE can't snapshot a model on more than one GPU, and the plan puts this one on 4 (SNAPSHOTS_NEED_ONE_GPU)"},
	} {
		r := modelservice.SnapshotsRefusal(c.ms, c.res)
		switch {
		case c.want == "" && r != nil:
			t.Errorf("%s: refused, %q; want no refusal", c.name, r.Line("Qwen/Qwen3-14B"))
		case c.want != "" && r == nil:
			t.Errorf("%s: no refusal; want %q", c.name, c.want)
		case c.want != "" && (r.Line("Qwen/Qwen3-14B") != c.want || r.Code != modelservice.SnapshotsOneGPUCode):
			t.Errorf("%s: %q (%s); want %q", c.name, r.Line("Qwen/Qwen3-14B"), r.Code, c.want)
		}
	}
}
