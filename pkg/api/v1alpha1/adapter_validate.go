package v1alpha1

import (
	"fmt"

	"sigs.k8s.io/yaml"
)

// adapter_validate.go holds what the CRD's schema can't: defaults, the CLI's and the operator's checks, and
// reading an Adapter from a file (docs/design/modelservice.md, "Adapter").

// loraRanks are the values of spec.lora.maxLoraRank: those of vLLM's --max-lora-rank that one of
// podserve's GPUs has room for.
var loraRanks = map[int32]bool{8: true, 16: true, 32: true, 64: true, 128: true}

// LoRA's defaults (D-119).
const (
	DefaultMaxLoras    = 4
	DefaultMaxLoraRank = 32
	DefaultMaxCPULoras = 8
)

// DefaultLoRA is spec.lora with every omitted limit filled in; nil stays nil.
func DefaultLoRA(l *LoRASpec) {
	if l == nil {
		return
	}
	if l.MaxLoras == 0 {
		l.MaxLoras = DefaultMaxLoras
	}
	if l.MaxLoraRank == 0 {
		l.MaxLoraRank = DefaultMaxLoraRank
	}
	if l.MaxCPULoras == 0 {
		l.MaxCPULoras = DefaultMaxCPULoras
	}
}

// loraErrors checks spec.lora, with its defaults filled in, and what it can't be used with.
func loraErrors(ms *ModelService) []FieldError {
	l := ms.Spec.LoRA
	if l == nil {
		return nil
	}
	var errs []FieldError
	switch task := ms.Spec.Model.Task; {
	case SnapshotsRequested(ms):
		errs = append(errs, FieldError{Path: "spec.lora", Message: "can't be used with spec.snapshots"})
	case ms.Spec.Accelerator.Count > 1:
		errs = append(errs, FieldError{Path: "spec.lora", Message: fmt.Sprintf("needs one GPU (spec.accelerator.count is %d)", ms.Spec.Accelerator.Count)})
	case task == TaskEmbed || task == TaskRerank:
		errs = append(errs, FieldError{Path: "spec.lora", Message: fmt.Sprintf("is for a text-generation model (spec.model.task is %s)", task)})
	}
	if l.MaxLoras < 1 || l.MaxLoras > 8 {
		errs = append(errs, FieldError{Path: "spec.lora.maxLoras", Message: "must be between 1 and 8"})
	}
	if !loraRanks[l.MaxLoraRank] {
		errs = append(errs, FieldError{Path: "spec.lora.maxLoraRank", Message: "must be one of 8, 16, 32, 64, 128"})
	}
	switch {
	case l.MaxCPULoras < 1 || l.MaxCPULoras > 16:
		errs = append(errs, FieldError{Path: "spec.lora.maxCpuLoras", Message: "must be between 1 and 16"})
	case l.MaxLoras <= 8 && l.MaxCPULoras < l.MaxLoras:
		errs = append(errs, FieldError{Path: "spec.lora.maxCpuLoras", Message: fmt.Sprintf("must be at least spec.lora.maxLoras (%d)", l.MaxLoras)})
	}
	return errs
}

// DefaultAdapter fills an Adapter's omitted fields: the namespace, the revision (main) and the served name
// (the repo id).
func DefaultAdapter(a *Adapter) {
	if a.Namespace == "" {
		a.Namespace = "podserve"
	}
	if a.Spec.Revision == "" {
		a.Spec.Revision = "main"
	}
	if a.Spec.ServedModelName == "" {
		a.Spec.ServedModelName = repoID(a.Spec.Source)
	}
}

// ValidateAdapter checks a defaulted Adapter and returns every problem, in field order; nil means valid.
// Its messages are Validate's for the same kind of field.
func ValidateAdapter(a *Adapter) []FieldError {
	errs := metaErrors(a.Name, a.Namespace)
	errs = append(errs, sourceErrors("spec.source", a.Spec.Source)...)
	errs = append(errs, revisionErrors("spec.revision", a.Spec.Revision)...)
	switch base := a.Spec.Base; {
	case base == "":
		errs = append(errs, FieldError{Path: "spec.base", Message: "required"})
	case len(base) > 40 || !nameRe.MatchString(base):
		errs = append(errs, FieldError{Path: "spec.base", Message: "must be the name of a ModelService"})
	}
	return append(errs, servedNameErrors(a.Spec.ServedModelName)...)
}

// FileKind is the kind an object file names, so `deploy -f` knows which loader to use: Kind or AdapterKind.
// Anything else is Load's error.
func FileKind(data []byte) (string, error) {
	var t struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
	}
	if err := yaml.Unmarshal(data, &t); err != nil {
		return "", err
	}
	if t.APIVersion != Group+"/"+Version || (t.Kind != Kind && t.Kind != AdapterKind) {
		return "", fmt.Errorf("want apiVersion podserve.dev/v1alpha1 and kind ModelService or Adapter, got %s %s", t.APIVersion, t.Kind)
	}
	return t.Kind, nil
}

// LoadAdapter parses one Adapter from YAML or JSON as Load does a ModelService.
func LoadAdapter(data []byte) (*Adapter, error) {
	a := &Adapter{}
	if err := yaml.UnmarshalStrict(data, a); err != nil {
		return nil, err
	}
	if a.APIVersion != Group+"/"+Version || a.Kind != AdapterKind {
		return nil, fmt.Errorf("want apiVersion podserve.dev/v1alpha1 and kind Adapter, got %s %s", a.APIVersion, a.Kind)
	}
	return a, nil
}
