package profile_test

// P08 T2 (spine): the LoRA catalogue loads, marks its bases and refuses what isn't one. The rules themselves
// are pinned by the generated tables (adapter_test.go and profile_test.go).

import (
	"reflect"
	"testing"

	"github.com/ryanymt/podserve/catalog"
	"github.com/ryanymt/podserve/pkg/profile"
)

func TestLoRACatalogue(t *testing.T) {
	r, err := profile.LoadLoRARules(catalog.VLLMLoRA)
	if err != nil {
		t.Fatal(err)
	}
	seven := []string{"down_proj", "gate_proj", "k_proj", "o_proj", "q_proj", "up_proj", "v_proj"}
	for _, a := range []string{"Qwen2ForCausalLM", "Qwen3ForCausalLM", "LlamaForCausalLM", "MistralForCausalLM"} {
		if !reflect.DeepEqual(r.Architectures[a], seven) {
			t.Errorf("%s: %v, want the seven modules the memory formula counts", a, r.Architectures[a])
		}
	}
	marked := 0
	for name, roles := range architectures(t) {
		if roles.LoRA {
			marked++
			if r.Architectures[name] == nil {
				t.Errorf("%s is marked and not in the catalogue", name)
			}
		}
	}
	if marked != len(r.Architectures) {
		t.Errorf("%d architectures marked, want %d", marked, len(r.Architectures))
	}
	for what, a := range map[string]profile.LoRARules{
		"unknown":  {Architectures: map[string][]string{"X": nil}},
		"a vision": {Architectures: map[string][]string{"V": nil}},
	} {
		if _, err := profile.LoadArchitectures([]byte("T\n"), []byte("vision: [V]\n"), a); err == nil {
			t.Errorf("%s base was accepted", what)
		}
	}
	for what, y := range map[string]string{"empty": "", "an unknown key": "rank: [1]\n"} {
		if _, err := profile.LoadLoRARules([]byte(y)); err == nil {
			t.Errorf("%s was accepted", what)
		}
	}
}

func TestNamedBase(t *testing.T) {
	for want, a := range map[string]profile.Adapter{
		"":        {},
		"Q/base":  {Config: &profile.AdapterConfig{BaseModel: "Q/base"}, CardBase: []string{"Q/card"}},
		"Q/card":  {Config: &profile.AdapterConfig{BaseModel: "/home/me/models/base"}, CardBase: []string{"Q/card", "Q/b"}},
		"Q/other": {CardBase: []string{"Q/other"}},
	} {
		if got := a.NamedBase(); got != want {
			t.Errorf("NamedBase(%+v) = %q, want %q", a, got, want)
		}
	}
}
