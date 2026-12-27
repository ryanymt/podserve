package profile_test

// Spine test (P08 T2) for T6: `git mv` it to pkg/profile/lora_plan_test.go, unchanged. It runs every case in
// testdata/profile/lora-cases.json through profile.Plan and compares the result with lora-expected.json, which
// testdata/spine/profile/expected.py generates from docs/design/profile.md "LoRA" independently of the Go code.
// change is adapter_test.go's (T5).

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/ryanymt/podserve/catalog"
	"github.com/ryanymt/podserve/internal/hffixture"
	"github.com/ryanymt/podserve/pkg/profile"
)

func TestPlanWithLoRAMatchesReference(t *testing.T) {
	var cases struct {
		Cases []struct {
			Name    string          `json:"name"`
			Repo    string          `json:"repo"`
			Request profile.Request `json:"request"`
			Model   json.RawMessage `json:"model"`
		} `json:"cases"`
	}
	var want struct {
		Cases []expectedCase `json:"cases"`
	}
	readTestdata(t, "profile/lora-cases.json", &cases)
	readTestdata(t, "profile/lora-expected.json", &want)
	if len(cases.Cases) != len(want.Cases) || len(want.Cases) < 25 {
		t.Fatalf("%d cases, %d expected: regenerate them", len(cases.Cases), len(want.Cases))
	}
	cat, err := profile.LoadCatalog(catalog.GPUsYAML)
	if err != nil {
		t.Fatal(err)
	}
	archs, codes := architectures(t), map[string]bool{}
	for i, c := range cases.Cases {
		exp := want.Cases[i]
		t.Run(c.Name, func(t *testing.T) {
			if exp.Name != c.Name || c.Request.LoRA == nil {
				t.Fatalf("case %d is %q (lora %v), want %q", i, exp.Name, c.Request.LoRA, c.Name)
			}
			f, err := hffixture.Load(c.Repo)
			if err != nil {
				t.Fatal(err)
			}
			m, err := f.Model(c.Request.HasToken)
			if err != nil {
				t.Fatal(err)
			}
			if c.Model != nil {
				change(t, c.Model, &m)
			}
			got, err := profile.Plan(m, c.Request, cat, archs)
			if exp.Refusal != nil {
				codes[exp.Refusal.Code] = true
				checkRefusal(t, exp, got, err)
				return
			}
			if err != nil {
				t.Fatalf("want a profile, got error %v", err)
			}
			b, _ := json.Marshal(got)
			if g, w := normalise(t, b), normalise(t, exp.Result); !reflect.DeepEqual(g, w) {
				t.Errorf("\n got: %v\nwant: %v", g, w)
			}
		})
	}
	for _, c := range []profile.Code{profile.UnsupportedLoRABase, profile.LoRADoesNotFit, profile.DoesNotFit, profile.InvalidConfig} {
		if !codes[string(c)] {
			t.Errorf("no case is refused with %s", c)
		}
	}
}
