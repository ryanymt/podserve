package render_test

// Parked spine test (P04 T1) for P04 T2: `git mv` it to pkg/render/gateway_refs_test.go, unchanged.
// render.ModelGatewayRefs names the objects render.ModelGateway renders, from the model's name
// alone, in the order the operator's stop deletes them (docs/design/operator.md, step 3; D2).

import (
	"reflect"
	"sort"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/render"
)

func refKey(u *unstructured.Unstructured) string {
	return u.GetAPIVersion() + " " + u.GetKind() + " " + u.GetNamespace() + "/" + u.GetName()
}

func refKeys(objs []*unstructured.Unstructured) []string {
	var out []string
	for _, o := range objs {
		out = append(out, refKey(o))
	}
	return out
}

func TestModelGatewayRefsInTheStopsOrder(t *testing.T) {
	want := []string{
		"gateway.networking.k8s.io/v1 HTTPRoute podserve/qwen3-8b",
		"networking.gke.io/v1 HealthCheckPolicy podserve/qwen3-8b",
		"networking.gke.io/v1 GCPBackendPolicy podserve/qwen3-8b",
		"inference.networking.k8s.io/v1 InferencePool podserve/qwen3-8b",
		"apps/v1 Deployment podserve/qwen3-8b-epp",
		"v1 Service podserve/qwen3-8b-epp",
	}
	if got := refKeys(render.ModelGatewayRefs("qwen3-8b")); !reflect.DeepEqual(got, want) {
		t.Errorf("order:\n got %v\nwant %v", got, want)
	}
}

// Whatever ModelGateway renders, a stop deletes: an object added to one and not the other fails here.
func TestModelGatewayRefsNameWhatModelGatewayRenders(t *testing.T) {
	for _, c := range cases() {
		t.Run(c.golden, func(t *testing.T) {
			objs, err := render.ModelGateway(c.in, c.owner)
			if err != nil {
				t.Fatal(err)
			}
			refs := render.ModelGatewayRefs(c.in.Service.Name)
			got, want := refKeys(refs), refKeys(objs)
			sort.Strings(got)
			sort.Strings(want)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("objects:\n got %v\nwant %v", got, want)
			}
			for _, r := range refs {
				if _, ok := kube.ResourceFor(r.GetKind()); !ok {
					t.Errorf("%s: kube doesn't know this kind", refKey(r))
				}
				bare := map[string]any{"apiVersion": r.GetAPIVersion(), "kind": r.GetKind(),
					"metadata": map[string]any{"name": r.GetName(), "namespace": platform.Namespace}}
				if !reflect.DeepEqual(r.Object, bare) {
					t.Errorf("%s: a reference carries only apiVersion, kind, name and namespace, got %v", refKey(r), r.Object)
				}
			}
		})
	}
}
