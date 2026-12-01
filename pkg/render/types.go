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
	// LargestFetchFileBytes sizes the fetch Job's volume (hf.LargestFetchFile).
	LargestFetchFileBytes int64
	// Version is the CLI's version (`podserve version`). The fetch Job passes it as
	// PODSERVE_VERSION, which the completion marker records (P03 T1, validation finding F3).
	Version string
}

// Fetch Job sizing (docs/design/platform.md): the volume holds one file at a time.
const (
	FetchVolumeMarginBytes = 2 << 30  // + 2 GiB on top of the largest file
	FetchVolumeMinBytes    = 10 << 30 // never below 10 GiB
)

// Owner is the owner reference the serving objects carry: the applied ModelService record.
type Owner = metav1.OwnerReference
