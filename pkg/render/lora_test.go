package render_test

// Parked spine test (P08 T2) for T7: `git mv` it to pkg/render/lora_test.go, unchanged. A LoRA base's objects
// (docs/design/platform.md "A LoRA base's pod" and "The gateway") against testdata/render/lora/*.golden.yaml, and what
// an upgrade from v0.5 changes for every other model.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/render"
)

const loraUID = "11111111-2222-3333-4444-555555555555"

// loraBase is Qwen3-8B planned with spec.lora: l, defaulted.
func loraBase(t *testing.T, l v1alpha1.LoRASpec) render.Input {
	t.Helper()
	in := planned(t, "qwen3-8b", "Qwen/Qwen3-8B")
	ms := in.Service.DeepCopy()
	ms.Spec.LoRA = &l
	return replanned(t, in, ms)
}

func objects(t *testing.T, typed ...any) []*unstructured.Unstructured {
	t.Helper()
	var out []*unstructured.Unstructured
	for _, o := range typed {
		b, err := json.Marshal(o)
		if err != nil {
			t.Fatal(err)
		}
		u := &unstructured.Unstructured{}
		if err := u.UnmarshalJSON(b); err != nil {
			t.Fatal(err)
		}
		out = append(out, u)
	}
	return out
}

func TestALoRABaseMatchesItsGoldens(t *testing.T) {
	in, o := loraBase(t, v1alpha1.LoRASpec{}), owner("qwen3-8b", loraUID)
	for _, snapshots := range []bool{false, true} { // the platform's snapshot default never reaches a LoRA base
		in.Platform.Levers.PodSnapshots = snapshots
		dep, _, _, err := render.Serving(in, o)
		if err != nil {
			t.Fatal(err)
		}
		compareDocs(t, "../lora/deployment.golden.yaml", objects(t, dep))
		if p, err := render.SnapshotPolicy(in, o); err != nil || p != nil {
			t.Errorf("a snapshot policy with the platform's default %v: %v, %v", snapshots, p, err)
		}
	}
	gw, err := render.ModelGateway(in, o)
	if err != nil {
		t.Fatal(err)
	}
	compareDocs(t, "../lora/gateway.golden.yaml", gw)
	route, err := render.ModelRoute(in, o)
	if err != nil || !reflect.DeepEqual(route, gw[len(gw)-1]) {
		t.Errorf("ModelRoute differs from ModelGateway's HTTPRoute (%v)", err)
	}
}

func TestSnapshotsAreNeverOnForALoRABase(t *testing.T) {
	in := loraBase(t, v1alpha1.LoRASpec{})
	in.Service.Spec.Snapshots = ptr(true) // Validate refuses the two together; render never mixes them
	if render.SnapshotsOn(in) {
		t.Error("SnapshotsOn is true for a model with spec.lora")
	}
}

// /cache and the ephemeral-storage request grow by the room for maxCpuLoras of the largest adapters.
func TestTheRoomForAdapters(t *testing.T) {
	for _, c := range []struct {
		lora         v1alpha1.LoRASpec
		cache, asked string
	}{
		{v1alpha1.LoRASpec{MaxLoras: 1, MaxCPULoras: 1}, "5Gi", "11Gi"},                     // 337 MiB
		{v1alpha1.LoRASpec{}, "7Gi", "13Gi"},                                                // 8 x 337 MiB = 2.6 GiB
		{v1alpha1.LoRASpec{MaxLoras: 1, MaxLoraRank: 128, MaxCPULoras: 16}, "25Gi", "31Gi"}, // 16 x 1,336 MiB = 20.9 GiB
	} {
		in := loraBase(t, c.lora)
		dep, _, _, err := render.Serving(in, owner("qwen3-8b", loraUID))
		if err != nil {
			t.Fatal(err)
		}
		pod := dep.Spec.Template.Spec
		cache := ""
		for _, v := range pod.Volumes {
			if v.Name == platform.CacheVolume {
				cache = v.EmptyDir.SizeLimit.String()
			}
		}
		asked := pod.Containers[0].Resources.Requests.StorageEphemeral().String()
		if cache != c.cache || asked != c.asked {
			t.Errorf("%+v: /cache %s and ephemeral storage %s, want %s and %s", c.lora, cache, asked, c.cache, c.asked)
		}
	}
}

func TestLoRAsArgumentsComeBeforeThePort(t *testing.T) {
	in := loraBase(t, v1alpha1.LoRASpec{MaxLoras: 2, MaxLoraRank: 16, MaxCPULoras: 5})
	in.Service.Spec.Engine.ExtraArgs = []string{"--seed=1"}
	in.Service.Spec.Autoscaling = &v1alpha1.AutoscalingSpec{MinReplicas: ptr(int32(1)), MaxReplicas: 2}
	_, c, _ := vllmPod(t, in)
	launcher, engine := engineArgs(t, c)
	if want := fmt.Sprintf("--adapter-max-bytes=%d", in.Profile.LoRA.AdapterMaxBytes); launcher[len(launcher)-1] != want {
		t.Errorf("the launcher's flags end %q, want %s last", launcher, want)
	}
	want := []string{"--enable-lora", "--max-loras=2", "--max-lora-rank=16", "--max-cpu-loras=5", "--middleware=podserve_guard.Guard", "--port=8000", "--shutdown-timeout=20", "--seed=1"}
	if n := len(engine) - len(want); n < 0 || !reflect.DeepEqual(engine[n:], want) {
		t.Errorf("the engine's arguments\n got: %q\nwant at the end: %q", engine, want)
	}
}

func TestALoRABaseNeedsItsPlan(t *testing.T) {
	in := loraBase(t, v1alpha1.LoRASpec{})
	in.Profile.LoRA = nil
	if _, _, _, err := render.Serving(in, owner("qwen3-8b", loraUID)); err == nil || err.Error() != "render: spec.lora is set and the profile has no LoRA" {
		t.Errorf("error %v", err)
	}
}

func TestAdapterConfigMaps(t *testing.T) {
	uri := func(repo, sha string) string { return platform.ModelURI(plat.Bucket, repo, sha) }
	owl := render.HeldAdapter{Name: "owl", URI: uri("Sauers/Qwen3-8B-tawny-owl-128-neurons", "620d13b2ae1df84992c5074225d38d048fe68a07")}
	npc := render.HeldAdapter{Name: "team/npc", URI: uri("NicoDeVargas/qwen3-8b-npc-dialogue-lora", "471f79f669d96521e1ad303884cb590c03e073dc")}
	o := owner("qwen3-8b", loraUID)
	held, routed := []render.HeldAdapter{npc, owl}, []string{"team/npc", "owl"} // any order gives the same objects
	list, routes := render.AdapterConfigMaps("qwen3-8b", "Qwen/Qwen3-8B", held, routed, o)
	compareDocs(t, "../lora/configmaps.golden.yaml", objects(t, list, routes))
	if held[0] != npc || routed[0] != "team/npc" {
		t.Error("AdapterConfigMaps changed what it was given")
	}
	if got := string(render.AdapterList(held)); got != list.Data[platform.AdaptersKey] {
		t.Errorf("AdapterList %s\nthe ConfigMap  %s", got, list.Data[platform.AdaptersKey])
	}

	list, routes = render.AdapterConfigMaps("m", "a/b", nil, nil, o)
	if got := list.Data[platform.AdaptersKey]; got != `{"adapters":[]}` {
		t.Errorf("no adapters: %s", got)
	}
	if got := routes.Data; !reflect.DeepEqual(got, map[string]string{platform.RoutesBaseModelKey: "a/b", platform.RoutesAdaptersKey: "[]"}) {
		t.Errorf("no routes: %v", got)
	}

	var names []string
	for _, r := range render.AdapterConfigMapRefs("m") {
		if r.GetAPIVersion() != "v1" || r.GetKind() != "ConfigMap" || r.GetNamespace() != platform.Namespace {
			t.Errorf("reference %v", r)
		}
		names = append(names, r.GetName())
	}
	if want := []string{routes.Name, list.Name}; !reflect.DeepEqual(names, want) {
		t.Errorf("references %v, want %v: the routes go first", names, want)
	}
}

// An upgrade from v0.5 changes nothing in the pod of a model without spec.lora but the launcher's text (which the
// goldens leave out), and nothing in its gateway objects. Rendering again gives the same objects. testdata/render/v05 is
// v0.5's own rendering.
func TestAnUpgradeFromV05(t *testing.T) {
	c := cases()[0]
	var last []any
	for range 2 {
		dep, _, _, err := render.Serving(c.in, c.owner)
		if err != nil {
			t.Fatal(err)
		}
		gw, err := render.ModelGateway(c.in, c.owner)
		if err != nil {
			t.Fatal(err)
		}
		compareDocs(t, "../v05/qwen3-8b.deployment.yaml", objects(t, dep))
		old := gatewayGolden(t, "../v05/qwen3-8b.gateway.yaml")
		if len(old) != len(gw) {
			t.Fatalf("%d gateway objects, v0.5 had %d", len(gw), len(old))
		}
		var changed []string
		var now []any
		for i, o := range gw {
			now = append(now, toGeneric(t, o.Object))
			diffs := map[string][2]any{}
			differences("", old[i], now[i], diffs)
			for path, d := range diffs {
				changed = append(changed, fmt.Sprintf("%s%s: %v to %v", o.GetKind(), path, d[0], d[1]))
			}
		}
		sort.Strings(changed)
		if got, want := strings.Join(changed, "\n"), ""; got != want {
			t.Errorf("the gateway's objects changed:\n%s\nwant:\n%s", got, want)
		}
		if last != nil && !reflect.DeepEqual(now, last) {
			t.Error("rendering the same model twice gives two gateways")
		}
		last = now
	}
}

// replanned is in with the service ms, defaulted, validated and planned again.
func replanned(t *testing.T, in render.Input, ms *v1alpha1.ModelService) render.Input {
	t.Helper()
	v1alpha1.Default(ms)
	if errs := v1alpha1.Validate(ms); len(errs) != 0 {
		t.Fatal(errs)
	}
	_, res, refusal, err := modelservice.Plan(context.Background(), recordedHub{}, in.Repo, "main", modelservice.RequestFor(ms, false))
	if err != nil || refusal != nil {
		t.Fatalf("refusal %+v, error %v", refusal, err)
	}
	in.Service, in.Profile = ms, res
	return in
}

// gke-l7-rilb refuses a route that matches on the method, and stops taking changes to the whole gateway with it (GWCER104,
// P08 T14). The fake API server can't know that, so this test does, for every route podserve renders.
func TestNoRouteMatchesOnAMethod(t *testing.T) {
	routes := 0
	for _, dir := range []string{"gateway", "lora", "v05"} {
		files, err := filepath.Glob("../../testdata/render/" + dir + "/*.yaml")
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			data, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			routes += strings.Count(string(data), "kind: HTTPRoute\n")
			if regexp.MustCompile(`(?m)^\s*(- )?method:`).Match(data) {
				t.Errorf("%s: a route matches on the method", f)
			}
		}
	}
	if routes < 5 {
		t.Errorf("%d routes read", routes)
	}
}
