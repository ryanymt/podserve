package render_test

// Parked spine test (P03 T10) for P03 T12: `git mv` it to pkg/render/gateway_test.go, unchanged.
// render.ModelGateway and render.Install (docs/design/platform.md "The gateway" and "The operator's
// install"; D11, D19) against testdata/render/gateway/*.golden.yaml, compared as parsed objects in
// order. The goldens follow the manifests that ran live in P03 T9 (testdata/gateway/llm-d-v1.0.0/
// and the pool, policy and route manifests beside it), with podserve's names.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/ryanymt/podserve/internal/hffixture"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/render"
)

const testOperatorImage = "us-central1-docker.pkg.dev/my-project/podserve/operator@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func gatewayGolden(t *testing.T, name string) []any {
	t.Helper()
	root, err := hffixture.Root() // .../testdata/hf
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(root), "render", "gateway", name))
	if err != nil {
		t.Fatal(err)
	}
	var docs []any
	for _, d := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n---\n") {
		j, err := yaml.YAMLToJSON([]byte(d))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var v any
		if err := json.Unmarshal(j, &v); err != nil {
			t.Fatal(err)
		}
		docs = append(docs, prune(v))
	}
	return docs
}

func compareDocs(t *testing.T, golden string, objs []*unstructured.Unstructured) {
	t.Helper()
	want := gatewayGolden(t, golden)
	if len(objs) != len(want) {
		t.Fatalf("%s: rendered %d objects, the golden has %d", golden, len(objs), len(want))
	}
	for i, o := range objs {
		if o.GetAPIVersion() == "" || o.GetKind() == "" {
			t.Errorf("%s[%d]: apiVersion and kind must be set", golden, i)
		}
		diff(t, golden+": "+o.GetKind()+" "+o.GetName(), toGeneric(t, o.Object), want[i])
	}
}

func TestModelGatewayMatchesGoldens(t *testing.T) {
	for _, c := range cases() {
		t.Run(c.golden, func(t *testing.T) {
			objs, err := render.ModelGateway(c.in, c.owner)
			if err != nil {
				t.Fatal(err)
			}
			compareDocs(t, c.golden, objs)

			var kinds []string
			for _, o := range objs {
				kinds = append(kinds, o.GetKind())
				if refs := o.GetOwnerReferences(); len(refs) != 1 || refs[0].UID != c.owner.UID {
					t.Errorf("%s %s: want one owner reference to the ModelService", o.GetKind(), o.GetName())
				}
			}
			wantKinds := []string{"InferencePool", "Deployment", "Service", "HealthCheckPolicy", "GCPBackendPolicy", "HTTPRoute"}
			if !reflect.DeepEqual(kinds, wantKinds) {
				t.Errorf("order: got %v, want %v", kinds, wantKinds)
			}

			// D11: the picker's pods never carry the model label, so the pool doesn't select them.
			labels, _, _ := unstructured.NestedStringMap(objs[1].Object, "spec", "template", "metadata", "labels")
			if _, ok := labels[platform.ModelLabel]; ok || labels[platform.EndpointPickerLabel] != c.in.Service.Name {
				t.Errorf("picker pod labels: got %v", labels)
			}
		})
	}
}

func TestModelGatewayNeedsTheServedName(t *testing.T) {
	c := cases()[0]
	in := c.in
	ms := *in.Service
	ms.Spec.ServedModelName = ""
	in.Service = &ms
	if _, err := render.ModelGateway(in, c.owner); err == nil {
		t.Error("an empty servedModelName (spec not defaulted): want an error")
	}
}

func TestInstallMatchesTheGolden(t *testing.T) {
	objs, err := render.Install(testOperatorImage, operator.Rules, "us-central1-a")
	if err != nil {
		t.Fatal(err)
	}
	compareDocs(t, "install.golden.yaml", objs)

	var got []string
	for _, o := range objs {
		got = append(got, o.GetKind()+"/"+o.GetName())
		if o.GetNamespace() != platform.Namespace || o.GetLabels()[platform.ManagedByLabel] != platform.ManagedByValue {
			t.Errorf("%s %s: want namespace podserve and the managed-by label", o.GetKind(), o.GetName())
		}
	}
	want := []string{
		"ServiceAccount/podserve-operator", "Role/podserve-operator", "RoleBinding/podserve-operator",
		"Deployment/podserve-operator", "Service/podserve-gateway-proxy", "Service/podserve-responder", "PodMonitoring/podserve-operator",
		"ConfigMap/podserve-epp", "ConfigMap/podserve-epp-lora", "ServiceAccount/podserve-epp", "Role/podserve-epp", "RoleBinding/podserve-epp",
		"ConfigMap/podserve-router", "ServiceAccount/podserve-router", "Role/podserve-router", "RoleBinding/podserve-router",
		"Deployment/podserve-router", "Service/podserve-router", "HealthCheckPolicy/podserve-router",
		"Gateway/podserve-gateway", "GCPRoutingExtension/podserve-router", "HTTPRoute/podserve-catch-all",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("install order:\n got %v\nwant %v", got, want)
	}

	// The operator's Role is exactly operator.Rules.
	rules, _, _ := unstructured.NestedSlice(objs[1].Object, "rules")
	if len(rules) != len(operator.Rules) {
		t.Errorf("operator Role: %d rules, operator.Rules has %d", len(rules), len(operator.Rules))
	}
}

func TestInstallNeedsAnOperatorImage(t *testing.T) {
	if _, err := render.Install("", operator.Rules, ""); err == nil {
		t.Error("no operator image: want an error")
	}
}
