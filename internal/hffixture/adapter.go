package hffixture

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sort"

	"github.com/ryanymt/podserve/pkg/profile"
)

// Adapter is what a correct pkg/hf client returns for this fixture read as an adapter (v0.6, P08 T2). The one
// hop reads the named base's own recording; a base that wasn't recorded counts as one the Hub doesn't have.
func (f *Fixture) Adapter(withToken bool) (profile.Adapter, error) {
	a := profile.Adapter{
		Repo:     f.Info.ID,
		Revision: f.Info.SHA,
		Gated:    f.Info.Gated == "auto" || f.Info.Gated == "manual",
		License:  f.Info.CardData.License,
		CardBase: bases(f.Info.CardData.BaseModel),
	}
	for _, s := range f.Info.Siblings {
		a.Files = append(a.Files, profile.File{Name: s.RFilename, Size: s.Size})
	}
	if f.AdapterConfigJSON == nil || (a.Gated && !withToken) {
		return a, nil
	}
	var err error
	if a.Config, err = ParseAdapterConfig(f.AdapterConfigJSON); err != nil {
		return a, fmt.Errorf("%s/adapter_config.json: %w", f.Dir, err)
	}
	if f.AdapterHeader != nil {
		var header map[string]profile.Tensor
		if err := json.Unmarshal(f.AdapterHeader, &header); err != nil {
			return a, fmt.Errorf("%s/adapter_header.json: %w", f.Dir, err)
		}
		for name, t := range header {
			t.Name = name
			a.Tensors = append(a.Tensors, t)
		}
		sort.Slice(a.Tensors, func(i, j int) bool { return a.Tensors[i].Name < a.Tensors[j].Name })
	}
	if named := a.NamedBase(); profile.IsRepoID(named) {
		base, err := Load(named)
		if errors.Is(err, fs.ErrNotExist) {
			return a, nil
		}
		if err != nil {
			return a, err
		}
		a.NamedBaseCard = bases(base.Info.CardData.BaseModel)
	}
	return a, nil
}

// bases reads a card's base_model.
func bases(v any) []string {
	switch b := v.(type) {
	case string:
		if b != "" {
			return []string{b}
		}
	case []any:
		var out []string
		for _, e := range b {
			if s, ok := e.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// ParseAdapterConfig maps adapter_config.json to profile.AdapterConfig (the table in pkg/hf/types.go).
func ParseAdapterConfig(data []byte) (*profile.AdapterConfig, error) {
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	str := func(k string) string { s, _ := raw[k].(string); return s }
	num := func(v any) float64 { n, _ := v.(float64); return n }
	c := &profile.AdapterConfig{
		PeftType: str("peft_type"), R: int(num(raw["r"])), LoraAlpha: num(raw["lora_alpha"]),
		BaseModel: str("base_model_name_or_path"), Bias: str("bias"), InitWeights: str("init_lora_weights"),
	}
	if p, _ := raw["rank_pattern"].(map[string]any); len(p) > 0 {
		c.RankPattern = map[string]int{}
		for k, v := range p {
			c.RankPattern[k] = int(num(v))
		}
	}
	if l, _ := raw["modules_to_save"].([]any); len(l) > 0 {
		for _, e := range l {
			if s, ok := e.(string); ok {
				c.ModulesToSave = append(c.ModulesToSave, s)
			}
		}
	}
	for _, k := range []string{"r", "lora_alpha", "target_modules"} {
		if raw[k] == nil {
			c.Missing = append(c.Missing, k)
		}
	}
	for k, v := range raw {
		set := true
		switch v := v.(type) {
		case nil:
			set = false
		case bool:
			set = v
		case float64:
			set = v != 0
		case string:
			set = v != ""
		case []any:
			set = len(v) > 0
		case map[string]any:
			set = len(v) > 0
		}
		if set {
			c.Set = append(c.Set, k)
		}
	}
	sort.Strings(c.Set)
	return c, nil
}
