package v1alpha1_test

// Spine test (P05 T2), live on main: how many pods a spec asks for. The renderer, the operator and the
// CLI all read it through these functions.

import (
	"testing"
	"time"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
)

func TestReplicaCounts(t *testing.T) {
	n := func(v int32) *int32 { return &v }
	auto := func(min *int32, max int32, idle string) *v1alpha1.AutoscalingSpec {
		return &v1alpha1.AutoscalingSpec{MinReplicas: min, MaxReplicas: max, IdleAfter: idle}
	}
	cases := map[string]struct {
		replicas        *int32
		auto            *v1alpha1.AutoscalingSpec
		floor, ceiling  int32
		scalesOut, zero bool
		idle            time.Duration
	}{
		"fixed, undefaulted":         {nil, nil, 1, 1, false, false, 0},
		"fixed at 3":                 {n(3), nil, 3, 3, false, false, 0},
		"min 0, max 3":               {n(1), auto(n(0), 3, "5m"), 1, 3, true, true, 5 * time.Minute},
		"min 0, max 1: sleeps only":  {n(1), auto(n(0), 1, ""), 1, 1, false, true, 15 * time.Minute},
		"min omitted, max 3":         {n(1), auto(nil, 3, ""), 1, 3, true, false, 0},
		"min 2, max 2":               {n(1), auto(n(2), 2, ""), 2, 2, false, false, 0},
		"min 2, max 5, replicas 8":   {n(8), auto(n(2), 5, ""), 2, 5, true, false, 0},
		"max below min (invalid)":    {n(1), auto(n(4), 2, ""), 4, 4, false, false, 0},
		"an idle period that's junk": {n(1), auto(n(0), 2, "soon"), 1, 2, true, true, 15 * time.Minute},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ms := &v1alpha1.ModelService{Spec: v1alpha1.ModelServiceSpec{Replicas: c.replicas, Autoscaling: c.auto}}
			if f, l, s, z, i := v1alpha1.Floor(ms), v1alpha1.Ceiling(ms), v1alpha1.ScalesOut(ms), v1alpha1.Sleeps(ms), v1alpha1.IdleAfter(ms); f != c.floor ||
				l != c.ceiling || s != c.scalesOut || z != c.zero || i != c.idle {
				t.Errorf("floor %d ceiling %d scalesOut %v sleeps %v idleAfter %s; want %d %d %v %v %s",
					f, l, s, z, i, c.floor, c.ceiling, c.scalesOut, c.zero, c.idle)
			}
		})
	}
}
