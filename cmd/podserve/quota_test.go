package main

// Parked spine test (P03 T1) for P03 T3: `git mv` it to cmd/podserve/quota_test.go, unchanged.
// The quota check in `plan` and `deploy` (docs/design/cli.md, plan "Quota", deploy "Quota
// preflight"; AC1), through the harness's deps.Output fake (cli_test.go), which answers gcloud from
// testdata/quota/. Helpers are prefixed p03q.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

var (
	p03qConfigProject = []string{"gcloud", "config", "get-value", "project", "--quiet"}
	p03qConfigRegion  = []string{"gcloud", "config", "get-value", "compute/region", "--quiet"}
)

func p03qDescribe(region, project string) []string {
	return []string{"gcloud", "compute", "regions", "describe", region, "--project", project, "--format=json", "--quiet"}
}

// p03qTimeouts checks that every gcloud run had the 10-second timeout (D3).
func p03qTimeouts(t *testing.T, e *env) {
	t.Helper()
	for i, d := range e.outputTimeouts {
		if d != 10*time.Second {
			t.Errorf("run %d (%v) had timeout %s, want 10s", i, e.outputs[i], d)
		}
	}
}

// p03qQuotaLine is the line of plan's text output that starts with "Quota:".
func p03qQuotaLine(t *testing.T, out string) string {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "Quota:") {
			return l
		}
	}
	t.Fatalf("no Quota line in:\n%s", out)
	return ""
}

// ---- plan -----------------------------------------------------------------------------------------

func TestPlanQuotaFromGcloudsDefaults(t *testing.T) {
	e := newEnv(t, false)
	if code := e.run("plan", "hf://Qwen/Qwen3-8B"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	want := "Quota:        spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-project: limit 16, in use 0, free 16, need 1"
	if got := p03qQuotaLine(t, e.stdout.String()); got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	// the line follows Deployable
	if !strings.Contains(e.stdout.String(), "Deployable:   yes\n"+want+"\n") {
		t.Errorf("the Quota line must follow Deployable:\n%s", e.stdout.String())
	}
	wantRuns := [][]string{p03qConfigProject, p03qConfigRegion, p03qDescribe("us-central1", "my-project")}
	if !reflect.DeepEqual(e.outputs, wantRuns) {
		t.Errorf("gcloud runs\n got: %v\nwant: %v", e.outputs, wantRuns)
	}
	p03qTimeouts(t, e)
	if len(e.execs) != 0 || e.stderr.Len() != 0 {
		t.Errorf("execs %v, stderr %q", e.execs, e.stderr.String())
	}
}

func TestPlanQuotaFlags(t *testing.T) {
	e := newEnv(t, false)
	if code := e.run("plan", "hf://Qwen/Qwen3-8B", "--project", "other-project", "--region", "europe-west4"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	// the fake answers with the us-central1 recording; the line names what was asked
	want := "Quota:        spot PREEMPTIBLE_NVIDIA_L4_GPUS in europe-west4, project other-project: limit 16, in use 0, free 16, need 1"
	if got := p03qQuotaLine(t, e.stdout.String()); got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if want := [][]string{p03qDescribe("europe-west4", "other-project")}; !reflect.DeepEqual(e.outputs, want) {
		t.Errorf("with both flags, gcloud's config isn't read\n got: %v\nwant: %v", e.outputs, want)
	}

	// --project alone still reads the region from gcloud's config
	e = newEnv(t, false)
	e.run("plan", "hf://Qwen/Qwen3-8B", "--project", "other-project")
	if want := [][]string{p03qConfigRegion, p03qDescribe("us-central1", "other-project")}; !reflect.DeepEqual(e.outputs, want) {
		t.Errorf("--project alone\n got: %v\nwant: %v", e.outputs, want)
	}
}

func TestPlanQuotaOnDemand(t *testing.T) {
	e := newEnv(t, false)
	if code := e.run("plan", "hf://Qwen/Qwen3-8B", "--spot=false"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	want := "Quota:        on-demand NVIDIA_L4_GPUS in us-central1, project my-project: limit 16, in use 0, free 16, need 1"
	if got := p03qQuotaLine(t, e.stdout.String()); got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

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
			"Quota:        spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-project: limit 0, in use 0, free 0, need 1 (no quota)"},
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

func TestPlanQuotaNotChecked(t *testing.T) {
	timeout := fmt.Errorf("gcloud: %w", context.DeadlineExceeded)
	cases := []struct {
		name  string
		setup func(e *env)
		want  string
		runs  int // gcloud runs made before giving up
	}{
		{"no project", func(e *env) { e.gcloudProject = "" },
			"no project: pass --project, or run gcloud config set project PROJECT", 1},
		{"no region", func(e *env) { e.gcloudRegion = "" },
			"no region: pass --region, or run gcloud config set compute/region REGION", 2},
		{"gcloud not installed", func(e *env) {
			e.output = func(string, ...string) ([]byte, []byte, error) {
				return nil, nil, &exec.Error{Name: "gcloud", Err: exec.ErrNotFound}
			}
		}, "gcloud not found", 1},
		{"config times out", func(e *env) {
			e.output = func(string, ...string) ([]byte, []byte, error) { return nil, nil, timeout }
		}, "gcloud timed out after 10s", 1},
		{"describe times out", func(e *env) {
			e.output = func(name string, args ...string) ([]byte, []byte, error) {
				if args[0] == "compute" {
					return nil, nil, timeout
				}
				return e.fakeGcloud(name, args...)
			}
		}, "gcloud timed out after 10s", 3},
		{"describe fails", func(e *env) {
			e.output = func(name string, args ...string) ([]byte, []byte, error) {
				if args[0] == "compute" {
					return nil, []byte("ERROR: (gcloud.compute.regions.describe) Could not fetch resource:\n - The resource 'projects/my-project' was not found\n\n"), errors.New("exit status 1")
				}
				return e.fakeGcloud(name, args...)
			}
		}, "gcloud: Could not fetch resource: - The resource 'projects/my-project' was not found", 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, false)
			c.setup(e)
			if code := e.run("plan", "hf://Qwen/Qwen3-8B"); code != 0 {
				t.Fatalf("plan never fails on its quota: exit %d\n%s", code, e.stderr.String())
			}
			if got, want := p03qQuotaLine(t, e.stdout.String()), "Quota:        not checked ("+c.want+")"; got != want {
				t.Errorf("got  %q\nwant %q", got, want)
			}
			if len(e.outputs) != c.runs {
				t.Errorf("%d gcloud runs, want %d: %v", len(e.outputs), c.runs, e.outputs)
			}
			if e.stderr.Len() != 0 {
				t.Errorf("gcloud's errors must not reach stderr: %q", e.stderr.String())
			}
		})
	}
}

func TestPlanQuotaUnreadableOutput(t *testing.T) {
	e := newEnv(t, false)
	e.output = func(name string, args ...string) ([]byte, []byte, error) {
		if args[0] == "compute" {
			return []byte("Updates are available for some Google Cloud CLI components."), nil, nil
		}
		return e.fakeGcloud(name, args...)
	}
	if code := e.run("plan", "hf://Qwen/Qwen3-8B"); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got := p03qQuotaLine(t, e.stdout.String()); !strings.HasPrefix(got, "Quota:        not checked (unreadable gcloud output: ") {
		t.Errorf("got %q", got)
	}
}

func TestPlanQuotaJSON(t *testing.T) {
	e := newEnv(t, false)
	e.regionsFixture = "regions-short.json"
	if code := e.run("plan", "hf://Qwen/Qwen3-8B", "-o", "json", "--gpus", "2"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(e.stdout.Bytes(), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, e.stdout.String())
	}
	want := map[string]any{"verdict": "short", "project": "my-project", "region": "us-central1", "capacity": "spot",
		"metric": "PREEMPTIBLE_NVIDIA_L4_GPUS", "need": float64(2), "limit": float64(16), "usage": float64(15),
		"free": float64(1), "why": ""}
	if !reflect.DeepEqual(doc["quota"], want) {
		t.Errorf("quota\n got: %v\nwant: %v", doc["quota"], want)
	}

	e = newEnv(t, false)
	e.gcloudProject = ""
	e.run("plan", "hf://Qwen/Qwen3-8B", "-o", "json")
	_ = json.Unmarshal(e.stdout.Bytes(), &doc)
	want = map[string]any{"verdict": "not-checked", "project": "", "region": "", "capacity": "spot",
		"metric": "PREEMPTIBLE_NVIDIA_L4_GPUS", "need": float64(1), "limit": float64(0), "usage": float64(0),
		"free": float64(0), "why": "no project: pass --project, or run gcloud config set project PROJECT"}
	if !reflect.DeepEqual(doc["quota"], want) {
		t.Errorf("quota, not checked\n got: %v\nwant: %v", doc["quota"], want)
	}
}

func TestPlanRefusalRunsNoGcloud(t *testing.T) {
	for _, args := range [][]string{
		{"plan", "hf://Qwen/Qwen2.5-VL-7B-Instruct"},
		{"plan", "hf://Qwen/Qwen3-Embedding-0.6B", "-o", "json"},
	} {
		e := newEnv(t, false)
		if code := e.run(args...); code != 3 {
			t.Errorf("%v: exit %d, want 3", args, code)
		}
		if len(e.outputs) != 0 || strings.Contains(e.stdout.String(), "quota") {
			t.Errorf("%v: a refusal checks no quota: runs %v, stdout %q", args, e.outputs, e.stdout.String())
		}
	}
}

// ---- deploy ---------------------------------------------------------------------------------------

const p03qPlanned = "Planned: 1x nvidia-l4, tensor-parallel 1, context 17408 (Qwen/Qwen3-8B @ b968826d9c46)\n"

// With room, the preflight prints nothing: deploy's output is v0.1.1's (TestDeployListDeleteLifecycle
// pins it whole). It reads the project and region from the platform ConfigMap, not gcloud's config.
func TestDeployQuotaPreflightWithRoom(t *testing.T) {
	e := newEnv(t, false)
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	if !strings.HasPrefix(e.stdout.String(), p03qPlanned+"[0:00] record ") || strings.Contains(e.stdout.String(), "quota") {
		t.Errorf("stdout:\n%s", e.stdout.String())
	}
	if want := [][]string{p03qDescribe("us-central1", "my-project")}; !reflect.DeepEqual(e.outputs, want) {
		t.Errorf("gcloud runs\n got: %v\nwant: %v", e.outputs, want)
	}
	p03qTimeouts(t, e)
}

func TestDeployQuotaPreflightUsesThePlatformsProject(t *testing.T) {
	e := newEnv(t, true)
	p := testPlatform
	p.Project, p.Region = "cm-project", "europe-west4"
	cm := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": platform.ConfigMapName, "namespace": platform.Namespace}}}
	data := map[string]any{}
	for k, v := range p.Data() {
		data[k] = v
	}
	cm.Object["data"] = data
	if err := e.cluster.Add(kube.ConfigMaps, cm); err != nil {
		t.Fatal(err)
	}
	e.regionsFixture = "regions-short.json"
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B", "--replicas", "2"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	if want := [][]string{p03qDescribe("europe-west4", "cm-project")}; !reflect.DeepEqual(e.outputs, want) {
		t.Errorf("gcloud runs\n got: %v\nwant: %v", e.outputs, want)
	}
	// need = 1 GPU x 2 replicas
	want := "warning: quota: spot PREEMPTIBLE_NVIDIA_L4_GPUS in europe-west4, project cm-project: limit 16, in use 15, free 1, need 2 (short by 1)\n"
	if !strings.HasPrefix(e.stdout.String(), p03qPlanned+want+"[0:00] record ") {
		t.Errorf("stdout:\n%s\nwant it to start:\n%s%s", e.stdout.String(), p03qPlanned, want)
	}
}

func TestDeployQuotaPreflightWarns(t *testing.T) {
	cases := []struct {
		name  string
		setup func(e *env)
		args  []string
		want  string
	}{
		{"short", func(e *env) { e.regionsFixture = "regions-short.json" }, []string{"--replicas", "2"},
			"warning: quota: spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-project: limit 16, in use 15, free 1, need 2 (short by 1)\n"},
		{"short on demand", func(e *env) { e.regionsFixture = "regions-short.json" }, []string{"--spot=false"},
			"warning: quota: on-demand NVIDIA_L4_GPUS in us-central1, project my-project: limit 16, in use 16, free 0, need 1 (short by 1)\n"},
		{"timed out", func(e *env) {
			e.output = func(string, ...string) ([]byte, []byte, error) {
				return nil, nil, fmt.Errorf("gcloud: %w", context.DeadlineExceeded)
			}
		}, nil, "warning: quota: not checked (gcloud timed out after 10s)\n"},
		{"gcloud not installed", func(e *env) {
			e.output = func(string, ...string) ([]byte, []byte, error) {
				return nil, nil, &exec.Error{Name: "gcloud", Err: exec.ErrNotFound}
			}
		}, nil, "warning: quota: not checked (gcloud not found)\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, false)
			c.setup(e)
			if code := e.run(append([]string{"deploy", "hf://Qwen/Qwen3-8B"}, c.args...)...); code != 0 {
				t.Fatalf("a warning doesn't stop the deploy: exit %d\n%s", code, e.stderr.String())
			}
			if !strings.HasPrefix(e.stdout.String(), p03qPlanned+c.want+"[0:00] record ") {
				t.Errorf("stdout:\n%s\nwant it to start:\n%s%s", e.stdout.String(), p03qPlanned, c.want)
			}
			if !strings.Contains(e.stdout.String(), "] ready     qwen3-8b is ready\n") {
				t.Errorf("the deploy didn't finish:\n%s", e.stdout.String())
			}
		})
	}
}

func TestDeployQuotaPreflightRefusesAtZero(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{nil, "podserve: cannot serve Qwen/Qwen3-8B: project my-project has no PREEMPTIBLE_NVIDIA_L4_GPUS quota in us-central1 (limit 0); request it, or try on-demand with --spot=false (NO_GPU_QUOTA)\n"},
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

func TestDeployDryRunSkipsThePreflight(t *testing.T) {
	e := newEnv(t, false)
	e.regionsFixture = "regions-zero.json"
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B", "--dry-run"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	if len(e.outputs) != 0 {
		t.Errorf("--dry-run ran gcloud: %v", e.outputs)
	}
}

// A refusal or NOT_DEPLOYABLE comes from planning, before the preflight.
func TestDeployNotDeployableRunsNoGcloud(t *testing.T) {
	e := newEnv(t, false)
	if code := e.run("deploy", "hf://Qwen/Qwen3-235B-A22B"); code != 3 {
		t.Fatalf("exit %d", code)
	}
	if len(e.outputs) != 0 {
		t.Errorf("gcloud runs %v", e.outputs)
	}
}
