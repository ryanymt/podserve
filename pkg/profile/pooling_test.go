package profile_test

// P07 T2 (spine): which module holds an embedding model's pooling settings, and which file podserve reads
// them from (docs/design/profile.md "Pooling").

import (
	"testing"

	"github.com/ryanymt/podserve/pkg/profile"
)

func TestPoolingModule(t *testing.T) {
	const old, newer = "sentence_transformers.models.Pooling", "sentence_transformers.sentence_transformer.modules.pooling.Pooling"
	mod := func(typ, path string) profile.Module { return profile.Module{Type: typ, Path: path} }
	for _, c := range []struct {
		name    string
		modules []profile.Module
		want    string // the path; "-" for none
	}{
		{"none", nil, "-"},
		{"no pooling", []profile.Module{mod("sentence_transformers.models.Transformer", "")}, "-"},
		{"after the transformer", []profile.Module{mod("sentence_transformers.models.Transformer", ""), mod(old, "1_Pooling")}, "1_Pooling"},
		{"the newer name", []profile.Module{mod(newer, "p")}, "p"},
		{"the first of two", []profile.Module{mod(old, "a"), mod(newer, "b")}, "a"},
		{"another class called Pooling", []profile.Module{mod("custom.Pooling", "x")}, "-"},
	} {
		got, ok := profile.PoolingModule(c.modules)
		if !ok {
			got.Path = "-"
		}
		if got.Path != c.want {
			t.Errorf("%s: %q, want %q", c.name, got.Path, c.want)
		}
	}
}

func TestModuleConfigFile(t *testing.T) {
	for path, want := range map[string]string{
		"1_Pooling": "1_Pooling/config.json", "pool.v2": "pool.v2/config.json", "_p": "_p/config.json",
		"": "", ".": "", "..": "", ".hidden": "", "/etc": "", "a/b": "", "../x": "", "a/": "", "a b": "", "a\n": "", "-p": "",
	} {
		if got := (profile.Module{Path: path}).ConfigFile(); got != want {
			t.Errorf("%q: %q, want %q", path, got, want)
		}
	}
}
