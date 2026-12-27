// Package v1alpha1 is the ModelService API: what a user asks podserve to serve.
//
// This file is the single source of the spec (D-019). controller-gen generates the CRD
// (config/crd/podserve.dev_modelservices.yaml) and the DeepCopy code from the markers here;
// docs/design/modelservice.md explains each field. Validation beyond the markers lives in
// validation.go (T4). Types only in this file.
//
// +kubebuilder:object:generate=true
// +groupName=podserve.dev
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	Group    = "podserve.dev"
	Version  = "v1alpha1"
	Kind     = "ModelService"
	Resource = "modelservices"
)

// GroupVersion is podserve.dev/v1alpha1.
var GroupVersion = schema.GroupVersion{Group: Group, Version: Version}

// GroupVersionResource addresses ModelService objects through the dynamic client.
var GroupVersionResource = GroupVersion.WithResource(Resource)

// GroupVersionKind is the ModelService kind.
var GroupVersionKind = GroupVersion.WithKind(Kind)

// ModelService asks podserve to serve one Hugging Face model behind an OpenAI-compatible API.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=msvc,categories=podserve
// +kubebuilder:printcolumn:name="Model",type=string,JSONPath=`.spec.model.source`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Stage",type=string,JSONPath=`.status.stage`
// +kubebuilder:printcolumn:name="GPU",type=string,JSONPath=`.status.profile.gpuType`
// +kubebuilder:printcolumn:name="GPUs",type=integer,JSONPath=`.status.profile.gpuCount`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type ModelService struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ModelServiceSpec   `json:"spec"`
	Status ModelServiceStatus `json:"status,omitempty"`
}

// ModelServiceList is a list of ModelService.
//
// +kubebuilder:object:root=true
type ModelServiceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ModelService `json:"items"`
}

// ModelServiceSpec is what the user asks for. Everything except model.source has a default.
//
// The API server applies the rules below, and those on AutoscalingSpec and AcceleratorSpec, to every
// write from v0.5 (P07 T2), so `kubectl` gets a bad combination refused at once. Validate has the same
// rules, and more: the CEL ones are guarded with has(), because an object can reach them without the
// defaults.
//
// +kubebuilder:validation:XValidation:rule="!has(self.snapshots) || !self.snapshots || !has(self.accelerator) || !has(self.accelerator.count) || self.accelerator.count <= 1",message="spec.snapshots needs one GPU: GKE can't snapshot a model on more than one"
// +kubebuilder:validation:XValidation:rule="!has(self.snapshots) || !self.snapshots || !has(self.model.task) || !(self.model.task in ['embed', 'rerank'])",message="spec.snapshots is for a text-generation model: spec.model.task must not be embed or rerank"
// +kubebuilder:validation:XValidation:rule="!has(self.lora) || !has(self.snapshots) || !self.snapshots",message="spec.lora can't be used with spec.snapshots"
// +kubebuilder:validation:XValidation:rule="!has(self.lora) || !has(self.accelerator) || !has(self.accelerator.count) || self.accelerator.count <= 1",message="spec.lora needs one GPU"
// +kubebuilder:validation:XValidation:rule="!has(self.lora) || !has(self.model.task) || !(self.model.task in ['embed', 'rerank'])",message="spec.lora is for a text-generation model: spec.model.task must not be embed or rerank"
type ModelServiceSpec struct {
	// Model is the Hugging Face model to serve.
	Model ModelSource `json:"model"`

	// ServedModelName is the name clients send as `model` and the `model_name` metric label.
	// Defaults to the HF repo id, e.g. "Qwen/Qwen3-8B" (D-017).
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._/-]*$`
	// +optional
	ServedModelName string `json:"servedModelName,omitempty"`

	// Accelerator constrains the GPU choice. Omitted fields are chosen by the settings engine.
	// +optional
	Accelerator AcceleratorSpec `json:"accelerator,omitempty"`

	// Engine tunes the vLLM engine. Omitted fields are chosen by the settings engine.
	// +optional
	Engine EngineSpec `json:"engine,omitempty"`

	// Replicas is the fixed number of serving pods. It is ignored while Autoscaling is set (v0.3).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=8
	// +kubebuilder:default=1
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// Autoscaling makes the number of serving pods follow the traffic (v0.3). Without it the model
	// keeps Replicas pods.
	// +optional
	Autoscaling *AutoscalingSpec `json:"autoscaling,omitempty"`

	// Snapshots starts the model's pods from a GKE Pod snapshot of its own first start (v0.4, P06 D8):
	// true or false, or unset for the platform's default (podSnapshots in the platform ConfigMap, from
	// Terraform's pod_snapshots, off unless set; K34). Only a model on one GPU can have them: Validate
	// refuses true with an accelerator count above 1, the operator refuses it when the plan gives
	// tensor parallelism above 1, and the platform's default doesn't apply there. A pod with snapshots
	// runs under GKE Sandbox (gVisor) and is Guaranteed (docs/design/platform.md "Pod snapshots").
	// +optional
	Snapshots *bool `json:"snapshots,omitempty"`

	// LoRA lets the model serve LoRA adapters, each an Adapter naming this model as its base (v0.6,
	// P08 D-112, D-119). Only for an unquantised or FP8 text model on one GPU without snapshots (D-120).
	// +optional
	LoRA *LoRASpec `json:"lora,omitempty"`
}

// AutoscalingSpec bounds the serving pods of a model that scales with its traffic (P05 D4).
//
// +kubebuilder:validation:XValidation:rule="!has(self.minReplicas) || self.maxReplicas >= self.minReplicas",message="maxReplicas must be at least minReplicas"
// +kubebuilder:validation:XValidation:rule="!has(self.idleAfter) || (has(self.minReplicas) && self.minReplicas == 0)",message="idleAfter needs minReplicas 0 (only a model that can sleep has an idle period)"
// +kubebuilder:validation:XValidation:rule="!has(self.idleAfter) || (duration(self.idleAfter) >= duration('5m') && duration(self.idleAfter) <= duration('24h'))",message="idleAfter must be a duration from 5m to 24h, such as 15m"
// +kubebuilder:validation:XValidation:rule="!has(self.warmNode) || !self.warmNode || (has(self.minReplicas) && self.minReplicas == 0)",message="warmNode needs minReplicas 0 (only a model that sleeps has a warm node)"
type AutoscalingSpec struct {
	// MinReplicas is the fewest serving pods the model keeps. 0 lets it sleep: with no requests for
	// IdleAfter it goes to zero pods, and the next request wakes it. A pointer, so that a requested 0
	// survives omitempty and an omitted field never means 0.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=8
	// +kubebuilder:default=1
	// +optional
	MinReplicas *int32 `json:"minReplicas,omitempty"`

	// MaxReplicas is the most serving pods the model gets under load; at least MinReplicas.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=8
	MaxReplicas int32 `json:"maxReplicas"`

	// IdleAfter is how long a model with MinReplicas 0 goes without a request before it sleeps: a Go
	// duration from 5m to 24h, 15m when omitted. It has no default here, because it is refused when
	// MinReplicas is 1 or more. A string, so that a duration that doesn't parse is a problem Validate
	// reports, not an object nothing can read.
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ms|s|m|h))+$`
	// +optional
	IdleAfter string `json:"idleAfter,omitempty"`

	// WarmNode keeps a GPU node ready for the model while it is Idle (v0.4, P06 D6): an active
	// CapacityBuffer shaped from the model's Deployment, so a wake needn't wait for a node. The node is
	// billed while the model sleeps. Only with MinReplicas 0, and refused on a cluster that doesn't
	// serve the CapacityBuffer kind (docs/design/operator.md).
	// +optional
	WarmNode bool `json:"warmNode,omitempty"`
}

// ModelSource names a model revision.
type ModelSource struct {
	// Source is the model URI. v0.1 accepts hf://ORG/MODEL only.
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:validation:Pattern=`^hf://[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`
	Source string `json:"source"`

	// Revision is a branch, tag or commit SHA. podserve resolves it to a commit SHA at deploy time
	// and records that in status.resolvedRevision.
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._/-]*$`
	// +kubebuilder:default=main
	// +optional
	Revision string `json:"revision,omitempty"`

	// Task says what the model is for, when the Hub's pipeline tag is wrong or missing (v0.5, P07 D2):
	// auto (decide from the model), generate, embed or rerank. It never overrides the architecture: a
	// task the architecture can't do is refused (docs/design/profile.md "Detecting the kind").
	// +kubebuilder:default=auto
	// +optional
	Task ModelTask `json:"task,omitempty"`
}

// ModelTask is spec.model.task's values, the ones profile.Request.Task takes.
// +kubebuilder:validation:Enum=auto;generate;embed;rerank
type ModelTask string

const (
	TaskAuto     ModelTask = "auto"
	TaskGenerate ModelTask = "generate"
	TaskEmbed    ModelTask = "embed"
	TaskRerank   ModelTask = "rerank"
)

// AcceleratorSpec constrains which GPUs the model may run on.
//
// +kubebuilder:validation:XValidation:rule="!has(self.count) || self.count == 0 || (has(self.type) && self.type != 'auto')",message="count needs type set (not auto)"
type AcceleratorSpec struct {
	// Type is a GPU type from catalog/gpus.yaml, or "auto" to let podserve choose.
	// +kubebuilder:validation:Enum=auto;nvidia-l4;nvidia-tesla-a100;nvidia-a100-80gb;nvidia-h100-80gb
	// +kubebuilder:default=auto
	// +optional
	Type string `json:"type,omitempty"`

	// Count is the number of GPUs per replica; 0 lets podserve choose.
	// +kubebuilder:validation:Enum=0;1;2;4;8
	// +kubebuilder:default=0
	// +optional
	Count int32 `json:"count,omitempty"`

	// Spot asks for spot capacity. Defaults to true.
	// +kubebuilder:default=true
	// +optional
	Spot *bool `json:"spot,omitempty"`
}

// EngineSpec tunes vLLM.
type EngineSpec struct {
	// MaxModelLen caps the context length in tokens; 0 lets podserve choose from the KV-cache room.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1048576
	// +kubebuilder:default=0
	// +optional
	MaxModelLen int32 `json:"maxModelLen,omitempty"`

	// GPUMemoryPercent is the share of each GPU's memory vLLM may use (vLLM's
	// --gpu-memory-utilization, as a whole percent). An integer, because CRD schemas avoid floats.
	// +kubebuilder:validation:Minimum=50
	// +kubebuilder:validation:Maximum=98
	// +kubebuilder:default=90
	// +optional
	GPUMemoryPercent int32 `json:"gpuMemoryPercent,omitempty"`

	// ExtraArgs are passed to `vllm serve` after podserve's own arguments. Arguments podserve sets
	// itself (model, served name, tensor parallelism, context length, memory, dtype, load format,
	// port, CUDA graph sizes, runner, conversion, media sources, LoRA, middleware) are rejected; see docs/design/modelservice.md.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	ExtraArgs []string `json:"extraArgs,omitempty"`
}

// Phase is where a ModelService is in its lifecycle.
// +kubebuilder:validation:Enum=Pending;Caching;Deploying;Ready;Idle;Failed
type Phase string

const (
	PhasePending   Phase = "Pending"
	PhaseCaching   Phase = "Caching"
	PhaseDeploying Phase = "Deploying"
	PhaseReady     Phase = "Ready"
	PhaseIdle      Phase = "Idle" // asleep at zero pods; the next request wakes it (v0.3)
	PhaseFailed    Phase = "Failed"
)

// ModelServiceStatus is written through the /status subresource: by the CLI in v0.1, and only by the
// operator from v0.2 (D13).
type ModelServiceStatus struct {
	// Phase is the lifecycle phase.
	// +optional
	Phase Phase `json:"phase,omitempty"`

	// ResolvedRevision is the commit SHA spec.model.revision resolved to.
	// +optional
	ResolvedRevision string `json:"resolvedRevision,omitempty"`

	// Profile is the serving profile the settings engine chose.
	// +optional
	Profile *ProfileStatus `json:"profile,omitempty"`

	// Endpoint is the cluster-internal OpenAI base URL, e.g. http://NAME.podserve.svc:8000/v1.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// Message is a human-readable note on the current phase, e.g. why it failed.
	// +optional
	Message string `json:"message,omitempty"`

	// ObservedGeneration is the metadata.generation this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Attempt is the current deploy attempt (v0.2, D13): a spec change or a new restarted-at
	// annotation starts a new one.
	// +optional
	Attempt *Attempt `json:"attempt,omitempty"`

	// Stage is where the model is: fetch, node, image, loading, snapshot (v0.4), route, ready, idle or stopped.
	// +optional
	Stage Stage `json:"stage,omitempty"`

	// Reason is the current waiting or failure reason code (docs/design/cli.md); "" for none.
	// +optional
	Reason string `json:"reason,omitempty"`

	// ReasonMessage is Reason's message: Kubernetes' text with whitespace collapsed, plus the
	// autoscaler's cause for a failed scale-up (D16).
	// +optional
	ReasonMessage string `json:"reasonMessage,omitempty"`

	// Fetch is how the attempt's weights got into GCS.
	// +optional
	Fetch *FetchStatus `json:"fetch,omitempty"`

	// Failure is why the attempt failed, written before the model is stopped (D13).
	// +optional
	Failure *Failure `json:"failure,omitempty"`

	// Replicas and ReadyReplicas are copied from the model's Deployment on each pass (v0.3): the pods
	// asked for (its spec.replicas), and the pods that are Ready.
	// +optional
	Replicas int32 `json:"replicas,omitempty"`
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`

	// LastStart is the model's latest start and how long each of its stages took (v0.3, P05 D9). A
	// model that v0.2's operator started has none.
	// +optional
	LastStart *LastStart `json:"lastStart,omitempty"`

	// CacheKey is the key of the model's engine configuration (v0.4, P06 D13, K9): its compile cache is
	// stored under it, its pods carry it as the podserve.dev/cache-key label, and its revision's
	// ModelCache keeps one entry per key. The operator writes it on each pass that renders the model.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	CacheKey string `json:"cacheKey,omitempty"`

	// KVCache is the engine's real KV cache (v0.5, P07 D8), which Profile only estimates: read from
	// vLLM's own metrics once per attempt. Absent until it has been read, and in a status v0.4 wrote.
	// +optional
	KVCache *KVCacheStatus `json:"kvCache,omitempty"`
}

// KVCacheStatus is the KV cache vLLM made, across all of one pod's GPUs.
type KVCacheStatus struct {
	// None is true for a model with no KV cache (a BERT-style encoder); Tokens and Bytes are then absent.
	// +optional
	None bool `json:"none,omitempty"`

	// Tokens is how many tokens it holds.
	// +optional
	Tokens int64 `json:"tokens,omitempty"`

	// Bytes is its size: Tokens x the profile's kvBytesPerToken.
	// +optional
	Bytes int64 `json:"bytes,omitempty"`
}

// LastStart is one start of the model: a deploy, a restart, a wake-up, or a recovery after its pods
// went. Only the latest is kept here; the operator's metrics keep the history.
type LastStart struct {
	// Kind is deploy, restart, wake or recover.
	Kind StartKind `json:"kind"`

	// StartedAt is when the start began: the attempt's start for a deploy or a restart (so the fetch
	// is one of its stages), the wake's pass for a wake, and the pass that found too few pods Ready
	// for a recover.
	StartedAt metav1.Time `json:"startedAt"`

	// ReadyAt is when the start ended with the model Ready.
	// +optional
	ReadyAt *metav1.Time `json:"readyAt,omitempty"`

	// Stages are the stages the start has been through, in order, the last one being where it is until
	// ReadyAt is set. A start that falls back to an earlier stage (a reclaimed node) lists it again;
	// after MaxStartStages entries the oldest goes. The operator notes a stage when a pass finds the
	// model there, so the times are good to one pass, about 5 s.
	// +kubebuilder:validation:MaxItems=20
	// +optional
	Stages []StartStage `json:"stages,omitempty"`

	// Engine is how the start's pods began (v0.4, P06 D9): restored, when every Ready pod of the
	// model's floor had GKE's PodRestored condition at the pass that ended the start, or cold. Set when
	// the start ends Ready: absent while it runs, for a start that failed, and before v0.4.
	// +optional
	Engine StartEngine `json:"engine,omitempty"`
}

// MaxStartStages bounds LastStart.Stages (its MaxItems).
const MaxStartStages = 20

// StartStage is one visit of a start to a stage.
type StartStage struct {
	// Stage is fetch, node, image, loading, snapshot (v0.4) or route.
	Stage Stage `json:"stage"`

	// StartedAt is when the operator first saw the start at this stage.
	StartedAt metav1.Time `json:"startedAt"`

	// Seconds is how long the start stayed, in whole seconds, set when it left the stage.
	// +optional
	Seconds *int64 `json:"seconds,omitempty"`
}

// ReasonGoingIdle is status.reason while a Ready model goes to sleep (P05 D6): its route is gone, and
// the operator waits for the last requests before it scales the model to zero. The CLI reads it, so it
// is here and not with the operator's other reasons.
const ReasonGoingIdle = "GoingIdle"

// StartKind is what began a start (P05 D9).
// +kubebuilder:validation:Enum=deploy;restart;wake;recover
type StartKind string

const (
	StartDeploy  StartKind = "deploy"  // a new generation of the spec
	StartRestart StartKind = "restart" // a new restarted-at annotation on the same generation
	StartWake    StartKind = "wake"    // a request for an Idle model
	StartRecover StartKind = "recover" // a Ready model with fewer Ready pods than its floor
)

// StartEngine is how a start's pods began (v0.4, P06 D9; docs/design/modelservice.md "The last start").
// +kubebuilder:validation:Enum=cold;restored
type StartEngine string

const (
	EngineCold     StartEngine = "cold"     // a pod of the floor loaded the model itself
	EngineRestored StartEngine = "restored" // every Ready pod of the floor was restored from a Pod snapshot
)

// Attempt identifies one deploy attempt: the generation and the restarted-at annotation it serves.
type Attempt struct {
	// StartedAt is when the operator began the attempt.
	StartedAt metav1.Time `json:"startedAt"`

	// ServingSince is when the operator first saw the fetch done or cached. The start deadline
	// counts from here (D14).
	// +optional
	ServingSince *metav1.Time `json:"servingSince,omitempty"`

	// ReadyAt is when the attempt first became Ready. From then on the start deadline no longer
	// applies: a model that loses its pods later (a spot reclaim) goes back to Deploying and waits
	// (D14).
	// +optional
	ReadyAt *metav1.Time `json:"readyAt,omitempty"`

	// Generation is the metadata.generation the attempt serves.
	Generation int64 `json:"generation"`

	// RestartedAt is the podserve.dev/restarted-at annotation value it serves; "" for none.
	// +optional
	RestartedAt string `json:"restartedAt,omitempty"`
}

// FetchStatus is the fetch Job's outcome for the attempt.
type FetchStatus struct {
	// Outcome is running, reused, cached, copied or failed.
	// +kubebuilder:validation:Enum=running;reused;cached;copied;failed
	Outcome FetchOutcome `json:"outcome"`

	// Code is the fetch Job's error code when Outcome is failed, e.g. GATED_NO_TOKEN.
	// +optional
	Code string `json:"code,omitempty"`

	// Bytes is what the fetch copied into GCS, from its done event (v0.4, P06 AC6). Only a copied
	// fetch has it: a reused or cached one copied nothing.
	// +optional
	Bytes int64 `json:"bytes,omitempty"`
}

// Failure records why an attempt failed. The CLI prints it and maps Kind to its exit code.
type Failure struct {
	// Kind is Invalid, Refused, FetchFailed, StartFailed or Timeout.
	// +kubebuilder:validation:Enum=Invalid;Refused;FetchFailed;StartFailed;Timeout
	Kind FailureKind `json:"kind"`

	// Message is the failure in one line, as podserve deploy prints it.
	Message string `json:"message"`

	// LastExitCode is the crash-looping container's last exit code (StartFailed).
	// +optional
	LastExitCode *int32 `json:"lastExitCode,omitempty"`

	// LastTerminationReason is how its last run ended, e.g. Error or OOMKilled.
	// +optional
	LastTerminationReason string `json:"lastTerminationReason,omitempty"`

	// LogTail is the last lines of the vllm container's previous log, at most 20.
	// +optional
	LogTail []string `json:"logTail,omitempty"`

	// LogError says why the log couldn't be read.
	// +optional
	LogError string `json:"logError,omitempty"`

	// StopError says why the model couldn't be stopped; the operator keeps retrying.
	// +optional
	StopError string `json:"stopError,omitempty"`
}

// Stage is where an attempt is (docs/design/modelservice.md).
// +kubebuilder:validation:Enum=fetch;node;image;loading;snapshot;route;ready;idle;stopped
type Stage string

const (
	StageFetch   Stage = "fetch"
	StageNode    Stage = "node"
	StageImage   Stage = "image"
	StageLoading Stage = "loading"
	// StageSnapshot (v0.4, P06 D9, K5): a pod has started and is frozen while GKE saves its Pod snapshot.
	StageSnapshot Stage = "snapshot"
	StageRoute    Stage = "route" // the pods are ready; waiting for a request through the Gateway to reach the model (D11)
	StageReady    Stage = "ready"
	StageIdle     Stage = "idle"    // asleep: the route is gone and the Deployment is at zero (v0.3)
	StageStopped  Stage = "stopped" // Failed, and the Deployment has zero replicas
)

// FetchOutcome is the fetch Job's outcome for an attempt.
type FetchOutcome string

const (
	FetchRunning FetchOutcome = "running"
	FetchReused  FetchOutcome = "reused"
	FetchCached  FetchOutcome = "cached"
	FetchCopied  FetchOutcome = "copied"
	FetchFailed  FetchOutcome = "failed"
)

// FailureKind classifies a failed attempt; each maps to one exit code of podserve deploy.
type FailureKind string

const (
	FailureInvalid     FailureKind = "Invalid"     // exit 2: the spec fails validation
	FailureRefused     FailureKind = "Refused"     // exit 3: the settings engine refuses the model
	FailureTimeout     FailureKind = "Timeout"     // exit 5: not Ready within the start timeout
	FailureFetchFailed FailureKind = "FetchFailed" // exit 6: the fetch Job failed
	FailureStartFailed FailureKind = "StartFailed" // exit 7: the model can't start (D15)
)

// Annotations the CLI sends with the spec, in one server-side apply (v0.5; a JSON merge patch until v0.4, D14).
const (
	// AnnotationStartTimeout is a Go duration: how long an attempt may take to become Ready.
	AnnotationStartTimeout = "podserve.dev/start-timeout"
	// AnnotationRestartedAt is an RFC 3339 time; a new value starts a new attempt.
	AnnotationRestartedAt = "podserve.dev/restarted-at"
)

// ProfileStatus records the chosen profile. Sizes are integers (bytes, tokens), never floats.
type ProfileStatus struct {
	GPUType            string `json:"gpuType"`
	GPUCount           int32  `json:"gpuCount"`
	MachineType        string `json:"machineType"`
	TensorParallelSize int32  `json:"tensorParallelSize"`
	Dtype              string `json:"dtype"`
	MaxModelLen        int32  `json:"maxModelLen"`
	GPUMemoryPercent   int32  `json:"gpuMemoryPercent"`
	// WeightsBytes is the estimated weight memory across all GPUs.
	WeightsBytes int64 `json:"weightsBytes"`
	// KVCacheBytes is the estimated KV-cache room across all GPUs.
	KVCacheBytes int64 `json:"kvCacheBytes"`
	// KVBytesPerToken is the KV-cache cost of one token across all GPUs.
	KVBytesPerToken int64 `json:"kvBytesPerToken"`
	// TokenCapacity is how many tokens of KV cache fit.
	TokenCapacity int64 `json:"tokenCapacity"`

	// Kind is what the model is served as (v0.5, P07 D2): text, vision, embed or rerank. Absent in a
	// status v0.4 wrote, which served text only.
	// +kubebuilder:validation:Enum=text;vision;embed;rerank
	// +optional
	Kind string `json:"kind,omitempty"`
	// Quantization is the checkpoint's format as `plan` prints it, e.g. "awq 4-bit"; absent for none.
	// +optional
	Quantization string `json:"quantization,omitempty"`
	// ToolCallParser is the vLLM tool-call parser podserve turned on; absent when it turned none on.
	// +optional
	ToolCallParser string `json:"toolCallParser,omitempty"`
}
