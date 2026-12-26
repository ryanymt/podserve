package v1alpha1_test

// P07 T2 (spine): what v0.5 adds to the API: spec.model.task, the arguments podserve newly owns, snapshots
// beside a task, and whose tool-calling arguments win (docs/design/modelservice.md). It tests spine files
// and passes on main. The API server's own rules (CEL) were checked with its own library.

import (
	"testing"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
)

func v05(edit func(*v1alpha1.ModelService)) *v1alpha1.ModelService {
	ms := &v1alpha1.ModelService{}
	ms.Name = "m"
	ms.Spec.Model.Source = "hf://Qwen/Qwen3-8B"
	edit(ms)
	v1alpha1.Default(ms)
	return ms
}

func TestTask(t *testing.T) {
	if got := v05(func(*v1alpha1.ModelService) {}).Spec.Model.Task; got != v1alpha1.TaskAuto {
		t.Errorf("default task %q, want auto", got)
	}
	for task, want := range map[v1alpha1.ModelTask]string{
		"": "", "auto": "", "generate": "", "embed": "", "rerank": "",
		"Embed":    "spec.model.task: must be one of auto, generate, embed, rerank",
		"classify": "spec.model.task: must be one of auto, generate, embed, rerank",
	} {
		errs := v1alpha1.Validate(v05(func(ms *v1alpha1.ModelService) { ms.Spec.Model.Task = task }))
		got := ""
		if len(errs) > 0 {
			got = errs[0].Error()
		}
		if got != want || len(errs) > 1 {
			t.Errorf("task %q: %v, want %q", task, errs, want)
		}
	}
}

func TestV05OwnedArguments(t *testing.T) {
	for arg, want := range map[string]string{
		"--runner=generate":               "sets --runner, which podserve owns",
		"--runn":                          "abbreviates --runner, which podserve owns",
		"--convert":                       "sets --convert, which podserve owns",
		"--allowed-media-domains=x.com":   "sets --allowed-media-domains, which podserve owns",
		"--allowed_media_domains":         "sets --allowed_media_domains, which podserve owns",
		"--allowed-local-media-path=/etc": "sets --allowed-local-media-path, which podserve owns",
		"--allowed":                       "abbreviates --allowed-media-domains, which podserve owns",
		"--limit-mm-per-prompt":           "",
		"--enable-auto-tool-choice":       "",
		"--tool-call-parser=hermes":       "",
		"--pooler-config":                 "",
	} {
		errs := v1alpha1.Validate(v05(func(ms *v1alpha1.ModelService) { ms.Spec.Engine.ExtraArgs = []string{arg} }))
		got := ""
		if len(errs) > 0 {
			got = errs[0].Message
		}
		if got != want {
			t.Errorf("%s: %q, want %q", arg, got, want)
		}
	}
}

func TestSnapshotsNeedATextTask(t *testing.T) {
	yes, no := true, false
	for _, c := range []struct {
		snapshots *bool
		task      v1alpha1.ModelTask
		want      string
	}{
		{&yes, "auto", ""}, {&yes, "generate", ""}, {&no, "embed", ""}, {nil, "rerank", ""},
		{&yes, "embed", "spec.snapshots: is for a text-generation model (spec.model.task is embed)"},
		{&yes, "rerank", "spec.snapshots: is for a text-generation model (spec.model.task is rerank)"},
	} {
		errs := v1alpha1.Validate(v05(func(ms *v1alpha1.ModelService) { ms.Spec.Snapshots, ms.Spec.Model.Task = c.snapshots, c.task }))
		got := ""
		if len(errs) > 0 {
			got = errs[0].Error()
		}
		if got != c.want {
			t.Errorf("task %s: %q, want %q", c.task, got, c.want)
		}
	}
}

func TestSetsToolCalling(t *testing.T) {
	for _, c := range []struct {
		args []string
		want bool
	}{
		{nil, false},
		{[]string{"--enable-auto-tool-choice"}, true},
		{[]string{"--enable_auto_tool_choice"}, true},
		{[]string{"--no-enable-auto-tool-choice"}, true},
		{[]string{"--no-enable-auto"}, true},
		{[]string{"--enable-auto"}, true},
		{[]string{"--tool-call-parser", "hermes"}, true},
		{[]string{"--tool-call-parser=hermes"}, true},
		{[]string{" --tool-call-parser hermes"}, true},
		{[]string{"--tool-call"}, true},
		{[]string{"--max-num-seqs", "8", "--tool-call-parser=x"}, true},
		{[]string{"--tool-parser-plugin=/x.py"}, false},
		{[]string{"--enable-prefix-caching"}, false},
		{[]string{"--no-enable-prefix-caching"}, false},
		{[]string{"tool-call-parser"}, false},
		{[]string{"-"}, false},
		{[]string{"--"}, false},
		{[]string{"--reasoning-parser=qwen3"}, false},
	} {
		if got := v1alpha1.SetsToolCalling(v05(func(ms *v1alpha1.ModelService) { ms.Spec.Engine.ExtraArgs = c.args })); got != c.want {
			t.Errorf("%q: %v, want %v", c.args, got, c.want)
		}
	}
}
