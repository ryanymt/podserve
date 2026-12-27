// Package profile is the settings engine: given a model revision and a request, it picks the GPU
// type and count, tensor-parallel size, dtype and context length, or refuses with a code. It is a
// pure function (no network, no cluster), so it is fully unit-tested. The formula is
// docs/design/profile.md. Spine file (P01 T1): types and constants only; Plan is in profile.go (T3).
package profile

// Constants of the formula in docs/design/profile.md. testdata/spine/profile/expected.py copies
// them; tests/profile-expected.test.sh fails if the two disagree.
const (
	// DefaultGPUMemoryPercent is vLLM's --gpu-memory-utilization (as a percent) when the spec omits it.
	DefaultGPUMemoryPercent = 90
	// MinContextTokens is the smallest context a profile may offer; below it, try more GPUs.
	MinContextTokens = 4096
	// ContextStepTokens: an automatic max context is rounded down to a multiple of this.
	ContextStepTokens = 1024
	// KVBytesPerElement is the KV-cache element size (16-bit KV cache in v0.1).
	KVBytesPerElement = 2
)

// GPU counts tried, in order.
var GPUCounts = []int{1, 2, 4, 8}

// Catalog is catalog/gpus.yaml.
type Catalog struct {
	GPUs []GPU `json:"gpus"`
}

// GPU is one accelerator type.
type GPU struct {
	Type       string   `json:"type"`
	Deployable bool     `json:"deployable"`
	UsableMiB  int64    `json:"usableMiB"`
	Quota      GPUQuota `json:"quota"`
	Shapes     []Shape  `json:"shapes"`
}

// GPUQuota names the regional Compute Engine quota metrics a node of the type counts against
// (P03 D2): on demand, and on spot. pkg/quota checks them; the settings engine ignores them.
type GPUQuota struct {
	OnDemand string `json:"onDemand"` // e.g. NVIDIA_L4_GPUS
	Spot     string `json:"spot"`     // e.g. PREEMPTIBLE_NVIDIA_L4_GPUS
}

// Shape is the machine for a GPU count, and the pod's CPU and memory requests on it.
type Shape struct {
	GPUs        int    `json:"gpus"`
	MachineType string `json:"machineType"`
	CPU         string `json:"cpu"`
	Memory      string `json:"memory"`
	// SnapshotMemory is the memory of a pod with Pod snapshots on (v0.4, P06 K36), on a shape that can
	// have them; "" elsewhere. A save or a restore holds the GPU's memory in the pod's.
	SnapshotMemory string `json:"snapshotMemory,omitempty"`
}

// Architectures says what podserve can serve each architecture as (v0.5, P07 D2): vLLM's
// text-generation table and catalog/kinds.yaml, by LoadArchitectures. An architecture it lacks has the
// zero Roles and is refused.
type Architectures map[string]Roles

// Roles are the kinds one architecture can be (docs/design/profile.md "What an architecture can be").
// Only Text has more than one use: a ...ForCausalLM can also be an embedding model or, unserved, a reranker.
type Roles struct {
	Text    bool // vLLM's text-generation table
	Vision  bool // image and text in, text out
	Embed   bool // an embedding model
	Rerank  bool // sequence classification: a reranker when it has one label
	Encoder bool // with Embed or Rerank: no KV cache
	LoRA    bool // with Text: podserve serves LoRA adapters on it (v0.6, P08 D-120)
}

// Kind is what a model is to podserve (v0.5, P07 D2). It picks the memory reserve, vLLM's arguments, the
// readiness request and the metrics the model scales on. "" in a Result or a status means KindText: v0.4's
// had none.
type Kind string

const (
	KindText   Kind = "text"   // text in, text out
	KindVision Kind = "vision" // images and text in, text out
	KindEmbed  Kind = "embed"  // /v1/embeddings
	KindRerank Kind = "rerank" // /v1/rerank
)

// Request.Task's values, spec.model.task's (v0.5). They beat the Hub's tag, never the architecture. A
// vision model is TaskGenerate.
const (
	TaskAuto     = "auto"
	TaskGenerate = "generate"
	TaskEmbed    = "embed"
	TaskRerank   = "rerank"
)

// Tool-call parsers podserve picks by itself (v0.5, P07 D3), vLLM's names; the table that maps a model
// to one is in docs/design/profile.md "Tool calling".
const (
	ParserHermes     = "hermes"
	ParserQwen3XML   = "qwen3_xml"
	ParserLlama3JSON = "llama3_json"
	ParserOpenAI     = "openai"
)

// The memory kept free on each GPU, beside the weights and the KV cache, by kind (v0.5, P07 D8, K6;
// docs/design/profile.md "The reserve"). P07 measured them, in T1 and T16.
// Reserve picks one.
const (
	ReserveTextMiB     = 2400 // text on one, four or eight GPUs
	ReserveTextWideMiB = 2816 // text on one GPU with a hidden size above WideHiddenSize
	ReserveTextTwoMiB  = 1536 // text on two GPUs
	ReserveVisionMiB   = 3200 // vision, any GPU count
	ReservePoolingMiB  = 2560 // embed and rerank, any GPU count
	WideHiddenSize     = 4096
)

// File is one file in a model revision.
type File struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// Model is what the engine knows about one model revision. pkg/hf fills it from the Hub; tests fill
// it from testdata/hf/.
type Model struct {
	Repo        string `json:"repo"`        // "Qwen/Qwen3-8B"
	Revision    string `json:"revision"`    // commit SHA
	PipelineTag string `json:"pipelineTag"` // "" when the Hub has none
	Gated       bool   `json:"gated"`
	License     string `json:"license"`
	Files       []File `json:"files"` // every file in the revision, with sizes
	// IndexWeightFiles are the distinct file names in model.safetensors.index.json's weight_map,
	// sorted; nil when the revision has no index.
	IndexWeightFiles []string `json:"indexWeightFiles"`
	// Config is nil when config.json could not be read (a gated model without a token).
	Config *Config `json:"config"`

	// v0.5 (P07 T2), each from a file the revision lists; a file it doesn't list, or whose request
	// answers 404, leaves the field's zero value (pkg/hf/types.go).

	// ChatTemplate is the chat template's text: chat_template.jinja, else tokenizer_config.json's
	// chat_template; "" for none.
	ChatTemplate string `json:"chatTemplate,omitempty"`
	// TokenizerMaxLength is tokenizer_config.json's model_max_length when it is from 1 to 2^31-1; else 0
	// (some repositories write 1e30 for "no limit").
	TokenizerMaxLength int `json:"tokenizerMaxLength,omitempty"`
	// Modules are modules.json's, in order: the model's Sentence Transformers parts. nil without the file.
	Modules []Module `json:"modules,omitempty"`
	// PoolingModes are the modes the first Pooling module's config.json turns on, sorted, each without its
	// pooling_mode_ prefix ("mean_tokens", "lasttoken"); nil when that file isn't there.
	PoolingModes []string `json:"poolingModes,omitempty"`
	// MaxSeqLength is sentence_bert_config.json's max_seq_length; 0 when there is none.
	MaxSeqLength int `json:"maxSeqLength,omitempty"`
}

// Module is one entry of modules.json.
type Module struct {
	Type string `json:"type"` // "sentence_transformers.models.Pooling"
	Path string `json:"path"` // the module's folder, "" for the repository's top
}

// Config is the subset of config.json the formula uses. pkg/hf reads each field from the top
// level, falling back to "text_config" when the top level lacks it.
type Config struct {
	Architectures         []string `json:"architectures"`
	HiddenSize            int      `json:"hiddenSize"`
	NumHiddenLayers       int      `json:"numHiddenLayers"`
	NumAttentionHeads     int      `json:"numAttentionHeads"`
	NumKeyValueHeads      int      `json:"numKeyValueHeads"` // 0 when absent: means NumAttentionHeads
	HeadDim               int      `json:"headDim"`          // 0 when absent: means HiddenSize/NumAttentionHeads
	MaxPositionEmbeddings int      `json:"maxPositionEmbeddings"`
	Dtype                 string   `json:"dtype"`         // "dtype", else "torch_dtype"; "" when neither
	KVLoraRank            int      `json:"kvLoraRank"`    // MLA (DeepSeek-style); 0 otherwise
	QKRopeHeadDim         int      `json:"qkRopeHeadDim"` // MLA; 0 otherwise
	QuantMethod           string   `json:"quantMethod"`   // quantization_config.quant_method; "" if none

	// v0.5 (P07 T2).

	// NumLabels is num_labels, else the number of entries of id2label; 0 when the config has neither
	// (Hugging Face's own default is then two).
	NumLabels int `json:"numLabels,omitempty"`
	// Quant is the rest of quantization_config, as the formats podserve accepts need it.
	Quant Quant `json:"quant"`

	// IntermediateSize is the MLP's width, intermediate_size (v0.6, P08 T2): LoRA's memory needs it. 0 when absent.
	IntermediateSize int `json:"intermediateSize,omitempty"`
}

// Quant is what quantization_config says beside its method (docs/design/profile.md "Quantised
// checkpoints"). For compressed-tensors, Bits and Type are config_groups' weights'.
type Quant struct {
	Bits   int    `json:"bits,omitempty"`   // bits, or the groups' weights.num_bits; 0 when not stated
	Type   string `json:"type,omitempty"`   // the groups' weights.type: "int" or "float"
	Format string `json:"format,omitempty"` // format, e.g. "pack-quantized"
	// ActivationBits is the smallest input_activations.num_bits of the groups; 0 when none quantises them.
	ActivationBits int `json:"activationBits,omitempty"`
	// Mixed is true when the groups' weights differ in bits or type.
	Mixed bool `json:"mixed,omitempty"`
	// Sparse is true when sparsity_config names a format other than "dense".
	Sparse bool `json:"sparse,omitempty"`
}

// Request is what the spec constrains. Zero values mean "choose".
type Request struct {
	GPUType          string `json:"gpuType"`          // "auto" or "" = choose; else a catalog type
	GPUCount         int    `json:"gpuCount"`         // 0 = choose
	MaxModelLen      int    `json:"maxModelLen"`      // 0 = choose
	GPUMemoryPercent int    `json:"gpuMemoryPercent"` // 0 = DefaultGPUMemoryPercent
	HasToken         bool   `json:"hasToken"`         // an HF token is available for gated models
	Task             string `json:"task"`             // v0.5: TaskAuto or "" = by the model; else TaskGenerate, TaskEmbed or TaskRerank
	// NoToolParser (v0.5, P07 D3) leaves Result.ToolParser empty: spec.engine.extraArgs sets tool calling
	// itself (v1alpha1.SetsToolCalling).
	NoToolParser bool `json:"noToolParser"`
	// LoRA (v0.6, P08 D-119) plans a base for adapters: on one GPU, with their memory off the KV cache. nil = off.
	LoRA *LoRALimits `json:"lora,omitempty"`
}

// Detection is what Detect finds a model to be (v0.5, P07 T5; docs/design/profile.md "Detecting the kind").
type Detection struct {
	Kind         Kind
	Convert      string   // "embed" when vLLM must turn a text-generation architecture into an embedding model
	Quantization string   // the checkpoint's format as plan prints it, e.g. "awq 4-bit"; "" for none
	ToolParser   string   // vLLM's --tool-call-parser; "" for no tool calling. Request.NoToolParser clears it
	NoKVCache    bool     // an encoder
	Warnings     []string // in order
}

// Result is a chosen profile.
type Result struct {
	GPUType            string `json:"gpuType"`
	GPUCount           int    `json:"gpuCount"`
	Shape              Shape  `json:"shape"`
	TensorParallelSize int    `json:"tensorParallelSize"`
	Dtype              string `json:"dtype"`
	MaxModelLen        int    `json:"maxModelLen"`
	GPUMemoryPercent   int    `json:"gpuMemoryPercent"`
	// Deployable is false when only a GPU type podserve doesn't deploy fits (podserve deploy refuses).
	Deployable bool `json:"deployable"`
	// Estimates, across all GPUs of one replica.
	WeightsBytes    int64 `json:"weightsBytes"`
	KVBytesPerToken int64 `json:"kvBytesPerToken"`
	KVCacheBytes    int64 `json:"kvCacheBytes"`
	TokenCapacity   int64 `json:"tokenCapacity"`
	SeqsAtMaxLen    int64 `json:"seqsAtMaxLen"`
	// Warnings are shown by `podserve plan`, e.g. a missing pipeline_tag.
	Warnings []string `json:"warnings"`

	// v0.5 (P07): Detection's fields. Each is left out of the JSON when empty; a Result without a kind is
	// a text model's.
	Kind         Kind   `json:"kind,omitempty"`
	Convert      string `json:"convert,omitempty"`
	Quantization string `json:"quantization,omitempty"`
	ToolParser   string `json:"toolParser,omitempty"`
	// NoKVCache is true for an encoder; the KV estimates above are then 0.
	NoKVCache bool `json:"noKVCache,omitempty"`
	// ModelMaxLen is the longest context the model takes: max_position_embeddings, and for an embedding
	// model or a reranker the length docs/design/profile.md "The longest input" gives.
	ModelMaxLen int `json:"modelMaxLen,omitempty"`

	// LoRA is what Request.LoRA takes (v0.6); nil without it.
	LoRA *LoRAMemory `json:"lora,omitempty"`
}

// Code is a refusal reason. The CLI's message for each is in docs/design/cli.md.
type Code string

const (
	UnsupportedArchitecture Code = "UNSUPPORTED_ARCHITECTURE"
	NoSafetensors           Code = "NO_SAFETENSORS"
	GatedNoToken            Code = "GATED_NO_TOKEN"
	DoesNotFit              Code = "DOES_NOT_FIT"
	InvalidConfig           Code = "INVALID_CONFIG"
	UnknownGPUType          Code = "UNKNOWN_GPU_TYPE"

	// v0.5 (P07 D2, D12).
	LoRAAdapter             Code = "LORA_ADAPTER"
	UnsupportedKind         Code = "UNSUPPORTED_KIND"
	TaskMismatch            Code = "TASK_MISMATCH"
	NotAReranker            Code = "NOT_A_RERANKER"
	UnsupportedReranker     Code = "UNSUPPORTED_RERANKER"
	UnsupportedPooling      Code = "UNSUPPORTED_POOLING"
	UnsupportedQuantization Code = "UNSUPPORTED_QUANTIZATION"
)

// Refusal is the error Plan returns when it won't produce a profile.
type Refusal struct {
	Code    Code   `json:"code"`
	Message string `json:"message"`
}

func (r *Refusal) Error() string { return string(r.Code) + ": " + r.Message }
