// Package platform holds the cluster-wide settings every podserve command reads, and the fixed
// names and layouts that tie Terraform, the CLI, the fetch job and the serving pods together.
// docs/design/platform.md is the contract; this file is its code. Spine file (P01 T1).
package platform

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// Fixed names (D-024). Terraform's Workload Identity grants name these, so they are constants.
const (
	Namespace        = "podserve"
	ConfigMapName    = "podserve-platform"
	FetchSA          = "podserve-fetch" // writes the model bucket, reads the HF-token secret
	ModelSA          = "podserve-model" // reads the model bucket
	FieldManager     = "podserve"       // server-side apply field manager
	MarkerName       = "_PODSERVE_COMPLETE"
	ServingPort      = 8000
	FetchTTLSeconds  = 3600 // a finished fetch Job is deleted an hour later (D-021)
	ManagedByLabel   = "app.kubernetes.io/managed-by"
	ManagedByValue   = "podserve"
	ModelLabel       = "podserve.dev/model"    // the ModelService name
	RevisionLabel    = "podserve.dev/revision" // the commit SHA
	ComponentLabel   = "app.kubernetes.io/component"
	FetchHashLabel   = "podserve.dev/fetch" // the fetch Job's hash, on the Job and its pod
	StorageClassName = "standard-rwo"       // for the fetch Job's generic ephemeral volume
)

// The pinned serving image (D-003): vllm/vllm-openai:v0.32.0, by its multi-arch index digest. It
// needs NVIDIA driver 580+ (CUDA 13.0, compatibility mode off); T0 ran it on GKE's "latest" driver.
const (
	VLLMVersion     = "v0.32.0"
	VLLMImageName   = "vllm/vllm-openai"
	VLLMImageDigest = "sha256:befccf0e7e4089aa23926bb6f887a85c0d46c2a99e6de5c5ffdf5cb7957c5b34"
)

// VLLMImageRef is the serving image pulled through the Artifact Registry Docker Hub mirror, e.g.
// us-central1-docker.pkg.dev/PROJECT/podserve-dockerhub/vllm/vllm-openai@sha256:befccf0e....
func VLLMImageRef(dockerhubMirror string) string {
	return strings.TrimSuffix(dockerhubMirror, "/") + "/" + VLLMImageName + "@" + VLLMImageDigest
}

// ConfigMap keys of podserve/podserve-platform.
const (
	KeyProject    = "project"
	KeyRegion     = "region"
	KeyBucket     = "bucket"
	KeyVLLMImage  = "vllmImage"  // by digest, through the Artifact Registry mirror
	KeyFetchImage = "fetchImage" // by digest, built by `podserve init` (D-023)
	KeyHFSecret   = "hfTokenSecret"
	// KeyOperatorImage is the operator image by digest, built by `podserve init` (v0.2, D10). It is
	// optional when reading: a v0.1 ConfigMap has none.
	KeyOperatorImage = "operatorImage"
)

// The gateway and the operator (v0.2, D10, D11, D12, D19; docs/design/platform.md).
const (
	GatewayName        = "podserve-gateway" // the internal Gateway, class gke-l7-rilb, HTTP on 80
	GatewayClass       = "gke-l7-rilb"
	GatewayPort        = 80
	CatchAllRouteName  = "podserve-catch-all" // HTTPRoute: PathPrefix / to the responder
	RouterName         = "podserve-router"    // the body-based router's ServiceAccount, Role, Deployment, Service, ConfigMap, extension, policy
	RouterReplicas     = 2
	RouterMinReady     = 180 // seconds: long enough for the load balancer's proxies to pick up a new pod (T9)
	RouterPort         = 9004
	RouterHealthPort   = 9005
	EPPName            = "podserve-epp" // the endpoint pickers' shared ServiceAccount, Role, RoleBinding and ConfigMap
	EPPPort            = 9002           // ext_proc
	EPPHealthPort      = 9003
	EPPMetricsPort     = 9090
	OperatorName       = "podserve-operator"      // ServiceAccount, Role, RoleBinding, Deployment
	GatewayProxyName   = "podserve-gateway-proxy" // Service to the operator's TCP forwarder
	ResponderName      = "podserve-responder"     // Service to the operator's HTTP responder
	ForwardPort        = 8080
	RespondPort        = 8081
	BackendTimeoutSecs = 300 // GCPBackendPolicy per pool: T9's streams stopped at 31 s without it

	// EndpointPickerLabel marks a picker's pods with its model's name; never the model label (D11).
	EndpointPickerLabel = "podserve.dev/endpoint-picker-for"
	// ModelHeader is set by the body-based router from the request's model.
	ModelHeader = "X-Gateway-Model-Name"
	// ResponderHeader marks every answer of the operator's responder (D19), so the readiness probe
	// can tell them from the model's (D11).
	ResponderHeader = "X-Podserve-Responder"
	// ProbeHeader, with any value, marks the operator's own probes through the gateway (v0.3, P05 D6).
	// The responder neither counts such a request nor wakes a model for it. The gateway passes it on.
	ProbeHeader = "X-Podserve-Probe"
	// MetricsPort is where the operator serves its own metrics, at MetricsPath (v0.3, P05 D10). No
	// Service and no route point at it; only the operator's PodMonitoring does.
	MetricsPort = 8082
	MetricsPath = "/metrics"
	// The operator's metrics (docs/design/operator.md "The metrics page"). MetricStartStageSeconds is a
	// gauge with the labels model, kind and stage; the others are counters, MetricWakes and MetricSleeps
	// with the label model, MetricAnswers with model and code. dashboards/ query them by these names.
	MetricStartStageSeconds = "podserve_start_stage_seconds"
	MetricWakes             = "podserve_wakes_total"
	MetricSleeps            = "podserve_sleeps_total"
	MetricAnswers           = "podserve_responder_answers_total"
	// A model with spec.autoscaling loses pods while it serves, so a pod that is told to stop first
	// finishes the requests it is answering (v0.3, P05 D3; docs/design/platform.md "Finishing
	// requests"): for DrainSeconds, in a termination grace period of DrainGraceSeconds. GKE allows a
	// spot pod 25 seconds of grace at most, which leaves it SpotDrainSeconds.
	DrainSeconds      = 120
	DrainGraceSeconds = 130
	SpotDrainSeconds  = 20
	// ProxyOnlyRange is the proxy-only subnet's range; it overlaps none of the platform's.
	ProxyOnlyRange = "10.11.0.0/23"
)

// The endpoint picker and the router: llm-d v1.0.0, pinned by digest (owner, P03 T9 checkpoint).
const (
	EPPImage    = "ghcr.io/llm-d/llm-d-router-endpoint-picker@sha256:024188e998f516879f68532016ca24fabca00afbdcc2af9a61b17634e197df2c"      // v1.0.0
	RouterImage = "ghcr.io/llm-d/llm-d-inference-payload-processor@sha256:96e88e235f5388020c934f52e8385cce3f085fb0903a7ae8ce8c94b748273a88" // v1.0.0
)

// EPPObjectName is the per-model endpoint picker's Deployment and Service: NAME-epp.
func EPPObjectName(model string) string { return model + "-epp" }

// Platform is the parsed podserve/podserve-platform ConfigMap.
type Platform struct {
	Project    string
	Region     string
	Bucket     string
	VLLMImage  string
	FetchImage string
	// HFTokenSecret is the Secret Manager secret's resource name, projects/P/secrets/S (no version).
	HFTokenSecret string
	// OperatorImage is the operator image by digest (v0.2); "" in a v0.1 ConfigMap.
	OperatorImage string
}

// FromData parses the ConfigMap's data. Every key is required except operatorImage.
func FromData(data map[string]string) (Platform, error) {
	p := Platform{
		Project:       data[KeyProject],
		Region:        data[KeyRegion],
		Bucket:        data[KeyBucket],
		VLLMImage:     data[KeyVLLMImage],
		FetchImage:    data[KeyFetchImage],
		HFTokenSecret: data[KeyHFSecret],
		OperatorImage: data[KeyOperatorImage],
	}
	for k, v := range map[string]string{KeyProject: p.Project, KeyRegion: p.Region, KeyBucket: p.Bucket,
		KeyVLLMImage: p.VLLMImage, KeyFetchImage: p.FetchImage, KeyHFSecret: p.HFTokenSecret} {
		if v == "" {
			return Platform{}, fmt.Errorf("ConfigMap %s/%s is missing %q; re-run `podserve init`", Namespace, ConfigMapName, k)
		}
	}
	return p, nil
}

// Data is the inverse of FromData. operatorImage is left out when empty.
func (p Platform) Data() map[string]string {
	d := map[string]string{
		KeyProject: p.Project, KeyRegion: p.Region, KeyBucket: p.Bucket,
		KeyVLLMImage: p.VLLMImage, KeyFetchImage: p.FetchImage, KeyHFSecret: p.HFTokenSecret,
	}
	if p.OperatorImage != "" {
		d[KeyOperatorImage] = p.OperatorImage
	}
	return d
}

// ModelPrefix is the GCS object prefix for one revision, with no bucket and no trailing slash:
// models/hf/ORG/MODEL/SHA.
func ModelPrefix(repo, sha string) string {
	return "models/hf/" + repo + "/" + sha
}

// ModelURI is gs://BUCKET/models/hf/ORG/MODEL/SHA/ (trailing slash): vLLM's model argument.
func ModelURI(bucket, repo, sha string) string {
	return "gs://" + bucket + "/" + ModelPrefix(repo, sha) + "/"
}

// FetchHash is the first 12 hex characters of sha256("ORG/MODEL@SHA"). Hashing the repo as well as
// the SHA keeps two repos that share git history (HF duplicates) apart.
func FetchHash(repo, sha string) string {
	sum := sha256.Sum256([]byte(repo + "@" + sha))
	return hex.EncodeToString(sum[:])[:12]
}

// FetchJobName is podserve-fetch-HASH.
func FetchJobName(repo, sha string) string {
	return "podserve-fetch-" + FetchHash(repo, sha)
}

// RepoFromSource turns hf://ORG/MODEL into ORG/MODEL.
func RepoFromSource(source string) (string, error) {
	repo, ok := strings.CutPrefix(source, "hf://")
	if !ok || strings.Count(repo, "/") != 1 || strings.HasPrefix(repo, "/") || strings.HasSuffix(repo, "/") {
		return "", fmt.Errorf("model source %q: want hf://ORG/MODEL", source)
	}
	return repo, nil
}

// FetchFileAllowed is the fetch job's file filter (platform.md): what is copied from a revision.
// Weights are safetensors only (D-015); configs, tokenizers and chat templates come along.
func FetchFileAllowed(name string) bool {
	if strings.Contains(name, "/") { // top-level files only; subfolders (e.g. original/) are not served
		return false
	}
	for _, suffix := range []string{".safetensors", ".json", ".txt", ".model", ".jinja", ".tiktoken"} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

// EPPConfigYAML is the endpoint pickers' shared config, the ConfigMap podserve-epp's key
// EPPConfigKey (docs/design/platform.md; llm-d v1.0.0's default plugins, as T9 ran them).
const (
	EPPConfigKey  = "plugins.yaml"
	EPPConfigYAML = `apiVersion: llm-d.ai/v1
kind: EndpointPickerConfig
plugins:
- type: queue-scorer
- type: kv-cache-utilization-scorer
- type: prefix-cache-scorer
- type: metrics-data-source
  parameters: {scheme: http, path: /metrics, insecureSkipVerify: true}
- type: core-metrics-extractor
schedulingProfiles:
- name: default
  plugins:
  - {pluginRef: queue-scorer, weight: 2}
  - {pluginRef: kv-cache-utilization-scorer, weight: 2}
  - {pluginRef: prefix-cache-scorer, weight: 3}
`
	// RouterConfigKey and RouterConfigYAML are the router's config, the ConfigMap podserve-router.
	RouterConfigKey  = "config.yaml"
	RouterConfigYAML = `apiVersion: llm-d.ai/v1alpha1
kind: PayloadProcessorConfig
plugins:
- type: body-field-to-header
  parameters: {fieldName: model, headerName: X-Gateway-Model-Name}
- type: base-model-to-header
profiles:
- name: default
  plugins:
    request:
    - pluginRef: body-field-to-header
    - pluginRef: base-model-to-header
`
)
