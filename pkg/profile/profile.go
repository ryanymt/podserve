package profile

import (
	"fmt"
	"strconv"
	"strings"
)

// Plan picks a serving profile for one model revision, per docs/design/profile.md. A refusal is
// returned as a *Refusal error; any other error is a bug. It is a pure function: no network, no
// cluster, no clock. Zero-value request fields mean "choose": GPUType "" (or "auto") takes the
// catalogue's deployable types in order, GPUCount 0 tries 1, 2, 4, 8, MaxModelLen 0 picks a
// multiple of ContextStepTokens, GPUMemoryPercent 0 means DefaultGPUMemoryPercent.
func Plan(m Model, req Request, cat Catalog, archs Architectures) (Result, error) {
	pct := req.GPUMemoryPercent
	if pct == 0 {
		pct = DefaultGPUMemoryPercent
	}

	// Check 1: what the model is ("Detecting the kind"). Detect's warnings come first; Plan's own
	// (the dtype's) follow.
	det, err := Detect(m, req, archs)
	if err != nil {
		return Result{}, err
	}
	warnings := det.Warnings

	cfg := m.Config
	// With LoRA, which bases take it (v0.6, docs/design/profile.md "Which bases take LoRA"): checks
	// 1 to 3 are the adapter check's loraBase, and one GPU is the request's own. They come right
	// after Detect's, so an unsupported model is named as one.
	if req.LoRA != nil {
		if ref := loraBase(det, m, archs); ref != nil {
			return Result{}, ref
		}
		if req.GPUCount > 1 {
			return Result{}, &Refusal{UnsupportedLoRABase, fmt.Sprintf("podserve serves LoRA adapters on one GPU only, not %d", req.GPUCount)}
		}
	}
	// Check 2: the fields the formula needs, in the order the message names them, for every kind.
	// Detect checked the architecture before this, so an unsupported model with non-standard config
	// keys gets the more useful UNSUPPORTED_ARCHITECTURE.
	for _, f := range []struct {
		have int
		name string
	}{
		{cfg.NumHiddenLayers, "num_hidden_layers"},
		{cfg.NumAttentionHeads, "num_attention_heads"},
		{cfg.HiddenSize, "hidden_size"},
		{cfg.MaxPositionEmbeddings, "max_position_embeddings"},
	} {
		if f.have <= 0 {
			return Result{}, &Refusal{InvalidConfig, "config.json is unreadable or incomplete: missing " + f.name}
		}
	}

	// With LoRA, the formula needs intermediate_size as well (last in check 2's order), and the
	// slots it reserves come off the KV cache in the search below.
	var lora *LoRAMemory
	if req.LoRA != nil {
		if cfg.IntermediateSize <= 0 {
			return Result{}, &Refusal{InvalidConfig, "config.json is unreadable or incomplete: missing intermediate_size"}
		}
		mem := loraMemory(cfg, *req.LoRA)
		lora = &mem
	}

	// Check 3: weights. Sum the chosen files; a float32 model without a quant method is served in
	// 16-bit, and a quantised checkpoint is never halved.
	sizes := make(map[string]int64, len(m.Files))
	for _, f := range m.Files {
		sizes[f.Name] = f.Size
	}
	names, ref := weightFiles(m, sizes)
	if ref != nil {
		return Result{}, ref
	}
	if len(names) == 0 {
		return Result{}, &Refusal{NoSafetensors, "the repository has no .safetensors weights; podserve does not load pickle (.bin) weights"}
	}
	var weights int64
	for _, n := range names {
		weights += sizes[n]
	}
	if cfg.Dtype == "float32" && cfg.QuantMethod == "" {
		weights /= 2
	}
	// The served dtype (--dtype), the first rule of "Served dtype" that applies: awq and gptq are
	// always float16, whatever the config states; then the config's own 16-bit dtype; an encoder (no
	// KV cache) is float16; anything else is bfloat16. The last two warn about a config without a
	// dtype.
	dtype := "bfloat16"
	switch {
	case cfg.QuantMethod == "awq" || cfg.QuantMethod == "gptq":
		dtype = "float16"
	case cfg.Dtype == "bfloat16" || cfg.Dtype == "float16":
		dtype = cfg.Dtype
	case det.NoKVCache:
		dtype = "float16"
		if cfg.Dtype == "" {
			warnings = append(warnings, "config.json has no dtype; serving in float16")
		}
	default:
		if cfg.Dtype == "" {
			warnings = append(warnings, "config.json has no dtype; serving in bfloat16")
		}
	}

	// Check 4: the requested GPU type, if any, must be one the catalogue knows.
	byType := make(map[string]GPU, len(cat.GPUs))
	for _, g := range cat.GPUs {
		byType[g.Type] = g
	}
	gpuType := req.GPUType
	if gpuType == "" {
		gpuType = "auto"
	}
	if gpuType != "auto" {
		if _, ok := byType[gpuType]; !ok {
			known := make([]string, 0, len(cat.GPUs))
			for _, g := range cat.GPUs {
				known = append(known, g.Type)
			}
			return Result{}, &Refusal{UnknownGPUType, fmt.Sprintf("unknown GPU type %s; known types: %s", gpuType, strings.Join(known, ", "))}
		}
	}
	// Check 5: the request's context may not exceed the longest input the model takes, which is also
	// what the search aims for.
	longest := int64(longestInput(m, det.Kind))
	if req.MaxModelLen > int(longest) {
		return Result{}, &Refusal{InvalidConfig, fmt.Sprintf("config.json is unreadable or incomplete: maxModelLen %d exceeds the model's maximum %d", req.MaxModelLen, longest)}
	}

	// Check 6: the search.
	kv := newKVCache(cfg)
	wantLen := int64(req.MaxModelLen)
	// The context the search has to find: the request's, else the smallest one an automatic choice
	// may serve.
	need := wantLen
	if need == 0 {
		need = minI64(longest, MinContextTokens)
	}

	counts := GPUCounts
	if req.GPUCount != 0 {
		counts = []int{req.GPUCount}
	}
	if lora != nil {
		counts = []int{1} // LoRA is served on one GPU, check 4 of "Which bases take LoRA"
	}
	var deployable, rest []GPU
	for _, g := range cat.GPUs {
		if g.Deployable {
			deployable = append(deployable, g)
		} else {
			rest = append(rest, g)
		}
	}

	// The largest option tried, for the DOES_NOT_FIT message: the last type and count that passed
	// the shape and validity checks, recorded before the free-memory check ("None" when no
	// option was even tried, which gets its own message).
	lastCount, lastType := "None", "None"
	lastRoom := int64(0)

	// search tries each type with each count, in order; the first fit wins. It returns nil when
	// nothing in types fits. extra is the memory every GPU spends before the KV cache (LoRA's
	// slots); it comes off free before the capacity is computed.
	search := func(types []GPU, extra int64) *Result {
		for _, g := range types {
			shapes := make(map[int]Shape, len(g.Shapes))
			for _, s := range g.Shapes {
				shapes[s.GPUs] = s
			}
			for _, t := range counts {
				shape, ok := shapes[t]
				if !ok || !kv.valid(t) {
					continue
				}
				budget := g.UsableMiB * int64(pct) / 100
				reserve := reserveMiB(det.Kind, t, cfg.HiddenSize)
				lastCount, lastType, lastRoom = strconv.Itoa(t), g.Type, (budget-reserve)*mib*int64(t)
				free := (budget-reserve)*mib - ceilDiv(weights, int64(t)) - extra // bytes per GPU for KV
				if free <= 0 {
					continue
				}
				// An encoder has no KV cache: room for its weights is room to serve it. Its context
				// is the request's, else the longest input it takes, and its four KV numbers stay 0.
				if det.NoKVCache {
					maxLen := wantLen
					if maxLen == 0 {
						maxLen = longest
					}
					return &Result{
						GPUType:            g.Type,
						GPUCount:           t,
						Shape:              shape,
						TensorParallelSize: t,
						Dtype:              dtype,
						MaxModelLen:        int(maxLen),
						GPUMemoryPercent:   pct,
						Deployable:         g.Deployable,
						WeightsBytes:       weights,
						Warnings:           warnings,
						Kind:               det.Kind,
						Convert:            det.Convert,
						Quantization:       det.Quantization,
						ToolParser:         det.ToolParser,
						NoKVCache:          det.NoKVCache,
						ModelMaxLen:        int(longest),
						LoRA:               lora,
					}
				}
				capacity := free / kv.perGPU(t) // tokens, whole replica
				if capacity < need {
					continue
				}
				maxLen := wantLen
				if maxLen == 0 {
					maxLen = minI64(longest, capacity/ContextStepTokens*ContextStepTokens)
					if maxLen < need { // a short model (longest < one step): need <= capacity, so serve need
						maxLen = need
					}
				}
				seqs := capacity / maxLen
				return &Result{
					GPUType:            g.Type,
					GPUCount:           t,
					Shape:              shape,
					TensorParallelSize: t,
					Dtype:              dtype,
					MaxModelLen:        int(maxLen),
					GPUMemoryPercent:   pct,
					Deployable:         g.Deployable,
					WeightsBytes:       weights,
					KVBytesPerToken:    kv.perToken,
					KVCacheBytes:       free * int64(t),
					TokenCapacity:      capacity,
					SeqsAtMaxLen:       seqs,
					Warnings:           warnings,
					Kind:               det.Kind,
					Convert:            det.Convert,
					Quantization:       det.Quantization,
					ToolParser:         det.ToolParser,
					NoKVCache:          det.NoKVCache,
					ModelMaxLen:        int(longest),
					LoRA:               lora,
				}
			}
		}
		return nil
	}

	// The search's rounds: the type the request asks for, else the deployable types and then the
	// plan-only ones (a fit there returns its profile with Deployable false; deploy refuses it with
	// NOT_DEPLOYABLE). Without LoRA a round is tried once; with it, LoRA's memory comes off free,
	// and a round that finds nothing runs again without it: a fit there means LoRA is what doesn't
	// fit ("The search with LoRA").
	var rounds [][]GPU
	if gpuType != "auto" {
		rounds = [][]GPU{{byType[gpuType]}}
	} else {
		rounds = [][]GPU{deployable, rest}
	}
	var res *Result
	if lora == nil {
		for _, types := range rounds {
			if res = search(types, 0); res != nil {
				break
			}
		}
	} else {
		for _, types := range rounds {
			if res = search(types, lora.Bytes); res != nil {
				break
			}
			if bare := search(types, 0); bare != nil {
				// The context the type found without the slots would have left beside them.
				left := int64(0)
				if room := bare.KVCacheBytes - lora.Bytes; room > 0 {
					left = room / bare.KVBytesPerToken
				}
				return Result{}, &Refusal{LoRADoesNotFit, fmt.Sprintf("LoRA with %d slots of rank %d needs about %s GiB, which leaves room for %d tokens of context on 1x %s; it needs %d: lower maxLoras or maxLoraRank",
					lora.MaxLoras, lora.MaxLoraRank, gib1(lora.Bytes), left, bare.GPUType, need)}
			}
		}
	}
	if res == nil && lastType == "None" {
		return Result{}, &Refusal{DoesNotFit, fmt.Sprintf("needs about %s GiB for weights; no catalogued GPU shape suits its %d attention heads",
			gib1(weights), cfg.NumAttentionHeads)}
	}
	if res == nil {
		return Result{}, &Refusal{DoesNotFit, fmt.Sprintf("needs about %s GiB for weights; the largest option tried (%sx %s) has room for %s GiB",
			gib1(weights), lastCount, lastType, gib1(lastRoom))}
	}
	return *res, nil
}

// longestInput is the longest input the model takes (docs/design/profile.md "The longest input"):
// max_position_embeddings for a model with a KV cache; for an embedding model or a reranker,
// sentence_bert_config.json's max_seq_length when it states one (above 0), else the smaller of
// max_position_embeddings and the tokenizer's model_max_length, the latter ignored when 0. A
// RoBERTa-style encoder states 514 or 8194 positions and takes 512 or 8192 tokens; only its
// tokenizer says so.
func longestInput(m Model, k Kind) int {
	if k != KindEmbed && k != KindRerank {
		return m.Config.MaxPositionEmbeddings
	}
	if m.MaxSeqLength > 0 {
		return m.MaxSeqLength
	}
	n := m.Config.MaxPositionEmbeddings
	if m.TokenizerMaxLength > 0 && m.TokenizerMaxLength < n {
		n = m.TokenizerMaxLength
	}
	return n
}
