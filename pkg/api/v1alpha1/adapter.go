package v1alpha1

// adapter.go is the Adapter API (v0.6, P08 D-112): one LoRA adapter served beside its base model. Types and
// the constants they need only; docs/design/modelservice.md "Adapter" explains each field, and the rules
// beyond the markers are in adapter_validate.go.

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	AdapterKind     = "Adapter"
	AdapterResource = "adapters"
)

// AdapterGroupVersionResource addresses Adapter objects through the dynamic client.
var AdapterGroupVersionResource = GroupVersion.WithResource(AdapterResource)

// AdapterGroupVersionKind is the Adapter kind.
var AdapterGroupVersionKind = GroupVersion.WithKind(AdapterKind)

// Adapter asks podserve to serve one LoRA adapter from the Hugging Face Hub on a ModelService that has
// spec.lora. Adding, changing or deleting one never restarts the base's pods.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=lora,categories=podserve
// +kubebuilder:printcolumn:name="Adapter",type=string,JSONPath=`.spec.source`
// +kubebuilder:printcolumn:name="Base",type=string,JSONPath=`.spec.base`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.reason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Adapter struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AdapterSpec   `json:"spec"`
	Status AdapterStatus `json:"status,omitempty"`
}

// AdapterList is a list of Adapter.
//
// +kubebuilder:object:root=true
type AdapterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Adapter `json:"items"`
}

// AdapterSpec is what the user asks for.
type AdapterSpec struct {
	// Source is the adapter's repo, hf://ORG/ADAPTER.
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:validation:Pattern=`^hf://[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`
	Source string `json:"source"`

	// Revision is a branch, tag or commit SHA. podserve resolves it to a commit SHA and records that in
	// status.resolvedRevision.
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._/-]*$`
	// +kubebuilder:default=main
	// +optional
	Revision string `json:"revision,omitempty"`

	// Base is the name of the ModelService that serves the adapter. It needs spec.lora, and it can't be changed:
	// a new base is a new Adapter.
	// +kubebuilder:validation:MaxLength=40
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="base can't be changed: delete the Adapter and create it again"
	// +kubebuilder:validation:Pattern=`^[a-z]([-a-z0-9]*[a-z0-9])?$`
	Base string `json:"base"`

	// ServedModelName is the name clients send as `model`. Defaults to the adapter's repo id.
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._/-]*$`
	// +optional
	ServedModelName string `json:"servedModelName,omitempty"`

	// AllowBaseMismatch serves the adapter though its config and card name another base model. The shapes
	// of its weights must fit the base all the same (D-117).
	// +optional
	AllowBaseMismatch bool `json:"allowBaseMismatch,omitempty"`
}

// AdapterPhase is where an Adapter is.
// +kubebuilder:validation:Enum=Pending;Caching;Loading;Ready;Idle;Failed
type AdapterPhase string

const (
	AdapterPending AdapterPhase = "Pending" // not checked yet, or waiting for its base (Reason says which)
	AdapterCaching AdapterPhase = "Caching" // the fetch Job copies it to the model bucket
	AdapterLoading AdapterPhase = "Loading" // the base's Ready pods are loading it
	AdapterReady   AdapterPhase = "Ready"   // every Ready pod of its base holds it, and it is routed
	AdapterIdle    AdapterPhase = "Idle"    // its base sleeps; a request naming the adapter wakes it
	AdapterFailed  AdapterPhase = "Failed"
)

// An Adapter's status.reason (docs/design/modelservice.md, "Adapter", has each one's message). The first two go with
// Pending, as do the operator's own PlatformNotInitialised and HubUnavailable; the others with Failed, as does every
// code of the adapter check (pkg/profile/lora.go).
const (
	AdapterBaseMissing  = "BaseMissing"
	AdapterBaseNotReady = "BaseNotReady"

	AdapterInvalidSpec = "INVALID_SPEC"
	AdapterNameTaken   = "NAME_TAKEN"
	AdapterBaseNoLoRA  = "BASE_NO_LORA"
	AdapterNotFound    = "NOT_FOUND"
	AdapterTooMany     = "TOO_MANY_ADAPTERS"
	AdapterFetchFailed = "FETCH_FAILED"
	AdapterLoadFailed  = "LOAD_FAILED"
)

// AdapterStatus is written by the operator only, through the /status subresource.
type AdapterStatus struct {
	// Phase is the lifecycle phase.
	// +optional
	Phase AdapterPhase `json:"phase,omitempty"`

	// Reason is why the Adapter waits or failed (docs/design/operator.md, "Adapters"); "" for none.
	// +optional
	Reason string `json:"reason,omitempty"`

	// Message is Reason in one sentence.
	// +optional
	Message string `json:"message,omitempty"`

	// ObservedGeneration is the metadata.generation this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// RestartedAt is the podserve.dev/restarted-at annotation value this status describes; "" for none.
	// +optional
	RestartedAt string `json:"restartedAt,omitempty"`

	// ResolvedRevision is the commit SHA spec.revision resolved to.
	// +optional
	ResolvedRevision string `json:"resolvedRevision,omitempty"`

	// Rank is the adapter's effective rank: the largest of its r and its rank_pattern.
	// +optional
	Rank int32 `json:"rank,omitempty"`

	// SizeBytes is the size of the adapter's weights file.
	// +optional
	SizeBytes int64 `json:"sizeBytes,omitempty"`

	// Pods are the names of the base's Ready pods that hold the adapter, sorted.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	Pods []string `json:"pods,omitempty"`
}

// LoRASpec turns LoRA on for a base model and bounds what its pods hold (v0.6, P08 D-119). Changing it
// restarts the pods; adding an adapter doesn't.
//
// +kubebuilder:validation:XValidation:rule="!has(self.maxLoras) || !has(self.maxCpuLoras) || self.maxCpuLoras >= self.maxLoras",message="maxCpuLoras must be at least maxLoras"
type LoRASpec struct {
	// MaxLoras is how many adapters one batch may use: each takes a slot of GPU memory from the start.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=8
	// +kubebuilder:default=4
	// +optional
	MaxLoras int32 `json:"maxLoras,omitempty"`

	// MaxLoraRank is the largest rank an adapter may have, one of the values vLLM takes.
	// +kubebuilder:validation:Enum=8;16;32;64;128
	// +kubebuilder:default=32
	// +optional
	MaxLoraRank int32 `json:"maxLoraRank,omitempty"`

	// MaxCPULoras is how many adapters the base may have in all: every one stays in its pods' memory.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=16
	// +kubebuilder:default=8
	// +optional
	MaxCPULoras int32 `json:"maxCpuLoras,omitempty"`
}
