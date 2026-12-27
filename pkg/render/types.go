// Package render turns a ModelService, its chosen profile and the platform settings into the
// Kubernetes objects podserve applies. Pure functions: no cluster access, no UID lookups (D-021's
// owner reference arrives as an input from pkg/kube, via the CLI). Spine file (P01 T1): types only;
// the functions are in render.go and fetch.go (T6). The exact objects are pinned by
// testdata/render/*.golden.yaml, compared as parsed objects.
//
// v0.2 (P03 T10, D11, D19): the gateway's objects and the operator's install, per
// docs/design/platform.md "The gateway" and "The operator's install". T12 implements, in gateway.go,
// pinned by testdata/render/gateway/*.golden.yaml:
//
//	// ModelGateway renders one model's gateway children, each owned by owner and labelled with the
//	// managed-by and model labels, in this order: the InferencePool, the endpoint picker's
//	// Deployment and Service (named platform.EPPObjectName; its pods carry EndpointPickerLabel, never
//	// the model label), the pool's HealthCheckPolicy, its GCPBackendPolicy (timeoutSec
//	// platform.BackendTimeoutSecs) and the HTTPRoute matching the served model name. All are
//	// *unstructured.Unstructured with apiVersion and kind set.
//	func ModelGateway(in Input, owner Owner) ([]*unstructured.Unstructured, error)
//
//	// Install renders the install-wide objects `podserve init` applies after the ConfigMap, in this
//	// order, each labelled managed-by podserve:
//	//   the operator: ServiceAccount, Role (rules), RoleBinding, Deployment (operatorImage),
//	//     Service podserve-gateway-proxy, Service podserve-responder;
//	//   the endpoint pickers: ConfigMap podserve-epp (key plugins.yaml), ServiceAccount, Role,
//	//     RoleBinding;
//	//   the router: ConfigMap podserve-router (key config.yaml), ServiceAccount, Role, RoleBinding,
//	//     Deployment (two replicas, maxUnavailable 0, maxSurge 1, minReadySeconds
//	//     platform.RouterMinReady), Service, HealthCheckPolicy;
//	//   the Gateway, the GCPRoutingExtension, and the catch-all HTTPRoute.
//	// rules is operator.Rules (passed in, so render doesn't import the operator).
//	func Install(operatorImage string, rules []rbacv1.PolicyRule) ([]*unstructured.Unstructured, error)
//
// render.Serving is unchanged in v0.2.
//
// v0.6 (P08 T2, D-113 to D-116, D-121; docs/design/platform.md "A LoRA base's pod" and "The gateway"). Serving and
// ModelGateway take spec.lora from Input.Service and AdapterMaxBytes from Input.Profile.LoRA. T7 implements, in adapters.go,
// pinned by testdata/render/lora/*.golden.yaml:
//
//	// AdapterList is the list the pods hold as the launcher takes it, from the mounted ConfigMap and at /loras/sync:
//	// {"adapters":[{"name":...,"uri":...}]}, no spaces, sorted by name, never null. It doesn't change held.
//	func AdapterList(held []HeldAdapter) []byte
//
//	// AdapterConfigMaps renders a LoRA base's two ConfigMaps, owned by owner and labelled managed-by and with the
//	// model: platform.AdaptersConfigMap(name) with AdapterList(held), and platform.AdapterRoutesConfigMap(name) with the
//	// base's served name and routed, sorted, as a JSON list.
//	func AdapterConfigMaps(name, served string, held []HeldAdapter, routed []string, owner Owner) (list, routes *corev1.ConfigMap)
//
//	// AdapterConfigMapRefs names the two, the routes first, so a base that loses spec.lora stops routing first.
//	func AdapterConfigMapRefs(name string) []*unstructured.Unstructured
package render

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/profile"
)

// Input is everything one ModelService renders from.
type Input struct {
	// Service is the ModelService, defaulted and validated (its Name is the object name).
	Service *v1alpha1.ModelService
	// Repo is ORG/MODEL; Revision the resolved commit SHA.
	Repo     string
	Revision string
	Profile  profile.Result
	Platform platform.Platform
	// FetchScratchBytes sizes the fetch Job's volume (hf.FetchScratchBytes): from v0.4 the two
	// largest files' sum (P06 D12).
	FetchScratchBytes int64
	// FetchExtraFiles are the files the fetch Job copies from subfolders (hf.FetchExtraFiles, v0.5): the
	// Pooling module's settings, or none.
	FetchExtraFiles []string
	// Version is the CLI's version (`podserve version`). The fetch Job passes it as
	// PODSERVE_VERSION, which the completion marker records (P03 T1, validation finding F3).
	Version string
	// Launcher is the script that wraps vLLM in every model pod (v0.4, P06 D10, D15, D16): the
	// operator and the CLI pass launcher.Files(); render's goldens pass a fixture.
	Launcher Launcher
}

// Launcher is the launcher as render takes it (docs/design/platform.md "The launcher").
type Launcher struct {
	// Source is the Python source, passed inline as `python3 -c SOURCE`.
	Source string
	// AheadDirs is the read-ahead's folder list as the launcher's --read-ahead takes it: base64 of the
	// gzipped list. Render passes it only while the platform's read-ahead lever is on.
	AheadDirs string
}

// HeldAdapter is one adapter a base's pods hold (v0.6): its served name, and platform.ModelURI of its repo and commit.
type HeldAdapter struct {
	Name string `json:"name"`
	URI  string `json:"uri"`
}

// Fetch Job sizing (docs/design/platform.md): the volume holds the two largest files from v0.4.
const (
	FetchVolumeMarginBytes = 2 << 30  // + 2 GiB on top of the largest file
	FetchVolumeMinBytes    = 10 << 30 // never below 10 GiB
)

// Owner is the owner reference the serving objects carry: the applied ModelService record.
type Owner = metav1.OwnerReference
