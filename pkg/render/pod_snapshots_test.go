package render_test

// Parked spine test (P06 T20) for T21: `git mv` it to pkg/render/pod_snapshots_test.go, unchanged. A model
// pod with Pod snapshots on (docs/design/platform.md "Pod snapshots"; P06 K33, K35, K36, K37, K38). It uses
// snapshotpolicy_test.go's snapshotCase and pod_v04_test.go's vllmPod and engineArgs. A pod with snapshots
// off is the goldens'.

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/render"
)

// snapshotPodCase is the one-GPU golden case with spec.snapshots true, on the L4 shape with
// snapshotMemory as catalog/gpus.yaml has it ("" for a shape without one).
func snapshotPodCase(snapshotMemory string) render.Input {
	in := snapshotCase(ptr(true), false)
	in.Profile.Shape.SnapshotMemory = snapshotMemory
	return in
}

func TestSnapshotPod(t *testing.T) {
	in := snapshotPodCase("28Gi")
	labels, c, ps := vllmPod(t, in)

	if ps.RuntimeClassName == nil || *ps.RuntimeClassName != platform.RuntimeGVisor {
		t.Errorf("runtimeClassName %v, want gvisor", ps.RuntimeClassName)
	}
	if v, ok := ps.NodeSelector["cloud.google.com/gke-gpu-driver-version"]; ok {
		t.Errorf("a gVisor pod selects the driver version %q: a sandbox GPU node is labelled with its version, never latest (K33)", v)
	}
	if ps.NodeSelector["cloud.google.com/gke-accelerator"] != "nvidia-l4" || ps.NodeSelector["cloud.google.com/gke-accelerator-count"] != "1" {
		t.Errorf("the GPU's selectors are gone: %v", ps.NodeSelector)
	}

	// Guaranteed: limits equal requests for cpu and memory, the memory snapshotMemory (K36).
	req, lim := c.Resources.Requests, c.Resources.Limits
	for _, r := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		q, ok := lim[r]
		if !ok || q.Cmp(req[r]) != 0 {
			t.Errorf("%s: request %v, limit %v; want them equal (Guaranteed)", r, req[r], lim[r])
		}
	}
	if want := resource.MustParse("28Gi"); req.Memory().Cmp(want) != 0 {
		t.Errorf("memory %v, want the shape's snapshotMemory 28Gi", req.Memory())
	}
	if want := resource.MustParse("6"); req.Cpu().Cmp(want) != 0 {
		t.Errorf("cpu %v, want the shape's 6", req.Cpu())
	}
	if gpu := lim["nvidia.com/gpu"]; gpu.Value() != 1 {
		t.Errorf("GPU limit %v, want 1", gpu.Value())
	}

	// The env: VLLM_HOST_IP=127.0.0.1, last; the hash covers it.
	if n := len(c.Env); n == 0 || c.Env[n-1].Name != "VLLM_HOST_IP" || c.Env[n-1].Value != "127.0.0.1" {
		t.Errorf("env %v: want VLLM_HOST_IP=127.0.0.1 last", c.Env)
	}
	launcher, engine := engineArgs(t, c)
	if !contains(launcher, "--env-hash="+render.EnvHash(c.Env)) {
		t.Errorf("launcher args %v: want --env-hash of the env with VLLM_HOST_IP", launcher)
	}
	// The launcher's --snapshot, its last flag.
	if len(launcher) == 0 || launcher[len(launcher)-1] != "--snapshot" {
		t.Errorf("launcher args %v: want --snapshot last", launcher)
	}
	if contains(engine, "--snapshot") {
		t.Errorf("vLLM got --snapshot: %v", engine)
	}

	// The labels: the cache key, with runtime gvisor, and the snapshot group.
	key := render.CacheKey(in)
	off := snapshotCase(nil, false)
	if key == render.CacheKey(off) {
		t.Error("the cache key doesn't change with the runtime")
	}
	if labels["podserve.dev/cache-key"] != key || labels[platform.SnapshotGroupLabel] != platform.SnapshotGroup("qwen3-8b", key) {
		t.Errorf("labels %v: want cache-key %s and snapshot-group %s", labels, key, platform.SnapshotGroup("qwen3-8b", key))
	}
	if !strings.HasPrefix(key, "k") || len(key) != 21 {
		t.Errorf("cache key %q", key)
	}
}

func TestSnapshotPodWithoutSnapshotMemory(t *testing.T) {
	_, c, _ := vllmPod(t, snapshotPodCase(""))
	req, lim := c.Resources.Requests, c.Resources.Limits
	if want := resource.MustParse("24Gi"); req.Memory().Cmp(want) != 0 || lim.Memory().Cmp(want) != 0 {
		t.Errorf("no snapshotMemory: memory %v / %v, want the shape's 24Gi for both", req.Memory(), lim.Memory())
	}
}

// Snapshots off: none of it. (The goldens hold the whole pod; this pins what snapshots add.)
func TestNoSnapshotPod(t *testing.T) {
	for name, in := range map[string]render.Input{
		"off":                     snapshotCase(nil, false),
		"false":                   snapshotCase(ptr(false), true),
		"two GPUs, platform's on": func() render.Input { in := cases()[1].in; in.Platform.Levers.PodSnapshots = true; return in }(),
	} {
		labels, c, ps := vllmPod(t, in)
		if ps.RuntimeClassName != nil {
			t.Errorf("%s: runtimeClassName %s", name, *ps.RuntimeClassName)
		}
		if ps.NodeSelector["cloud.google.com/gke-gpu-driver-version"] != "latest" {
			t.Errorf("%s: driver selector %q, want latest", name, ps.NodeSelector["cloud.google.com/gke-gpu-driver-version"])
		}
		if _, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
			t.Errorf("%s: a memory limit", name)
		}
		for _, e := range c.Env {
			if e.Name == "VLLM_HOST_IP" {
				t.Errorf("%s: VLLM_HOST_IP", name)
			}
		}
		launcher, _ := engineArgs(t, c)
		if contains(launcher, "--snapshot") {
			t.Errorf("%s: --snapshot", name)
		}
		if _, ok := labels[platform.SnapshotGroupLabel]; ok {
			t.Errorf("%s: a snapshot-group label", name)
		}
	}
}
