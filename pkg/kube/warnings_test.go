package kube_test

// Parked spine test (P04 T1) for P04 T4: `git mv` it to pkg/kube/warnings_test.go, unchanged.
// D-033's rule for the API server's warnings, shared by the CLI and the operator, and the operator's
// handler, which logs the warnings it keeps as JSON lines (docs/design/operator.md, "Logs"; D4).

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/ryanymt/podserve/pkg/kube"
)

// The texts are GKE Autopilot's, recorded live in P01 T11.
const (
	wTolerations = "autopilot-workload-defaulter:Autopilot added tolerations matching: cloud.google.com/gke-spot"
	wResources   = "autopilot-default-resources-mutator:Autopilot updated Deployment podserve/qwen3-8b: defaulted unspecified 'nvidia.com/gpu' resource for containers [vllm] (see http://g.co/gke/autopilot-defaults)."
	wDeprecated  = "apps/v1beta1 Deployment is deprecated"
)

func TestKeepWarning(t *testing.T) {
	for _, c := range []struct {
		code int
		text string
		want bool
	}{
		{299, wDeprecated, true},
		{299, "the autopilot-workload-defaulter is only named here", true},
		{299, wTolerations, false},
		{299, wResources, false},
		{299, "", false},
		{199, wDeprecated, false},
	} {
		if got := kube.KeepWarning(c.code, c.text); got != c.want {
			t.Errorf("KeepWarning(%d, %q) = %v, want %v", c.code, c.text, got, c.want)
		}
	}
}

func TestLogWarnings(t *testing.T) {
	var out bytes.Buffer
	h := kube.LogWarnings(slog.New(slog.NewJSONHandler(&out, nil)))
	h.HandleWarningHeader(299, "-", wTolerations)
	h.HandleWarningHeader(299, "-", wResources)
	h.HandleWarningHeader(299, "-", "")
	h.HandleWarningHeader(199, "-", wDeprecated)
	if out.Len() != 0 {
		t.Errorf("these warnings must be dropped:\n%s", out.String())
	}
	h.HandleWarningHeader(299, "-", wDeprecated)
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("want one line per warning, got %d:\n%s", len(lines), out.String())
	}
	var line map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &line); err != nil {
		t.Fatalf("not JSON: %v: %s", err, lines[0])
	}
	if line["level"] != "WARN" || line["msg"] != "api warning" || line["warning"] != wDeprecated {
		t.Errorf(`want level WARN, msg "api warning" and the text as "warning", got %s`, lines[0])
	}
}
