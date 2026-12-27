package render

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/profile"
)

// Names podserve owns that platform leaves to the renderer: the serving component value, the
// GPU toleration's key, and GKE's node-selector keys. The fetch Job's own are in fetch.go.
const (
	serverComponent         = "server"
	gpuTaintKey             = "nvidia.com/gpu"
	nodeSelectorAccelerator = "cloud.google.com/gke-accelerator"
	nodeSelectorGPUCount    = "cloud.google.com/gke-accelerator-count"
	nodeSelectorGPUDriver   = "cloud.google.com/gke-gpu-driver-version"
	nodeSelectorSpot        = "cloud.google.com/gke-spot"
)

// Record is the ModelService object to server-side apply (spec, labels; no status).
func Record(in Input) (*v1alpha1.ModelService, error) {
	if in.Service == nil {
		return nil, fmt.Errorf("render: nil ModelService")
	}
	out := in.Service.DeepCopy() // never mutate the caller's object
	out.APIVersion = v1alpha1.GroupVersion.String()
	out.Kind = v1alpha1.Kind
	if out.Labels == nil {
		out.Labels = map[string]string{}
	}
	out.Labels[platform.ManagedByLabel] = platform.ManagedByValue
	out.OwnerReferences = nil
	out.Status = v1alpha1.ModelServiceStatus{}
	return out, nil
}

// Serving is the Deployment, Service and PodMonitoring, each owned by owner.
func Serving(in Input, owner Owner) (*appsv1.Deployment, *corev1.Service, *unstructured.Unstructured, error) {
	if in.Service == nil {
		return nil, nil, nil, fmt.Errorf("render: nil ModelService")
	}
	lora, err := loraOf(in)
	if err != nil {
		return nil, nil, nil, err
	}
	name := in.Service.Name

	servingLabels := map[string]string{
		platform.ManagedByLabel: platform.ManagedByValue,
		platform.ComponentLabel: serverComponent,
		platform.ModelLabel:     name,
		platform.RevisionLabel:  in.Revision,
	}
	podLabels := make(map[string]string, len(servingLabels)+2)
	for k, v := range servingLabels {
		podLabels[k] = v
	}
	// The pool's label selects the model's pods (D16) and the cache key names what they compiled
	// with (K9); both are on every template, whatever the levers. With snapshots on, the snapshot
	// group names what the pods restore as (K38): the model and its gVisor cache key, one snapshot
	// per group.
	key := CacheKey(in)
	podLabels[platform.PoolLabel(name)] = platform.PoolLabelValue
	podLabels[platform.CacheKeyLabel] = key
	if SnapshotsOn(in) {
		podLabels[platform.SnapshotGroupLabel] = platform.SnapshotGroup(name, key)
	}
	metricLabels := make(map[string]string, len(servingLabels)-1)
	for k, v := range servingLabels {
		if k != platform.RevisionLabel {
			metricLabels[k] = v
		}
	}
	owners := []metav1.OwnerReference{owner}

	dep := &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{
			APIVersion: appsv1.SchemeGroupVersion.String(),
			Kind:       "Deployment",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       platform.Namespace,
			Labels:          servingLabels,
			OwnerReferences: owners,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: replicas(in.Service),
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{platform.ModelLabel: name},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: podLabels},
				Spec:       podSpec(in, lora),
			},
		},
	}

	svc := &corev1.Service{
		TypeMeta: metav1.TypeMeta{
			APIVersion: corev1.SchemeGroupVersion.String(),
			Kind:       "Service",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       platform.Namespace,
			Labels:          metricLabels,
			OwnerReferences: owners,
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: map[string]string{platform.ModelLabel: name},
			Ports: []corev1.ServicePort{{
				Name:       "http",
				Port:       platform.ServingPort,
				TargetPort: intstr.FromString("http"),
			}},
		},
	}

	pm := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "monitoring.googleapis.com/v1",
		"kind":       "PodMonitoring",
		"metadata": map[string]interface{}{
			"name":            name,
			"namespace":       platform.Namespace,
			"labels":          metricLabels,
			"ownerReferences": owners,
		},
		"spec": map[string]interface{}{
			"selector": map[string]interface{}{
				"matchLabels": map[string]interface{}{platform.ModelLabel: name},
			},
			"endpoints": []interface{}{map[string]interface{}{
				"port":     "http",
				"path":     "/metrics",
				"interval": "15s",
			}},
		},
	}}

	// An unstructured object may hold only JSON-shaped values (map[string]any, []any, string, int64,
	// bool, ...); typed values such as map[string]string or []metav1.OwnerReference make
	// unstructured.DeepCopy panic. Round-trip through JSON to normalise.
	raw, err := json.Marshal(pm.Object)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("render: PodMonitoring: %w", err)
	}
	pm = &unstructured.Unstructured{}
	if err := pm.UnmarshalJSON(raw); err != nil {
		return nil, nil, nil, fmt.Errorf("render: PodMonitoring: %w", err)
	}
	return dep, svc, pm, nil
}

// podSpec is the serving pod: the podserve-model identity, the pinned vLLM container, its shm
// volume and the compile cache's (D10), on the accelerator the profile chose. The pod needs no
// Kubernetes API, so it mounts no service-account token: the launcher takes its GCS token from the
// GKE metadata server, and no token lands in a snapshot. An on-demand pod names the one GPU
// toleration (P05 V4): Autopilot's webhook adds the rest, and nothing owns what it adds, so a pod
// moved from spot to on-demand kept spot's until podserve named its own. A spot pod names none.
// With Pod snapshots on (v0.4, D2) the pod is sandboxed: GKE saves a pod's sandbox, so only one
// under gVisor has a snapshot, and it leaves the driver-version selector out — a sandbox GPU node
// is labelled with its driver's version, never latest (K33), and the pod takes the sandbox's.
// lora is the base's plan (v0.6): nil, unless spec.lora is set and the profile planned it.
func podSpec(in Input, lora *profile.LoRAMemory) corev1.PodSpec {
	snapshots := SnapshotsOn(in)
	nodeSelector := map[string]string{
		nodeSelectorAccelerator: in.Profile.GPUType,
		nodeSelectorGPUCount:    strconv.Itoa(in.Profile.GPUCount),
	}
	if !snapshots {
		nodeSelector[nodeSelectorGPUDriver] = "latest"
	}
	onDemand := in.Service.Spec.Accelerator.Spot != nil && !*in.Service.Spec.Accelerator.Spot
	if !onDemand {
		nodeSelector[nodeSelectorSpot] = "true"
	}

	var tolerations []corev1.Toleration
	if onDemand {
		tolerations = []corev1.Toleration{{
			Key:      gpuTaintKey,
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoSchedule,
		}}
	}

	_, grace := drainSeconds(in.Service)
	var runtimeClass *string
	if snapshots {
		rc := platform.RuntimeGVisor
		runtimeClass = &rc
	}
	volumes := []corev1.Volume{
		{
			Name: "shm",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{
					Medium:    corev1.StorageMediumMemory,
					SizeLimit: resource.NewQuantity(8<<30, resource.BinarySI),
				},
			},
		},
		{
			Name: platform.CacheVolume,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{
					SizeLimit: ptr(cacheSize(in, lora)),
				},
			},
		},
	}
	// A LoRA base's mounts and volumes last (docs/design/platform.md "A LoRA base's pod"): the list
	// the launcher reads, a whole folder and optional, so the base's first pods start before the
	// operator applies it and the kubelet updates it as it changes.
	if lora != nil {
		volumes = append(volumes, adaptersVolume(in.Service.Name))
	}
	return corev1.PodSpec{
		ServiceAccountName:            platform.ModelSA,
		AutomountServiceAccountToken:  ptr(false),
		EnableServiceLinks:            ptr(false),
		TerminationGracePeriodSeconds: ptr(grace),
		RuntimeClassName:              runtimeClass,
		NodeSelector:                  nodeSelector,
		Tolerations:                   tolerations,
		Containers:                    []corev1.Container{vllmContainer(in, lora)},
		Volumes:                       volumes,
	}
}

// cacheSize is the compile cache's room: platform.CacheVolumeSize, and — for a LoRA base — room for
// the adapters it may hold (G) on top, so their folders fit beside what vLLM compiles.
func cacheSize(in Input, lora *profile.LoRAMemory) resource.Quantity {
	size := resource.MustParse(platform.CacheVolumeSize)
	if room := adapterRoom(in, lora); room > 0 {
		size.Add(*resource.NewQuantity(room<<30, resource.BinarySI))
	}
	return size
}

// adapterRoom is the room a base's adapters may take, G in docs/design/platform.md "A LoRA base's
// pod": maxCpuLoras (the spec's, defaulted) of the largest adapter (the plan's), in whole GiB,
// rounded up. lora is nil for a model without spec.lora, whose volumes keep their defaults.
func adapterRoom(in Input, lora *profile.LoRAMemory) int64 {
	if lora == nil {
		return 0
	}
	const gib = int64(1 << 30)
	return (int64(in.Service.Spec.LoRA.MaxCPULoras)*lora.AdapterMaxBytes + gib - 1) / gib
}

// loraOf is the plan's LoRA for a spec.lora: nil without the spec, the plan with it, and the error
// the document gives the base whose plan has none ("A LoRA base's pod"). Serving, the gateway and
// the route share it, so such a base renders nothing.
func loraOf(in Input) (*profile.LoRAMemory, error) {
	if in.Service == nil || in.Service.Spec.LoRA == nil {
		return nil, nil
	}
	if in.Profile.LoRA == nil {
		return nil, fmt.Errorf("render: spec.lora is set and the profile has no LoRA")
	}
	return in.Profile.LoRA, nil
}

// adaptersVolume is the ConfigMap of the adapters a base's pods hold, as the volume the launcher
// reads at platform.AdaptersDir. optional: a base's pods start before its operator pass applies it.
func adaptersVolume(name string) corev1.Volume {
	return corev1.Volume{
		Name: platform.AdaptersVolume,
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: platform.AdaptersConfigMap(name)},
				Optional:             ptr(true),
			},
		},
	}
}

// vllmContainer is the serving container: the launcher runs vLLM as its child (v0.4, P06 D10), so
// the command is `python3 -c SOURCE` and vLLM's command line follows the launcher's flags and a
// "--". The probes ask the launcher, not vLLM: /started says the start is done, / says it serves.
func vllmContainer(in Input, lora *profile.LoRAMemory) corev1.Container {
	env := []corev1.EnvVar{
		{Name: "HF_HUB_OFFLINE", Value: "1"},
		{Name: "VLLM_CACHE_ROOT", Value: platform.CacheRoot},
		{Name: platform.KeepAliveEnv, Value: platform.KeepAliveSecs},
	}
	// A vision model follows no image URL's redirects (v0.5): the pod's environment, so the engine
	// starts with it too.
	if in.Profile.Kind == profile.KindVision {
		env = append(env, corev1.EnvVar{Name: platform.MediaRedirectsEnv, Value: "0"})
	}
	// A restored pod has a new IP, so vLLM's workers talk over loopback (v0.4, D8).
	if SnapshotsOn(in) {
		env = append(env, corev1.EnvVar{Name: "VLLM_HOST_IP", Value: "127.0.0.1"})
	}
	// A LoRA base's two, last (docs/design/platform.md "A LoRA base's pod"): vLLM serves the
	// endpoints that load and unload an adapter, and finds the guard the launcher writes on
	// PYTHONPATH.
	if lora != nil {
		env = append(env,
			corev1.EnvVar{Name: platform.LoRAUpdatingEnv, Value: "1"},
			corev1.EnvVar{Name: "PYTHONPATH", Value: platform.GuardDir},
		)
	}

	// The launcher's flags, then "--" and the engine's command line (docs/design/platform.md
	// "The launcher"): the env hash always, the cache's bucket and key with the lever on, the
	// read-ahead's folders with its lever on, the restart and save with snapshots on, the
	// kind for embed and rerank (v0.5), and the adapters' limit last for a LoRA base.
	args := []string{"--env-hash=" + EnvHash(env)}
	if in.Platform.Levers.CompileCache {
		args = append(args, "--cache-bucket="+in.Platform.CacheBucket, "--cache-key="+CacheKey(in))
	}
	if in.Platform.Levers.ReadAhead {
		args = append(args, "--read-ahead="+in.Launcher.AheadDirs)
	}
	if SnapshotsOn(in) {
		args = append(args, "--snapshot")
	}
	switch in.Profile.Kind {
	case profile.KindEmbed, profile.KindRerank:
		args = append(args, "--kind="+string(in.Profile.Kind))
	}
	if lora != nil {
		args = append(args, fmt.Sprintf("--adapter-max-bytes=%d", lora.AdapterMaxBytes))
	}
	args = append(args, "--")
	args = append(args, engineArgs(in, lora)...)

	// The shm volume and the cache's; a LoRA base adds its adapters' folder, last, read-only.
	mounts := []corev1.VolumeMount{
		{Name: "shm", MountPath: "/dev/shm"},
		{Name: platform.CacheVolume, MountPath: platform.CacheMountPath},
	}
	if lora != nil {
		mounts = append(mounts, corev1.VolumeMount{
			Name:      platform.AdaptersVolume,
			MountPath: platform.AdaptersDir,
			ReadOnly:  true,
		})
	}

	return corev1.Container{
		Name:    "vllm",
		Image:   in.Platform.VLLMImage,
		Command: []string{"python3", "-c", in.Launcher.Source},
		Args:    args,
		Env:     env,
		Ports: []corev1.ContainerPort{
			{Name: "http", ContainerPort: platform.ServingPort},
			{Name: "launcher", ContainerPort: platform.LauncherPort},
		},
		StartupProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{Path: "/started", Port: intstr.FromString("launcher")},
			},
			PeriodSeconds:    2,
			TimeoutSeconds:   2,
			FailureThreshold: 900, // 30 minutes, as v0.3's startup probe
		},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{Path: "/", Port: intstr.FromString("launcher")},
			},
			PeriodSeconds:    2,
			TimeoutSeconds:   2,
			FailureThreshold: 2,
		},
		Resources:    containerResources(in, lora),
		VolumeMounts: mounts,
	}
}

// containerResources is the serving container's requests and limits. With Pod snapshots on the pod
// is Guaranteed (v0.4, K36): limits equal requests for cpu and memory, so GKE can save the pod,
// and the memory is the GPU shape's snapshotMemory where the shape has one (catalog/gpus.yaml; the
// shape's own 24Gi on one L4 from v0.5, P07 K9). Otherwise, as v0.3: requests only,
// and the GPUs as the only limit (an extended resource's request is its limit).
func containerResources(in Input, lora *profile.LoRAMemory) corev1.ResourceRequirements {
	memory := in.Profile.Shape.Memory
	if SnapshotsOn(in) && in.Profile.Shape.SnapshotMemory != "" {
		memory = in.Profile.Shape.SnapshotMemory
	}
	requests := corev1.ResourceList{
		corev1.ResourceCPU:              resource.MustParse(in.Profile.Shape.CPU),
		corev1.ResourceMemory:           resource.MustParse(memory),
		corev1.ResourceEphemeralStorage: ephemeralStorage(in, lora),
	}
	limits := corev1.ResourceList{
		"nvidia.com/gpu": *resource.NewQuantity(int64(in.Profile.GPUCount), resource.BinarySI),
	}
	if SnapshotsOn(in) {
		limits[corev1.ResourceCPU] = requests[corev1.ResourceCPU]
		limits[corev1.ResourceMemory] = requests[corev1.ResourceMemory]
	}
	return corev1.ResourceRequirements{Requests: requests, Limits: limits}
}

// ephemeralStorage is the serving container's request: 10Gi, and for a LoRA base room for the
// adapters it may hold (G) on top, which the launcher downloads to the cache volume.
func ephemeralStorage(in Input, lora *profile.LoRAMemory) resource.Quantity {
	size := resource.MustParse("10Gi")
	if room := adapterRoom(in, lora); room > 0 {
		size.Add(*resource.NewQuantity(room<<30, resource.BinarySI))
	}
	return size
}

// engineArgs is the engine's command line, what follows the launcher's "--" (docs/design/platform.md
// "The model's pod (v0.4, P06)"): `vllm serve` and the model's URI, then podserve's own arguments in
// a fixed order — the loader's config, the graph sizes, the served name through the port (the kind's
// arguments sit between the dtype and the port, v0.5, and a LoRA base's LoRA group between those
// and the port, v0.6), and --shutdown-timeout — and spec.engine.extraArgs last, as given.
func engineArgs(in Input, lora *profile.LoRAMemory) []string {
	args := []string{
		"vllm", "serve",
		platform.ModelURI(in.Platform.Bucket, in.Repo, in.Revision),
		"--load-format=runai_streamer",
		"--model-loader-extra-config=" + loaderConfig(in),
	}
	// The graph sizes come right after the loader's config, so a podserve flag always ends their
	// list.
	if sizes := in.Platform.Levers.CUDAGraphSizes; len(sizes) > 0 {
		args = append(args, "--cudagraph-capture-sizes")
		for _, n := range sizes {
			args = append(args, strconv.Itoa(n))
		}
	}
	args = append(args,
		"--served-model-name="+in.Service.Spec.ServedModelName,
		"--tensor-parallel-size="+strconv.Itoa(in.Profile.TensorParallelSize),
		"--max-model-len="+strconv.Itoa(in.Profile.MaxModelLen),
		fmt.Sprintf("--gpu-memory-utilization=0.%02d", in.Profile.GPUMemoryPercent),
		"--dtype="+in.Profile.Dtype,
	)
	args = append(args, kindArgs(in.Profile)...)
	// A LoRA base's LoRA group, right after the kind's own arguments (docs/design/platform.md "A
	// LoRA base's pod"); the guard keeps every caller but the pod itself off vLLM's adapter
	// endpoints (D-115). They are in the cache key, as every argument is.
	if lora != nil {
		args = append(args,
			"--enable-lora",
			fmt.Sprintf("--max-loras=%d", lora.MaxLoras),
			fmt.Sprintf("--max-lora-rank=%d", lora.MaxLoraRank),
			fmt.Sprintf("--max-cpu-loras=%d", in.Service.Spec.LoRA.MaxCPULoras),
			"--middleware="+platform.GuardMiddleware,
		)
	}
	args = append(args, "--port="+strconv.Itoa(platform.ServingPort))
	// The last of podserve's own arguments (D3): with autoscaling, a stopping pod finishes its
	// running requests for this long before it goes.
	if drain, _ := drainSeconds(in.Service); drain > 0 {
		args = append(args, fmt.Sprintf("--shutdown-timeout=%d", drain))
	}
	return append(args, in.Service.Spec.Engine.ExtraArgs...)
}

// kindArgs are the arguments a model's kind needs (docs/design/platform.md "The arguments of each
// kind", v0.5, P07 D2, D3, D7), between --dtype and --port. A text model — an empty Kind is one —
// adds the tool-calling pair when the plan chose a parser, and nothing otherwise, so it keeps v0.4's
// arguments; a vision model refuses every image URL by link first; an embedding model and a reranker
// run the pooling runner, and an embedding model that needs it converts (they are in the cache key,
// as every argument is).
func kindArgs(r profile.Result) []string {
	var args []string
	switch r.Kind {
	case profile.KindVision:
		args = append(args, "--allowed-media-domains="+platform.MediaDomains)
		fallthrough
	case "", profile.KindText:
		if r.ToolParser != "" {
			args = append(args, "--enable-auto-tool-choice", "--tool-call-parser="+r.ToolParser)
		}
	case profile.KindEmbed:
		args = append(args, "--runner=pooling")
		if r.Convert != "" {
			args = append(args, "--convert="+r.Convert)
		}
	case profile.KindRerank:
		args = append(args, "--runner=pooling")
	}
	return args
}

// loaderConfig is --model-loader-extra-config's JSON, sorted keys and no spaces (Go's json.Marshal
// of a map): the streamer's memory limit always, its concurrency with the lever on, and the
// sharding setup with tensor parallelism above 1.
func loaderConfig(in Input) string {
	extra := map[string]any{"memory_limit": int64(4 << 30)}
	if in.Platform.Levers.StreamerConcurrency > 0 {
		extra["concurrency"] = in.Platform.Levers.StreamerConcurrency
	}
	if in.Profile.TensorParallelSize > 1 {
		extra["distributed"] = true // only TP>1 needs the runai_streamer sharding setup
	}
	b, err := json.Marshal(extra)
	if err != nil {
		panic("render: model-loader-extra-config: " + err.Error()) // constant map: cannot fail
	}
	return string(b)
}

// CacheKey is the compile cache's key for one model (K9): platform.CacheKey of the serving image's
// digest, the profile's GPU type, the runtime class, the repo and revision, and the engine's
// arguments after the model's URI — everything that changes what vLLM compiles, in order, a LoRA
// base's LoRA group included (v0.6). The served name, the port and --shutdown-timeout change
// nothing compiled and stay out, and so do the adapters themselves: they change nothing that is
// compiled (T1). The runtime class is gvisor with Pod snapshots on (v0.4, D8), so a snapshot pod
// never shares a compile cache with a runc one, and runc otherwise.
func CacheKey(in Input) string {
	// A base whose spec.lora the plan has no LoRA for is refused in Serving, before this runs; its
	// key is beside the point, and there is nothing to add for it.
	lora, _ := loraOf(in)
	engine := engineArgs(in, lora)
	var args []string
	for _, a := range engine[3:] {
		if strings.HasPrefix(a, "--served-model-name=") || strings.HasPrefix(a, "--port=") ||
			strings.HasPrefix(a, "--shutdown-timeout=") {
			continue
		}
		args = append(args, a)
	}
	runtimeClass := platform.RuntimeRunc
	if SnapshotsOn(in) {
		runtimeClass = platform.RuntimeGVisor
	}
	return platform.CacheKey(platform.CacheKeyInputs{
		VLLMImageDigest: platform.ImageDigest(in.Platform.VLLMImage),
		GPUType:         in.Profile.GPUType,
		RuntimeClass:    runtimeClass,
		Repo:            in.Repo,
		Revision:        in.Revision,
		Args:            args,
	})
}

// EnvHash is the environment's identity for the launcher (D10): the first 12 hex characters of the
// SHA-256 of one NAME=VALUE line per variable, in order. GKE's snapshot hash doesn't cover a pod's
// environment; the command line, which the launcher records, does.
func EnvHash(env []corev1.EnvVar) string {
	var b strings.Builder
	for _, e := range env {
		b.WriteString(e.Name)
		b.WriteByte('=')
		b.WriteString(e.Value)
		b.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])[:12]
}

// replicas is the Deployment's count: none while spec.autoscaling is set (D15), whatever
// spec.replicas says — server-side apply would otherwise put the count back over the HPA's on every
// pass, and only the Deployment's scale subresource may change it. Otherwise it copies the spec's
// count, defaulting to 1 (the CRD's default) when nil.
func replicas(ms *v1alpha1.ModelService) *int32 {
	if ms.Spec.Autoscaling != nil {
		return nil
	}
	if ms.Spec.Replicas == nil {
		return ptr(int32(1))
	}
	return ptr(*ms.Spec.Replicas)
}

// drainSeconds is the pair of numbers that let a stopping pod finish its requests (docs/design/
// platform.md "Finishing requests"; P05 D3): how long vLLM's --shutdown-timeout and the load
// balancer's connectionDraining wait — the same number, worked out here — and the pod's grace
// period, which outlasts it. A model without spec.autoscaling drains nothing (an upgrade must
// restart no v0.2 model): drain 0, and the 25 s grace v0.2 rendered. A spot pod can't have more
// than 25 s of grace, so it drains for SpotDrainSeconds within the same 25.
func drainSeconds(ms *v1alpha1.ModelService) (drain, grace int64) {
	if ms.Spec.Autoscaling == nil {
		return 0, 25
	}
	if spot := ms.Spec.Accelerator.Spot; spot == nil || *spot {
		return platform.SpotDrainSeconds, 25
	}
	return platform.DrainSeconds, platform.DrainGraceSeconds
}
