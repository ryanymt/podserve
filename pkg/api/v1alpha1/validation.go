package v1alpha1

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

// FieldError is one invalid field. Path uses the CRD's JSON path form, e.g. "spec.model.source".
//
// Every non-API type in this package needs the marker below, or controller-gen (run by
// tests/lint.sh) generates DeepCopy code for it and the committed zz_generated file goes stale.
//
// +kubebuilder:object:generate=false
type FieldError struct {
	Path    string
	Message string
}

func (e FieldError) Error() string { return e.Path + ": " + e.Message }

var (
	// nameRe is a DNS-1035 label (docs/design/modelservice.md caps it at 40 characters, because
	// the name is reused for the Deployment and Service).
	nameRe = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)
	// sourceRe is hf://ORG/MODEL (v0.1 accepts Hugging Face repos only).
	sourceRe = regexp.MustCompile(`^hf://[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)
	// idRe is a HF repo id, branch, tag or commit SHA.
	idRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
)

// gpuTypes is spec.accelerator.type's enum, from catalog/gpus.yaml plus "auto".
var gpuTypes = []string{"auto", "nvidia-l4", "nvidia-tesla-a100", "nvidia-a100-80gb", "nvidia-h100-80gb"}

// ownedArgs are the `vllm serve` arguments podserve sets itself; extraArgs may not set them, in
// any form vLLM's parser accepts (docs/design/modelservice.md, "Validation beyond the schema",
// rule 4).
var ownedArgs = map[string]bool{
	"--model": true, "--served-model-name": true,
	"--tensor-parallel-size": true, "-tp": true,
	"--max-model-len": true, "--gpu-memory-utilization": true, "--dtype": true,
	"--load-format": true, "--model-loader-extra-config": true,
	"--port": true, "--host": true, "--download-dir": true, "--config": true,
	"--cudagraph-capture-sizes": true, // v0.4: a platform lever (P06 D11)
	// v0.5: how each kind is served, and which images a vision model may read (P07 D2, D7)
	"--runner": true, "--convert": true,
	"--allowed-media-domains": true, "--allowed-local-media-path": true,
	// v0.6: spec.lora sets LoRA (P08 D-119): vLLM's whole LoRA group, both forms of its switches; and the
	// guard on the adapter endpoints is a middleware (D-115)
	"--enable-lora": true, "--no-enable-lora": true,
	"--max-loras": true, "--max-lora-rank": true, "--max-cpu-loras": true, "--lora-modules": true,
	"--lora-dtype": true, "--lora-target-modules": true, "--default-mm-loras": true, "--max-lora-cls-labels": true,
	"--fully-sharded-loras": true, "--no-fully-sharded-loras": true,
	"--specialize-active-lora": true, "--no-specialize-active-lora": true,
	"--enable-tower-connector-lora": true, "--no-enable-tower-connector-lora": true,
	"--enable-mixed-moe-lora-format": true, "--no-enable-mixed-moe-lora-format": true,
	"--enable-moe-shared-loras": true, "--no-enable-moe-shared-loras": true,
	"--middleware": true,
}

// ownedList is ownedArgs sorted. The abbreviation search wants the shortest owned argument a
// token is a prefix of, alphabetically first on a tie; scanning in order and keeping a strictly
// shorter match does exactly that.
var ownedList = func() []string {
	list := make([]string, 0, len(ownedArgs))
	for arg := range ownedArgs {
		list = append(list, arg)
	}
	sort.Strings(list)
	return list
}()

// Validate checks a defaulted ModelService against docs/design/modelservice.md and returns every
// problem found, in field order. nil means valid.
func Validate(ms *ModelService) []FieldError {
	errs := metaErrors(ms.Name, ms.Namespace)
	errs = append(errs, sourceErrors("spec.model.source", ms.Spec.Model.Source)...)
	errs = append(errs, revisionErrors("spec.model.revision", ms.Spec.Model.Revision)...)
	switch ms.Spec.Model.Task {
	case "", TaskAuto, TaskGenerate, TaskEmbed, TaskRerank:
	default:
		errs = append(errs, FieldError{Path: "spec.model.task", Message: "must be one of auto, generate, embed, rerank"})
	}
	errs = append(errs, servedNameErrors(ms.Spec.ServedModelName)...)

	if !gpuTypeAllowed(ms.Spec.Accelerator.Type) {
		errs = append(errs, FieldError{Path: "spec.accelerator.type", Message: "must be one of " + strings.Join(gpuTypes, ", ")})
	}
	switch count := ms.Spec.Accelerator.Count; {
	case count != 0 && count != 1 && count != 2 && count != 4 && count != 8:
		errs = append(errs, FieldError{Path: "spec.accelerator.count", Message: "must be one of 0, 1, 2, 4, 8"})
	case count != 0 && (ms.Spec.Accelerator.Type == "" || ms.Spec.Accelerator.Type == "auto"):
		errs = append(errs, FieldError{Path: "spec.accelerator.count", Message: "needs spec.accelerator.type set (not auto)"})
	}

	switch n := ms.Spec.Engine.MaxModelLen; {
	case n < 0 || n > 1048576:
		errs = append(errs, FieldError{Path: "spec.engine.maxModelLen", Message: "must be between 0 and 1048576"})
	case n != 0 && n < 256:
		errs = append(errs, FieldError{Path: "spec.engine.maxModelLen", Message: "must be 0 (choose) or at least 256"})
	}
	if mem := ms.Spec.Engine.GPUMemoryPercent; mem < 50 || mem > 98 {
		errs = append(errs, FieldError{Path: "spec.engine.gpuMemoryPercent", Message: "must be between 50 and 98"})
	}
	if args := ms.Spec.Engine.ExtraArgs; len(args) > 32 {
		errs = append(errs, FieldError{Path: "spec.engine.extraArgs", Message: "at most 32 items"})
	} else {
		for i, arg := range args {
			if token := firstToken(arg); token != "" {
				if msg := ownedMessage(token); msg != "" {
					errs = append(errs, FieldError{
						Path:    fmt.Sprintf("spec.engine.extraArgs[%d]", i),
						Message: msg,
					})
				}
			}
		}
	}

	if r := ms.Spec.Replicas; r != nil && (*r < 1 || *r > 8) {
		errs = append(errs, FieldError{Path: "spec.replicas", Message: "must be between 1 and 8"})
	}
	if a := ms.Spec.Autoscaling; a != nil {
		errs = append(errs, autoscalingErrors(a)...)
	}
	// spec.snapshots (v0.4, rule 7): GKE can't snapshot a model on more than one GPU, so a spec that
	// asks for them with a larger count is refused here; the platform's default never applies to one
	// (SnapshotsOn), so only an explicit true is a problem. A model the plan puts on more than one
	// GPU with the field unset just doesn't get snapshots.
	// Nor does podserve snapshot an embedding model or a reranker (v0.5, P07 D10).
	switch task := ms.Spec.Model.Task; {
	case !SnapshotsRequested(ms):
	case ms.Spec.Accelerator.Count > 1:
		errs = append(errs, FieldError{
			Path:    "spec.snapshots",
			Message: fmt.Sprintf("needs one GPU: GKE can't snapshot a model on more than one (spec.accelerator.count is %d)", ms.Spec.Accelerator.Count),
		})
	case task == TaskEmbed || task == TaskRerank:
		errs = append(errs, FieldError{
			Path:    "spec.snapshots",
			Message: fmt.Sprintf("is for a text-generation model (spec.model.task is %s)", task),
		})
	}
	return append(errs, loraErrors(ms)...)
}

// The checks a ModelService and an Adapter share, with one text for both.

func metaErrors(name, namespace string) []FieldError {
	var errs []FieldError
	if name == "" {
		errs = append(errs, FieldError{Path: "metadata.name", Message: "required"})
	} else if len(name) > 40 || !nameRe.MatchString(name) {
		errs = append(errs, FieldError{Path: "metadata.name", Message: "must be a lowercase DNS label of at most 40 characters (a-z, 0-9, '-', starting with a letter)"})
	} else if msg := reservedNameMessage(name); msg != "" {
		errs = append(errs, FieldError{Path: "metadata.name", Message: msg})
	}
	if namespace != "" && namespace != "podserve" {
		errs = append(errs, FieldError{Path: "metadata.namespace", Message: `must be "podserve" (podserve uses one namespace)`})
	}
	return errs
}

func sourceErrors(path, src string) []FieldError {
	switch {
	case src == "":
		return []FieldError{{Path: path, Message: "required"}}
	case len(src) > 200:
		return []FieldError{{Path: path, Message: "must be at most 200 characters"}}
	case !sourceRe.MatchString(src):
		return []FieldError{{Path: path, Message: "must be hf://ORG/MODEL"}}
	}
	return nil
}

func revisionErrors(path, rev string) []FieldError {
	if rev != "" && (len(rev) > 128 || !idRe.MatchString(rev)) {
		return []FieldError{{Path: path, Message: "must be a branch, tag or commit SHA (letters, digits, '.', '_', '-', '/'), at most 128 characters"}}
	}
	return nil
}

func servedNameErrors(name string) []FieldError {
	if name != "" && (len(name) > 128 || !idRe.MatchString(name)) {
		return []FieldError{{Path: "spec.servedModelName", Message: "must match [A-Za-z0-9][A-Za-z0-9._/-]*, at most 128 characters"}}
	}
	return nil
}

// reservedNameMessage is the FieldError message for a name podserve uses for its own objects
// (docs/design/modelservice.md, "Validation beyond the schema", rule 1): podserve's own objects
// start with "podserve-", and NAME-epp is the endpoint picker of the model NAME. "" for a name
// podserve doesn't use.
func reservedNameMessage(name string) string {
	if strings.HasPrefix(name, "podserve-") {
		return `must not start with "podserve-" (podserve's own objects use those names)`
	}
	if strings.HasSuffix(name, "-epp") {
		return `must not end with "-epp" (a model's endpoint picker uses that name)`
	}
	return ""
}

// autoscalingErrors checks a spec's autoscaling block: minReplicas, then maxReplicas, then idleAfter,
// then warmNode, at most one problem each. An omitted minReplicas (a spec that wasn't defaulted) is 1.
func autoscalingErrors(a *AutoscalingSpec) []FieldError {
	var errs []FieldError
	min := int32(1)
	if a.MinReplicas != nil {
		min = *a.MinReplicas
	}
	if min < 0 || min > 8 {
		errs = append(errs, FieldError{Path: "spec.autoscaling.minReplicas", Message: "must be between 0 and 8"})
	}
	switch {
	case a.MaxReplicas == 0:
		errs = append(errs, FieldError{Path: "spec.autoscaling.maxReplicas", Message: "required, between 1 and 8"})
	case a.MaxReplicas < 0 || a.MaxReplicas > 8:
		errs = append(errs, FieldError{Path: "spec.autoscaling.maxReplicas", Message: "must be between 1 and 8"})
	case min >= 0 && min <= 8 && a.MaxReplicas < min:
		errs = append(errs, FieldError{Path: "spec.autoscaling.maxReplicas", Message: fmt.Sprintf("must be at least spec.autoscaling.minReplicas (%d)", min)})
	}
	if a.IdleAfter != "" {
		if min != 0 {
			errs = append(errs, FieldError{Path: "spec.autoscaling.idleAfter", Message: "needs spec.autoscaling.minReplicas 0 (only a model that can sleep has an idle period)"})
		} else if d, err := time.ParseDuration(a.IdleAfter); err != nil || d < MinIdleAfter || d > MaxIdleAfter {
			errs = append(errs, FieldError{Path: "spec.autoscaling.idleAfter", Message: "must be a duration from 5m to 24h, such as 15m"})
		}
	}
	if a.WarmNode && min != 0 {
		errs = append(errs, FieldError{Path: "spec.autoscaling.warmNode", Message: "needs spec.autoscaling.minReplicas 0 (only a model that sleeps has a warm node)"})
	}
	return errs
}

// gpuTypeAllowed reports whether t is unset, "auto", or a GPU type from catalog/gpus.yaml.
func gpuTypeAllowed(t string) bool {
	if t == "" {
		return true
	}
	for _, allowed := range gpuTypes {
		if t == allowed {
			return true
		}
	}
	return false
}

// firstToken is an extraArg's flag token, reduced the way docs/design/modelservice.md
// ("Validation beyond the schema", rule 4) reduces it: trimmed, then cut at the first "=", "." or
// whitespace character, whichever comes first. "" means the item is a value (it doesn't start
// with "-"), which is never refused.
func firstToken(arg string) string {
	token := strings.TrimSpace(arg)
	if !strings.HasPrefix(token, "-") {
		return ""
	}
	if end := strings.IndexFunc(token, func(r rune) bool {
		return r == '=' || r == '.' || unicode.IsSpace(r)
	}); end >= 0 {
		token = token[:end]
	}
	return token
}

// toolArgs are the arguments podserve sets for tool calling (docs/design/profile.md "Tool calls"), and the
// form argparse adds to turn the switch off.
var toolArgs = []string{"--enable-auto-tool-choice", "--no-enable-auto-tool-choice", "--tool-call-parser"}

// SetsToolCalling says whether the spec's extraArgs set tool calling themselves (v0.5, P07 D3): any item
// that is, abbreviates or negates --enable-auto-tool-choice or --tool-call-parser, read as rule 4 reads an
// owned argument. podserve then sets neither (profile.Request.NoToolParser), so the user's choice stands
// whole.
func SetsToolCalling(ms *ModelService) bool {
	for _, arg := range ms.Spec.Engine.ExtraArgs {
		token := firstToken(arg)
		if !strings.HasPrefix(token, "--") || token == "--" {
			continue
		}
		norm := strings.ReplaceAll(token, "_", "-")
		for _, own := range toolArgs {
			if strings.HasPrefix(own, norm) {
				return true
			}
		}
	}
	return false
}

// ownedMessage is the FieldError message for an extraArg's flag token: "sets <TOKEN>, ..." when
// the token is an owned argument ("_" counts as "-" in "--" tokens, which vLLM's parser converts;
// <TOKEN> is the token as written), "abbreviates <ARG>, ..." when it is a proper prefix of one
// (argparse accepts abbreviations; <ARG> is the shortest owned argument it is a prefix of,
// alphabetically first on a tie), and "" when the token is allowed. "-" and "--" alone are never
// refused.
func ownedMessage(token string) string {
	if token == "-" || token == "--" {
		return ""
	}
	norm := token
	if strings.HasPrefix(token, "--") {
		norm = strings.ReplaceAll(norm, "_", "-")
	}
	if ownedArgs[norm] {
		return "sets " + token + ", which podserve owns"
	}
	by := ""
	for _, arg := range ownedList {
		if strings.HasPrefix(arg, norm) && (by == "" || len(arg) < len(by)) {
			by = arg
		}
	}
	if by == "" {
		return ""
	}
	return "abbreviates " + by + ", which podserve owns"
}
