// Package platform holds the cluster-wide settings every podserve command reads, and the fixed
// names and layouts that tie Terraform, the CLI, the fetch job and the serving pods together.
// docs/design/platform.md is the contract; this file is its code. Spine file (P01 T1).
package platform

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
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

	// v0.4's keys (P06 D10, D11, D15, D16), from Terraform's outputs of the same meaning; all optional
	// when reading, since a v0.3 ConfigMap has none. docs/design/platform.md "The levers".
	KeyCacheBucket         = "cacheBucket"         // the compile cache's bucket
	KeyCompileCache        = "compileCache"        // "true" or "false"
	KeyStreamerConcurrency = "streamerConcurrency" // the Run:ai streamer's concurrency; absent or "0": vLLM's default
	KeyCUDAGraphSizes      = "cudaGraphSizes"      // CUDA graph capture sizes, ascending, space-separated; absent: vLLM's default
	KeyReadAhead           = "readAhead"           // "true" or "false"
	KeyOperatorZone        = "operatorZone"        // the zone the operator's pod prefers; absent: none
	KeySnapshotBucket      = "snapshotBucket"      // the Pod snapshots' bucket (P06 D2); absent: none
	KeyPodSnapshots        = "podSnapshots"        // spec.snapshots' default, "true" or "false" (P06 D8, K34)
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
	// ResponderCatchAll and ResponderPool are ResponderHeader's values (v0.4, P06 D16): the responder
	// answers on its own port 8081 for the catch-all route with "true", and on the pool's port 8000, for
	// a model whose pool the operator stands in for, with "pool". The probe tells the two apart.
	ResponderCatchAll = "true"
	ResponderPool     = "pool"
	// ProbeHeader, with any value, marks the operator's own probes through the gateway (v0.3, P05 D6).
	// The responder neither counts such a request nor wakes a model for it. The gateway passes it on.
	ProbeHeader = "X-Podserve-Probe"
	// MetricsPort is where the operator serves its own metrics, at MetricsPath (v0.3, P05 D10). No
	// Service and no route point at it; only the operator's PodMonitoring does.
	MetricsPort = 8082
	MetricsPath = "/metrics"
	// The operator's metrics (docs/design/operator.md "The metrics page"). MetricStartStageSeconds is a
	// gauge with the labels model, kind and stage; the others are counters, MetricWakes, MetricSleeps and
	// MetricPoolSilent (v0.4) with the label model, MetricAnswers with model and code. dashboards/ query
	// them by these names.
	MetricStartStageSeconds = "podserve_start_stage_seconds"
	MetricWakes             = "podserve_wakes_total"
	MetricSleeps            = "podserve_sleeps_total"
	MetricPoolSilent        = "podserve_pool_silent_total"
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

// v0.4's names (P06; docs/design/platform.md "The launcher", "The label pool", "The warm node",
// "The compile cache").
const (
	// PoolLabelPrefix and PoolLabelValue make a model's pool label, PoolLabel(NAME): "true". The model's
	// pod template always carries it, and the operator's own pod carries it while the model has no Ready
	// pod of its newest template (D16). The pool selects it.
	PoolLabelPrefix = "pool.podserve.dev/"
	PoolLabelValue  = "true"
	// CacheKeyLabel is on a model's pod template: its cache key (CacheKey), as status.cacheKey has it.
	CacheKeyLabel = "podserve.dev/cache-key"
	// LauncherPort is where a model pod's launcher answers (/, /started, /report, /drain, /undrain). It
	// is RespondPort's number, so the pool's health check on one fixed port reaches a model pod's
	// launcher or the operator's responder alike (D16).
	LauncherPort = RespondPort
	// CacheVolume is the model pod's emptyDir at CacheMountPath, CacheVolumeSize at most; vLLM's cache
	// root, CacheRoot, is in it (VLLM_CACHE_ROOT).
	CacheVolume     = "cache"
	CacheMountPath  = "/cache"
	CacheRoot       = "/cache/vllm"
	CacheVolumeSize = "4Gi"
	// RuntimeRunc is the cache key's runtime for a pod with no runtime class; RuntimeGVisor is GKE
	// Sandbox's runtime class, which a pod with Pod snapshots on runs under (P06 D8), and its key's.
	RuntimeRunc   = "runc"
	RuntimeGVisor = "gvisor"
	// SnapshotGroupLabel is on the pod template of a model with Pod snapshots on: SnapshotGroup(NAME,
	// KEY). The model's PodSnapshotPolicy groups its snapshots by it and keeps one per group, and GKE
	// copies it onto each PodSnapshot (K38).
	SnapshotGroupLabel = "podserve.dev/snapshot-group"
	// SnapshotStorageConfig is the cluster-scoped PodSnapshotStorageConfig `podserve init` applies for
	// the snapshot bucket, and the one every model's PodSnapshotPolicy names (K35).
	SnapshotStorageConfig = "podserve"
	// PodSnapshotAPIVersion is GKE's Pod snapshot API; its kinds are PodSnapshot (one saved pod, made by
	// GKE), PodSnapshotPolicy (one per model, rendered) and PodSnapshotStorageConfig (one per cluster).
	PodSnapshotAPIVersion        = "podsnapshot.gke.io/v1"
	PodSnapshotKind              = "PodSnapshot"
	PodSnapshotPolicyKind        = "PodSnapshotPolicy"
	PodSnapshotStorageConfigKind = "PodSnapshotStorageConfig"
	// CapacityBufferAPIVersion and CapacityBufferKind are the warm node's buffer (D6); its strategy is
	// CapacityBufferActive. GKE serves the kind from 1.37.1-gke.3020000.
	CapacityBufferAPIVersion = "autoscaling.x-k8s.io/v1beta1"
	CapacityBufferKind       = "CapacityBuffer"
	CapacityBufferActive     = "buffer.x-k8s.io/active-capacity"
)

// v0.6's names for LoRA (P08; docs/design/platform.md "The gateway", "A LoRA base's pod").
const (
	// BaseModelHeader is set by the router to the base's served name, for a request whose model is one of the
	// base's adapters or the base itself.
	BaseModelHeader = "X-Gateway-Base-Model-Name"
	// EPPLoRAConfigName is the ConfigMap of a LoRA base's picker, EPPLoRAConfigYAML under EPPConfigKey (D-121).
	EPPLoRAConfigName = "podserve-epp-lora"
	// RouterManagedLabel, "true", marks the ConfigMaps the router reads its adapters from, with the keys
	// RoutesBaseModelKey and RoutesAdaptersKey.
	RouterManagedLabel = "inference.llm-d.ai/ipp-managed"
	RoutesBaseModelKey = "baseModel"
	RoutesAdaptersKey  = "adapters"
	// AdaptersKey is the list's key in the ConfigMap AdaptersConfigMap, mounted as AdaptersVolume at AdaptersDir.
	AdaptersKey    = "adapters.json"
	AdaptersVolume = "adapters"
	AdaptersDir    = "/etc/podserve/adapters"
	// GuardDir is where the launcher writes the guard's module, on PYTHONPATH; GuardMiddleware is vLLM's --middleware (D-115).
	GuardDir        = "/cache/guard"
	GuardMiddleware = "podserve_guard.Guard"
	// LoRAUpdatingEnv has vLLM serve the endpoints that load and unload an adapter.
	LoRAUpdatingEnv = "VLLM_ALLOW_RUNTIME_LORA_UPDATING"
	// LorasSyncPath is the launcher's: the operator posts the list of the adapters a pod is to hold.
	LorasSyncPath = "/loras/sync"
)

// BlockedPaths are vLLM's endpoints that change its adapters, as path prefixes: the catch-all route sends them to the
// responder, which answers 404 before it looks up any model (D-115).
var BlockedPaths = []string{"/v1/load_lora_adapter", "/v1/unload_lora_adapter", "/adapters"}

// AdaptersConfigMap is the ConfigMap of the adapters a base's pods hold: NAME-adapters, which the launcher reads.
func AdaptersConfigMap(model string) string { return model + "-adapters" }

// AdapterRoutesConfigMap is the ConfigMap of the adapters routed to a base: NAME-adapter-routes, which the router reads.
func AdapterRoutesConfigMap(model string) string { return model + "-adapter-routes" }

// PoolLabel is the label key model's InferencePool selects: pool.podserve.dev/NAME (D16).
func PoolLabel(model string) string { return PoolLabelPrefix + model }

// BufferName is the warm node's CapacityBuffer for model: NAME, as the model's other children.
func BufferName(model string) string { return model }

// SnapshotGroup is the snapshot group of a model's pods with Pod snapshots on: NAME.KEY, at most 62
// characters (a name has at most 40, a key 21), so a label value. One model's snapshots of one engine
// configuration share it, whatever GKE groups across policies.
func SnapshotGroup(model, key string) string { return model + "." + key }

// ModelCacheName is the ModelCache of one revision: cache-HASH, with FetchHash's hash, so a revision's
// ModelCache and its fetch Job share the hash.
func ModelCacheName(repo, sha string) string { return "cache-" + FetchHash(repo, sha) }

// CacheObjectName is the compile cache archive's object in the cache bucket: compile/KEY.tar.
func CacheObjectName(key string) string { return "compile/" + key + ".tar" }

// CacheKeyInputs are what makes a compile cache or a Pod snapshot wrong for another pod (K9).
type CacheKeyInputs struct {
	// VLLMImageDigest is the serving image's digest, "sha256:...".
	VLLMImageDigest string
	// GPUType is the profile's GPU, e.g. nvidia-l4.
	GPUType string
	// RuntimeClass is RuntimeRunc, or the pod's runtime class (RuntimeGVisor with Pod snapshots on).
	RuntimeClass string
	// Repo and Revision are the model's ORG/MODEL and commit SHA.
	Repo     string
	Revision string
	// Args are the rendered vLLM arguments that change what is compiled, in order: render.CacheKey
	// passes every argument after the model's URI except --served-model-name, --port and
	// --shutdown-timeout, spec.engine.extraArgs included.
	Args []string
}

// CacheKey is the key of an engine configuration: "k" and the first 20 hex characters of the SHA-256
// of the text "podserve-cache-key v1\n", then one line each, each ending in "\n": "image=DIGEST",
// "gpu=TYPE", "runtime=CLASS", "model=REPO@REVISION", and "arg=ARG" for each argument in order. It
// starts with a letter and has 21 characters, so it is a valid label value and object name part.
func CacheKey(in CacheKeyInputs) string {
	var b strings.Builder
	b.WriteString("podserve-cache-key v1\n")
	fmt.Fprintf(&b, "image=%s\ngpu=%s\nruntime=%s\nmodel=%s@%s\n", in.VLLMImageDigest, in.GPUType, in.RuntimeClass, in.Repo, in.Revision)
	for _, a := range in.Args {
		b.WriteString("arg=" + a + "\n")
	}
	sum := sha256.Sum256([]byte(b.String()))
	return "k" + hex.EncodeToString(sum[:])[:20]
}

// ImageDigest is the digest part of an image reference by digest, "sha256:..." after the "@"; "" for a
// reference without one.
func ImageDigest(ref string) string {
	_, digest, ok := strings.Cut(ref, "@")
	if !ok {
		return ""
	}
	return digest
}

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
	// CacheBucket is the compile cache's bucket (v0.4, P06 D10); "" in a v0.3 ConfigMap.
	CacheBucket string
	// Levers are v0.4's loading levers (P06 D11). A v0.3 ConfigMap has none: every lever is off.
	Levers Levers
	// OperatorZone is the zone the operator's pod prefers (v0.4, P06 D16); "" for no preference.
	OperatorZone string
	// SnapshotBucket is the Pod snapshots' bucket (v0.4, P06 D2); "" in a v0.3 ConfigMap. `init` applies
	// the PodSnapshotStorageConfig for it; the operator only checks that there is one (K35).
	SnapshotBucket string
}

// Levers are the platform's settings for v0.4's loading levers (P06 D11, D15): Terraform variables that
// reach the operator through the platform ConfigMap (docs/design/platform.md "The levers"). The zero
// value is every lever off: v0.3's vLLM arguments, no compile cache and no read-ahead.
type Levers struct {
	// CompileCache keeps vLLM's compile cache per cache key in CacheBucket (D4, D10).
	CompileCache bool
	// StreamerConcurrency is the Run:ai streamer's concurrency; 0 leaves vLLM's default.
	StreamerConcurrency int
	// CUDAGraphSizes are vLLM's CUDA graph capture sizes, ascending; nil leaves vLLM's default.
	CUDAGraphSizes []int
	// ReadAhead has the launcher read the image's small files before vLLM starts (D15).
	ReadAhead bool
	// PodSnapshots is spec.snapshots' default: whether a model that doesn't say starts from a Pod
	// snapshot of its own first start (D8; off by K34). It applies only to a model on one GPU.
	PodSnapshots bool
}

// FromData parses the ConfigMap's data. Every key is required except operatorImage and v0.4's keys
// (cacheBucket, snapshotBucket, the levers, operatorZone): a missing lever is off. A lever's value that
// doesn't parse, compileCache true without a cacheBucket, or podSnapshots true without a snapshotBucket,
// is a *DataError that names the key.
func FromData(data map[string]string) (Platform, error) {
	p := Platform{
		Project:       data[KeyProject],
		Region:        data[KeyRegion],
		Bucket:        data[KeyBucket],
		VLLMImage:     data[KeyVLLMImage],
		FetchImage:    data[KeyFetchImage],
		HFTokenSecret: data[KeyHFSecret],
		OperatorImage: data[KeyOperatorImage],
		CacheBucket:   data[KeyCacheBucket],
		OperatorZone:  data[KeyOperatorZone],
		// v0.4's snapshot bucket (K35)
		SnapshotBucket: data[KeySnapshotBucket],
	}
	for _, k := range []string{KeyProject, KeyRegion, KeyBucket, KeyVLLMImage, KeyFetchImage, KeyHFSecret} {
		if data[k] == "" {
			return Platform{}, fmt.Errorf("ConfigMap %s/%s is missing %q; re-run `podserve init`", Namespace, ConfigMapName, k)
		}
	}
	bad := func(key, want string) error { return &DataError{Key: key, Value: data[key], Want: want} }
	var err error
	if p.Levers.CompileCache, err = parseBool(data[KeyCompileCache]); err != nil {
		return Platform{}, bad(KeyCompileCache, "true or false")
	}
	if p.Levers.ReadAhead, err = parseBool(data[KeyReadAhead]); err != nil {
		return Platform{}, bad(KeyReadAhead, "true or false")
	}
	if p.Levers.PodSnapshots, err = parseBool(data[KeyPodSnapshots]); err != nil {
		return Platform{}, bad(KeyPodSnapshots, "true or false")
	}
	if v := data[KeyStreamerConcurrency]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 256 {
			return Platform{}, bad(KeyStreamerConcurrency, "a whole number from 0 to 256")
		}
		p.Levers.StreamerConcurrency = n
	}
	if v := strings.TrimSpace(data[KeyCUDAGraphSizes]); v != "" {
		for _, f := range strings.Fields(v) {
			n, err := strconv.Atoi(f)
			if err != nil || n < 1 || (len(p.Levers.CUDAGraphSizes) > 0 && n <= p.Levers.CUDAGraphSizes[len(p.Levers.CUDAGraphSizes)-1]) {
				return Platform{}, bad(KeyCUDAGraphSizes, "ascending whole numbers above 0, separated by spaces")
			}
			p.Levers.CUDAGraphSizes = append(p.Levers.CUDAGraphSizes, n)
		}
	}
	if p.Levers.CompileCache && p.CacheBucket == "" {
		return Platform{}, &DataError{Key: KeyCacheBucket, Value: "", Want: "a bucket name while compileCache is true"}
	}
	if p.Levers.PodSnapshots && p.SnapshotBucket == "" {
		return Platform{}, &DataError{Key: KeySnapshotBucket, Value: "", Want: "a bucket name while podSnapshots is true"}
	}
	return p, nil
}

// DataError is a ConfigMap value that doesn't parse (v0.4's levers). Its message is the ConfigMap's;
// `podserve init`, which writes the value from a Terraform output, prints Key, Value and Want itself
// (docs/design/cli.md, init).
type DataError struct {
	Key, Value, Want string
}

func (e *DataError) Error() string {
	return fmt.Sprintf("ConfigMap %s/%s: %s is %q, want %s; re-run `podserve init`", Namespace, ConfigMapName, e.Key, e.Value, e.Want)
}

// parseBool reads a lever's switch: "true" or "false", and "" (absent) as false.
func parseBool(v string) (bool, error) {
	switch v {
	case "true":
		return true, nil
	case "false", "":
		return false, nil
	}
	return false, fmt.Errorf("not a bool")
}

// Data is the inverse of FromData. operatorImage, cacheBucket, snapshotBucket and operatorZone are left
// out when empty, and each lever when it is off, so a Platform with no v0.4 settings gives v0.3's keys.
func (p Platform) Data() map[string]string {
	d := map[string]string{
		KeyProject: p.Project, KeyRegion: p.Region, KeyBucket: p.Bucket,
		KeyVLLMImage: p.VLLMImage, KeyFetchImage: p.FetchImage, KeyHFSecret: p.HFTokenSecret,
	}
	if p.OperatorImage != "" {
		d[KeyOperatorImage] = p.OperatorImage
	}
	if p.CacheBucket != "" {
		d[KeyCacheBucket] = p.CacheBucket
	}
	if p.OperatorZone != "" {
		d[KeyOperatorZone] = p.OperatorZone
	}
	if p.SnapshotBucket != "" {
		d[KeySnapshotBucket] = p.SnapshotBucket
	}
	if p.Levers.PodSnapshots {
		d[KeyPodSnapshots] = "true"
	}
	if p.Levers.CompileCache {
		d[KeyCompileCache] = "true"
	}
	if p.Levers.ReadAhead {
		d[KeyReadAhead] = "true"
	}
	if p.Levers.StreamerConcurrency != 0 {
		d[KeyStreamerConcurrency] = strconv.Itoa(p.Levers.StreamerConcurrency)
	}
	if len(p.Levers.CUDAGraphSizes) > 0 {
		d[KeyCUDAGraphSizes] = GraphSizesString(p.Levers.CUDAGraphSizes)
	}
	return d
}

// GraphSizesString is sizes as the ConfigMap and Terraform's output hold them: "1 2 4 8".
func GraphSizesString(sizes []int) string {
	f := make([]string, len(sizes))
	for i, n := range sizes {
		f[i] = strconv.Itoa(n)
	}
	return strings.Join(f, " ")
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

// The readiness request by kind (v0.5, P07 D2; docs/design/platform.md "The readiness request"): the
// launcher sends it to its own engine before the pod is Ready, and the operator through the gateway before
// the model is. LauncherKind is the launcher's flag for a kind that isn't asked for a completion.
const (
	KindEmbed  = "embed"
	KindRerank = "rerank"
	// MediaDomains is a vision model's --allowed-media-domains: one value no URL's host can equal, so vLLM
	// fetches no image itself, and says why (P07 D7, K3). An empty list would allow every host.
	MediaDomains = "none (send the image inside the request)"
	// MediaRedirectsEnv, "0" in a vision model's pod, stops vLLM following an image URL's redirects.
	MediaRedirectsEnv = "VLLM_MEDIA_URL_ALLOW_REDIRECTS"
)

// KeepAliveEnv is how long vLLM keeps an idle connection open, in seconds. The load balancer reuses its
// connections to a pod for 600 s, a fixed time, so the pod must keep them for longer. With vLLM's own 5 s, a
// connection could be closed under a request that had just been sent on it: a 503 (P07 T16).
const (
	KeepAliveEnv  = "VLLM_HTTP_TIMEOUT_KEEP_ALIVE"
	KeepAliveSecs = "620"
)

// ReadyRequest is the path and JSON body of the smallest real request a model of kind answers: a one-token
// completion for text and vision, and for "", one embedding for KindEmbed, one score for KindRerank.
func ReadyRequest(kind, served string) (path string, body []byte) {
	var v any
	switch kind {
	case KindEmbed:
		path = "/v1/embeddings"
		v = struct {
			Model string `json:"model"`
			Input string `json:"input"`
		}{served, "ping"}
	case KindRerank:
		path = "/v1/rerank"
		v = struct {
			Model     string   `json:"model"`
			Query     string   `json:"query"`
			Documents []string `json:"documents"`
		}{served, "ping", []string{"ping"}}
	default:
		path = "/v1/completions"
		v = struct {
			Model     string `json:"model"`
			Prompt    string `json:"prompt"`
			MaxTokens int    `json:"max_tokens"`
		}{served, "ping", 1}
	}
	body, err := json.Marshal(v)
	if err != nil {
		panic("platform: ready request: " + err.Error()) // strings and an int: cannot fail
	}
	return path, body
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
	// EPPLoRAConfigYAML is the config of a LoRA base's picker, the ConfigMap podserve-epp-lora's (v0.6, P08 D-121):
	// EPPConfigYAML and the LoRA-affinity scorer.
	EPPLoRAConfigYAML = `apiVersion: llm-d.ai/v1
kind: EndpointPickerConfig
plugins:
- type: queue-scorer
- type: kv-cache-utilization-scorer
- type: prefix-cache-scorer
- type: lora-affinity-scorer
- type: metrics-data-source
  parameters: {scheme: http, path: /metrics, insecureSkipVerify: true}
- type: core-metrics-extractor
schedulingProfiles:
- name: default
  plugins:
  - {pluginRef: queue-scorer, weight: 2}
  - {pluginRef: kv-cache-utilization-scorer, weight: 2}
  - {pluginRef: prefix-cache-scorer, weight: 3}
  - {pluginRef: lora-affinity-scorer, weight: 4}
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
