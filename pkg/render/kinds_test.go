package render_test

// Parked spine test (P07 T2) for T7: `git mv` it to pkg/render/kinds_test.go, unchanged. What each kind of model
// renders (docs/design/platform.md "The arguments of each kind"), from the recorded model through the plan, as the
// CLI and the operator do it, against testdata/render/kinds/*.golden.yaml; and what an upgrade from v0.4 changes.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/ryanymt/podserve/internal/hffixture"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/profile"
	"github.com/ryanymt/podserve/pkg/render"
)

// recordedHub answers with testdata/hf's models.
type recordedHub struct{}

func (recordedHub) Model(_ context.Context, repo, _ string) (profile.Model, error) {
	f, err := hffixture.Load(repo)
	if err != nil {
		return profile.Model{}, err
	}
	return f.Model(false)
}

// planned is the render input for repo served as name, planned as the CLI and the operator plan it.
func planned(t *testing.T, name, repo string, extraArgs ...string) render.Input {
	t.Helper()
	ms := &v1alpha1.ModelService{}
	ms.Name, ms.Namespace = name, platform.Namespace
	ms.Spec.Model.Source = "hf://" + repo
	ms.Spec.Engine.ExtraArgs = extraArgs
	v1alpha1.Default(ms)
	if errs := v1alpha1.Validate(ms); len(errs) != 0 {
		t.Fatalf("%s: %v", repo, errs)
	}
	m, res, refusal, err := modelservice.Plan(context.Background(), recordedHub{}, repo, "main", modelservice.RequestFor(ms, false))
	if err != nil || refusal != nil {
		t.Fatalf("%s: refusal %+v, error %v", repo, refusal, err)
	}
	return render.Input{Service: ms, Repo: repo, Revision: m.Revision, Profile: res, Platform: plat,
		FetchScratchBytes: 1 << 30, Version: "v0.1.0-test", Launcher: launcherFixture()}
}

func readDeployment(t *testing.T, path ...string) any {
	t.Helper()
	root, err := hffixture.Root()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(append([]string{filepath.Dir(root), "render"}, path...)...))
	if err != nil {
		t.Fatal(err)
	}
	var v any
	if err := yaml.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return prune(v)
}

var kindModels = map[string]string{
	"text-awq":      "Qwen/Qwen3-14B-AWQ",
	"vision":        "Qwen/Qwen3-VL-4B-Instruct",
	"embed":         "Qwen/Qwen3-Embedding-0.6B",
	"embed-encoder": "intfloat/e5-small-v2",
	"rerank":        "BAAI/bge-reranker-v2-m3",
}

func TestKindsMatchTheirGoldens(t *testing.T) {
	for name, repo := range kindModels {
		t.Run(name, func(t *testing.T) {
			in := planned(t, name, repo)
			for _, snapshots := range []bool{false, true} { // the platform's default is for text models only
				if snapshots && in.Profile.Kind == profile.KindText {
					continue
				}
				in.Platform.Levers.PodSnapshots = snapshots
				dep, _, _, err := render.Serving(in, owner(name, "11111111-2222-3333-4444-555555555555"))
				if err != nil {
					t.Fatal(err)
				}
				diff(t, fmt.Sprintf("the Deployment, snapshots by default %v,", snapshots), toGeneric(t, dep), readDeployment(t, "kinds", name+".golden.yaml"))
				if p, err := render.SnapshotPolicy(in, owner(name, "u")); err != nil || p != nil {
					t.Errorf("a snapshot policy with the platform's default %v: %v, %v", snapshots, p, err)
				}
			}
		})
	}
}

// Asking for snapshots in the spec doesn't turn them on for another kind either: the plan refuses it first
// (modelservice.SnapshotsRefusal), and render never mixes the two.
func TestSnapshotsOnlyForText(t *testing.T) {
	for _, k := range []profile.Kind{"", profile.KindText, profile.KindVision, profile.KindEmbed, profile.KindRerank} {
		in := cases()[0].in
		in.Service = in.Service.DeepCopy()
		in.Service.Spec.Snapshots = ptr(true)
		in.Profile.Kind = k
		if got, want := render.SnapshotsOn(in), k == "" || k == profile.KindText; got != want {
			t.Errorf("%q: SnapshotsOn = %v, want %v", k, got, want)
		}
	}
}

// Every form validation.go accepts for a tool-calling flag leaves the parser to the user: podserve sets neither
// argument, and the user's come last as given.
func TestToolCallingInExtraArgs(t *testing.T) {
	for _, extra := range [][]string{
		{"--tool-call-parser=pythonic"},
		{"--tool-call-parser", "pythonic"},
		{"--enable-auto-tool-choice"},
		{"--enable-auto-tool-choice", "--tool-call-parser=pythonic", "--seed=1"},
	} {
		for _, repo := range []string{"Qwen/Qwen3-8B", "Qwen/Qwen3-VL-4B-Instruct"} {
			_, c, _ := vllmPod(t, planned(t, "m", repo, extra...))
			_, engine := engineArgs(t, c)
			n := len(engine) - len(extra)
			if !reflect.DeepEqual(engine[n:], extra) {
				t.Errorf("%s %q: the engine's arguments end %q", repo, extra, engine[n:])
			}
			for _, a := range engine[:n] {
				if strings.HasPrefix(a, "--tool-call-parser") || strings.HasPrefix(a, "--enable-auto-tool-choice") {
					t.Errorf("%s %q: podserve added %s", repo, extra, a)
				}
			}
		}
	}
	_, c, _ := vllmPod(t, planned(t, "m", "Qwen/Qwen3-8B", "--seed=1"))
	if _, engine := engineArgs(t, c); !contains(engine, "--tool-call-parser=hermes") || !contains(engine, "--enable-auto-tool-choice") {
		t.Errorf("an unrelated argument turned tool calling off: %q", engine)
	}
}

// A model with no KV cache scales on its queue alone; an embedding model with one keeps both metrics.
func TestScalingWithoutAKVCache(t *testing.T) {
	scale := func(in render.Input) render.Input {
		in.Service.Spec.Replicas = nil
		in.Service.Spec.Autoscaling = &v1alpha1.AutoscalingSpec{MinReplicas: ptr(int32(1)), MaxReplicas: 3}
		return in
	}
	o := owner("qwen3-8b", "11111111-2222-3333-4444-555555555555")
	for repo, golden := range map[string]string{
		"intfloat/e5-small-v2":      "no-kv-cache.golden.yaml",
		"BAAI/bge-reranker-v2-m3":   "no-kv-cache.golden.yaml",
		"Qwen/Qwen3-Embedding-0.6B": "qwen3-8b.golden.yaml",
		"Qwen/Qwen3-VL-4B-Instruct": "qwen3-8b.golden.yaml",
	} {
		objs, err := render.Autoscaling(scale(planned(t, "qwen3-8b", repo)), o)
		if err != nil {
			t.Fatal(err)
		}
		compareDocs(t, "../autoscaling/"+golden, objs)
	}
}

// differences are the paths at which a and b differ, each with both values.
func differences(path string, a, b any, out map[string][2]any) {
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if aok && bok {
		for k := range am {
			differences(path+"/"+k, am[k], bm[k], out)
		}
		for k := range bm {
			if _, ok := am[k]; !ok {
				out[path+"/"+k] = [2]any{nil, bm[k]}
			}
		}
		return
	}
	al, aok := a.([]any)
	bl, bok := b.([]any)
	if aok && bok && len(al) == len(bl) {
		for i := range al {
			differences(fmt.Sprintf("%s/%d", path, i), al[i], bl[i], out)
		}
		return
	}
	if !reflect.DeepEqual(a, b) {
		out[path] = [2]any{a, b}
	}
}

// An upgrade changes a model's pod once, and only by what v0.5 adds: v0.4's own rendering of this spec
// (testdata/render/v04, made by v0.4's code) gains the tool-calling arguments and the cache key that covers them.
// Rendering v0.5's again gives the same template, so nothing restarts a second time.
func TestAnUpgradeChangesThePodOnce(t *testing.T) {
	c := cases()[0]
	in := planned(t, "qwen3-8b", "Qwen/Qwen3-8B")
	in.Service = c.in.Service
	deployment := func() any {
		t.Helper()
		dep, _, _, err := render.Serving(in, c.owner)
		if err != nil {
			t.Fatal(err)
		}
		return toGeneric(t, dep)
	}
	old, now := readDeployment(t, "v04", "qwen3-8b.deployment.yaml"), deployment()
	if again := deployment(); !reflect.DeepEqual(now, again) {
		t.Error("rendering the same spec twice gives two templates")
	}
	diffs := map[string][2]any{}
	differences("", old, now, diffs)
	var paths []string
	for p := range diffs {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	const args, env, key = "/spec/template/spec/containers/0/args", "/spec/template/spec/containers/0/env", "/spec/template/metadata/labels/podserve.dev/cache-key"
	if !reflect.DeepEqual(paths, []string{key, args, env}) {
		t.Fatalf("the pod changed at %v, want the cache key's label, the arguments and the environment only", paths)
	}
	wantEnv := append(append([]any{}, diffs[env][0].([]any)...), map[string]any{"name": platform.KeepAliveEnv, "value": "620"})
	if !reflect.DeepEqual(diffs[env][1], wantEnv) {
		t.Errorf("environment\n got: %v\nwant: %v", diffs[env][1], wantEnv)
	}
	oldKey, newKey := diffs[key][0].(string), diffs[key][1].(string)
	var want []any
	for _, a := range diffs[args][0].([]any) {
		if a == "--cache-key="+oldKey {
			a = "--cache-key=" + newKey
		}
		if a == "--env-hash=cde357956cd5" {
			a = "--env-hash=1d44e8365f8c" // KeepAliveEnv (T16)
		}
		if a == "--max-model-len=17408" {
			a = "--max-model-len=18432" // the smaller reserve (T16)
		}
		want = append(want, a)
		if a == "--dtype=bfloat16" {
			want = append(want, "--enable-auto-tool-choice", "--tool-call-parser=hermes")
		}
	}
	if !reflect.DeepEqual(diffs[args][1], want) {
		t.Errorf("arguments\n got: %q\nwant: %q", diffs[args][1], want)
	}
}
