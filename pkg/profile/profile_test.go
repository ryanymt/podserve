package profile_test

// Spine test (P01 T2; rewritten by P07 T2 for v0.5's kinds). P07 T6 moves it over pkg/profile/profile_test.go
// with `git mv`, unchanged. It runs every case in testdata/profile/plan-cases.json through profile.Plan and
// compares the result, field by field, with testdata/profile/plan-expected.json, which
// testdata/spine/profile/expected.py generates from docs/design/profile.md independently of the Go code
// (tests/profile-expected.test.sh keeps it fresh). The cases and their loader are detect_test.go's (T5).

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/ryanymt/podserve/catalog"
	"github.com/ryanymt/podserve/pkg/profile"
)

// normalise turns a Result (or expected result) into a generic map with "warnings" always a list.
func normalise(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["warnings"] == nil {
		m["warnings"] = []any{}
	}
	return m
}

func TestPlanMatchesReference(t *testing.T) {
	cat, err := profile.LoadCatalog(catalog.GPUsYAML)
	if err != nil {
		t.Fatal(err)
	}
	archs := architectures(t)
	eachCase(t, "profile/plan-expected.json", func(t *testing.T, model profile.Model, req profile.Request, exp expectedCase) {
		got, err := profile.Plan(model, req, cat, archs)
		if exp.Refusal != nil {
			checkRefusal(t, exp, got, err)
			return
		}
		if err != nil {
			t.Fatalf("want a profile, got error %v", err)
		}
		gotJSON, _ := json.Marshal(got)
		g, w := normalise(t, gotJSON), normalise(t, exp.Result)
		for k, wv := range w {
			if !reflect.DeepEqual(g[k], wv) {
				t.Errorf("%s: got %v, want %v", k, g[k], wv)
			}
		}
		for k := range g {
			if _, ok := w[k]; !ok {
				t.Errorf("unexpected field %s = %v in Result JSON", k, g[k])
			}
		}
	})
}

// No text model v0.4 served gets a shorter automatic context, more GPUs or a refusal in v0.5, but for the
// exceptions docs/design/profile.md "The reserve" and "Quantised checkpoints" name (PLAN.md, "The upgrade from
// v0.4"). v0.4's answers are testdata/profile/expected.json, as its own reference script gave them.
func TestNoModelShrinksAgainstV04(t *testing.T) {
	type answer struct {
		GPUCount    int `json:"gpuCount"`
		MaxModelLen int `json:"maxModelLen"`
	}
	read := func(rel string) map[string]*answer {
		var f struct {
			Cases []struct {
				Name   string  `json:"name"`
				Result *answer `json:"result"`
			} `json:"cases"`
		}
		readTestdata(t, rel, &f)
		out := map[string]*answer{}
		for _, c := range f.Cases {
			out[c.Name] = c.Result
		}
		return out
	}
	before, now := read("profile/expected.json"), read("profile/plan-expected.json")
	served := 0
	for name, b := range before {
		if b == nil {
			continue
		}
		served++
		n := now[name]
		if n == nil || n.GPUCount > b.GPUCount || n.MaxModelLen < b.MaxModelLen {
			t.Errorf("%s: v0.4 gave %+v, v0.5 gives %+v", name, *b, n)
		}
	}
	if served < 10 {
		t.Errorf("only %d of v0.4's cases were served: the comparison proves little", served)
	}
}

func TestRefusalIsAnError(t *testing.T) {
	var r *profile.Refusal
	var err error = &profile.Refusal{Code: profile.DoesNotFit, Message: "x"}
	if err.Error() != "DOES_NOT_FIT: x" || !errors.As(err, &r) {
		t.Errorf("Refusal.Error() = %q", err.Error())
	}
}
