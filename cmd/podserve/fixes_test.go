package main

// Parked spine test (P03 T1) for P03 T4: `git mv` it to cmd/podserve/fixes_test.go, unchanged. The
// public v0.1.1 validation's CLI findings, as docs/design/cli.md now says:
//   - F1: `status` of a model being fetched (phase Pending or Caching) shows the fetch stage;
//   - F4: an unknown `-o` exits 2 before anything runs, and a derived name always fits
//     metadata.name.
// Helpers are prefixed p03f.

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
)

// p03fRecord seeds a qwen3-8b record with phase and message, the way deploy writes it before the
// fetch: a resolved revision and a profile, no endpoint, and no Deployment.
func p03fRecord(t *testing.T, e *env, phase v1alpha1.Phase, message string) {
	t.Helper()
	one, yes := int32(1), true
	ms := &v1alpha1.ModelService{}
	ms.APIVersion, ms.Kind = "podserve.dev/v1alpha1", "ModelService"
	ms.Name, ms.Namespace = "qwen3-8b", "podserve"
	ms.Spec = v1alpha1.ModelServiceSpec{
		Model:           v1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-8B", Revision: "main"},
		ServedModelName: "Qwen/Qwen3-8B",
		Accelerator:     v1alpha1.AcceleratorSpec{Type: "auto", Spot: &yes},
		Engine:          v1alpha1.EngineSpec{GPUMemoryPercent: 90},
		Replicas:        &one,
	}
	kc := &kube.Client{Dynamic: e.cluster}
	ctx := context.Background()
	if _, err := kc.ApplyRecord(ctx, ms); err != nil {
		t.Fatal(err)
	}
	if err := kc.UpdateStatus(ctx, "qwen3-8b", v1alpha1.ModelServiceStatus{
		Phase:            phase,
		Message:          message,
		ResolvedRevision: "b968826d9c46dd6066d109eabc6255188de91218",
		Profile:          &v1alpha1.ProfileStatus{GPUType: "nvidia-l4", GPUCount: 1, MachineType: "g2-standard-8", TensorParallelSize: 1},
	}); err != nil {
		t.Fatal(err)
	}
}

// ---- F1: status while fetching -------------------------------------------------------------------

// ---- F4: -o ---------------------------------------------------------------------------------------

func TestUnknownOutputFormat(t *testing.T) {
	for _, args := range [][]string{
		{"plan", "hf://Qwen/Qwen3-8B", "-o", "yaml"},
		{"plan", "hf://Qwen/Qwen3-8B", "--output=yaml"},
		{"list", "-o", "yaml"},
		{"status", "qwen3-8b", "-o", "yaml"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			e := newEnv(t, false)
			code := e.run(args...)
			if code != 2 || e.stderr.String() != "podserve: unknown output format yaml; want text or json\n" || e.stdout.Len() != 0 {
				t.Errorf("exit %d, stdout %q, stderr %q", code, e.stdout.String(), e.stderr.String())
			}
			if n := len(e.cluster.Actions()); n != 0 || len(e.outputs) != 0 || len(e.execs) != 0 {
				t.Errorf("ran something first: %d cluster actions, gcloud %v, execs %v", n, e.outputs, e.execs)
			}
		})
	}
	// the two known values still work, upper case is not one of them
	e := newEnv(t, false)
	if code := e.run("list", "-o", "JSON"); code != 2 {
		t.Errorf("-o JSON: exit %d, want 2", code)
	}
	if code := e.run("list", "-o", "json"); code != 0 {
		t.Errorf("-o json: exit %d", code)
	}
	if code := e.run("list", "-o", "text"); code != 0 {
		t.Errorf("-o text: exit %d", code)
	}
}

// ---- F4: derived names ----------------------------------------------------------------------------

var p03fNameRE = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)

func TestDerivedName(t *testing.T) {
	cases := []struct{ repo, want string }{
		{"Qwen/Qwen3-8B", "qwen3-8b"},
		{"meta-llama/Llama-3.1-8B-Instruct", "llama-3-1-8b-instruct"},
		{"org/3B-model", "m-3b-model"},
		{"org/__Model__", "model"},
		{"org/___", "m"},
		// over 40 with '-' at index 39: cut, then trim the '-' the cut left at the end
		{"org/" + strings.Repeat("a", 39) + "-" + strings.Repeat("b", 10), strings.Repeat("a", 39)},
		// a leading digit and over 40: the m- prefix counts within the 40
		{"org/1" + strings.Repeat("x", 50), "m-1" + strings.Repeat("x", 37)},
		// a leading digit, and the cut after the prefix lands on a '-'
		{"org/9" + strings.Repeat("q", 36) + "-rr", "m-9" + strings.Repeat("q", 36)},
		// exactly 40 stays whole
		{"org/" + strings.Repeat("c", 40), strings.Repeat("c", 40)},
	}
	for _, c := range cases {
		got := derivedName(c.repo)
		if got != c.want {
			t.Errorf("derivedName(%q) = %q, want %q", c.repo, got, c.want)
		}
		if len(got) > 40 || !p03fNameRE.MatchString(got) {
			t.Errorf("derivedName(%q) = %q does not fit metadata.name", c.repo, got)
		}
	}
}

// The derived name passes the spec's validation, so `deploy` of such a model needs no --name.
func TestDerivedNamePassesValidation(t *testing.T) {
	ms := &v1alpha1.ModelService{}
	ms.Name = derivedName("org/7" + strings.Repeat("b", 60))
	ms.Spec.Model.Source = "hf://org/model"
	v1alpha1.Default(ms)
	if errs := v1alpha1.Validate(ms); len(errs) != 0 {
		t.Errorf("%q: %v", ms.Name, errs)
	}
}
