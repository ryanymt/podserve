package profile

// adapter.go describes one LoRA adapter against one base model (v0.6, P08 T5; docs/design/profile.md
// "The adapter check"): CheckAdapter, and the two helpers Plan shares, loraBase and loraMemory. It is
// pure: no network, no cluster, no clock. The tensors decide what an adapter changes, not
// target_modules, which may be a pattern or name modules the base doesn't have; vLLM reads the
// safetensors header the same way.

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/ryanymt/podserve/catalog"
)

// defaultMaxLoraRank is the base's rank limit when the request doesn't state one.
const defaultMaxLoraRank = 32

// A LoRA weight's name, once PEFT's "base_model.model." prefix is off: a module's low-rank factors
// (<PATH>.lora_A.weight, <PATH>.lora_B.weight), or an embedding's (<PATH>.lora_embedding_A, _B).
var loraWeight = regexp.MustCompile(`^(.+)\.(?:lora_([AB])\.weight|lora_embedding_([AB]))$`)

// loraPlace is where the seven modules may sit: a layer's attention or its MLP. A module anywhere
// else isn't one of the adapter's weights, whatever its name says.
var loraPlace = regexp.MustCompile(`^model\.layers\.([0-9]+)\.(self_attn|mlp)\.[a-z_]+$`)

// The seven modules an adapter may change, by where they sit in a layer; the memory formula counts
// all seven. Only these lower-case names: an upper-case one isn't one of them.
var (
	loraAttention = []string{"q_proj", "k_proj", "v_proj", "o_proj"}
	loraMLP       = []string{"gate_proj", "up_proj", "down_proj"}
)

// CheckAdapter describes one adapter revision against one base model, or refuses it with a *Refusal
// (docs/design/profile.md "The adapter check"): the first failure of the table wins, so what vLLM
// would only fail on minutes later, and an adapter on the wrong base that would answer wrongly with
// no error, are named here, before anything runs on a GPU. It reads its arguments and changes none.
func CheckAdapter(a Adapter, base Model, req AdapterRequest, archs Architectures, rules LoRARules) (AdapterResult, error) {
	// 1 – 6: the adapter's config, as far as its own fields go. A gated revision without a token is
	// the one way a real adapter repo has no config here.
	if a.Gated && !req.HasToken {
		return AdapterResult{}, &Refusal{GatedNoToken, "the adapter is gated; set HF_TOKEN to a token whose owner has accepted its licence"}
	}
	cfg := a.Config
	if cfg == nil {
		return AdapterResult{}, &Refusal{NotAnAdapter, "the repository has no adapter_config.json"}
	}
	incomplete := "adapter_config.json is unreadable or incomplete: "
	if cfg.PeftType == "" {
		return AdapterResult{}, &Refusal{InvalidAdapter, incomplete + "missing peft_type"}
	}
	if cfg.PeftType != "LORA" {
		return AdapterResult{}, &Refusal{NotLoRA, fmt.Sprintf("its peft_type is %s; podserve serves LoRA adapters only", cfg.PeftType)}
	}
	if len(cfg.Missing) > 0 {
		return AdapterResult{}, &Refusal{InvalidAdapter, incomplete + "missing " + cfg.Missing[0]}
	}
	// The effective rank, the largest of r and rank_pattern's values, as vLLM takes it; the smallest
	// is what a rank below one is refused by.
	rank, smallest := cfg.R, cfg.R
	for _, r := range cfg.RankPattern {
		if r > rank {
			rank = r
		}
		if r < smallest {
			smallest = r
		}
	}
	if smallest < 1 {
		return AdapterResult{}, &Refusal{InvalidAdapter, fmt.Sprintf("%sa rank of %d", incomplete, smallest)}
	}

	// 7 – 10: the settings vLLM doesn't take — the fields it refuses, in the rules' order, then bias,
	// whole replaced modules, and an init it doesn't know (its case doesn't matter).
	set := make(map[string]bool, len(cfg.Set))
	for _, s := range cfg.Set {
		set[s] = true
	}
	no := "which vLLM " + catalog.VLLMVersion + " doesn't support"
	for _, f := range rules.RefusedFields {
		if set[f] {
			return AdapterResult{}, &Refusal{UnsupportedAdapter, fmt.Sprintf("adapter_config.json sets %s, %s", f, no)}
		}
	}
	if cfg.Bias != "" && cfg.Bias != "none" {
		return AdapterResult{}, &Refusal{UnsupportedAdapter, fmt.Sprintf("adapter_config.json sets bias to %s, %s", cfg.Bias, no)}
	}
	if len(cfg.ModulesToSave) > 0 {
		return AdapterResult{}, &Refusal{UnsupportedAdapter, fmt.Sprintf("it replaces whole modules of its base (modules_to_save: %s), which podserve doesn't serve", strings.Join(cfg.ModulesToSave, ", "))}
	}
	if cfg.InitWeights != "" && !slices.Contains(rules.InitWeights, strings.ToLower(cfg.InitWeights)) {
		return AdapterResult{}, &Refusal{UnsupportedAdapter, fmt.Sprintf("adapter_config.json sets init_lora_weights to %s, %s", cfg.InitWeights, no)}
	}

	// 11 – 12: the weights. A pickle (.bin) adapter is refused, and so is an empty safetensors one.
	var size int64
	haveWeights := false
	for _, f := range a.Files {
		if f.Name == "adapter_model.safetensors" {
			size, haveWeights = f.Size, true
			break
		}
	}
	if !haveWeights {
		return AdapterResult{}, &Refusal{NoSafetensors, "the adapter has no adapter_model.safetensors; podserve does not load pickle (.bin) weights"}
	}
	if len(a.Tensors) == 0 {
		return AdapterResult{}, &Refusal{InvalidAdapter, "adapter_model.safetensors has no tensors"}
	}

	// 13 – 14: the base, before any tensor is read against it. What it refuses is named as the
	// base's, since the adapter is one thing podserve can't serve without.
	if base.Gated && base.Config == nil {
		return AdapterResult{}, &Refusal{GatedNoToken, fmt.Sprintf("its base %s is gated; set HF_TOKEN to a token whose owner has accepted its licence", base.Repo)}
	}
	if ref := baseChecks(base, req.HasToken, archs); ref != nil {
		return AdapterResult{}, &Refusal{ref.Code, fmt.Sprintf("its base %s: %s", base.Repo, ref.Message)}
	}

	// 15: what the tensors change, in the order of the names, so the same fault is always named the
	// same way. One goes through once here, and once more for the shapes below.
	arch := base.Config.Architectures[0]
	allowed := rules.Architectures[arch]
	type changed struct {
		tensor Tensor
		layer  int
		module string
		ab     byte // 'A' or 'B'
	}
	var seen []changed
	for _, t := range a.Tensors {
		// A saved base layer beside the adapter's own weights, which vLLM skips.
		if strings.HasSuffix(t.Name, ".embed_tokens.base_layer.weight") || strings.HasSuffix(t.Name, ".lm_head.base_layer.weight") {
			continue
		}
		notAWeight := &Refusal{UnsupportedAdapterTarget, fmt.Sprintf("its tensor %s is not a LoRA weight vLLM %s reads", t.Name, catalog.VLLMVersion)}
		m := loraWeight.FindStringSubmatch(strings.TrimPrefix(t.Name, "base_model.model."))
		if m == nil {
			return AdapterResult{}, notAWeight
		}
		module := m[1][strings.LastIndex(m[1], ".")+1:]
		if m[3] != "" || !slices.Contains(allowed, module) {
			return AdapterResult{}, &Refusal{UnsupportedAdapterTarget, fmt.Sprintf("it changes %s, which podserve doesn't serve on %s; an adapter may change %s", module, arch, strings.Join(allowed, ", "))}
		}
		at := loraPlace.FindStringSubmatch(m[1])
		if at == nil {
			return AdapterResult{}, notAWeight
		}
		seat := loraAttention
		if at[2] == "mlp" {
			seat = loraMLP
		}
		if !slices.Contains(seat, module) {
			return AdapterResult{}, notAWeight
		}
		layer, _ := strconv.Atoi(at[1])
		seen = append(seen, changed{t, layer, module, m[2][0]})
	}

	// 16 – 17: the rank the base takes, and the weights' size against the room one slot of it leaves.
	limit := req.MaxLoraRank
	if limit == 0 {
		limit = defaultMaxLoraRank
	}
	if rank > limit {
		return AdapterResult{}, &Refusal{AdapterRankTooHigh, fmt.Sprintf("its rank is %d, above the base's limit of %d (maxLoraRank)", rank, limit)}
	}
	most := loraMemory(base.Config, LoRALimits{MaxLoras: 1, MaxLoraRank: limit}).AdapterMaxBytes
	if size > most {
		return AdapterResult{}, &Refusal{AdapterTooLarge, fmt.Sprintf("its weights are %s GiB, above the limit of %s GiB for rank %d", gib1(size), gib1(most), limit)}
	}

	// 18: whose adapter it is (D-117): by name, in any case of letters, or through the one hop. The
	// shapes are checked whatever the names say, so a mismatch goes on with the allowance — with a
	// warning that its answers may be wrong.
	warnings := []string{}
	named := a.NamedBase()
	if !namesBase(a, base.Repo) {
		if !req.AllowBaseMismatch {
			if named != "" {
				return AdapterResult{}, &Refusal{BaseMismatch, fmt.Sprintf("it was made on %s, not on %s; allowBaseMismatch (--allow-base-mismatch) serves it if its shapes fit", named, base.Repo)}
			}
			return AdapterResult{}, &Refusal{BaseMismatch, fmt.Sprintf("it doesn't say which model it was made on; allowBaseMismatch (--allow-base-mismatch) serves it on %s if its shapes fit", base.Repo)}
		}
		if named != "" {
			warnings = append(warnings, fmt.Sprintf("made on %s, served on %s: its answers may be wrong", named, base.Repo))
		} else {
			warnings = append(warnings, "it doesn't say which model it was made on: its answers may be wrong")
		}
	}

	// 19: the shapes, whatever the names say. Each factor takes its module's fan-in or fan-out, in
	// steps of 1 up to the effective rank, and both factors of a pair must be there.
	dims := moduleDims(base.Config)
	type half struct {
		layer  int
		module string
		ab     string
	}
	pairs := make(map[half]bool, len(seen))
	for _, s := range seen {
		pairs[half{s.layer, s.module, string(s.ab)}] = true
	}
	for _, s := range seen {
		if s.layer >= base.Config.NumHiddenLayers {
			return AdapterResult{}, &Refusal{AdapterShapeMismatch, fmt.Sprintf("it changes layer %d, and %s has %d layers, from 0", s.layer, base.Repo, base.Config.NumHiddenLayers)}
		}
		in, out := dims[s.module][0], dims[s.module][1]
		shape := s.tensor.Shape
		good := len(shape) == 2
		if good && s.ab == 'A' {
			good = int64(shape[1]) == in && int64(shape[0]) >= 1 && int64(shape[0]) <= int64(rank)
		}
		if good && s.ab == 'B' {
			good = int64(shape[0]) == out && int64(shape[1]) >= 1 && int64(shape[1]) <= int64(rank)
		}
		if !good {
			want := fmt.Sprintf("[%d, r]", out)
			if s.ab == 'A' {
				want = fmt.Sprintf("[r, %d]", in)
			}
			return AdapterResult{}, &Refusal{AdapterShapeMismatch, fmt.Sprintf("its tensor %s is [%s], and %s needs %s", s.tensor.Name, shapeString(shape), base.Repo, want)}
		}
		other := "B"
		if s.ab == 'B' {
			other = "A"
		}
		if !pairs[half{s.layer, s.module, other}] {
			return AdapterResult{}, &Refusal{AdapterShapeMismatch, fmt.Sprintf("its tensor %s has no lora_%s", s.tensor.Name, other)}
		}
	}

	modules := make(map[string]bool, len(seen))
	layers := make(map[int]bool, len(seen))
	for _, s := range seen {
		modules[s.module] = true
		layers[s.layer] = true
	}
	targets := make([]string, 0, len(modules))
	for m := range modules {
		targets = append(targets, m)
	}
	sort.Strings(targets)
	return AdapterResult{
		Repo:     a.Repo,
		Revision: a.Revision,
		License:  a.License,
		Rank:     rank,
		// TargetModules are the modules of its tensors, not target_modules, which may be a pattern.
		TargetModules: targets,
		Layers:        len(layers),
		SizeBytes:     size,
		Base:          base.Repo,
		NamedBase:     named,
		Warnings:      warnings,
	}, nil
}

// baseChecks is what the base itself must pass before a tensor is read against it: what Detect
// refuses in it ("Detecting the kind"), which bases take LoRA (checks 1 – 3), and the fields the
// formula needs, check 2 of Plan's table with intermediate_size last.
func baseChecks(base Model, hasToken bool, archs Architectures) *Refusal {
	det, err := Detect(base, Request{HasToken: hasToken}, archs)
	if err != nil {
		return err.(*Refusal) // Detect refuses with a *Refusal, or not at all
	}
	if ref := loraBase(det, base, archs); ref != nil {
		return ref
	}
	cfg := base.Config
	for _, f := range []struct {
		have int
		name string
	}{
		{cfg.NumHiddenLayers, "num_hidden_layers"},
		{cfg.NumAttentionHeads, "num_attention_heads"},
		{cfg.HiddenSize, "hidden_size"},
		{cfg.MaxPositionEmbeddings, "max_position_embeddings"},
		{cfg.IntermediateSize, "intermediate_size"},
	} {
		if f.have <= 0 {
			return &Refusal{InvalidConfig, "config.json is unreadable or incomplete: missing " + f.name}
		}
	}
	return nil
}

// loraBase is "Which bases take LoRA", checks 1 to 3: the kind, the architecture and the checkpoint's
// quantisation. The fourth, one GPU, is the request's, so Plan makes it itself. Detect has already
// read the config, so m's architecture is here.
func loraBase(det Detection, m Model, archs Architectures) *Refusal {
	if det.Kind != KindText {
		return &Refusal{UnsupportedLoRABase, fmt.Sprintf("podserve serves LoRA adapters on text-generation models only; this one is %s", det.Kind)}
	}
	arch := ""
	if m.Config != nil && len(m.Config.Architectures) > 0 {
		arch = m.Config.Architectures[0]
	}
	if !archs[arch].LoRA {
		return &Refusal{UnsupportedLoRABase, fmt.Sprintf("podserve serves LoRA adapters on %s, not on %s", strings.Join(loraBases(archs), ", "), arch)}
	}
	if det.Quantization != "" && det.Quantization != "fp8" {
		return &Refusal{UnsupportedLoRABase, fmt.Sprintf("podserve serves LoRA adapters on unquantised and fp8 models only; this one is %s", det.Quantization)}
	}
	return nil
}

// loraBases lists, in alphabetical order, the architectures podserve serves LoRA adapters on.
func loraBases(archs Architectures) []string {
	names := make([]string, 0, len(archs))
	for name, roles := range archs {
		if roles.LoRA {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// moduleDims is each module's fan-in and fan-out in one layer of the base, what an adapter's factors
// must fit: the attention modules' from the head count and dim, the MLP's from intermediate_size.
func moduleDims(cfg *Config) map[string][2]int64 {
	hidden := int64(cfg.HiddenSize)
	headDim := int64(cfg.HeadDim)
	if headDim == 0 {
		headDim = hidden / int64(cfg.NumAttentionHeads)
	}
	kvHeads := int64(cfg.NumKeyValueHeads)
	if kvHeads == 0 {
		kvHeads = int64(cfg.NumAttentionHeads)
	}
	q, kv := int64(cfg.NumAttentionHeads)*headDim, kvHeads*headDim
	wide := int64(cfg.IntermediateSize)
	return map[string][2]int64{
		"q_proj":    {hidden, q},
		"k_proj":    {hidden, kv},
		"v_proj":    {hidden, kv},
		"o_proj":    {q, hidden},
		"gate_proj": {hidden, wide},
		"up_proj":   {hidden, wide},
		"down_proj": {wide, hidden},
	}
}

// loraMemory is what LoRA takes of a base's GPU ("LoRA's memory"): vLLM reserves maxLoras slots of
// rank maxLoraRank on every layer at the start, in 16-bit, used or not, plus a quarter as much again
// and a fixed part. AdapterMaxBytes is the largest adapter_model.safetensors the base takes: one slot
// in float32, twice SlotBytes, and room for its header.
func loraMemory(cfg *Config, l LoRALimits) LoRAMemory {
	var perLayer int64
	for _, d := range moduleDims(cfg) {
		perLayer += d[0] + d[1]
	}
	slot := perLayer * int64(cfg.NumHiddenLayers) * int64(l.MaxLoraRank) * 2
	slots := slot * int64(l.MaxLoras)
	return LoRAMemory{
		LoRALimits:      l,
		SlotBytes:       slot,
		Bytes:           slots + slots/LoRAExtraDivisor + LoRAFixedMiB*mib,
		AdapterMaxBytes: slot*2 + AdapterHeaderMaxBytes,
	}
}

// namesBase says whether the adapter names this base, in any case of letters (D-117): its config's
// base_model_name_or_path, its card's base_model, or the one hop — the card of the repo those name,
// which covers an adapter made on a copy whose card names the original.
func namesBase(a Adapter, repo string) bool {
	if a.Config != nil && strings.EqualFold(a.Config.BaseModel, repo) {
		return true
	}
	for _, n := range a.CardBase {
		if strings.EqualFold(n, repo) {
			return true
		}
	}
	for _, n := range a.NamedBaseCard {
		if strings.EqualFold(n, repo) {
			return true
		}
	}
	return false
}

// shapeString renders a tensor's shape the way the refusals print it: "[16, 4096]".
func shapeString(shape []int) string {
	parts := make([]string, len(shape))
	for i, n := range shape {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ", ")
}
