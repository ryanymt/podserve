package hf

// config.json -> profile.Config, with the alias table from types.go: for each field the first key
// present (non-null) at the top level wins; if none is, the same keys are tried inside
// "text_config". Architectures is read from the top level only. Absent means zero / "".

import (
	"encoding/json"
	"sort"

	"github.com/ryanymt/podserve/pkg/profile"
)

// ParseConfig maps a config.json to profile.Config. Numbers are JSON numbers.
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

// parseQuant reads quantization_config beside its method (docs/design/profile.md "Quantised
// checkpoints"): Bits and Format, Sparse when sparsity_config names a format other than "" or
// "dense", and from config_groups (compressed-tensors), in the order of the groups' names, Bits and
// Type from the first group's weights.num_bits and weights.type, Mixed when another group's differ,
// ActivationBits the smallest input_activations.num_bits above 0.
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
