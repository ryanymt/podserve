package profile

import "regexp"

var repoIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)

// lora.go is the contract for LoRA (v0.6, P08 D-117, D-119, D-120; docs/design/profile.md "LoRA"): what the
// Hub says of an adapter, what CheckAdapter answers, and what a base's plan carries. Spine file (P08 T2);
// CheckAdapter is adapter.go's (T5), with two helpers Plan shares (T6):
//
//	loraBase(det Detection, m Model, archs Architectures) *Refusal   // "Which bases take LoRA", checks 1 to 3
//	loraMemory(cfg *Config, l LoRALimits) LoRAMemory                 // "LoRA's memory"

// LoRARules are catalog/vllm-<version>-lora.yaml: what the pinned vLLM takes as an adapter.
type LoRARules struct {
	Ranks         []int    `json:"ranks"`         // --max-lora-rank's values
	RefusedFields []string `json:"refusedFields"` // adapter_config.json's fields vLLM refuses when set
	InitWeights   []string `json:"initWeights"`   // the strings init_lora_weights may be
	// Architectures are the bases podserve serves with LoRA, each with the modules an adapter may name.
	Architectures map[string][]string `json:"architectures"`
}

// LoRA's memory on the GPU, off the KV cache's (P08 T1; docs/design/profile.md "LoRA's memory"): the slots
// and a quarter as much again, and a fixed part.
const (
	LoRAExtraDivisor = 4
	LoRAFixedMiB     = 160
)

// Limits on an adapter's files, beside its slot's size.
const (
	AdapterConfigMaxBytes = 1 << 20 // adapter_config.json
	AdapterHeaderMaxBytes = 4 << 20 // the safetensors header, as pkg/hf reads it
)

// LoRALimits are spec.lora's maxLoras and maxLoraRank. In a Request they turn LoRA on.
type LoRALimits struct {
	MaxLoras    int `json:"maxLoras"`
	MaxLoraRank int `json:"maxLoraRank"`
}

// LoRAMemory is what LoRA takes of a base's GPU.
type LoRAMemory struct {
	LoRALimits
	SlotBytes int64 `json:"slotBytes"` // one adapter of MaxLoraRank on every layer, in 16-bit
	Bytes     int64 `json:"bytes"`     // everything LoRA keeps from the KV cache
	// AdapterMaxBytes is the largest adapter_model.safetensors the base takes: a slot in float32, twice
	// SlotBytes, and room for its header.
	AdapterMaxBytes int64 `json:"adapterMaxBytes"`
}

// Adapter is what the Hub says of one adapter revision. pkg/hf fills it (T4).
type Adapter struct {
	Repo     string `json:"repo"`
	Revision string `json:"revision"` // commit SHA
	Gated    bool   `json:"gated"`
	License  string `json:"license"`
	Files    []File `json:"files"`
	// Config is nil when the revision has no adapter_config.json, or it couldn't be read (gated, no token).
	Config *AdapterConfig `json:"config"`
	// CardBase is the card's base_model, a string or a list there.
	CardBase []string `json:"cardBase,omitempty"`
	// NamedBaseCard is the one hop (D-117): base_model of the card of the repo NamedBase gives; nil when
	// that repo doesn't exist or its card has none.
	NamedBaseCard []string `json:"namedBaseCard,omitempty"`
	// Tensors are adapter_model.safetensors' header, sorted by name; nil without the file.
	Tensors []Tensor `json:"tensors,omitempty"`
}

// NamedBase is the repo the adapter says it was made on: its config's base_model_name_or_path when that is a
// repo id (it is often a path on someone's disk), else the card's first base_model, else "".
func (a Adapter) NamedBase() string {
	if a.Config != nil && IsRepoID(a.Config.BaseModel) {
		return a.Config.BaseModel
	}
	if len(a.CardBase) > 0 {
		return a.CardBase[0]
	}
	return ""
}

// IsRepoID says whether s has a Hugging Face repo id's form, ORG/MODEL.
func IsRepoID(s string) bool { return repoIDRe.MatchString(s) }

// AdapterConfig is what podserve reads of adapter_config.json. A null field reads as absent.
type AdapterConfig struct {
	PeftType  string  `json:"peftType"`
	R         int     `json:"r"`
	LoraAlpha float64 `json:"loraAlpha"`
	// RankPattern is rank_pattern: a rank for the modules a pattern names.
	RankPattern map[string]int `json:"rankPattern,omitempty"`
	BaseModel   string         `json:"baseModel"` // base_model_name_or_path
	Bias        string         `json:"bias"`      // "" when absent, which means "none"
	// ModulesToSave is modules_to_save.
	ModulesToSave []string `json:"modulesToSave,omitempty"`
	// InitWeights is init_lora_weights when it is a string; "" for true, false or absent.
	InitWeights string `json:"initWeights,omitempty"`
	// Missing are the fields vLLM requires and the file lacks: r, lora_alpha, target_modules, in that order.
	Missing []string `json:"missing,omitempty"`
	// Set are the names of the top-level fields whose value Python takes as true (not null, false, 0, "",
	// [] or {}), sorted. LoRARules.RefusedFields is compared with it.
	Set []string `json:"set,omitempty"`
}

// Tensor is one entry of a safetensors header.
type Tensor struct {
	Name  string `json:"name"`
	Dtype string `json:"dtype"` // "F32", "BF16", ...
	Shape []int  `json:"shape"`
}

// AdapterRequest is what the check is asked.
type AdapterRequest struct {
	MaxLoraRank       int  // the base's limit; 0 means 32
	AllowBaseMismatch bool // spec.allowBaseMismatch
	HasToken          bool
}

// AdapterResult describes an adapter that fits its base.
type AdapterResult struct {
	Repo     string `json:"repo"`
	Revision string `json:"revision"`
	License  string `json:"license"`
	// Rank is the effective rank: the largest of r and rank_pattern's.
	Rank int `json:"rank"`
	// TargetModules are the modules its tensors change, sorted; Layers is on how many layers.
	TargetModules []string `json:"targetModules"`
	Layers        int      `json:"layers"`
	SizeBytes     int64    `json:"sizeBytes"` // adapter_model.safetensors
	// Base is the repo it was checked against, and NamedBase the one it says it was made on.
	Base      string   `json:"base"`
	NamedBase string   `json:"namedBase"`
	Warnings  []string `json:"warnings"`
}

// Refusals (docs/design/profile.md "The adapter check" and "Which bases take LoRA"). GATED_NO_TOKEN and
// NO_SAFETENSORS are a model's, with messages of their own.
const (
	UnsupportedLoRABase      Code = "UNSUPPORTED_LORA_BASE"
	LoRADoesNotFit           Code = "LORA_DOES_NOT_FIT"
	NotAnAdapter             Code = "NOT_AN_ADAPTER"
	InvalidAdapter           Code = "INVALID_ADAPTER"
	NotLoRA                  Code = "NOT_LORA"
	UnsupportedAdapter       Code = "UNSUPPORTED_ADAPTER"
	UnsupportedAdapterTarget Code = "UNSUPPORTED_ADAPTER_TARGET"
	AdapterRankTooHigh       Code = "ADAPTER_RANK_TOO_HIGH"
	AdapterTooLarge          Code = "ADAPTER_TOO_LARGE"
	BaseMismatch             Code = "BASE_MISMATCH"
	AdapterShapeMismatch     Code = "ADAPTER_SHAPE_MISMATCH"
)
