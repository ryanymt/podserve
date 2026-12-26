package render_test

// P07 T2 (spine): the fetch Job names the Pooling module's settings, and only them (docs/design/platform.md
// "The fetch Job interface").

import (
	"testing"

	"github.com/ryanymt/podserve/pkg/hf"
	"github.com/ryanymt/podserve/pkg/profile"
	"github.com/ryanymt/podserve/pkg/render"
)

func TestFetchJobExtraFiles(t *testing.T) {
	pooling := func(path string) []profile.Module {
		return []profile.Module{{Type: "sentence_transformers.models.Transformer"}, {Type: "sentence_transformers.models.Pooling", Path: path}}
	}
	files := []profile.File{{Name: "config.json"}, {Name: "1_Pooling/config.json"}, {Name: "1_Pooling/other.bin"}, {Name: "onnx/config.json"}}
	for _, c := range []struct {
		name    string
		modules []profile.Module
		want    string // the variable's value, "" for no variable
	}{
		{"no modules", nil, ""},
		{"a Pooling module", pooling("1_Pooling"), `["1_Pooling/config.json"]`},
		{"a folder the repository lacks", pooling("9_Pooling"), ""},
		{"a path that climbs out", pooling(".."), ""},
		{"a nested path", pooling("a/b"), ""},
		{"no path", pooling(""), ""},
	} {
		in := cases()[0].in
		in.FetchExtraFiles = hf.FetchExtraFiles(profile.Model{Modules: c.modules, Files: files})
		job, err := render.FetchJob(in)
		if err != nil {
			t.Fatal(err)
		}
		env := job.Spec.Template.Spec.Containers[0].Env
		got := ""
		if last := env[len(env)-1]; last.Name == "PODSERVE_EXTRA_FILES" {
			got = last.Value
		}
		if got != c.want || (c.want == "") != (len(env) == 7) {
			t.Errorf("%s: %q in %d variables, want %q", c.name, got, len(env), c.want)
		}
	}
}
