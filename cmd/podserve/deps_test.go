package main

// Spine tests (P02 T2) for the CLI's shared client config and D-033's warning filter; P03 T1 adds
// deps.Output's.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// The filter is installed on the config both clients are built from, so a test of the filter alone
// can't pass while the CLI still prints Autopilot's warnings.
func TestRestConfigInstallsTheWarningFilter(t *testing.T) {
	dir := t.TempDir()
	kubeconfig := filepath.Join(dir, "config")
	os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "https://127.0.0.1:1"}}]
users: [{name: u, user: {token: t}}]
contexts: [{name: x, context: {cluster: c, user: u}}]
current-context: x
`), 0o600)
	t.Setenv("KUBECONFIG", kubeconfig)
	var stderr bytes.Buffer
	cfg, err := restConfig(&stderr)
	if err != nil {
		t.Fatal(err)
	}
	h, ok := cfg.WarningHandler.(autopilotWarnings)
	if !ok {
		t.Fatalf("WarningHandler is %T, want autopilotWarnings", cfg.WarningHandler)
	}
	if h.w != &stderr {
		t.Error("the filter doesn't write to the given stderr")
	}
}

func TestAutopilotWarningsAreDropped(t *testing.T) {
	var out bytes.Buffer
	h := autopilotWarnings{w: &out}
	// recorded live on GKE Autopilot in P01 T11 (t11-live/deploy-stage-lines.txt)
	h.HandleWarningHeader(299, "", "autopilot-workload-defaulter:Autopilot added tolerations matching: cloud.google.com/gke-spot")
	h.HandleWarningHeader(299, "", "autopilot-default-resources-mutator:Autopilot updated Deployment podserve/qwen3-8b: defaulted unspecified 'nvidia.com/gpu' resource for containers [vllm] (see http://g.co/gke/autopilot-defaults).")
	if out.Len() != 0 {
		t.Errorf("Autopilot's warnings got through:\n%s", out.String())
	}
	h.HandleWarningHeader(299, "", "apps/v1beta1 Deployment is deprecated")
	if out.String() != "Warning: apps/v1beta1 Deployment is deprecated\n" {
		t.Errorf("other warnings must still print, got %q", out.String())
	}
}

// The quota check's gcloud runs (P03 T1, D3) can never prompt or hang: deps.Output closes stdin,
// kills the command at its timeout, and says which of the two failures it was.
func TestOutputClosesStdin(t *testing.T) {
	// Give the process a stdin with an answer waiting: a command that inherited it would read it.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	w.WriteString("y\n")
	w.Close()
	saved := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = saved; r.Close() })
	// cat copies stdin until EOF: with stdin closed it returns at once, with nothing.
	stdout, stderr, err := runOutput(context.Background(), 5*time.Second, "cat")
	if err != nil || len(stdout) != 0 || len(stderr) != 0 {
		t.Errorf("cat: stdout %q stderr %q err %v", stdout, stderr, err)
	}
}

func TestOutputCapturesBothStreams(t *testing.T) {
	stdout, stderr, err := runOutput(context.Background(), 5*time.Second, "sh", "-c", "echo out; echo err >&2; exit 3")
	var exitErr *exec.ExitError
	if string(stdout) != "out\n" || string(stderr) != "err\n" || !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Errorf("stdout %q stderr %q err %v", stdout, stderr, err)
	}
}

func TestOutputTimesOut(t *testing.T) {
	start := time.Now()
	_, _, err := runOutput(context.Background(), 200*time.Millisecond, "sleep", "10")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err %v, want one wrapping context.DeadlineExceeded", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("returned after %s; the timeout was 200ms", took)
	}
}

func TestOutputMissingCommand(t *testing.T) {
	_, _, err := runOutput(context.Background(), 5*time.Second, "podserve-no-such-command")
	if !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("err %v, want one wrapping exec.ErrNotFound", err)
	}
}
