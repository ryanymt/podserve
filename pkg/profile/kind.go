package profile

// kind.go decides what a model revision is to podserve (v0.5, P07 T5): the nine checks of
// docs/design/profile.md "Detecting the kind", in order, the first refusal winning, then the kind's
// own settings for pooling, quantisation and tool calls. Every message is docs/design/cli.md
// "Refusals", exactly.

import (
	"fmt"
	"sort"
	"strings"

	"github.com/ryanymt/podserve/catalog"
)

// unservedTags are the Hub pipeline tags no kind serves ("The unserved tags"). A tag can be wrong,
// so a task the spec sets skips this check; model_index.json can't be.
var unservedTags = map[string]bool{
	// audio
	"audio-classification": true, "audio-text-to-text": true, "audio-to-audio": true,
	"automatic-speech-recognition": true, "text-to-audio": true, "text-to-speech": true,
	"voice-activity-detection": true,
	// video
	"image-text-to-video": true, "image-to-video": true, "text-to-video": true,
	"video-classification": true, "video-text-to-text": true, "video-to-video": true,
	// image and 3D generation
	"image-text-to-image": true, "image-to-3d": true, "image-to-image": true, "text-to-3d": true,
	"text-to-image": true, "unconditional-image-generation": true,
	// other image tasks
	"depth-estimation": true, "image-classification": true, "image-feature-extraction": true,
	"image-segmentation": true, "keypoint-detection": true, "mask-generation": true,
	"object-detection": true, "zero-shot-image-classification": true, "zero-shot-object-detection": true,
	// others
	"graph-ml": true, "reinforcement-learning": true, "robotics": true, "tabular-classification": true,
	"tabular-regression": true, "time-series-forecasting": true,
}

// embeddingTags are the Hub tags that say an embedding model; rankingTag says a reranker ("What an
// architecture can be"). On an architecture that cannot be either, the tag is refused there.
var embeddingTags = map[string]bool{"feature-extraction": true, "sentence-similarity": true}

const rankingTag = "text-ranking"

// poolingModes are the modes a Pooling module may state ("Pooling").
var poolingModes = map[string]bool{
	"cls": true, "cls_token": true, "last": true, "lasttoken": true, "mean": true, "mean_tokens": true,
}

// normalizeTypes are sentence-transformers' Normalize module, by the package paths its versions use.
var normalizeTypes = []string{
	"sentence_transformers.models.Normalize",
	"sentence_transformers.base.modules.normalize.Normalize",
	"sentence_transformers.sentence_transformer.modules.normalize.Normalize",
}

// qwenArchs are the Qwen architectures whose tool-call format the table names ("Tool calls").
var qwenArchs = map[string]bool{
	"Qwen2ForCausalLM": true, "Qwen2MoeForCausalLM": true, "Qwen3ForCausalLM": true,
	"Qwen3MoeForCausalLM": true, "Qwen3NextForCausalLM": true,
	"Qwen2VLForConditionalGeneration": true, "Qwen2_5_VLForConditionalGeneration": true,
	"Qwen3VLForConditionalGeneration": true, "Qwen3VLMoeForConditionalGeneration": true,
	"Qwen3_5ForConditionalGeneration": true, "Qwen3_5MoeForConditionalGeneration": true,
}

// ctServes are the compressed-tensors formats podserve serves, by the weights each stands for.
var ctServes = []struct {
	format string
	bits   int
	typ    string
	what   string
}{
	{"pack-quantized", 4, "int", "compressed-tensors 4-bit int"},
	{"int-quantized", 8, "int", "compressed-tensors 8-bit int"},
	{"float-quantized", 8, "float", "compressed-tensors 8-bit float"},
}

// Detect decides what kind of model m is, or returns a *Refusal.
func Detect(m Model, req Request, archs Architectures) (Detection, error) {
	// The task the spec sets, auto when it doesn't; it beats the Hub's tag, never the architecture.
	task := req.Task
	if task == "" {
		task = TaskAuto
	}
	tag := m.PipelineTag

	// 1. A LoRA adapter: its own config, without the whole model's beside it.
	var adapter, whole, pipeline bool
	for _, f := range m.Files {
		switch f.Name {
		case "adapter_config.json":
			adapter = true
		case "config.json":
			whole = true
		case "model_index.json":
			pipeline = true
		}
	}
	if adapter && !whole {
		return Detection{}, &Refusal{LoRAAdapter, "the repository is a LoRA adapter, not a whole model; deploy it beside its base model with --base NAME (an Adapter object)"}
	}
	// 2. A diffusion pipeline: model_index.json, which no task says wrong.
	if pipeline {
		return Detection{}, &Refusal{UnsupportedKind, "it is a diffusion pipeline (model_index.json); podserve serves text, vision, embedding and reranker models only"}
	}
	// 3. A Hub tag nothing serves. The last check refuses the tags this one doesn't list.
	if task == TaskAuto && unservedTags[tag] {
		return Detection{}, &Refusal{UnsupportedKind, fmt.Sprintf("its Hub pipeline tag is %s; podserve serves text, vision, embedding and reranker models only (if the tag is wrong, set spec.model.task, or --task)", tag)}
	}
	// 4. A gated model without a token, before anything reads the config.
	if m.Gated && !req.HasToken {
		return Detection{}, &Refusal{GatedNoToken, "the model is gated; set HF_TOKEN to a token whose owner has accepted its licence"}
	}
	// 5. config.json unreadable, or without architectures (the same two details Plan refuses on).
	if m.Config == nil {
		return Detection{}, &Refusal{InvalidConfig, "config.json is unreadable or incomplete: config.json could not be read"}
	}
	cfg := m.Config
	if len(cfg.Architectures) == 0 {
		return Detection{}, &Refusal{InvalidConfig, "config.json is unreadable or incomplete: no architectures"}
	}
	arch := cfg.Architectures[0]
	// 6. An architecture neither of podserve's lists serves.
	roles, ok := archs[arch]
	if !ok {
		return Detection{}, &Refusal{UnsupportedArchitecture, fmt.Sprintf("architecture %s is not one podserve serves on vLLM %s", arch, catalog.VLLMVersion)}
	}

	// 7. The role, the task and the tag must agree ("What an architecture can be"); the first row
	// that applies wins.
	var kind Kind
	var convert string
	var warnings []string
	switch {
	case roles.Rerank:
		// A reranker only with one label: more labels is a classifier, and none stated is
		// Hugging Face's default of two.
		if task == TaskGenerate || task == TaskEmbed {
			return Detection{}, taskMismatch(task, arch, TaskRerank)
		}
		if cfg.NumLabels != 1 {
			return Detection{}, notAReranker(arch, cfg.NumLabels)
		}
		kind = KindRerank
	case roles.Embed:
		if task == TaskGenerate || task == TaskRerank {
			return Detection{}, taskMismatch(task, arch, TaskEmbed)
		}
		kind = KindEmbed
	case roles.Vision:
		if task == TaskEmbed || task == TaskRerank {
			return Detection{}, taskMismatch(task, arch, TaskGenerate)
		}
		if task == TaskAuto && (embeddingTags[tag] || tag == rankingTag) {
			return Detection{}, tagNotOnArchitecture(tag, arch)
		}
		kind = KindVision
	case roles.Text && strings.HasSuffix(arch, "ForCausalLM"):
		// vLLM's conversion to an embedding model names the converted class after this ending, so
		// only these architectures can be one. Their reranker form (Qwen3-Reranker) needs its own
		// prompt and token settings, which podserve doesn't have.
		if task == TaskRerank || (task == TaskAuto && tag == rankingTag) {
			return Detection{}, unsupportedReranker(arch, archs)
		}
		if task == TaskEmbed || (task == TaskAuto && embeddingTags[tag]) {
			kind, convert = KindEmbed, "embed"
		}
	case roles.Text:
		if task == TaskEmbed || task == TaskRerank {
			return Detection{}, taskMismatch(task, arch, TaskGenerate)
		}
		if task == TaskAuto && (embeddingTags[tag] || tag == rankingTag) {
			return Detection{}, tagNotOnArchitecture(tag, arch)
		}
	}
	if kind == "" {
		// Text, any: the rows every architecture of the text-generation table shares.
		if task == TaskGenerate || (task == TaskAuto && (tag == "text-generation" || tag == "")) {
			kind = KindText
			if task == TaskAuto {
				if tag == "" {
					warnings = append(warnings, fmt.Sprintf("model has no pipeline_tag; treating it as text-generation because its architecture is %s", arch))
				}
				if _, pooling := PoolingModule(m.Modules); pooling {
					// v0.4 served such a model as text, so v0.5 still does.
					warnings = append(warnings, "modules.json has a Pooling module, so this may be an embedding model; it is served as text generation (spec.model.task embed, or --task embed, serves it as an embedding model)")
				}
			}
		} else {
			return Detection{}, &Refusal{UnsupportedKind, fmt.Sprintf("its Hub pipeline tag is %s; podserve serves text, vision, embedding and reranker models only (if the tag is wrong, set spec.model.task, or --task)", tag)}
		}
	}

	// 8. An embedding model's pooling ("Pooling"): every module, then the first Pooling module's
	// folder, its settings and its mode. Allowed without any of it; plan says what vLLM does then.
	if kind == KindEmbed {
		warn, ref := pooling(m, arch)
		if ref != nil {
			return Detection{}, ref
		}
		if warn != "" {
			warnings = append(warnings, warn)
		}
	}
	// 9. The checkpoint's quantisation ("Quantised checkpoints"), on every kind.
	quant, ref := quantisation(cfg.QuantMethod, cfg.Quant, arch)
	if ref != nil {
		return Detection{}, ref
	}
	// The tool-call parser, for the kinds that generate text ("Tool calls").
	parser := ""
	if (kind == KindText || kind == KindVision) && !req.NoToolParser {
		parser = toolParser(arch, m.ChatTemplate)
	}
	return Detection{
		Kind:         kind,
		Convert:      convert,
		Quantization: quant,
		ToolParser:   parser,
		NoKVCache:    roles.Encoder,
		Warnings:     warnings,
	}, nil
}

// taskMismatch refuses a task the architecture's role doesn't serve.
func taskMismatch(task, arch, serves string) *Refusal {
	return &Refusal{TaskMismatch, fmt.Sprintf("spec.model.task is %s, but podserve serves %s only as %s", task, arch, serves)}
}

// notAReranker refuses a sequence-classification model whose label count isn't one: it is a
// classifier. Without a count, Hugging Face's default of two is what it would be.
func notAReranker(arch string, labels int) *Refusal {
	stated := fmt.Sprintf("%d labels", labels)
	if labels == 0 {
		stated = "no stated number of labels (two by default)"
	}
	return &Refusal{NotAReranker, fmt.Sprintf("%s with %s is a classifier, not a reranker; podserve serves only one with one label", arch, stated)}
}

// tagNotOnArchitecture refuses a Hub tag the architecture could never serve.
func tagNotOnArchitecture(tag, arch string) *Refusal {
	return &Refusal{UnsupportedKind, fmt.Sprintf("its Hub pipeline tag is %s, which podserve does not serve on %s", tag, arch)}
}

// unsupportedReranker refuses a reranker on a text-generation architecture, naming the
// architectures podserve does serve rerankers on.
func unsupportedReranker(arch string, archs Architectures) *Refusal {
	names := make([]string, 0, len(archs))
	for name, roles := range archs {
		if roles.Rerank {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return &Refusal{UnsupportedReranker, fmt.Sprintf("it is a reranker on the text-generation architecture %s, which needs settings podserve does not have; podserve serves rerankers on %s", arch, strings.Join(names, ", "))}
}

// pooling is check 8 ("Pooling") for an embedding model. It returns the warning for a repository
// that states no pooling at all, or the refusal for one whose pooling vLLM wouldn't use as asked.
func pooling(m Model, arch string) (string, *Refusal) {
	// The modules, one at a time: anything whose weights sit in a subfolder would make the vectors
	// wrong to leave out, and vLLM wouldn't refuse it.
	for _, mod := range m.Modules {
		if !servedModule(mod.Type) {
			return "", &Refusal{UnsupportedPooling, fmt.Sprintf("modules.json has a %s module; podserve serves embedding models made of Transformer, Pooling and Normalize modules only", mod.Type)}
		}
	}
	// No Pooling module, or no modules.json: vLLM silently uses the architecture's default.
	pool, ok := PoolingModule(m.Modules)
	if !ok {
		return fmt.Sprintf("the repository has no pooling settings; vLLM uses its default for %s", arch), nil
	}
	// The Pooling module's settings must be one folder at the repository's top, and be there.
	file := pool.ConfigFile()
	if file == "" {
		return "", &Refusal{UnsupportedPooling, fmt.Sprintf("modules.json has its Pooling module in %q; podserve reads a plain folder name only", pool.Path)}
	}
	if !inFiles(m, file) {
		return "", &Refusal{UnsupportedPooling, fmt.Sprintf("modules.json needs %s, which is not in the repository", file)}
	}
	// Exactly one known mode: vLLM's default for an unknown one is silent, so podserve refuses it.
	switch {
	case len(m.PoolingModes) == 0:
		return "", &Refusal{UnsupportedPooling, "its pooling mode is not stated; podserve serves one of cls, lasttoken and mean"}
	case len(m.PoolingModes) == 1 && poolingModes[m.PoolingModes[0]]:
		return "", nil
	}
	return "", &Refusal{UnsupportedPooling, fmt.Sprintf("its pooling mode is %s; podserve serves one of cls, lasttoken and mean", strings.Join(m.PoolingModes, " + "))}
}

// servedModule says whether podserve serves a module of modules.json ("Pooling"): a Pooling one, a
// Normalize one, or a Transformer one under any of its package names.
func servedModule(typ string) bool {
	for _, t := range PoolingTypes {
		if typ == t {
			return true
		}
	}
	for _, t := range normalizeTypes {
		if typ == t {
			return true
		}
	}
	if i := strings.LastIndex(typ, "."); i >= 0 {
		typ = typ[i+1:]
	}
	return typ == "Transformer"
}

// inFiles says whether the revision lists a file.
func inFiles(m Model, name string) bool {
	for _, f := range m.Files {
		if f.Name == name {
			return true
		}
	}
	return false
}

// quantisation is check 9 ("Quantised checkpoints"): the checkpoint's format as plan prints it, or
// the refusal naming what it is, by what the config states.
func quantisation(method string, q Quant, arch string) (string, *Refusal) {
	if method == "" {
		return "", nil
	}
	var what string
	switch method {
	case "awq":
		if q.Bits == 4 {
			return "awq 4-bit", nil
		}
		what = "awq" + bitSize(q.Bits)
	case "gptq":
		if q.Bits == 4 || q.Bits == 8 {
			return fmt.Sprintf("gptq %d-bit", q.Bits), nil
		}
		what = "gptq" + bitSize(q.Bits)
	case "fp8":
		return "fp8", nil
	case "mxfp4":
		// gpt-oss's own format, on its architecture only.
		if arch == "GptOssForCausalLM" {
			return "mxfp4", nil
		}
		what = "mxfp4 on " + arch
	case "compressed-tensors":
		for _, s := range ctServes {
			if q.Format == s.format && q.Bits == s.bits && q.Type == s.typ &&
				(q.ActivationBits == 0 || q.ActivationBits == 8) && !q.Mixed && !q.Sparse {
				return s.what, nil
			}
		}
		// Unserved: name every part the config states, in the document's order.
		what = "compressed-tensors"
		if q.Format != "" {
			what += " " + q.Format
		}
		if q.Bits > 0 {
			what += bitSize(q.Bits)
			if q.Type != "" {
				what += " " + q.Type
			}
		}
		if q.ActivationBits != 0 && q.ActivationBits != 8 {
			what += fmt.Sprintf(" with %d-bit activations", q.ActivationBits)
		}
		if q.Mixed {
			what += " in mixed groups"
		}
		if q.Sparse {
			what += " with sparsity"
		}
	default:
		what = method
	}
	return "", &Refusal{UnsupportedQuantization, fmt.Sprintf("its weights are quantised as %s; podserve serves awq (4-bit), gptq (4- and 8-bit), fp8, compressed-tensors (4- and 8-bit int, 8-bit float) and gpt-oss's mxfp4 only", what)}
}

// bitSize is " <B>-bit" for a stated bit count, "" when none is.
func bitSize(bits int) string {
	if bits > 0 {
		return fmt.Sprintf(" %d-bit", bits)
	}
	return ""
}

// toolParser is the vLLM --tool-call-parser podserve turns on ("Tool calls"), "" when the model is
// served without tool calling. The first row that applies wins; a model of a row needs both its
// family and the marks in its template that say how it was taught to call.
func toolParser(arch, template string) string {
	switch {
	case arch == "GptOssForCausalLM":
		if template != "" {
			return ParserOpenAI
		}
	case qwenArchs[arch] && strings.Contains(template, "<tool_call>") && strings.Contains(template, "<function="):
		return ParserQwen3XML
	case (qwenArchs[arch] || arch == "LlamaForCausalLM" || arch == "MistralForCausalLM") &&
		strings.Contains(template, "<tool_call>") && strings.Contains(template, `"name"`):
		return ParserHermes
	case arch == "LlamaForCausalLM" && strings.Contains(template, `"parameters"`) &&
		(strings.Contains(template, "<|python_tag|>") || strings.Contains(template, "ipython")):
		return ParserLlama3JSON
	}
	// Mistral's own format is off (its call ids are nine characters, vLLM's aren't), and so is any
	// template without its row's marks.
	return ""
}
