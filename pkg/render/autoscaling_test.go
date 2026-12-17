package render_test

// Parked spine test (P05 T2) for P05 T5: `git mv` it to pkg/render/autoscaling_test.go, unchanged.
// What a model that scales with its traffic renders (docs/design/platform.md "Autoscaling"; D3, D4,
// D6, D15): the AutoscalingMetric and the HPA against testdata/render/autoscaling/*.golden.yaml, the
// Deployment's replicas, and the model's HTTPRoute on its own.

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/render"
)

// scaling is the first render case (qwen3-8b, spot) with an autoscaling section instead of its count.
func scaling(a v1alpha1.AutoscalingSpec) cas {
	c := cases()[0]
	c.in.Service = c.in.Service.DeepCopy()
	c.in.Service.Spec.Replicas = nil
	c.in.Service.Spec.Autoscaling = &a
	return c
}

func TestAutoscalingMatchesTheGolden(t *testing.T) {
	// 0 to 3 and 1 to 3 give the same objects: the HPA's minimum is the floor, never 0.
	for _, min := range []int32{0, 1} {
		c := scaling(v1alpha1.AutoscalingSpec{MinReplicas: ptr(min), MaxReplicas: 3})
		objs, err := render.Autoscaling(c.in, c.owner)
		if err != nil {
			t.Fatal(err)
		}
		compareDocs(t, "../autoscaling/qwen3-8b.golden.yaml", objs)
		for _, o := range objs {
			o.DeepCopy() // panics on a value that isn't JSON-shaped
			if refs := o.GetOwnerReferences(); len(refs) != 1 || refs[0].UID != c.owner.UID {
				t.Errorf("min %d: %s: want one owner reference to the ModelService", min, o.GetKind())
			}
		}
	}
}

func TestAutoscalingKeepsAHigherFloor(t *testing.T) {
	c := scaling(v1alpha1.AutoscalingSpec{MinReplicas: ptr(int32(2)), MaxReplicas: 4})
	objs, err := render.Autoscaling(c.in, c.owner)
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 2 {
		t.Fatalf("got %d objects, want the AutoscalingMetric and the HPA", len(objs))
	}
	spec, _ := toGeneric(t, objs[1].Object).(map[string]any)["spec"].(map[string]any)
	if spec["minReplicas"] != float64(2) || spec["maxReplicas"] != float64(4) {
		t.Errorf("HPA bounds: got %v to %v, want 2 to 4", spec["minReplicas"], spec["maxReplicas"])
	}
}

func TestAutoscalingRendersNothingWithoutAScaleOut(t *testing.T) {
	for name, c := range map[string]cas{
		"a fixed count":   cases()[0],
		"two, fixed":      cases()[1],
		"sleeps, 0 to 1":  scaling(v1alpha1.AutoscalingSpec{MinReplicas: ptr(int32(0)), MaxReplicas: 1}),
		"one to one":      scaling(v1alpha1.AutoscalingSpec{MinReplicas: ptr(int32(1)), MaxReplicas: 1}),
		"three to three":  scaling(v1alpha1.AutoscalingSpec{MinReplicas: ptr(int32(3)), MaxReplicas: 3}),
		"no minimum, one": scaling(v1alpha1.AutoscalingSpec{MaxReplicas: 1}),
	} {
		if objs, err := render.Autoscaling(c.in, c.owner); err != nil || len(objs) != 0 {
			t.Errorf("%s: got %d objects, error %v; want none", name, len(objs), err)
		}
	}
}

func TestAutoscalingNeedsAService(t *testing.T) {
	if _, err := render.Autoscaling(render.Input{}, cases()[0].owner); err == nil {
		t.Error("nil Service: want an error")
	}
	if _, err := render.ModelRoute(render.Input{}, cases()[0].owner); err == nil {
		t.Error("ModelRoute, nil Service: want an error")
	}
}

// The refs name what Autoscaling renders, the HPA first, and carry nothing else.
func TestAutoscalingRefs(t *testing.T) {
	want := []*unstructured.Unstructured{
		{Object: map[string]any{"apiVersion": "autoscaling/v2", "kind": "HorizontalPodAutoscaler",
			"metadata": map[string]any{"name": "qwen3-8b", "namespace": "podserve"}}},
		{Object: map[string]any{"apiVersion": "autoscaling.gke.io/v1beta1", "kind": "AutoscalingMetric",
			"metadata": map[string]any{"name": "qwen3-8b", "namespace": "podserve"}}},
	}
	if got := render.AutoscalingRefs("qwen3-8b"); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
}

// A model with an autoscaling section never renders a count: the operator starts the Deployment at the
// floor, and after that the HPA or a sleep sets it (D4). A fixed count renders as before.
func TestDeploymentReplicas(t *testing.T) {
	for name, tc := range map[string]struct {
		c    cas
		want *int32
	}{
		"fixed at one":         {cases()[0], ptr(int32(1))},
		"fixed at two":         {cases()[1], ptr(int32(2))},
		"zero to one":          {scaling(v1alpha1.AutoscalingSpec{MinReplicas: ptr(int32(0)), MaxReplicas: 1}), nil},
		"one to three":         {scaling(v1alpha1.AutoscalingSpec{MinReplicas: ptr(int32(1)), MaxReplicas: 3}), nil},
		"two, both the bounds": {scaling(v1alpha1.AutoscalingSpec{MinReplicas: ptr(int32(2)), MaxReplicas: 2}), nil},
	} {
		dep, _, _, err := render.Serving(tc.c.in, tc.c.owner)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !reflect.DeepEqual(dep.Spec.Replicas, tc.want) {
			t.Errorf("%s: spec.replicas is %v, want %v", name, show(dep.Spec.Replicas), show(tc.want))
		}
	}

	// A count left in the spec beside an autoscaling section is ignored too.
	c := scaling(v1alpha1.AutoscalingSpec{MinReplicas: ptr(int32(0)), MaxReplicas: 2})
	c.in.Service.Spec.Replicas = ptr(int32(1))
	dep, _, _, err := render.Serving(c.in, c.owner)
	if err != nil {
		t.Fatal(err)
	}
	if dep.Spec.Replicas != nil {
		t.Errorf("replicas beside autoscaling: spec.replicas is %d, want none", *dep.Spec.Replicas)
	}
}

func show(n *int32) any {
	if n == nil {
		return "unset"
	}
	return *n
}

// The route alone is the object ModelGateway gives last, and its reference the one the stop deletes
// first: a sleep deletes it and a wake applies it, with the pool and the policies kept (D6).
func TestModelRoute(t *testing.T) {
	for _, c := range cases() {
		all, err := render.ModelGateway(c.in, c.owner)
		if err != nil {
			t.Fatal(err)
		}
		route, err := render.ModelRoute(c.in, c.owner)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(route, all[len(all)-1]) {
			t.Errorf("%s: ModelRoute differs from ModelGateway's HTTPRoute", c.golden)
		}
		name := c.in.Service.Name
		if got, want := render.ModelRouteRef(name), render.ModelGatewayRefs(name)[0]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: ModelRouteRef is %v, want %v", name, got, want)
		}
	}
	if got := render.ModelRouteRef("m"); got == nil || got.GetKind() != "HTTPRoute" || got.GetNamespace() != platform.Namespace {
		t.Errorf("ModelRouteRef: got %v", got)
	}
}

// V4 (T1's finding): Autopilot's webhook adds the tolerations, and nobody's field manager owns them, so
// a model moved from spot to on-demand kept spot's. An on-demand pod names the one toleration every GPU
// pod needs: podserve then owns the list, and the webhook adds only what on-demand pods get. A spot pod
// names none, which keeps its template as v0.2.1 rendered it.
func TestOnlyOnDemandPodsNameTheirTolerations(t *testing.T) {
	spot, onDemand := cases()[0], cases()[1]
	dep, _, _, err := render.Serving(spot.in, spot.owner)
	if err != nil {
		t.Fatal(err)
	}
	if got := dep.Spec.Template.Spec.Tolerations; len(got) != 0 {
		t.Errorf("spot: tolerations %v, want none", got)
	}
	dep, _, _, err = render.Serving(onDemand.in, onDemand.owner)
	if err != nil {
		t.Fatal(err)
	}
	got := dep.Spec.Template.Spec.Tolerations
	if len(got) != 1 || got[0].Key != "nvidia.com/gpu" || got[0].Operator != "Exists" || got[0].Effect != "NoSchedule" ||
		got[0].Value != "" || got[0].TolerationSeconds != nil {
		t.Errorf("on-demand: tolerations %v, want nvidia.com/gpu Exists NoSchedule alone", got)
	}
}

// A model that scales with its traffic loses pods while it serves, so its pods finish their requests
// before they go (D3, "Finishing requests"): vLLM waits, the pod's grace period outlasts it, and the load
// balancer keeps the connections. A spot pod can't have more than 25 s of grace. A model without
// autoscaling has none of it, so that v0.3 doesn't restart v0.2's models.
func TestAutoscalingPodsFinishTheirRequests(t *testing.T) {
	spotTo3 := scaling(v1alpha1.AutoscalingSpec{MinReplicas: ptr(int32(1)), MaxReplicas: 3})
	onDemandTo3 := scaling(v1alpha1.AutoscalingSpec{MinReplicas: ptr(int32(1)), MaxReplicas: 3})
	onDemandTo3.in.Service.Spec.Accelerator.Spot = ptr(false)
	sleeps := scaling(v1alpha1.AutoscalingSpec{MinReplicas: ptr(int32(0)), MaxReplicas: 1})
	sleeps.in.Service.Spec.Accelerator.Spot = ptr(false)

	for name, tc := range map[string]struct {
		c     cas
		drain string // "" for none
		grace int64
		lb    any // the GCPBackendPolicy's connectionDraining
	}{
		"fixed, spot":         {cases()[0], "", 25, nil},
		"fixed, on-demand":    {cases()[1], "", 25, nil},
		"one to three, spot":  {spotTo3, "--shutdown-timeout=20", 25, map[string]any{"drainingTimeoutSec": float64(20)}},
		"one to three":        {onDemandTo3, "--shutdown-timeout=120", 130, map[string]any{"drainingTimeoutSec": float64(120)}},
		"zero to one, no HPA": {sleeps, "--shutdown-timeout=120", 130, map[string]any{"drainingTimeoutSec": float64(120)}},
	} {
		tc.c.in.Service = tc.c.in.Service.DeepCopy()
		tc.c.in.Service.Spec.Engine.ExtraArgs = []string{"--max-num-seqs=64"}
		dep, _, _, err := render.Serving(tc.c.in, tc.c.owner)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		pod := dep.Spec.Template.Spec
		if pod.TerminationGracePeriodSeconds == nil || *pod.TerminationGracePeriodSeconds != tc.grace {
			t.Errorf("%s: want a grace period of %d s", name, tc.grace)
		}
		var got []string
		for _, a := range pod.Containers[0].Args {
			if strings.HasPrefix(a, "--shutdown-timeout") {
				got = append(got, a)
			}
		}
		args := pod.Containers[0].Args
		switch {
		case tc.drain == "" && len(got) != 0:
			t.Errorf("%s: got %v, want no --shutdown-timeout", name, got)
		case tc.drain != "" && (len(got) != 1 || got[0] != tc.drain):
			t.Errorf("%s: got %v, want %s", name, got, tc.drain)
		case tc.drain != "" && slices.Index(args, tc.drain) != len(args)-2:
			t.Errorf("%s: %s isn't the last argument before extraArgs: %v", name, tc.drain, args)
		}

		objs, err := render.ModelGateway(tc.c.in, tc.c.owner)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		found := false
		for _, o := range objs {
			if o.GetKind() != "GCPBackendPolicy" {
				continue
			}
			found = true
			o.DeepCopy() // panics on a value that isn't JSON-shaped
			policy := toGeneric(t, o.Object).(map[string]any)["spec"].(map[string]any)["default"].(map[string]any)
			if !reflect.DeepEqual(policy["connectionDraining"], tc.lb) {
				t.Errorf("%s: connectionDraining is %v, want %v", name, policy["connectionDraining"], tc.lb)
			}
			if policy["timeoutSec"] != float64(platform.BackendTimeoutSecs) {
				t.Errorf("%s: timeoutSec is %v", name, policy["timeoutSec"])
			}
		}
		if !found {
			t.Errorf("%s: no GCPBackendPolicy", name)
		}
	}
}
