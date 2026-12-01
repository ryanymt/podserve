package main

// Parked spine test (P03, after T19's finding 5) for T2b: `git mv` it to
// cmd/podserve/quota_spot_test.go, unchanged. The spot fallback in `plan` and `deploy` (D3;
// docs/design/cli.md, plan "Quota", deploy "Quota preflight"): a project without preemptible quota
// runs spot VMs on the standard quota, so the CLI passes the GPU type's on-demand metric as
// quota.Request.Standard, and only both limits at 0 refuse a spot deploy. TestPlanQuotaShortAndZero
// and TestDeployQuotaPreflightRefusesAtZero moved here from quota_test.go with their spot
// expectations changed.

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/ryanymt/podserve/pkg/kube"
)

const p03qFallback = "Quota:        spot NVIDIA_L4_GPUS (no PREEMPTIBLE_NVIDIA_L4_GPUS quota) in us-central1, project my-project: "

func TestPlanQuotaShortAndZero(t *testing.T) {
	cases := []struct {
		fixture string
		args    []string
		want    string
	}{
		{"regions-short.json", []string{"--gpu", "nvidia-l4", "--gpus", "2"},
			"Quota:        spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-project: limit 16, in use 15, free 1, need 2 (short by 1)"},
		{"regions-short.json", []string{"--spot=false"},
			"Quota:        on-demand NVIDIA_L4_GPUS in us-central1, project my-project: limit 16, in use 16, free 0, need 1 (short by 1)"},
		{"regions-zero.json", nil,
			p03qFallback + "limit 0, in use 0, free 0, need 1 (no quota)"},
		{"regions-zero.json", []string{"--spot=false"},
			"Quota:        on-demand NVIDIA_L4_GPUS in us-central1, project my-project: limit 0, in use 0, free 0, need 1 (no quota)"},
		{"regions-preemptible-zero.json", nil,
			p03qFallback + "limit 16, in use 0, free 16, need 1"},
		{"regions-missing.json", nil,
			"Quota:        not checked (us-central1 lists no PREEMPTIBLE_NVIDIA_L4_GPUS quota)"},
	}
	for _, c := range cases {
		t.Run(c.fixture+strings.Join(c.args, ""), func(t *testing.T) {
			e := newEnv(t, false)
			e.regionsFixture = c.fixture
			if code := e.run(append([]string{"plan", "hf://Qwen/Qwen3-8B"}, c.args...)...); code != 0 {
				t.Fatalf("plan never fails on its quota: exit %d\n%s", code, e.stderr.String())
			}
			if got := p03qQuotaLine(t, e.stdout.String()); got != c.want {
				t.Errorf("got  %q\nwant %q", got, c.want)
			}
		})
	}
}

// plan -o json: "metric" names the quota that applies, and the object keeps its keys.
func TestPlanQuotaJSONSpotFallback(t *testing.T) {
	e := newEnv(t, false)
	e.regionsFixture = "regions-preemptible-zero.json"
	if code := e.run("plan", "hf://Qwen/Qwen3-8B", "-o", "json"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(e.stdout.Bytes(), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, e.stdout.String())
	}
	want := map[string]any{"verdict": "enough", "project": "my-project", "region": "us-central1", "capacity": "spot",
		"metric": "NVIDIA_L4_GPUS", "need": float64(1), "limit": float64(16), "usage": float64(0),
		"free": float64(16), "why": ""}
	if !reflect.DeepEqual(doc["quota"], want) {
		t.Errorf("quota\n got: %v\nwant: %v", doc["quota"], want)
	}
}

func TestDeployQuotaPreflightRefusesAtZero(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{nil, "podserve: cannot serve Qwen/Qwen3-8B: project my-project has no PREEMPTIBLE_NVIDIA_L4_GPUS or NVIDIA_L4_GPUS quota in us-central1 (both limits 0); request either one (NO_GPU_QUOTA)\n"},
		{[]string{"--spot=false"}, "podserve: cannot serve Qwen/Qwen3-8B: project my-project has no NVIDIA_L4_GPUS quota in us-central1 (limit 0); request it, or try spot with --spot=true (NO_GPU_QUOTA)\n"},
	}
	for _, c := range cases {
		t.Run(strings.Join(c.args, ""), func(t *testing.T) {
			e := newEnv(t, false)
			e.regionsFixture = "regions-zero.json"
			code := e.run(append([]string{"deploy", "hf://Qwen/Qwen3-8B"}, c.args...)...)
			if code != 3 || e.stderr.String() != c.want {
				t.Errorf("exit %d, stderr\n %q\nwant exit 3,\n %q", code, e.stderr.String(), c.want)
			}
			if e.stdout.String() != p03qPlanned {
				t.Errorf("stdout %q, want only the Planned line", e.stdout.String())
			}
			// nothing was created
			for _, a := range e.cluster.Actions() {
				if v := a.GetVerb(); v != "get" && v != "list" && v != "watch" {
					t.Errorf("the refused deploy wrote to the cluster: %s %s", v, a.GetResource().Resource)
				}
			}
			if _, err := e.cluster.Get(kube.ModelServices, "podserve", "qwen3-8b"); err == nil {
				t.Error("a ModelService exists after the refusal")
			}
		})
	}
}

// Spot capped at 0 alone: the standard quota has room, so deploy isn't refused and prints no
// warning; the one gcloud run is still the platform's regions describe.
func TestDeployQuotaSpotFallbackIsNotRefused(t *testing.T) {
	e := newEnv(t, false)
	e.regionsFixture = "regions-preemptible-zero.json"
	readyScript(t, e, "qwen3-8b")
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	if !strings.HasPrefix(e.stdout.String(), p03qPlanned+"[0:00] record ") || strings.Contains(e.stdout.String(), "quota") {
		t.Errorf("stdout:\n%s", e.stdout.String())
	}
	if _, err := e.cluster.Get(kube.ModelServices, "podserve", "qwen3-8b"); err != nil {
		t.Errorf("the deploy created no ModelService: %v", err)
	}
	if want := [][]string{p03qDescribe("us-central1", "my-project")}; !reflect.DeepEqual(e.outputs, want) {
		t.Errorf("gcloud runs\n got: %v\nwant: %v", e.outputs, want)
	}
}
