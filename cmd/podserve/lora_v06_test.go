package main

// Spine test (P08 T2) for T12: `git mv` it to cmd/podserve/lora_v06_test.go, unchanged. LoRA in the CLI
// (docs/design/cli.md; D-112, D-117, D-118): `deploy --lora`, `deploy --base`, and `list`, `status` and `delete` with
// adapters. `plan`'s text, JSON and refusals are the goldens in testdata/cli.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/ryanymt/podserve/internal/hffixture"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/profile"
)

const (
	owlRepo   = "Sauers/Qwen3-8B-tawny-owl-128-neurons"
	owlSHA    = "620d13b2ae1df84992c5074225d38d048fe68a07"
	owlPlan   = "Planned: rank 32, 216.0 MiB, on qwen3-8b (" + owlRepo + " @ 620d13b2ae1d)\n"
	owlRecord = "[0:00] record    applied podserve/owl\n"
	endLines  = "Endpoint (in the VPC): http://10.10.0.5/v1 (model \"owl\")\n" +
		"Try it: podserve port-forward   then   curl localhost:8000/v1/models\n"
)

// seedBase is a deployed base; lora nil is a model without spec.lora.
func seedBase(t *testing.T, e *env, name string, lora *v1alpha1.LoRASpec, st v1alpha1.ModelServiceStatus) {
	t.Helper()
	seedScaling(t, e, name, nil, st)
	if lora == nil {
		return
	}
	ms := modelOf(t, e, name)
	ms.Spec.LoRA = lora
	putObject(t, e, ms, kube.ModelServices)
}

var (
	limits    = &v1alpha1.LoRASpec{MaxLoras: 4, MaxLoraRank: 32, MaxCPULoras: 8}
	baseReady = v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseReady, Stage: v1alpha1.StageReady, ResolvedRevision: sha8,
		Endpoint: "http://10.10.0.5/v1", Replicas: 1, ReadyReplicas: 1, Profile: &v1alpha1.ProfileStatus{Kind: "text", GPUType: "nvidia-l4", GPUCount: 1}}
)

func putObject(t *testing.T, e *env, obj any, gvr schema.GroupVersionResource) {
	t.Helper()
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.cluster.Tracker().Update(gvr, &unstructured.Unstructured{Object: u}, platform.Namespace); err != nil {
		t.Fatal(err)
	}
}

func seedAdapter(t *testing.T, e *env, name, base string, st v1alpha1.AdapterStatus) {
	t.Helper()
	a := &v1alpha1.Adapter{Spec: v1alpha1.AdapterSpec{Source: "hf://" + owlRepo, Revision: "main", Base: base, ServedModelName: name}, Status: st}
	a.APIVersion, a.Kind, a.Name, a.Namespace = "podserve.dev/v1alpha1", "Adapter", name, platform.Namespace
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.cluster.Add(kube.Adapters, &unstructured.Unstructured{Object: u}); err != nil {
		t.Fatal(err)
	}
}

func adapterOf(t *testing.T, e *env, name string) *v1alpha1.Adapter {
	t.Helper()
	u, err := e.cluster.Get(kube.Adapters, platform.Namespace, name)
	if err != nil {
		t.Fatal(err)
	}
	var a v1alpha1.Adapter
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &a); err != nil {
		t.Fatal(err)
	}
	return &a
}

// adapterScript gives the Adapter the next status at each of deploy's sleeps, as the operator would.
func adapterScript(t *testing.T, e *env, name string, steps ...v1alpha1.AdapterStatus) {
	e.onSleep = func(n int) {
		if n > len(steps) {
			return
		}
		a := adapterOf(t, e, name)
		a.Status = steps[n-1]
		a.Status.ObservedGeneration, a.Status.RestartedAt = a.Generation, a.Annotations[v1alpha1.AnnotationRestartedAt]
		putObject(t, e, a, kube.Adapters)
	}
}

func at(phase v1alpha1.AdapterPhase, reasonAndMessage ...string) v1alpha1.AdapterStatus {
	st := v1alpha1.AdapterStatus{Phase: phase, ResolvedRevision: owlSHA, Rank: 32, SizeBytes: 226521064}
	if len(reasonAndMessage) == 2 {
		st.Reason, st.Message = reasonAndMessage[0], reasonAndMessage[1]
	}
	return st
}

func owlArgs(more ...string) []string {
	return append([]string{"deploy", "hf://" + owlRepo, "--base", "qwen3-8b", "--name", "owl", "--served-model-name", "owl"}, more...)
}

// ---- a base with LoRA -----------------------------------------------------------------------------

func TestDeployLoRABase(t *testing.T) {
	for _, c := range []struct {
		flags []string
		lora  map[string]any
		args  []string
	}{
		{[]string{"--lora"}, map[string]any{"maxLoras": 4.0, "maxLoraRank": 32.0, "maxCpuLoras": 8.0}, []string{"--max-loras=4", "--max-lora-rank=32", "--max-cpu-loras=8"}},
		{[]string{"--max-loras", "2", "--max-lora-rank=16", "--max-cpu-loras", "3"}, map[string]any{"maxLoras": 2.0, "maxLoraRank": 16.0, "maxCpuLoras": 3.0},
			[]string{"--max-loras=2", "--max-lora-rank=16", "--max-cpu-loras=3"}},
		{nil, nil, nil},
	} {
		e := newEnv(t, false)
		if code := e.run(append([]string{"deploy", "hf://Qwen/Qwen3-8B", "--dry-run"}, c.flags...)...); code != 0 {
			t.Fatalf("%q: exit %d\n%s", c.flags, code, e.stderr.String())
		}
		_, docs, _ := strings.Cut(e.stdout.String(), "\n") // after the Planned line
		var kinds []string
		for _, d := range yamlDocs(t, docs) {
			o := unstructured.Unstructured{Object: d.(map[string]any)}
			kinds = append(kinds, o.GetKind()+"/"+o.GetName())
			if o.GetKind() == "ModelService" {
				got, _, _ := unstructured.NestedMap(o.Object, "spec", "lora")
				if (got == nil) != (c.lora == nil) || (got != nil && !reflect.DeepEqual(got, c.lora)) {
					t.Errorf("%q: spec.lora is %v, want %v", c.flags, got, c.lora)
				}
			}
		}
		want := []string{"ModelService/qwen3-8b", "Job/" + platform.FetchJobName("Qwen/Qwen3-8B", sha8)}
		if c.lora != nil {
			want = append(want, "ConfigMap/qwen3-8b-adapters", "ConfigMap/qwen3-8b-adapter-routes")
		}
		want = append(want, "Deployment/qwen3-8b", "Service/qwen3-8b", "PodMonitoring/qwen3-8b")
		if len(kinds) < len(want) || !reflect.DeepEqual(kinds[:len(want)], want) {
			t.Errorf("%q: the dry run begins with %v, want %v", c.flags, kinds, want)
		}
		for _, a := range c.args {
			if !strings.Contains(docs, "- "+a+"\n") {
				t.Errorf("%q: the pod lacks %s", c.flags, a)
			}
		}
		if c.lora == nil && strings.Contains(docs, "lora") {
			t.Error("a model without --lora mentions LoRA")
		}
	}
}

func TestDeployLoRARefusals(t *testing.T) {
	for _, c := range []struct {
		args   []string
		exit   int
		stderr string
	}{
		{[]string{"hf://Qwen/Qwen3-8B", "--lora", "--snapshots"}, 2, "podserve: invalid spec: spec.lora: can't be used with spec.snapshots\n"},
		{[]string{"hf://Qwen/Qwen3-8B", "--lora", "--gpu", "nvidia-l4", "--gpus", "2"}, 2, "podserve: invalid spec: spec.lora: needs one GPU (spec.accelerator.count is 2)\n"},
		{[]string{"hf://Qwen/Qwen3-8B", "--lora", "--task", "embed"}, 2, "podserve: invalid spec: spec.lora: is for a text-generation model (spec.model.task is embed)\n"},
		{[]string{"hf://Qwen/Qwen3-8B", "--lora", "--task", "rerank"}, 2, "podserve: invalid spec: spec.lora: is for a text-generation model (spec.model.task is rerank)\n"},
		{[]string{"hf://Qwen/Qwen3-8B", "--max-loras", "9"}, 2, "podserve: invalid spec: spec.lora.maxLoras: must be between 1 and 8\n"},
		{[]string{"hf://intfloat/e5-small-v2", "--lora"}, 3, "podserve: cannot serve intfloat/e5-small-v2: podserve serves LoRA adapters on text-generation models only; this one is embed (UNSUPPORTED_LORA_BASE)\n"},
		// An adapter with no base is refused as before v0.6.
		{[]string{"hf://" + owlRepo}, 3, "podserve: cannot serve " + owlRepo + ": the repository is a LoRA adapter, not a whole model; deploy it beside its base model with --base NAME (an Adapter object) (LORA_ADAPTER)\n"},
	} {
		e := newEnv(t, false)
		code := e.run(append([]string{"deploy"}, c.args...)...)
		if code != c.exit || e.stderr.String() != c.stderr {
			t.Errorf("%q: exit %d, want %d\n got %q\nwant %q", c.args, code, c.exit, e.stderr.String(), c.stderr)
		}
	}
	e := newEnv(t, false)
	e.run("deploy", "--help")
	if help := e.stdout.String() + e.stderr.String(); !strings.Contains(help, "start the model's pods from a GKE Pod snapshot (text models on one GPU only)") {
		t.Errorf("--snapshots' help:\n%s", help)
	}
}

// ---- plan -----------------------------------------------------------------------------------------

func TestPlanAdapterErrors(t *testing.T) {
	for _, c := range []struct {
		args   []string
		exit   int
		stderr string
	}{
		{[]string{"--base", "Qwen/Qwen3-8B"}, 2, "podserve: model source Qwen/Qwen3-8B: want hf://ORG/MODEL\n"},
		{[]string{"--base", "hf://no/such"}, 4, "podserve: no/such@main not found on the Hugging Face Hub\n"},
		{[]string{"--base", "hf://Qwen/Qwen3-8B@nope"}, 4, "podserve: Qwen/Qwen3-8B@nope not found on the Hugging Face Hub\n"},
		{[]string{"--base", "hf://Qwen/Qwen3-8B", "--region", "r", "--gpu", "nvidia-l4"}, 2, "podserve: " + owlRepo + " is a LoRA adapter; --gpu is for a model\n"},
		{[]string{"--lora"}, 2, "podserve: " + owlRepo + " is a LoRA adapter; --lora is for a model\n"},
	} {
		e := newEnv(t, false)
		code := e.run(append([]string{"plan", "hf://" + owlRepo}, c.args...)...)
		if code != c.exit || e.stderr.String() != c.stderr || e.stdout.Len() != 0 {
			t.Errorf("%q: exit %d, want %d\n got %q\nwant %q", c.args, code, c.exit, e.stderr.String(), c.stderr)
		}
	}
	e := newEnv(t, false)
	if code := e.run("plan", "hf://"+owlRepo); code != 0 || len(e.outputs) != 0 {
		t.Errorf("exit %d; plan on an adapter ran gcloud: %v", code, e.outputs)
	}

	// An adapter that names no base.
	e = newEnv(t, false)
	d := e.deps()
	d.NewHF = func(string) HFClient { return namelessHF{} }
	if code := run(context.Background(), []string{"plan", "hf://" + owlRepo}, d); code != 2 ||
		e.stderr.String() != "podserve: "+owlRepo+" doesn't say which model it was made on; pass --base hf://ORG/MODEL\n" {
		t.Errorf("no base named: exit %d, %q", code, e.stderr.String())
	}
}

type namelessHF struct{ fakeHF }

func (n namelessHF) Adapter(ctx context.Context, repo, revision string) (profile.Adapter, error) {
	f, err := hffixture.Load(repo)
	if err != nil {
		return profile.Adapter{}, err
	}
	a, err := f.Adapter(false)
	a.Config.BaseModel, a.CardBase = "", nil
	return a, err
}

// ---- an adapter -----------------------------------------------------------------------------------

func TestDeployAdapterFollowsTheStatus(t *testing.T) {
	e := newEnv(t, false)
	e.advance = true
	seedBase(t, e, "qwen3-8b", limits, baseReady)
	adapterScript(t, e, "owl",
		at(v1alpha1.AdapterPending, "BaseNotReady", "its base qwen3-8b isn't up yet (Deploying)"),
		at(v1alpha1.AdapterPending, "BaseNotReady", "its base qwen3-8b isn't up yet (Deploying)"),
		at(v1alpha1.AdapterCaching), at(v1alpha1.AdapterLoading), at(v1alpha1.AdapterReady))
	if code := e.run(owlArgs()...); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	want := owlPlan + owlRecord +
		"[0:02] pending   BaseNotReady: its base qwen3-8b isn't up yet (Deploying)\n" +
		"[0:12] caching   " + owlRepo + "@620d13b2ae1d into gs://my-project-podserve-models/models/hf/" + owlRepo + "/" + owlSHA + "\n" +
		"[0:17] loading   on qwen3-8b\n" +
		"[0:22] ready     owl is ready\n" + endLines
	if e.stdout.String() != want {
		t.Errorf("stdout\n got:\n%s\nwant:\n%s", e.stdout.String(), want)
	}
	a := adapterOf(t, e, "owl")
	if want := (v1alpha1.AdapterSpec{Source: "hf://" + owlRepo, Revision: "main", Base: "qwen3-8b", ServedModelName: "owl"}); a.Spec != want {
		t.Errorf("spec %+v, want %+v", a.Spec, want)
	}
	if len(a.Annotations) != 0 {
		t.Errorf("annotations %v on a first deploy, want none", a.Annotations)
	}
	if len(e.outputs) != 0 {
		t.Errorf("deploying an adapter ran gcloud: %v", e.outputs)
	}
}

func TestDeployAdapterOntoASleepingBase(t *testing.T) {
	e := newEnv(t, false)
	st := baseReady
	st.Phase, st.Stage, st.Replicas, st.ReadyReplicas = v1alpha1.PhaseIdle, v1alpha1.StageIdle, 0, 0
	seedBase(t, e, "qwen3-8b", limits, st)
	before := modelOf(t, e, "qwen3-8b")
	adapterScript(t, e, "owl", at(v1alpha1.AdapterIdle))
	if code := e.run(owlArgs()...); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	if want := owlPlan + owlRecord + "[0:00] idle      qwen3-8b sleeps; the first request for owl wakes it\n" + endLines; e.stdout.String() != want {
		t.Errorf("stdout\n got:\n%s\nwant:\n%s", e.stdout.String(), want)
	}
	if after := modelOf(t, e, "qwen3-8b"); !reflect.DeepEqual(before, after) {
		t.Errorf("the base changed:\n%+v\n%+v", before, after)
	}
}

func TestDeployAdapterEnds(t *testing.T) {
	for _, c := range []struct {
		name   string
		st     v1alpha1.AdapterStatus
		exit   int
		stderr string
	}{
		{"the fetch failed", at(v1alpha1.AdapterFailed, "FETCH_FAILED", "fetch job failed: GATED_NO_TOKEN"), 6, "podserve: fetch job failed: GATED_NO_TOKEN\n"},
		{"the load failed", at(v1alpha1.AdapterFailed, "LOAD_FAILED", "qwen3-8b-x: no"), 7, "podserve: owl failed to load: qwen3-8b-x: no\n"},
		{"an invalid spec", at(v1alpha1.AdapterFailed, "INVALID_SPEC", "spec.base: required"), 2, "podserve: invalid spec: spec.base: required\n"},
		{"a refusal", at(v1alpha1.AdapterFailed, "TOO_MANY_ADAPTERS", "full"), 3, "podserve: cannot serve " + owlRepo + ": full (TOO_MANY_ADAPTERS)\n"},
		{"it takes too long", at(v1alpha1.AdapterLoading), 5, "podserve: owl is not ready after 1m0s (Loading); the operator keeps trying, see: podserve status owl\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, false)
			e.advance = true
			seedBase(t, e, "qwen3-8b", limits, baseReady)
			adapterScript(t, e, "owl", c.st)
			if code := e.run(owlArgs("--timeout", "1m")...); code != c.exit || e.stderr.String() != c.stderr {
				t.Errorf("exit %d, want %d\n got %q\nwant %q", code, c.exit, e.stderr.String(), c.stderr)
			}
		})
	}
	t.Run("no operator", func(t *testing.T) {
		e := newEnv(t, false)
		e.advance = true
		seedBase(t, e, "qwen3-8b", limits, baseReady)
		if code := e.run(owlArgs()...); code != 8 || e.stderr.String() != "podserve: no operator answered: owl has no status for generation 1 after 60s; check the operator with: kubectl -n podserve get deploy podserve-operator\n" {
			t.Errorf("exit %d, %q", code, e.stderr.String())
		}
	})
	t.Run("deleted meanwhile", func(t *testing.T) {
		e := newEnv(t, false)
		seedBase(t, e, "qwen3-8b", limits, baseReady)
		e.onSleep = func(n int) {
			if n == 1 {
				_ = e.cluster.Tracker().Delete(kube.Adapters, platform.Namespace, "owl")
			}
		}
		if code := e.run(owlArgs()...); code != 4 || e.stderr.String() != "podserve: no adapter named owl: it was deleted while deploy followed it\n" {
			t.Errorf("exit %d, %q", code, e.stderr.String())
		}
	})
}

// A Failed adapter is tried again: its deploy sets restarted-at, and an old status is never read as this deploy's.
func TestDeployAdapterAgain(t *testing.T) {
	e := newEnv(t, false)
	seedBase(t, e, "qwen3-8b", limits, baseReady)
	failed := at(v1alpha1.AdapterFailed, "FETCH_FAILED", "fetch job failed: UNKNOWN")
	failed.ObservedGeneration = 1
	seedAdapter(t, e, "owl", "qwen3-8b", failed)
	adapterScript(t, e, "owl", at(v1alpha1.AdapterReady))
	if code := e.run(owlArgs()...); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	const now = "2026-11-11T09:00:00Z"
	if got := adapterOf(t, e, "owl").Annotations[v1alpha1.AnnotationRestartedAt]; got != now {
		t.Errorf("restarted-at %q, want %q", got, now)
	}
	// Running now: the next deploy sends the value back unchanged.
	e2 := e
	e2.stdout.Reset()
	e2.sleeps, e2.now = 0, e.now.Add(3600e9)
	adapterScript(t, e2, "owl", at(v1alpha1.AdapterReady))
	if code := e2.run(owlArgs()...); code != 0 {
		t.Fatalf("exit %d\n%s", code, e2.stderr.String())
	}
	if got := adapterOf(t, e, "owl").Annotations[v1alpha1.AnnotationRestartedAt]; got != now {
		t.Errorf("restarted-at %q after a deploy of a Ready adapter, want %q", got, now)
	}
}

// Each of these ends the deploy with nothing written.
func TestDeployAdapterRefusedFirst(t *testing.T) {
	const cannot = "podserve: cannot serve " + owlRepo + ": "
	for _, c := range []struct {
		name   string
		args   []string
		lora   *v1alpha1.LoRASpec
		exit   int
		stderr string
	}{
		{"no such base", []string{"deploy", "hf://" + owlRepo, "--base", "other"}, limits, 4, "podserve: no model named other: deploy the base model first\n"},
		{"a base without LoRA", owlArgs(), nil, 3, cannot + "its base qwen3-8b serves no adapters; deploy the base again with --lora (spec.lora) (BASE_NO_LORA)\n"},
		{"the base's limit", owlArgs(), &v1alpha1.LoRASpec{MaxLoras: 4, MaxLoraRank: 16, MaxCPULoras: 8}, 3, cannot + "its rank is 32, above the base's limit of 16 (maxLoraRank) (ADAPTER_RANK_TOO_HIGH)\n"},
		{"a name a model has", []string{"deploy", "hf://" + owlRepo, "--base", "qwen3-8b", "--name", "qwen3-8b"}, limits, 2,
			"podserve: a model named qwen3-8b exists already; give the adapter another name with --name\n"},
		{"a bad name", []string{"deploy", "hf://" + owlRepo, "--base", "qwen3-8b", "--name", "Owl"}, limits, 2, "podserve: invalid spec: metadata.name: must be a lowercase DNS label"},
		{"a model's flag", owlArgs("--replicas", "2", "--gpu", "nvidia-l4"), limits, 2, "podserve: --base deploys a LoRA adapter; --gpu is for a model\n"},
		{"--lora", owlArgs("--lora"), limits, 2, "podserve: --base deploys a LoRA adapter; --lora is for a model\n"},
		{"the allowance alone", []string{"deploy", "hf://" + owlRepo, "--allow-base-mismatch"}, limits, 2,
			"podserve: --allow-base-mismatch is for a LoRA adapter; give its base with --base\n"},
		{"-f with --base", []string{"deploy", "-f", "x.yaml", "--base", "qwen3-8b"}, limits, 2, "podserve: -f FILE cannot be combined with SOURCE or spec flags\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, false)
			seedBase(t, e, "qwen3-8b", c.lora, baseReady)
			e.cluster.ClearActions()
			if code := e.run(c.args...); code != c.exit || !strings.HasPrefix(e.stderr.String(), c.stderr) || e.stdout.Len() != 0 {
				t.Errorf("exit %d, want %d; stdout %q\n got %q\nwant %q", code, c.exit, e.stdout.String(), e.stderr.String(), c.stderr)
			}
			noWrites(t, e)
		})
	}
}

func noWrites(t *testing.T, e *env) {
	t.Helper()
	for _, a := range e.cluster.Actions() {
		if v := a.GetVerb(); v != "get" && v != "list" {
			t.Errorf("wrote: %s %s", v, a.GetResource().Resource)
		}
	}
}

func TestDeployAdapterDryRunAndFile(t *testing.T) {
	e := newEnv(t, false)
	seedBase(t, e, "qwen3-8b", limits, baseReady)
	e.cluster.ClearActions()
	if code := e.run(owlArgs("--dry-run")...); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	docs, ok := strings.CutPrefix(e.stdout.String(), owlPlan)
	if !ok {
		t.Fatalf("no Planned line:\n%s", e.stdout.String())
	}
	got := yamlDocs(t, docs)
	if len(got) != 2 {
		t.Fatalf("%d documents, want the Adapter and its fetch Job:\n%s", len(got), docs)
	}
	adapter, job := unstructured.Unstructured{Object: got[0].(map[string]any)}, unstructured.Unstructured{Object: got[1].(map[string]any)}
	if adapter.GetKind() != "Adapter" || adapter.GetName() != "owl" || job.GetName() != platform.FetchJobName(owlRepo, owlSHA) {
		t.Errorf("documents %s/%s and %s/%s", adapter.GetKind(), adapter.GetName(), job.GetKind(), job.GetName())
	}
	if want := "value: gs://my-project-podserve-models/models/hf/" + owlRepo + "/" + owlSHA; !strings.Contains(docs, want) {
		t.Errorf("the fetch Job lacks %q", want)
	}
	noWrites(t, e)

	// From a file, with another base allowed. The dry run's Adapter is a file `deploy -f` takes.
	file := filepath.Join(t.TempDir(), "owl.yaml")
	text := "apiVersion: podserve.dev/v1alpha1\nkind: Adapter\nmetadata: {name: owl}\nspec: {source: \"hf://" + owlRepo + "\", base: qwen3-8b, servedModelName: owl, allowBaseMismatch: true}\n"
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	e = newEnv(t, false)
	seedBase(t, e, "qwen3-8b", limits, baseReady)
	adapterScript(t, e, "owl", at(v1alpha1.AdapterReady))
	if code := e.run("deploy", "-f", file); code != 0 {
		t.Fatalf("-f: exit %d\n%s", code, e.stderr.String())
	}
	if a := adapterOf(t, e, "owl"); !a.Spec.AllowBaseMismatch || a.Spec.Revision != "main" {
		t.Errorf("-f applied %+v", a.Spec)
	}
}

// ---- list, status, delete -------------------------------------------------------------------------

func TestListWithAdapters(t *testing.T) {
	e := newEnv(t, false)
	seedBase(t, e, "qwen3-8b", limits, baseReady)
	seedAdapter(t, e, "owl", "qwen3-8b", at(v1alpha1.AdapterReady))
	seedAdapter(t, e, "zoo", "gone", v1alpha1.AdapterStatus{Phase: v1alpha1.AdapterPending, Reason: "BaseMissing"})
	if code := e.run("list"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	want := "NAME      MODEL                                       KIND  REVISION      GPU           REPLICAS  PHASE    ENDPOINT\n" +
		"owl       hf://Sauers/Qwen3-8B-tawny-owl-128-neurons  lora  620d13b2ae1d  on qwen3-8b   -         Ready    http://10.10.0.5/v1\n" +
		"qwen3-8b  hf://Qwen/Qwen3-8B                          text  b968826d9c46  1x nvidia-l4  1/1       Ready    http://10.10.0.5/v1\n" +
		"zoo       hf://Sauers/Qwen3-8B-tawny-owl-128-neurons  lora  -             on gone       -         Pending  -\n"
	if e.stdout.String() != want {
		t.Errorf("list\n got:\n%s\nwant:\n%s", e.stdout.String(), want)
	}
	if code := e.run("list", "-o", "json"); code != 0 {
		t.Fatalf("json: exit %d", code)
	}
	var rows []map[string]any
	if err := json.Unmarshal(e.stdout.Bytes(), &rows); err != nil || len(rows) != 3 {
		t.Fatalf("json: %v, %d rows", err, len(rows))
	}
	owl := map[string]any{"name": "owl", "source": "hf://" + owlRepo, "kind": "lora", "base": "qwen3-8b", "quantization": "", "toolCallParser": "",
		"revision": "620d13b2ae1d", "gpuType": "", "gpuCount": 0.0, "replicas": 0.0, "readyReplicas": 0.0, "phase": "Ready", "endpoint": "http://10.10.0.5/v1"}
	if !reflect.DeepEqual(rows[0], owl) {
		t.Errorf("json\n got: %v\nwant: %v", rows[0], owl)
	}
	if b, ok := rows[1]["base"]; !ok || b != "" {
		t.Errorf("a model's base is %v (there: %v), want \"\"", b, ok)
	}
}

func TestStatusOfAnAdapterAndItsBase(t *testing.T) {
	e := newEnv(t, false)
	seedBase(t, e, "qwen3-8b", limits, baseReady)
	st := at(v1alpha1.AdapterReady)
	st.Pods = []string{"qwen3-8b-a", "qwen3-8b-b"}
	seedAdapter(t, e, "owl", "qwen3-8b", st)
	seedAdapter(t, e, "ant", "qwen3-8b", v1alpha1.AdapterStatus{Phase: v1alpha1.AdapterFailed, Reason: "NAME_TAKEN", Message: "taken"})
	seedAdapter(t, e, "zoo", "other", v1alpha1.AdapterStatus{})

	status := func(name string) string {
		t.Helper()
		if code := e.run("status", name); code != 0 {
			t.Fatalf("status %s: exit %d\n%s", name, code, e.stderr.String())
		}
		return e.stdout.String()
	}
	want := "Name:      owl\nAdapter:   hf://" + owlRepo + " @ 620d13b2ae1d\nBase:      qwen3-8b\nModel:     owl\nRank:      32\nWeights:   216.0 MiB\n" +
		"Phase:     Ready\nReason:    -\nEndpoint:  http://10.10.0.5/v1\nPods:      qwen3-8b-a, qwen3-8b-b\n"
	if got := status("owl"); got != want {
		t.Errorf("status owl\n got:\n%s\nwant:\n%s", got, want)
	}
	want = "Name:      ant\nAdapter:   hf://" + owlRepo + "\nBase:      qwen3-8b\nModel:     ant\nRank:      -\nWeights:   -\n" +
		"Phase:     Failed\nReason:    NAME_TAKEN: taken\nEndpoint:  -\nPods:      -\n"
	if got := status("ant"); got != want {
		t.Errorf("status ant\n got:\n%s\nwant:\n%s", got, want)
	}
	if got := status("qwen3-8b"); !strings.Contains(got, "\nKV cache:  not read yet (estimated 0.0 GiB)\nLoRA:      2 of 8 adapters (ant, owl), 4 at once, rank up to 32\nPhase:") &&
		!strings.Contains(got, "\nKV cache:  none\nLoRA:      2 of 8 adapters (ant, owl), 4 at once, rank up to 32\nPhase:") {
		t.Errorf("status of the base lacks its LoRA line after KV cache:\n%s", got)
	}

	doc := func(name string) map[string]any {
		t.Helper()
		if code := e.run("status", name, "-o", "json"); code != 0 {
			t.Fatalf("status %s -o json: exit %d", name, code)
		}
		var m map[string]any
		if err := json.Unmarshal(e.stdout.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	owl := map[string]any{"name": "owl", "source": "hf://" + owlRepo, "kind": "lora", "revision": "620d13b2ae1d", "base": "qwen3-8b", "servedModelName": "owl",
		"rank": 32.0, "sizeBytes": 226521064.0, "phase": "Ready", "reason": "", "message": "", "endpoint": "http://10.10.0.5/v1", "pods": []any{"qwen3-8b-a", "qwen3-8b-b"}}
	if got := doc("owl"); !reflect.DeepEqual(got, owl) {
		t.Errorf("json\n got: %v\nwant: %v", got, owl)
	}
	if got := doc("ant")["pods"]; !reflect.DeepEqual(got, []any{}) {
		t.Errorf("no pods in JSON: %v, want []", got)
	}
	if got, want := doc("qwen3-8b")["lora"], (map[string]any{"maxLoras": 4.0, "maxLoraRank": 32.0, "maxCpuLoras": 8.0, "adapters": []any{"ant", "owl"}}); !reflect.DeepEqual(got, want) {
		t.Errorf("the base's lora: %v, want %v", got, want)
	}

	// No adapters, and no LoRA.
	e = newEnv(t, false)
	seedBase(t, e, "qwen3-8b", limits, baseReady)
	seedBase(t, e, "plain", nil, baseReady)
	if got := status("qwen3-8b"); !strings.Contains(got, "\nLoRA:      0 of 8 adapters, 4 at once, rank up to 32\n") {
		t.Errorf("a base with no adapter:\n%s", got)
	}
	if got := status("plain"); strings.Contains(got, "LoRA") {
		t.Errorf("a model without spec.lora has a LoRA line:\n%s", got)
	}
	if got, ok := doc("plain")["lora"]; !ok || got != nil {
		t.Errorf("its JSON's lora is %v (there: %v), want null", got, ok)
	}
	if code := e.run("status", "nobody"); code != 4 || e.stderr.String() != "podserve: no model named nobody\n" {
		t.Errorf("an unknown name: exit %d, %q", code, e.stderr.String())
	}
}

func TestDeleteAdaptersAndTheirBase(t *testing.T) {
	e := newEnv(t, false)
	seedBase(t, e, "qwen3-8b", limits, baseReady)
	seedAdapter(t, e, "owl", "qwen3-8b", at(v1alpha1.AdapterReady))
	seedAdapter(t, e, "ant", "qwen3-8b", at(v1alpha1.AdapterReady))
	seedAdapter(t, e, "bee", "qwen3-8b", at(v1alpha1.AdapterReady))
	if code := e.run("delete", "owl"); code != 0 || e.stdout.String() != "Deleted owl; qwen3-8b unloads it once its open answers end, within about 5 minutes\n" {
		t.Errorf("exit %d, %q %q", code, e.stdout.String(), e.stderr.String())
	}
	if _, err := e.cluster.Get(kube.Adapters, platform.Namespace, "owl"); err == nil {
		t.Error("owl is still there")
	}
	modelOf(t, e, "qwen3-8b") // still there
	if code := e.run("delete", "qwen3-8b"); code != 0 || e.stdout.String() != "Deleted qwen3-8b (pods gone after 0:00)\n"+
		"note: 2 adapter(s) wait for a model named qwen3-8b: ant, bee; remove them with podserve delete\n" {
		t.Errorf("exit %d, %q %q", code, e.stdout.String(), e.stderr.String())
	}
	adapterOf(t, e, "ant") // still there
	if code := e.run("delete", "nobody"); code != 4 || e.stderr.String() != "podserve: no model named nobody\n" {
		t.Errorf("an unknown name: exit %d, %q", code, e.stderr.String())
	}
}
