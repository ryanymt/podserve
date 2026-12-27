// Package hffixture loads the Hugging Face Hub responses recorded under testdata/hf/ (by
// hack/record-hf-fixture.py) for tests. Spine helper (P01 T2), not parked: the profile, hf and CLI
// tests share it. It maps config.json to profile.Config with the alias table in pkg/hf/types.go,
// implemented here independently of pkg/hf so the two can be checked against each other.
package hffixture

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ryanymt/podserve/pkg/profile"
)

// Info is the trimmed model-info response.
type Info struct {
	ID          string `json:"id"`
	SHA         string `json:"sha"`
	Gated       any    `json:"gated"` // false, "auto" or "manual"
	PipelineTag string `json:"pipeline_tag"`
	CardData    struct {
		License   string `json:"license"`
		BaseModel any    `json:"base_model"` // a string or a list (v0.6)
	} `json:"cardData"`
	Siblings []struct {
		RFilename string `json:"rfilename"`
		Size      int64  `json:"size"`
	} `json:"siblings"`
}

// Meta is meta.json.
type Meta struct {
	Repo         string `json:"repo"`
	SHA          string `json:"sha"`
	ConfigStatus int    `json:"configStatus"`
	IndexStatus  *int   `json:"indexStatus"`
}

// Fixture is one recorded model. Raw bytes are kept so an HTTP fake can serve them verbatim.
type Fixture struct {
	Dir        string
	Meta       Meta
	Info       Info
	InfoJSON   []byte
	ConfigJSON []byte // nil when the Hub refused config.json
	IndexJSON  []byte // nil when the repo has no index
	// Extra are the other recorded files, by their name in the repo (v0.5, P07 T2): tokenizer_config.json,
	// chat_template.jinja, modules.json, sentence_bert_config.json and a Pooling module's config.json. A
	// file the repo lists and Extra lacks wasn't recorded; the fakes answer 404 for it, as for a missing one.
	Extra map[string][]byte
	// AdapterConfigJSON and AdapterHeader are a LoRA adapter's (v0.6, P08 T2): adapter_config.json, and the
	// header of adapter_model.safetensors as {"NAME": {"dtype", "shape"}}. nil for any other repo.
	AdapterConfigJSON []byte
	AdapterHeader     []byte
}

// optional are Extra's names at the top of a repo.
var optional = []string{"tokenizer_config.json", "chat_template.jinja", "modules.json", "sentence_bert_config.json"}

// Root is the repo's testdata/hf directory, found by walking up from the working directory to go.mod.
func Root() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return filepath.Join(dir, "testdata", "hf"), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("hffixture: go.mod not found above the working directory")
		}
		dir = parent
	}
}

// Load reads the fixture for repo ("ORG/MODEL").
func Load(repo string) (*Fixture, error) {
	root, err := Root()
	if err != nil {
		return nil, err
	}
	d := filepath.Join(root, strings.ReplaceAll(repo, "/", "__"))
	f := &Fixture{Dir: d}
	if f.InfoJSON, err = os.ReadFile(filepath.Join(d, "info.json")); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(f.InfoJSON, &f.Info); err != nil {
		return nil, fmt.Errorf("%s/info.json: %w", d, err)
	}
	b, err := os.ReadFile(filepath.Join(d, "meta.json"))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &f.Meta); err != nil {
		return nil, fmt.Errorf("%s/meta.json: %w", d, err)
	}
	if b, err := os.ReadFile(filepath.Join(d, "config.json")); err == nil {
		f.ConfigJSON = b
	}
	if b, err := os.ReadFile(filepath.Join(d, "index.json")); err == nil {
		f.IndexJSON = b
	}
	if b, err := os.ReadFile(filepath.Join(d, "adapter_config.json")); err == nil {
		f.AdapterConfigJSON = b
	}
	if b, err := os.ReadFile(filepath.Join(d, "adapter_header.json")); err == nil {
		f.AdapterHeader = b
	}
	f.Extra = map[string][]byte{}
	names := append([]string{}, optional...)
	nested, _ := filepath.Glob(filepath.Join(d, "*", "config.json"))
	for _, n := range nested {
		names = append(names, filepath.Base(filepath.Dir(n))+"/config.json")
	}
	for _, n := range names {
		if b, err := os.ReadFile(filepath.Join(d, filepath.FromSlash(n))); err == nil {
			f.Extra[n] = b
		}
	}
	return f, nil
}

// Repos lists every recorded repo, sorted.
func Repos() ([]string, error) {
	root, err := Root()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, strings.Replace(e.Name(), "__", "/", 1))
		}
	}
	sort.Strings(out)
	return out, nil
}

// Model is what a correct pkg/hf client returns for this fixture. withToken says whether the
// caller has an HF token: a gated model's config is only read with one (and these anonymous
// recordings have no config for gated models, so Config stays nil either way).
func (f *Fixture) Model(withToken bool) (profile.Model, error) {
	m := profile.Model{
		Repo:        f.Info.ID,
		Revision:    f.Info.SHA,
		PipelineTag: f.Info.PipelineTag,
		Gated:       f.Info.Gated == "auto" || f.Info.Gated == "manual",
		License:     f.Info.CardData.License,
	}
	for _, s := range f.Info.Siblings {
		m.Files = append(m.Files, profile.File{Name: s.RFilename, Size: s.Size})
	}
	if f.IndexJSON != nil {
		var idx struct {
			WeightMap map[string]string `json:"weight_map"`
		}
		if err := json.Unmarshal(f.IndexJSON, &idx); err != nil {
			return m, fmt.Errorf("%s/index.json: %w", f.Dir, err)
		}
		set := map[string]bool{}
		for _, file := range idx.WeightMap {
			set[file] = true
		}
		m.IndexWeightFiles = []string{}
		for file := range set {
			m.IndexWeightFiles = append(m.IndexWeightFiles, file)
		}
		sort.Strings(m.IndexWeightFiles)
	}
	if f.ConfigJSON != nil && (!m.Gated || withToken) {
		c, err := ParseConfig(f.ConfigJSON)
		if err != nil {
			return m, fmt.Errorf("%s/config.json: %w", f.Dir, err)
		}
		m.Config = c
	}
	if m.Gated && !withToken {
		return m, nil
	}
	return m, f.extras(&m)
}

// extras fills what v0.5 reads from the repo's other files (pkg/hf/types.go).
func (f *Fixture) extras(m *profile.Model) error {
	read := func(name string, v any) error {
		b, ok := f.Extra[name]
		if !ok {
			return nil
		}
		if err := json.Unmarshal(b, v); err != nil {
			return fmt.Errorf("%s/%s: %w", f.Dir, name, err)
		}
		return nil
	}
	var tok struct {
		Max      any `json:"model_max_length"`
		Template any `json:"chat_template"`
	}
	if err := read("tokenizer_config.json", &tok); err != nil {
		return err
	}
	if n, ok := tok.Max.(float64); ok && n >= 1 && n <= 1<<31-1 {
		m.TokenizerMaxLength = int(n)
	}
	switch t := tok.Template.(type) {
	case string:
		m.ChatTemplate = t
	case []any: // named templates: tool_use, else default
		named := map[string]string{}
		for _, e := range t {
			if o, ok := e.(map[string]any); ok {
				name, _ := o["name"].(string)
				named[name], _ = o["template"].(string)
			}
		}
		if m.ChatTemplate = named["tool_use"]; m.ChatTemplate == "" {
			m.ChatTemplate = named["default"]
		}
	}
	if b, ok := f.Extra["chat_template.jinja"]; ok {
		m.ChatTemplate = string(b)
	}
	if err := read("modules.json", &m.Modules); err != nil {
		return err
	}
	var sbert struct {
		Max int `json:"max_seq_length"`
	}
	if err := read("sentence_bert_config.json", &sbert); err != nil {
		return err
	}
	m.MaxSeqLength = sbert.Max
	for _, mod := range m.Modules {
		if !strings.HasSuffix(mod.Type, ".Pooling") {
			continue
		}
		var pooling map[string]any
		if err := read(mod.Path+"/config.json", &pooling); err != nil {
			return err
		}
		for k, v := range pooling {
			if mode, ok := strings.CutPrefix(k, "pooling_mode_"); ok && v == true {
				m.PoolingModes = append(m.PoolingModes, mode)
			}
		}
		switch v := pooling["pooling_mode"].(type) {
		case string:
			m.PoolingModes = append(m.PoolingModes, v)
		case []any:
			for _, e := range v {
				if s, ok := e.(string); ok {
					m.PoolingModes = append(m.PoolingModes, s)
				}
			}
		}
		sort.Strings(m.PoolingModes)
		break
	}
	return nil
}

// ParseConfig maps config.json to profile.Config with the alias table (pkg/hf/types.go).
func ParseConfig(data []byte) (*profile.Config, error) {
	var top map[string]any
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, err
	}
	text, _ := top["text_config"].(map[string]any)
	lookup := func(keys ...string) any {
		for _, scope := range []map[string]any{top, text} {
			if scope == nil {
				continue
			}
			for _, k := range keys {
				if v, ok := scope[k]; ok && v != nil {
					return v
				}
			}
		}
		return nil
	}
	num := func(keys ...string) int {
		if f, ok := lookup(keys...).(float64); ok {
			return int(f)
		}
		return 0
	}
	str := func(keys ...string) string {
		s, _ := lookup(keys...).(string)
		return s
	}
	c := &profile.Config{
		HiddenSize:            num("hidden_size", "n_embd", "d_model"),
		NumHiddenLayers:       num("num_hidden_layers", "n_layer", "num_layers"),
		NumAttentionHeads:     num("num_attention_heads", "n_head"),
		NumKeyValueHeads:      num("num_key_value_heads"),
		HeadDim:               num("head_dim"),
		MaxPositionEmbeddings: num("max_position_embeddings", "n_positions", "max_sequence_length", "seq_length"),
		Dtype:                 str("dtype", "torch_dtype"),
		KVLoraRank:            num("kv_lora_rank"),
		QKRopeHeadDim:         num("qk_rope_head_dim"),
		IntermediateSize:      num("intermediate_size"),
	}
	if archs, ok := top["architectures"].([]any); ok {
		for _, a := range archs {
			if s, ok := a.(string); ok {
				c.Architectures = append(c.Architectures, s)
			}
		}
	}
	if q, ok := lookup("quantization_config", "compression_config").(map[string]any); ok {
		c.QuantMethod, _ = q["quant_method"].(string)
		c.Quant = parseQuant(q)
	}
	if c.NumLabels = num("num_labels"); c.NumLabels == 0 {
		if labels, ok := lookup("id2label").(map[string]any); ok {
			c.NumLabels = len(labels)
		}
	}
	return c, nil
}

// parseQuant reads quantization_config beside its method (docs/design/profile.md "Quantised checkpoints").
func parseQuant(q map[string]any) profile.Quant {
	var out profile.Quant
	if n, ok := q["bits"].(float64); ok {
		out.Bits = int(n)
	}
	out.Format, _ = q["format"].(string)
	if s, ok := q["sparsity_config"].(map[string]any); ok {
		format, _ := s["format"].(string)
		out.Sparse = format != "" && format != "dense"
	}
	groups, _ := q["config_groups"].(map[string]any)
	names := make([]string, 0, len(groups))
	for n := range groups {
		names = append(names, n)
	}
	sort.Strings(names)
	for i, n := range names {
		g, _ := groups[n].(map[string]any)
		w, _ := g["weights"].(map[string]any)
		bits, _ := w["num_bits"].(float64)
		typ, _ := w["type"].(string)
		if i == 0 {
			out.Bits, out.Type = int(bits), typ
		} else if int(bits) != out.Bits || typ != out.Type {
			out.Mixed = true
		}
		a, _ := g["input_activations"].(map[string]any)
		if bits, _ := a["num_bits"].(float64); bits > 0 && (out.ActivationBits == 0 || int(bits) < out.ActivationBits) {
			out.ActivationBits = int(bits)
		}
	}
	return out
}
