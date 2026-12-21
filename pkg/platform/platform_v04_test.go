package platform_test

// P06 T2 (spine): v0.4's platform settings, names and the cache key (docs/design/platform.md).

import (
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"strings"
	"testing"

	"github.com/ryanymt/podserve/pkg/platform"
)

func v03Data() map[string]string {
	return map[string]string{"project": "p", "region": "r", "bucket": "b", "vllmImage": "v", "fetchImage": "f", "hfTokenSecret": "s"}
}

func TestV03ConfigMapHasEveryLeverOff(t *testing.T) {
	p, err := platform.FromData(v03Data())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(p.Levers, platform.Levers{}) || p.CacheBucket != "" || p.OperatorZone != "" {
		t.Errorf("a v0.3 ConfigMap: want every lever off, got %+v", p)
	}
	if got := p.Data(); !reflect.DeepEqual(got, v03Data()) {
		t.Errorf("Data of a v0.3 platform\n got: %v\nwant: %v", got, v03Data())
	}
}

func TestLeversRoundTrip(t *testing.T) {
	d := v03Data()
	d["cacheBucket"] = "podserve-cache-1c7cd944c28c"
	d["compileCache"] = "true"
	d["streamerConcurrency"] = "16"
	d["cudaGraphSizes"] = "1 2 4 8 16 32 48 64 96 128 192 256 384 512"
	d["readAhead"] = "true"
	d["operatorZone"] = "us-central1-a"
	p, err := platform.FromData(d)
	if err != nil {
		t.Fatal(err)
	}
	want := platform.Levers{CompileCache: true, StreamerConcurrency: 16, ReadAhead: true,
		CUDAGraphSizes: []int{1, 2, 4, 8, 16, 32, 48, 64, 96, 128, 192, 256, 384, 512}}
	if !reflect.DeepEqual(p.Levers, want) || p.CacheBucket != "podserve-cache-1c7cd944c28c" || p.OperatorZone != "us-central1-a" {
		t.Errorf("FromData: got %+v", p)
	}
	if got := p.Data(); !reflect.DeepEqual(got, d) {
		t.Errorf("Data\n got: %v\nwant: %v", got, d)
	}

	// Terraform's outputs for a lever that is off: the same platform as no key.
	off := v03Data()
	off["compileCache"], off["readAhead"], off["streamerConcurrency"], off["cudaGraphSizes"] = "false", "false", "0", ""
	p, err = platform.FromData(off)
	if err != nil || !reflect.DeepEqual(p.Levers, platform.Levers{}) {
		t.Errorf("levers off: got %+v, %v", p.Levers, err)
	}
}

func TestLeverErrors(t *testing.T) {
	for key, c := range map[string]struct{ value, want string }{
		"compileCache":        {"yes", `ConfigMap podserve/podserve-platform: compileCache is "yes", want true or false; re-run ` + "`podserve init`"},
		"readAhead":           {"1", `ConfigMap podserve/podserve-platform: readAhead is "1", want true or false; re-run ` + "`podserve init`"},
		"streamerConcurrency": {"-1", `ConfigMap podserve/podserve-platform: streamerConcurrency is "-1", want a whole number from 0 to 256; re-run ` + "`podserve init`"},
		"cudaGraphSizes":      {"1 4 2", `ConfigMap podserve/podserve-platform: cudaGraphSizes is "1 4 2", want ascending whole numbers above 0, separated by spaces; re-run ` + "`podserve init`"},
	} {
		d := v03Data()
		d["cacheBucket"] = "c"
		d[key] = c.value
		if _, err := platform.FromData(d); err == nil || err.Error() != c.want {
			t.Errorf("%s=%q: got %v, want %s", key, c.value, err, c.want)
		}
	}
	d := v03Data()
	d["compileCache"] = "true"
	want := `ConfigMap podserve/podserve-platform: cacheBucket is "", want a bucket name while compileCache is true; re-run ` + "`podserve init`"
	if _, err := platform.FromData(d); err == nil || err.Error() != want {
		t.Errorf("compile cache without a bucket: got %v", err)
	}
}

func TestV04Names(t *testing.T) {
	if got := platform.PoolLabel("qwen3-8b"); got != "pool.podserve.dev/qwen3-8b" {
		t.Errorf("PoolLabel = %q", got)
	}
	if got := platform.ModelCacheName("Qwen/Qwen3-8B", "b968826d9c46dd6066d109eabc6255188de91218"); got != "cache-"+platform.FetchHash("Qwen/Qwen3-8B", "b968826d9c46dd6066d109eabc6255188de91218") {
		t.Errorf("ModelCacheName = %q", got)
	}
	if got := platform.CacheObjectName("k0123"); got != "compile/k0123.tar" {
		t.Errorf("CacheObjectName = %q", got)
	}
	if platform.LauncherPort != 8081 || platform.BufferName("m") != "m" {
		t.Errorf("LauncherPort %d, BufferName %q", platform.LauncherPort, platform.BufferName("m"))
	}
	if got := platform.ImageDigest("x/vllm/vllm-openai@sha256:abc"); got != "sha256:abc" {
		t.Errorf("ImageDigest = %q", got)
	}
}

func TestCacheKey(t *testing.T) {
	in := platform.CacheKeyInputs{
		VLLMImageDigest: platform.VLLMImageDigest, GPUType: "nvidia-l4", RuntimeClass: platform.RuntimeRunc,
		Repo: "Qwen/Qwen3-8B", Revision: "b968826d9c46dd6066d109eabc6255188de91218",
		Args: []string{"--load-format=runai_streamer", "--tensor-parallel-size=1"},
	}
	text := "podserve-cache-key v1\nimage=" + platform.VLLMImageDigest + "\ngpu=nvidia-l4\nruntime=runc\n" +
		"model=Qwen/Qwen3-8B@b968826d9c46dd6066d109eabc6255188de91218\narg=--load-format=runai_streamer\narg=--tensor-parallel-size=1\n"
	sum := sha256.Sum256([]byte(text))
	want := "k" + hex.EncodeToString(sum[:])[:20]
	got := platform.CacheKey(in)
	if got != want || len(got) != 21 || !strings.HasPrefix(got, "k") {
		t.Errorf("CacheKey = %q, want %q", got, want)
	}
	for name, change := range map[string]func(*platform.CacheKeyInputs){
		"image":    func(c *platform.CacheKeyInputs) { c.VLLMImageDigest = "sha256:0" },
		"gpu":      func(c *platform.CacheKeyInputs) { c.GPUType = "nvidia-tesla-a100" },
		"runtime":  func(c *platform.CacheKeyInputs) { c.RuntimeClass = "gvisor" },
		"revision": func(c *platform.CacheKeyInputs) { c.Revision = "0000" },
		"an arg":   func(c *platform.CacheKeyInputs) { c.Args = append(c.Args, "--enforce-eager") },
		"order":    func(c *platform.CacheKeyInputs) { c.Args = []string{c.Args[1], c.Args[0]} },
	} {
		c := in
		c.Args = append([]string(nil), in.Args...)
		change(&c)
		if platform.CacheKey(c) == got {
			t.Errorf("a change of %s keeps the key", name)
		}
	}
}
