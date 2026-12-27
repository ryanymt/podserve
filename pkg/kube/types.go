// Package kube is podserve's cluster calls, through the dynamic client: apply the ModelService
// record and return its owner reference, write status through /status, server-side apply the
// serving objects, manage the per-revision fetch Job, wait for Ready, delete, and list. It never
// imports pkg/render; the CLI composes the two (D-021). Spine file (P01 T1): types only; the
// methods are in kube.go (T10a), pinned by testdata/spine/kube/kube_test.go on internal/fakekube.
package kube

import (
	"context"
	"errors"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// Resources podserve touches.
var (
	ModelServices  = schema.GroupVersionResource{Group: "podserve.dev", Version: "v1alpha1", Resource: "modelservices"}
	Deployments    = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	ReplicaSets    = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	Events         = schema.GroupVersionResource{Version: "v1", Resource: "events"}
	Services       = schema.GroupVersionResource{Version: "v1", Resource: "services"}
	Jobs           = schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
	Pods           = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	ConfigMaps     = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	Namespaces     = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	ServiceAccts   = schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}
	PodMonitorings = schema.GroupVersionResource{Group: "monitoring.googleapis.com", Version: "v1", Resource: "podmonitorings"}
	CRDs           = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

	// v0.2: the gateway, the operator's install and its RBAC (docs/design/platform.md).
	Roles                = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}
	RoleBindings         = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}
	Gateways             = schema.GroupVersionResource{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "gateways"}
	HTTPRoutes           = schema.GroupVersionResource{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "httproutes"}
	InferencePools       = schema.GroupVersionResource{Group: "inference.networking.k8s.io", Version: "v1", Resource: "inferencepools"}
	GCPRoutingExtensions = schema.GroupVersionResource{Group: "networking.gke.io", Version: "v1", Resource: "gcproutingextensions"}
	HealthCheckPolicies  = schema.GroupVersionResource{Group: "networking.gke.io", Version: "v1", Resource: "healthcheckpolicies"}
	GCPBackendPolicies   = schema.GroupVersionResource{Group: "networking.gke.io", Version: "v1", Resource: "gcpbackendpolicies"}

	// v0.3: a model's scale-out (P05 D3, D15).
	HPAs               = schema.GroupVersionResource{Group: "autoscaling", Version: "v2", Resource: "horizontalpodautoscalers"}
	AutoscalingMetrics = schema.GroupVersionResource{Group: "autoscaling.gke.io", Version: "v1beta1", Resource: "autoscalingmetrics"}

	// v0.4 (P06 T2): each revision's cache record (D7, D13), and a sleeping model's warm node (D6).
	ModelCaches     = schema.GroupVersionResource{Group: "podserve.dev", Version: "v1alpha1", Resource: "modelcaches"}
	CapacityBuffers = schema.GroupVersionResource{Group: "autoscaling.x-k8s.io", Version: "v1beta1", Resource: "capacitybuffers"}

	// v0.6 (P08 T2): the LoRA adapters served beside their base models (D-112).
	//
	// The Client's methods for them (T9, kube.go; pinned by testdata/spine/kube/adapters_test.go), each as its
	// ModelService twin does it:
	//
	//	GetAdapter(ctx, name) (*v1alpha1.Adapter, error)       // ErrNotFound for a missing object, and for a missing
	//	                                                       // resource: a cluster whose init predates v0.6
	//	ListAdapters(ctx) ([]v1alpha1.Adapter, error)          // sorted by name; none, and no error, without the resource
	//	ApplyAdapter(ctx, a) (*v1alpha1.Adapter, error)        // server-side apply of the metadata and the spec, never
	//	                                                       // the status; returns the object read back
	//	UpdateAdapterStatus(ctx, name, status) error           // through /status
	//	DeleteAdapter(ctx, name) error                         // ErrNotFound when there is none; waits for nothing
	//	AsAdapter(u) (*v1alpha1.Adapter, error)                // for the operator's informer
	//	BaseAdapters(ctx) (map[string]BaseAdapters, error)     // every LoRA base's two ConfigMaps, by the base's name
	Adapters = schema.GroupVersionResource{Group: "podserve.dev", Version: "v1alpha1", Resource: "adapters"}
)

// ResourceFor maps the kind of an object podserve applies to its resource: the serving objects, the
// gateway's and the operator's install objects (v0.2). ApplyChildren and Install use it.
func ResourceFor(kind string) (schema.GroupVersionResource, bool) {
	switch kind {
	case "Deployment":
		return Deployments, true
	case "Service":
		return Services, true
	case "PodMonitoring":
		return PodMonitorings, true
	case "ConfigMap":
		return ConfigMaps, true
	case "ServiceAccount":
		return ServiceAccts, true
	case "Role":
		return Roles, true
	case "RoleBinding":
		return RoleBindings, true
	case "Gateway":
		return Gateways, true
	case "HTTPRoute":
		return HTTPRoutes, true
	case "InferencePool":
		return InferencePools, true
	case "GCPRoutingExtension":
		return GCPRoutingExtensions, true
	case "HealthCheckPolicy":
		return HealthCheckPolicies, true
	case "GCPBackendPolicy":
		return GCPBackendPolicies, true
	case "HorizontalPodAutoscaler":
		return HPAs, true
	case "AutoscalingMetric":
		return AutoscalingMetrics, true
	case "CapacityBuffer": // the warm node's (v0.4, P06 D6): applied and deleted as a child
		return CapacityBuffers, true
	case "PodSnapshotPolicy": // a model's, with Pod snapshots on (v0.4, P06 T20): applied and deleted as a child
		return PodSnapshotPolicies, true
	case "PodSnapshotStorageConfig": // init's, cluster-scoped (v0.4, P06 T20): Install applies it without a namespace
		return PodSnapshotStorageConfigs, true
	}
	return schema.GroupVersionResource{}, false
}

// JobPhase says where a fetch Job is (FetchJobState). A Job without status yet counts as running.
type JobPhase string

const (
	JobRunning  JobPhase = "running"
	JobComplete JobPhase = "complete"
	JobFailed   JobPhase = "failed"
)

// FetchJobState is a fetch Job as one read sees it: the operator's poll (docs/design/operator.md,
// step 6), which never waits.
type FetchJobState struct {
	Exists bool     // false: no Job with that name
	Phase  JobPhase // when Exists
	// Outcome is FetchCached or FetchCopied for a complete Job, from its pod's termination message
	// ({"event":"cached"} -> cached, anything else -> copied).
	Outcome FetchOutcome
	// Code is a failed Job's code from its pod's termination message, "UNKNOWN" when there is none.
	Code string
	// FailedAt is a failed Job's Failed condition's lastTransitionTime (zero when unknown).
	FailedAt time.Time
	// Bytes is a copied Job's "bytes" from its done event (v0.4, P06 AC6, D13): what the fetch wrote to
	// the model bucket. 0 for a cached Job, or when the event has none.
	Bytes int64
}

// Stage is a step of `podserve deploy`'s wait, printed as it is reached (docs/design/cli.md).
type Stage string

const (
	StageFetch   Stage = "fetch"   // fetch Job running
	StageNode    Stage = "node"    // serving pod waiting for a node (Autopilot provisioning)
	StageImage   Stage = "image"   // pulling the vLLM image
	StageLoading Stage = "loading" // container started, not yet Ready (weights + CUDA graphs)
	// StageSnapshot (v0.4, P06 D9, K5, K38): with Serving.Snapshots, a frozen pod (Serving.PodSnapshots):
	// its vllm container has started (the kubelet's startup probe passed), it isn't Ready, it has no
	// PodRestored condition, and its own PodSnapshot is still saving.
	StageSnapshot Stage = "snapshot"
	StageReady    Stage = "ready"
)

// Clock is injected so tests run in milliseconds.
type Clock interface {
	Now() time.Time
	Sleep(d time.Duration)
}

// Options tune waiting. Zero values mean the defaults below.
type Options struct {
	PollInterval time.Duration // default 5s
	Timeout      time.Duration // default 30m (an Autopilot GPU cold start can take 7-12 min)
	Clock        Clock         // default: the real clock
	// Progress is called each time the stage changes: once per stage, in order, on a normal start,
	// and again for an earlier stage when the pods fall back to it (a pod replaced after its spot
	// node was reclaimed). May be nil.
	Progress func(Stage)
	// Reason is called while WaitReady waits, each time the waiting reason or its message changes,
	// and for the first reason after each change of stage; the same reason and message don't repeat
	// while they stay current. Never for a failure, which WaitReady returns. May be nil.
	Reason func(Diagnosis)
}

const (
	DefaultPollInterval = 5 * time.Second
	DefaultTimeout      = 30 * time.Minute
)

// Client is bound to the podserve namespace.
type Client struct {
	Dynamic dynamic.Interface
	Options Options
	// Logs reads a crash-looping container's previous log (D-029). May be nil: the failure is then
	// reported without log lines.
	Logs LogReader
	// Discovery says which kinds the cluster serves (v0.4, P06 D6: CapacityBuffer). May be nil: then
	// Serves says no kind is served.
	Discovery Discovery
}

// Discovery is the one discovery call the operator makes: discovery.DiscoveryInterface has it, and a
// test gives a map.
type Discovery interface {
	ServerResourcesForGroupVersion(groupVersion string) (*metav1.APIResourceList, error)
}

// LogReader reads the last lines of a container's previous run (D-029):
// GET /api/v1/namespaces/podserve/pods/<POD>/log?container=<C>&previous=true&tailLines=<N>.
type LogReader interface {
	PreviousLog(ctx context.Context, pod, container string, lines int64) ([]string, error)
}

// Reason says why a model is failing to start or still waiting (D-026). The values are Kubernetes'
// and Autopilot's own reason strings, so a user can search for them.
type Reason string

const (
	// Failures: the deploy stops, scales the model to zero and exits 7 (D-027, D-028).
	ReasonCrashLoop       Reason = "CrashLoopBackOff"
	ReasonImagePull       Reason = "ImagePullBackOff" // ErrImagePull or ImagePullBackOff for ImagePullGrace or longer
	ReasonInvalidImage    Reason = "InvalidImageName"
	ReasonCreateConfig    Reason = "CreateContainerConfigError"
	ReasonCreateContainer Reason = "CreateContainerError"

	// Waiting: reported once each through Options.Reason; the deploy keeps waiting.
	ReasonPullRetry     Reason = "ErrImagePull"         // an image pull failing for less than ImagePullGrace
	ReasonScaleUp       Reason = "TriggeredScaleUp"     // Autopilot is adding a node
	ReasonScaleUpFailed Reason = "FailedScaleUp"        // Autopilot tried to add a node and couldn't
	ReasonNoScaleUp     Reason = "NotTriggerScaleUp"    // Autopilot won't add a node for this pod
	ReasonReclaimed     Reason = "TerminationByKubelet" // a pod ended before Ready (spot reclaim); its ReplicaSet starts another
	// ReasonRestoreRefused (v0.4, P06 K6), only with Serving.Snapshots: a pod of the newest template whose
	// restore GKE refused (Diagnosis.Refused), with that RefusedRestore's message. GKE's own event reason.
	// It comes after TerminationByKubelet and before ErrImagePull in "Which reason counts" (cli.md). The
	// operator gives the snapshot up (operator.md "Pod snapshots"); Diagnose never makes it a failure.
	ReasonRestoreRefused Reason = EventPodSnapshotting
)

// ImagePullGrace is how long an image pull may keep failing before the deploy fails: a cold pull
// through the Artifact Registry mirror can fail once and then succeed (D-026).
const ImagePullGrace = 2 * time.Minute

// Serving is one model's serving objects as read from the cluster: the input to Diagnose.
type Serving struct {
	Deployment  *unstructured.Unstructured  // nil when there is none (yet)
	ReplicaSets []unstructured.Unstructured // owned by the Deployment
	Pods        []unstructured.Unstructured // labelled podserve.dev/model=<NAME>
	Events      []unstructured.Unstructured // the namespace's events; Diagnose keeps those about Pods
	// Floor is how many Ready pods of the newest template make the model Ready (P05 D16;
	// v1alpha1.Floor). Pods above it never change the diagnosis, and a scale alone never makes a Ready
	// model not Ready, even while the Deployment's observedGeneration is behind (docs/design/cli.md,
	// "Which reason counts"). 0 keeps D-036's rule: every replica the Deployment asks for, once it has
	// observed this generation.
	Floor int32
	// Snapshots says the model's Pod snapshots are on (v0.4, P06 D8; render.SnapshotsOn): a frozen pod
	// (below) is at StageSnapshot, a refused restore's StartError is no failure (K6; RefusedRestore), and
	// the Diagnosis carries Engine, Frozen and Refused. Without it, Diagnose is v0.3's and PodSnapshots is
	// ignored.
	Snapshots bool
	// PodSnapshots are the model's PodSnapshots (ListPodSnapshots of its policy; nil when the cluster
	// doesn't serve the kind). A pod is frozen while its vllm container has started, it isn't Ready, it
	// has no PodRestored=True, and the PodSnapshot whose origin-pod annotation names it is still saving
	// (SnapshotSaving). Started and not Ready alone isn't enough: a drained pod and an unhealthy one look
	// the same from the API (K38, amended 2026-12-20).
	PodSnapshots []unstructured.Unstructured
}

// Diagnosis is where a model's serving pods are and why (D-025). Diagnose (classify.go) computes it,
// purely, from a Serving and the time; deploy, status and the v0.2 operator all use it.
type Diagnosis struct {
	Stage   Stage  // node, image or loading; ready when Ready
	Ready   bool   // the newest pod template has its floor of Ready pods (P05 D16), or every replica (D-036)
	Failed  bool   // Reason is a failure
	Reason  Reason // "" when there is nothing to report
	Message string // Kubernetes' message for Reason, whitespace collapsed to one line
	Pod     string // the pod Reason is about, "" for none
	// Last is the crash-looping container's last termination (CrashLoopBackOff only).
	Last *Termination
	// EventAt and Zones come from the event Reason is about when a scale-up failed or was refused: its
	// lastTimestamp, and for a FailedScaleUp the zones its message names, in its order ("Node scale up
	// in zones us-central1-b, us-central1-a associated with this pod failed: ...", seen live in P05
	// T1). A NotTriggerScaleUp names no zone, so Zones is nil. Both are zero for every other reason,
	// TriggeredScaleUp included. The operator matches the autoscaler's log with them (V5,
	// docs/design/operator.md).
	EventAt time.Time
	Zones   []string
	// v0.4 (P06 D9, K5, K6, K38), only with Serving.Snapshots; zero otherwise:
	// Engine is set when Ready: restored when every Ready pod of the floor (every Ready pod of the newest
	// template without a floor) has PodRestored=True, cold otherwise.
	Engine Engine
	// Frozen are the newest template's live pods that are frozen (Serving.PodSnapshots), by name in the
	// API's order, whether they count toward the floor or not. Such a pod's stage is StageSnapshot.
	Frozen []string
	// Refused are the newest template's live pods whose restore GKE refused, in the API's order.
	Refused []RefusedRestore
}

// Engine is how a pod began: cold or restored (v0.4, P06 D9), as status.lastStart.engine has it.
type Engine string

const (
	EngineCold     Engine = "cold"
	EngineRestored Engine = "restored"
)

// RefusedRestore is a pod whose restore GKE refused (v0.4, P06 K6): its vllm container isn't running, and
// either the pod has GKE's warning that it falls back to a cold start (an event of type Warning with the
// reason GKEPodSnapshotting), or its last run ended with the reason StartError and Serving.PodSnapshots
// holds a ready one (SnapshotReady) of the pod's group (the label platform.SnapshotGroupLabel, the same on
// the pod and the PodSnapshot): there was something to restore. A StartError with nothing to restore is a
// start failure, as in v0.3 (under gVisor a real one ends StartError too; the T20 review's M2). Only for a
// pod with GKE's warning or something to restore (a refused pod, or one running between such starts, which
// D15's earlier catch also reads) is a CrashLoopBackOff, or that catch, with a StartError last no failure,
// as cli.md's "Failures" says. GKE also
// writes Normal events with the reason GKEPodSnapshotting ("Successfully checkpointed the pod…",
// "Successfully restored the pod…"), which say nothing of a refusal. A pod that came up after such starts
// (the restore race, T1) runs, so it isn't one.
type RefusedRestore struct {
	Pod string
	// Since is the time of the pod's first Failed event at or after its first Pulled event (an image
	// pull's failures come before it and don't count); of its first Failed event when it has no Pulled
	// one. An event's time is its firstTimestamp, or eventTime when that is empty. Zero without one.
	Since time.Time
	// WarnedAt is GKE's GKEPodSnapshotting Warning's time, the same way (the first, when there are
	// several); zero without one.
	WarnedAt time.Time
	// Message is the warning's message, or else the first Failed event's, with whitespace collapsed and
	// cut at MaxRefusedMessage characters: GKE's events quote the whole inline launcher (T1).
	Message string
}

// MaxRefusedMessage bounds RefusedRestore.Message.
const MaxRefusedMessage = 200

// GKE's names for a refused restore (T1's fixtures): the container's last termination reason, and the
// warning event's reason.
const (
	TerminationStartError = "StartError"
	EventPodSnapshotting  = "GKEPodSnapshotting"
)

// Termination is how a container's previous run ended.
type Termination struct {
	Reason   string // e.g. "Error", "OOMKilled"
	ExitCode int32
}

// FailedError is returned by WaitReady when the model can't start (Diagnosis.Failed). Log holds the
// last lines of the container's previous run for a crash loop; LogErr says why there are none.
type FailedError struct {
	Diagnosis Diagnosis
	Log       []string
	LogErr    error
}

func (e *FailedError) Error() string {
	return fmt.Sprintf("failed to start: %s: %s", e.Diagnosis.Reason, e.Diagnosis.Message)
}

// Errors the CLI maps to exit codes (docs/design/cli.md).
var (
	// ErrNotFound: no ModelService with that name in the podserve namespace.
	ErrNotFound = errors.New("model service not found")
	// ErrPlatformNotInitialised: the podserve/podserve-platform ConfigMap doesn't exist.
	ErrPlatformNotInitialised = errors.New("platform not initialised: ConfigMap podserve/podserve-platform not found; run podserve init")
)

// FetchError is returned when the fetch Job failed. Code is the "code" of the JSON error event the
// fetch job wrote to its termination log (platform.md), or "UNKNOWN" when there is none.
type FetchError struct{ Code string }

func (e *FetchError) Error() string { return "fetch job failed: " + e.Code }

// TimeoutError is returned when a wait runs out. Stage is the last stage reached; Reason and
// Message are the last waiting reason seen, if any.
type TimeoutError struct {
	Stage   Stage
	After   time.Duration
	Reason  Reason
	Message string
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("not ready after %s (stage: %s)", e.After, e.Stage)
}

// FetchOutcome says how the weights got (or already were) into GCS.
type FetchOutcome string

const (
	FetchReused FetchOutcome = "reused" // a completed fetch Job for the revision already existed
	FetchCached FetchOutcome = "cached" // the Job ran and found the GCS completion marker
	FetchCopied FetchOutcome = "copied" // the Job ran and copied the files
)

// BaseAdapters is what one LoRA base's two ConfigMaps say (v0.6, P08 T3; docs/design/platform.md "The two
// ConfigMaps"). Client.BaseAdapters reads them all in one list, by platform.ModelLabel. A ConfigMap whose data can't
// be read is there and empty; any other ConfigMap with the label is passed over.
type BaseAdapters struct {
	HasList   bool              // platform.AdaptersConfigMap(name) exists
	Held      map[string]string // its adapters: the URI of each served name; never nil
	HasRoutes bool              // platform.AdapterRoutesConfigMap(name) exists
	Routed    []string          // its adapters' served names, sorted
	BaseModel string            // its baseModel
}
