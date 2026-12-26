package render_test

// Parked spine test (P06 T2) for T5: `git mv` it to pkg/render/pod_v04_test.go, unchanged. The vLLM pod's
// v0.4 contract beyond the goldens (docs/design/platform.md "The launcher", "The cache key", "The
// levers"): the cache key and what it covers, the environment's hash, and each lever's arguments.

import (
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/render"
)

// vllmPod renders in's Deployment and returns its pod template's labels and its one container.
func vllmPod(t *testing.T, in render.Input) (map[string]string, corev1.Container, corev1.PodSpec) {
	t.Helper()
	dep, _, _, err := render.Serving(in, cases()[0].owner)
	if err != nil {
		t.Fatal(err)
	}
	ps := dep.Spec.Template.Spec
	if len(ps.Containers) != 1 || ps.Containers[0].Name != "vllm" || len(ps.InitContainers) != 0 {
		t.Fatalf("want one container named vllm and no init container, got %+v", ps.Containers)
	}
	return dep.Spec.Template.Labels, ps.Containers[0], ps
}

// engineArgs are the container's arguments after the launcher's "--": the engine's command line.
func engineArgs(t *testing.T, c corev1.Container) (launcherArgs, engine []string) {
	t.Helper()
	for i, a := range c.Args {
		if a == "--" {
			return c.Args[:i], c.Args[i+1:]
		}
	}
	t.Fatalf("no -- in the container's args: %q", c.Args)
	return nil, nil
}

func TestCacheKeyOfTheGoldens(t *testing.T) {
	want := map[string]string{"qwen3-8b.golden.yaml": "kf65538cd3b06184f4c82", "qwen3-14b.golden.yaml": "k3684faa77818c7fb64a0"}
	for _, c := range cases() {
		key := render.CacheKey(c.in)
		if key != want[c.golden] {
			t.Errorf("%s: CacheKey = %q, want %q", c.golden, key, want[c.golden])
		}
		labels, ctr, _ := vllmPod(t, c.in)
		if labels[platform.CacheKeyLabel] != key || labels[platform.PoolLabel(c.in.Service.Name)] != "true" {
			t.Errorf("%s: pod labels %v: want the cache key %s and the pool label", c.golden, labels, key)
		}
		launcherArgs, _ := engineArgs(t, ctr)
		if !contains(launcherArgs, "--cache-key="+key) {
			t.Errorf("%s: launcher args %q: want --cache-key=%s", c.golden, launcherArgs, key)
		}
	}
}

// The key is platform.CacheKey of the engine's arguments after the model's URI, without the served name,
// the port and --shutdown-timeout (K9).
func TestCacheKeyCoversWhatIsCompiled(t *testing.T) {
	base := cases()[0].in
	_, ctr, _ := vllmPod(t, base)
	_, engine := engineArgs(t, ctr)
	var args []string
	for _, a := range engine[3:] { // after "vllm", "serve" and the model's URI
		if !strings.HasPrefix(a, "--served-model-name=") && !strings.HasPrefix(a, "--port=") {
			args = append(args, a)
		}
	}
	want := platform.CacheKey(platform.CacheKeyInputs{
		VLLMImageDigest: platform.VLLMImageDigest, GPUType: "nvidia-l4", RuntimeClass: platform.RuntimeRunc,
		Repo: base.Repo, Revision: base.Revision, Args: args,
	})
	if got := render.CacheKey(base); got != want {
		t.Errorf("CacheKey = %q, want platform.CacheKey of %q = %q", got, args, want)
	}

	key := render.CacheKey(base)
	same := map[string]func(*render.Input){
		"the served name": func(in *render.Input) { in.Service.Spec.ServedModelName = "other" },
		"autoscaling's --shutdown-timeout": func(in *render.Input) {
			in.Service.Spec.Autoscaling = &v1alpha1.AutoscalingSpec{MinReplicas: ptr(int32(1)), MaxReplicas: 2}
		},
		"the read-ahead":    func(in *render.Input) { in.Platform.Levers.ReadAhead = false },
		"the cache's lever": func(in *render.Input) { in.Platform.Levers.CompileCache = false },
		"the model bucket":  func(in *render.Input) { in.Platform.Bucket = "other-bucket" },
	}
	for name, change := range same {
		in := withService(base)
		change(&in)
		if got := render.CacheKey(in); got != key {
			t.Errorf("a change of %s changed the key: %s, want %s", name, got, key)
		}
	}
	differ := map[string]func(*render.Input){
		"an extra argument": func(in *render.Input) { in.Service.Spec.Engine.ExtraArgs = []string{"--enforce-eager"} },
		"the graph sizes":   func(in *render.Input) { in.Platform.Levers.CUDAGraphSizes = []int{1, 2, 4} },
		"the context":       func(in *render.Input) { in.Profile.MaxModelLen = 8192 },
		"the image":         func(in *render.Input) { in.Platform.VLLMImage = "mirror/vllm/vllm-openai@sha256:0" },
		"the revision":      func(in *render.Input) { in.Revision = "0000000000000000000000000000000000000000" },
	}
	for name, change := range differ {
		in := withService(base)
		change(&in)
		if got := render.CacheKey(in); got == key {
			t.Errorf("a change of %s kept the key %s", name, key)
		}
	}
}

func TestEnvHashOnTheLaunchersCommandLine(t *testing.T) {
	_, ctr, _ := vllmPod(t, cases()[0].in)
	want := []corev1.EnvVar{{Name: "HF_HUB_OFFLINE", Value: "1"}, {Name: "VLLM_CACHE_ROOT", Value: "/cache/vllm"}, {Name: "VLLM_HTTP_TIMEOUT_KEEP_ALIVE", Value: "620"}}
	if !reflect.DeepEqual(ctr.Env, want) {
		t.Errorf("env %+v, want %+v", ctr.Env, want)
	}
	sum := sha256.Sum256([]byte("HF_HUB_OFFLINE=1\nVLLM_CACHE_ROOT=/cache/vllm\nVLLM_HTTP_TIMEOUT_KEEP_ALIVE=620\n"))
	hash := hex.EncodeToString(sum[:])[:12]
	if got := render.EnvHash(ctr.Env); got != hash {
		t.Errorf("EnvHash = %q, want %q", got, hash)
	}
	if len(ctr.Args) == 0 || ctr.Args[0] != "--env-hash="+hash {
		t.Errorf("the launcher's first argument: want --env-hash=%s, got %q", hash, ctr.Args)
	}
	if got := render.EnvHash([]corev1.EnvVar{{Name: "A", Value: "1"}}); got == hash {
		t.Error("EnvHash ignores the environment")
	}
}

func TestEveryLeverOffGivesV03sEngine(t *testing.T) {
	in := withService(cases()[0].in)
	in.Platform.Levers = platform.Levers{}
	in.Platform.CacheBucket = ""
	in.Profile.ToolParser = "" // tool calling is v0.5's (kinds_test.go)
	_, ctr, ps := vllmPod(t, in)
	launcherArgs, engine := engineArgs(t, ctr)
	if len(launcherArgs) != 1 || !strings.HasPrefix(launcherArgs[0], "--env-hash=") {
		t.Errorf("launcher args %q: want only --env-hash", launcherArgs)
	}
	want := []string{"vllm", "serve",
		"gs://my-project-podserve-models/models/hf/Qwen/Qwen3-8B/b968826d9c46dd6066d109eabc6255188de91218/",
		"--load-format=runai_streamer",
		`--model-loader-extra-config={"memory_limit":4294967296}`,
		"--served-model-name=Qwen/Qwen3-8B",
		"--tensor-parallel-size=1",
		"--max-model-len=18432",
		"--gpu-memory-utilization=0.90",
		"--dtype=bfloat16",
		"--port=8000",
	}
	if !reflect.DeepEqual(engine, want) {
		t.Errorf("engine args\n got: %q\nwant: %q", engine, want)
	}
	// Still the launcher, its probes, the cache volume and no token, whatever the levers.
	if !reflect.DeepEqual(ctr.Command[:2], []string{"python3", "-c"}) || ctr.Command[2] != in.Launcher.Source || len(ctr.Command) != 3 {
		t.Errorf("command %q: want python3 -c SOURCE", ctr.Command)
	}
	if ctr.StartupProbe == nil || ctr.StartupProbe.HTTPGet.Path != "/started" || ctr.ReadinessProbe == nil ||
		ctr.ReadinessProbe.HTTPGet.Path != "/" || ctr.LivenessProbe != nil {
		t.Errorf("probes: startup %+v, readiness %+v, liveness %+v", ctr.StartupProbe, ctr.ReadinessProbe, ctr.LivenessProbe)
	}
	if ps.AutomountServiceAccountToken == nil || *ps.AutomountServiceAccountToken {
		t.Error("automountServiceAccountToken: want false")
	}
}

func TestEachLeverAlone(t *testing.T) {
	for name, c := range map[string]struct {
		levers   platform.Levers
		launcher []string // after --env-hash
		loader   string
		graphs   bool
	}{
		"the compile cache": {platform.Levers{CompileCache: true}, []string{"--cache-bucket=podserve-cache-1c7cd944c28c", "--cache-key="}, `{"memory_limit":4294967296}`, false},
		"the read-ahead":    {platform.Levers{ReadAhead: true}, []string{"--read-ahead=RklYVFVSRTogdGhlIHJlYWQtYWhlYWQgbGlzdA=="}, `{"memory_limit":4294967296}`, false},
		"the streamer":      {platform.Levers{StreamerConcurrency: 16}, nil, `{"concurrency":16,"memory_limit":4294967296}`, false},
		"the graph sizes":   {platform.Levers{CUDAGraphSizes: []int{1, 2, 4}}, nil, `{"memory_limit":4294967296}`, true},
	} {
		in := withService(cases()[0].in)
		in.Platform.Levers = c.levers
		_, ctr, _ := vllmPod(t, in)
		launcherArgs, engine := engineArgs(t, ctr)
		got := launcherArgs[1:]
		if len(got) != len(c.launcher) {
			t.Errorf("%s: launcher args %q, want %q", name, got, c.launcher)
			continue
		}
		for i := range got {
			if !strings.HasPrefix(got[i], c.launcher[i]) {
				t.Errorf("%s: launcher arg %d %q, want %q...", name, i, got[i], c.launcher[i])
			}
		}
		if engine[4] != "--model-loader-extra-config="+c.loader {
			t.Errorf("%s: %q, want the loader's config %s", name, engine[4], c.loader)
		}
		hasGraphs := reflect.DeepEqual(engine[5:9], []string{"--cudagraph-capture-sizes", "1", "2", "4"})
		if hasGraphs != c.graphs || (!c.graphs && contains(engine, "--cudagraph-capture-sizes")) {
			t.Errorf("%s: graph sizes in %q: want %v", name, engine, c.graphs)
		}
	}
}

// --shutdown-timeout stays the last of podserve's own arguments, after the graph sizes, before extraArgs.
func TestShutdownTimeoutStaysLast(t *testing.T) {
	in := withService(cases()[0].in)
	in.Service.Spec.Autoscaling = &v1alpha1.AutoscalingSpec{MinReplicas: ptr(int32(1)), MaxReplicas: 2}
	in.Service.Spec.Engine.ExtraArgs = []string{"--enable-prefix-caching"}
	_, ctr, _ := vllmPod(t, in)
	_, engine := engineArgs(t, ctr)
	n := len(engine)
	if engine[n-2] != "--shutdown-timeout=20" || engine[n-1] != "--enable-prefix-caching" || engine[n-3] != "--port=8000" {
		t.Errorf("engine args end %q: want --port=8000, --shutdown-timeout=20, then extraArgs", engine[n-3:])
	}
}

// withService copies in with its own ModelService, so a case can change the spec.
func withService(in render.Input) render.Input {
	in.Service = in.Service.DeepCopy()
	in.Platform.Levers.CUDAGraphSizes = append([]int(nil), in.Platform.Levers.CUDAGraphSizes...)
	return in
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
