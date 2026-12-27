package v1alpha1_test

// P08 T2 (spine): what v0.6 adds to the API: spec.lora, the LoRA arguments podserve newly owns, and the
// Adapter resource (docs/design/modelservice.md). It tests spine files and passes on main.

import (
	"reflect"
	"testing"

	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"

	"github.com/ryanymt/podserve/config/crd"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
)

func messages(errs []v1alpha1.FieldError) []string {
	var out []string
	for _, e := range errs {
		out = append(out, e.Error())
	}
	return out
}

func TestLoRADefaults(t *testing.T) {
	if ms := v05(func(*v1alpha1.ModelService) {}); ms.Spec.LoRA != nil {
		t.Errorf("LoRA turned on by Default: %+v", ms.Spec.LoRA)
	}
	for _, c := range []struct{ in, want v1alpha1.LoRASpec }{
		{v1alpha1.LoRASpec{}, v1alpha1.LoRASpec{MaxLoras: 4, MaxLoraRank: 32, MaxCPULoras: 8}},
		{v1alpha1.LoRASpec{MaxLoras: 2, MaxLoraRank: 16}, v1alpha1.LoRASpec{MaxLoras: 2, MaxLoraRank: 16, MaxCPULoras: 8}},
		{v1alpha1.LoRASpec{MaxCPULoras: 4}, v1alpha1.LoRASpec{MaxLoras: 4, MaxLoraRank: 32, MaxCPULoras: 4}},
	} {
		in := c.in
		ms := v05(func(ms *v1alpha1.ModelService) { ms.Spec.LoRA = &in })
		if *ms.Spec.LoRA != c.want {
			t.Errorf("defaults: got %+v, want %+v", *ms.Spec.LoRA, c.want)
		}
		if errs := v1alpha1.Validate(ms); errs != nil {
			t.Errorf("%+v refused: %v", c.want, errs)
		}
	}
}

func TestLoRAValidation(t *testing.T) {
	yes := true
	for name, c := range map[string]struct {
		edit func(*v1alpha1.ModelService)
		want []string
	}{
		"too many slots": {func(ms *v1alpha1.ModelService) { ms.Spec.LoRA.MaxLoras = 9; ms.Spec.LoRA.MaxCPULoras = 9 },
			[]string{"spec.lora.maxLoras: must be between 1 and 8"}},
		"a rank vLLM doesn't take": {func(ms *v1alpha1.ModelService) { ms.Spec.LoRA.MaxLoraRank = 24 },
			[]string{"spec.lora.maxLoraRank: must be one of 8, 16, 32, 64, 128"}},
		"fewer in all than at once": {func(ms *v1alpha1.ModelService) { ms.Spec.LoRA.MaxCPULoras = 2 },
			[]string{"spec.lora.maxCpuLoras: must be at least spec.lora.maxLoras (4)"}},
		"too many in all": {func(ms *v1alpha1.ModelService) { ms.Spec.LoRA.MaxCPULoras = 17 },
			[]string{"spec.lora.maxCpuLoras: must be between 1 and 16"}},
		"snapshots": {func(ms *v1alpha1.ModelService) { ms.Spec.Snapshots = &yes },
			[]string{"spec.lora: can't be used with spec.snapshots"}},
		"two GPUs": {func(ms *v1alpha1.ModelService) { ms.Spec.Accelerator.Type = "nvidia-l4"; ms.Spec.Accelerator.Count = 2 },
			[]string{"spec.lora: needs one GPU (spec.accelerator.count is 2)"}},
		"embed":    {func(ms *v1alpha1.ModelService) { ms.Spec.Model.Task = "embed" }, []string{"spec.lora: is for a text-generation model (spec.model.task is embed)"}},
		"generate": {func(ms *v1alpha1.ModelService) { ms.Spec.Model.Task = "generate" }, nil},
	} {
		ms := v05(func(ms *v1alpha1.ModelService) { ms.Spec.LoRA = &v1alpha1.LoRASpec{}; c.edit(ms) })
		if got := messages(v1alpha1.Validate(ms)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestV06OwnedArguments(t *testing.T) {
	for arg, want := range map[string]string{
		"--enable-lora":                "sets --enable-lora, which podserve owns",
		"--enable_lora":                "sets --enable_lora, which podserve owns",
		"--no-enable-lora":             "sets --no-enable-lora, which podserve owns",
		"--enable-lor":                 "abbreviates --enable-lora, which podserve owns",
		"--max-loras=2":                "sets --max-loras, which podserve owns",
		"--max-lora-rank 64":           "sets --max-lora-rank, which podserve owns",
		"--max-lora":                   "abbreviates --max-loras, which podserve owns",
		"--max_cpu_loras=4":            "sets --max_cpu_loras, which podserve owns",
		"--max-cpu":                    "abbreviates --max-cpu-loras, which podserve owns",
		"--lora-modules":               "sets --lora-modules, which podserve owns",
		"--lora-dtype=float16":         "sets --lora-dtype, which podserve owns",
		"--lora-target-modules":        "sets --lora-target-modules, which podserve owns",
		"--default-mm-loras":           "sets --default-mm-loras, which podserve owns",
		"--fully-sharded-loras":        "sets --fully-sharded-loras, which podserve owns",
		"--no-fully-sharded-loras":     "sets --no-fully-sharded-loras, which podserve owns",
		"--specialize-active-lora":     "sets --specialize-active-lora, which podserve owns",
		"--middleware=x.Y":             "sets --middleware, which podserve owns",
		"--middle":                     "abbreviates --middleware, which podserve owns",
		"--max-num-seqs=8":             "",
		"--enable-prefix-caching":      "",
		"--no-enable-prefix-caching":   "",
		"--compilation-config":         "",
		"--max-logprobs":               "",
		"--enable-auto-tool-choice":    "",
		"--no-enable-auto-tool-choice": "",
	} {
		errs := v1alpha1.Validate(v05(func(ms *v1alpha1.ModelService) { ms.Spec.Engine.ExtraArgs = []string{arg} }))
		got := ""
		if len(errs) > 0 {
			got = errs[0].Message
		}
		if got != want {
			t.Errorf("%s: got %q, want %q", arg, got, want)
		}
	}
}

func adapter(edit func(*v1alpha1.Adapter)) *v1alpha1.Adapter {
	a := &v1alpha1.Adapter{}
	a.Name = "owl"
	a.Spec.Source = "hf://Sauers/Qwen3-8B-tawny-owl-128-neurons"
	a.Spec.Base = "qwen3-8b"
	edit(a)
	v1alpha1.DefaultAdapter(a)
	return a
}

func TestAdapterDefaultsAndValidation(t *testing.T) {
	a := adapter(func(*v1alpha1.Adapter) {})
	if a.Namespace != "podserve" || a.Spec.Revision != "main" || a.Spec.ServedModelName != "Sauers/Qwen3-8B-tawny-owl-128-neurons" || a.Spec.AllowBaseMismatch {
		t.Errorf("defaults: %+v", a)
	}
	for name, c := range map[string]struct {
		edit func(*v1alpha1.Adapter)
		want []string
	}{
		"valid":     {func(*v1alpha1.Adapter) {}, nil},
		"no name":   {func(a *v1alpha1.Adapter) { a.Name = "" }, []string{"metadata.name: required"}},
		"epp name":  {func(a *v1alpha1.Adapter) { a.Name = "x-epp" }, []string{`metadata.name: must not end with "-epp" (a model's endpoint picker uses that name)`}},
		"no source": {func(a *v1alpha1.Adapter) { a.Spec.Source = ""; a.Spec.ServedModelName = "owl" }, []string{"spec.source: required"}},
		"a path":    {func(a *v1alpha1.Adapter) { a.Spec.Source = "gs://b/x"; a.Spec.ServedModelName = "owl" }, []string{"spec.source: must be hf://ORG/MODEL"}},
		"no base":   {func(a *v1alpha1.Adapter) { a.Spec.Base = "" }, []string{"spec.base: required"}},
		"a repo as base": {func(a *v1alpha1.Adapter) { a.Spec.Base = "Qwen/Qwen3-8B" },
			[]string{"spec.base: must be the name of a ModelService"}},
		"served name": {func(a *v1alpha1.Adapter) { a.Spec.ServedModelName = "a,b" },
			[]string{"spec.servedModelName: must match [A-Za-z0-9][A-Za-z0-9._/-]*, at most 128 characters"}},
	} {
		if got := messages(v1alpha1.ValidateAdapter(adapter(c.edit))); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestLoadAdapterAndFileKind(t *testing.T) {
	good := "apiVersion: podserve.dev/v1alpha1\nkind: Adapter\nmetadata: {name: owl}\nspec: {source: hf://a/b, base: m}\n"
	if a, err := v1alpha1.LoadAdapter([]byte(good)); err != nil || a.Spec.Base != "m" {
		t.Errorf("LoadAdapter: %+v, %v", a, err)
	}
	if _, err := v1alpha1.LoadAdapter([]byte(good + "  extra: 1\n")); err == nil {
		t.Error("an unknown field was accepted")
	}
	for in, want := range map[string]string{
		good: "Adapter",
		"apiVersion: podserve.dev/v1alpha1\nkind: ModelService\n": "ModelService",
		"apiVersion: podserve.dev/v1alpha1\nkind: ModelCache\n":   "",
		"apiVersion: v1\nkind: Adapter\n":                         "",
	} {
		if got, err := v1alpha1.FileKind([]byte(in)); got != want || (err == nil) != (want != "") {
			t.Errorf("FileKind(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestAdapterCRDMatchesTypes(t *testing.T) {
	var c apiextv1.CustomResourceDefinition
	if err := yaml.Unmarshal(crd.AdaptersYAML, &c); err != nil {
		t.Fatal(err)
	}
	if c.Spec.Names.Kind != v1alpha1.AdapterKind || c.Spec.Names.Plural != v1alpha1.AdapterResource || c.Spec.Versions[0].Subresources == nil || c.Spec.Versions[0].Subresources.Status == nil {
		t.Fatalf("CRD %s/%s", c.Spec.Names.Kind, c.Spec.Names.Plural)
	}
	root := c.Spec.Versions[0].Schema.OpenAPIV3Schema
	for _, part := range []struct {
		name string
		typ  reflect.Type
	}{{"spec", reflect.TypeOf(v1alpha1.AdapterSpec{})}, {"status", reflect.TypeOf(v1alpha1.AdapterStatus{})}} {
		fromGo, fromCRD := map[string]bool{}, map[string]bool{}
		jsonFields(part.name, part.typ, fromGo)
		schemaFields(part.name, root.Properties[part.name], fromCRD)
		if !reflect.DeepEqual(keys(fromGo), keys(fromCRD)) {
			t.Errorf("%s fields differ\n Go: %v\nCRD: %v", part.name, keys(fromGo), keys(fromCRD))
		}
	}
	if req := root.Properties["spec"].Required; !reflect.DeepEqual(req, []string{"base", "source"}) {
		t.Errorf("spec required = %v, want [base source]", req)
	}
}
