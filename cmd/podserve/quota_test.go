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
		{"plan", "hf://openai/whisper-large-v3-turbo"},
		{"plan", "hf://llamafactory/tiny-random-Llama-3-lora", "--base", "hf://Qwen/Qwen3-8B", "-o", "json"},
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

const p03qPlanned = "Planned: 1x nvidia-l4, tensor-parallel 1, context 18432 (Qwen/Qwen3-8B @ b968826d9c46)\n"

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
