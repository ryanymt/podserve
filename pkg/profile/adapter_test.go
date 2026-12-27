package profile_test

// Spine test (P08 T2) for T5: `git mv` it to pkg/profile/adapter_test.go, unchanged. It runs every case in
// testdata/profile/adapter-cases.json through profile.CheckAdapter and compares the answer with
// adapter-expected.json, which testdata/spine/profile/expected.py generates from docs/design/profile.md "The
// adapter check" independently of the Go code.

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/ryanymt/podserve/catalog"
	"github.com/ryanymt/podserve/internal/hffixture"
	"github.com/ryanymt/podserve/pkg/profile"
)

func loraRules(t *testing.T) profile.LoRARules {
	t.Helper()
	r, err := profile.LoadLoRARules(catalog.VLLMLoRA)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCheckAdapterMatchesReference(t *testing.T) {
	var cases struct {
		Cases []struct {
			Name      string                 `json:"name"`
			Adapter   string                 `json:"adapter"`
			Base      string                 `json:"base"`
			BaseRepo  string                 `json:"baseRepo"`
			Change    json.RawMessage        `json:"change"`
			BaseModel json.RawMessage        `json:"baseModel"`
			Request   profile.AdapterRequest `json:"request"`
		} `json:"cases"`
	}
	var want struct {
		Cases []expectedCase `json:"cases"`
	}
	readTestdata(t, "profile/adapter-cases.json", &cases)
	readTestdata(t, "profile/adapter-expected.json", &want)
	if len(cases.Cases) != len(want.Cases) || len(want.Cases) < 50 {
		t.Fatalf("%d cases, %d expected: regenerate them", len(cases.Cases), len(want.Cases))
	}
	archs, rules, codes := architectures(t), loraRules(t), map[string]bool{}
	for i, c := range cases.Cases {
		exp := want.Cases[i]
		t.Run(c.Name, func(t *testing.T) {
			if exp.Name != c.Name {
				t.Fatalf("case %d is %q, want %q", i, exp.Name, c.Name)
			}
			af, err := hffixture.Load(c.Adapter)
			if err != nil {
				t.Fatal(err)
			}
			adapter, err := af.Adapter(c.Request.HasToken)
			if err != nil {
				t.Fatal(err)
			}
			bf, err := hffixture.Load(c.Base)
			if err != nil {
				t.Fatal(err)
			}
			base, err := bf.Model(c.Request.HasToken)
			if err != nil {
				t.Fatal(err)
			}
			if c.BaseRepo != "" {
				base.Repo = c.BaseRepo
			}
			if c.Change != nil {
				change(t, c.Change, &adapter)
			}
			if c.BaseModel != nil {
				change(t, c.BaseModel, &base)
			}
			before, _ := json.Marshal([]any{adapter, base})
			got, err := profile.CheckAdapter(adapter, base, c.Request, archs, rules)
			if after, _ := json.Marshal([]any{adapter, base}); string(after) != string(before) {
				t.Error("CheckAdapter changed what it was given")
			}
			if exp.Refusal != nil {
				codes[exp.Refusal.Code] = true
				checkRefusal(t, exp, got, err)
				return
			}
			if err != nil {
				t.Fatalf("want a result, got error %v", err)
			}
			b, _ := json.Marshal(got)
			var g, w any
			json.Unmarshal(b, &g)
			json.Unmarshal(exp.Result, &w)
			if !reflect.DeepEqual(g, w) {
				t.Errorf("\n got: %s\nwant: %v", b, w)
			}
		})
	}
	for _, c := range []profile.Code{profile.GatedNoToken, profile.NotAnAdapter, profile.InvalidAdapter, profile.NotLoRA, profile.UnsupportedAdapter,
		profile.NoSafetensors, profile.UnsupportedLoRABase, profile.UnsupportedAdapterTarget, profile.AdapterRankTooHigh, profile.AdapterTooLarge,
		profile.BaseMismatch, profile.AdapterShapeMismatch} {
		if !codes[string(c)] {
			t.Errorf("no case is refused with %s", c)
		}
	}
}

// change lays a case's JSON over v. A list or an object in it replaces v's; encoding/json would merge an object.
func change(t *testing.T, raw json.RawMessage, v any) {
	t.Helper()
	var over map[string]any
	if err := json.Unmarshal(raw, &over); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var all map[string]any
	json.Unmarshal(b, &all)
	for k, o := range over {
		if part, ok := o.(map[string]any); ok { // "config": its own fields, one by one
			if have, ok := all[k].(map[string]any); ok {
				for f, x := range part {
					have[f] = x
				}
				continue
			}
		}
		all[k] = o
	}
	b, _ = json.Marshal(all)
	reflect.ValueOf(v).Elem().SetZero()
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}
