package v1alpha1_test

// P06 T2 (spine): v0.4 owns the CUDA graph sizes (docs/design/modelservice.md rule 4; P06 D11), so a
// spec that sets them in extraArgs is refused rather than doubled.

import (
	"testing"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
)

func TestGraphSizesAreOwned(t *testing.T) {
	for arg, want := range map[string]string{
		"--cudagraph-capture-sizes":   "sets --cudagraph-capture-sizes, which podserve owns",
		"--cudagraph_capture_sizes=8": "sets --cudagraph_capture_sizes, which podserve owns",
		"--cudagraph-capture":         "abbreviates --cudagraph-capture-sizes, which podserve owns",
		"--cudagraph-capture-sizes-x": "",
		"--compilation-config":        "",
	} {
		ms := &v1alpha1.ModelService{}
		ms.Name = "m"
		ms.Spec.Model.Source = "hf://Qwen/Qwen3-8B"
		v1alpha1.Default(ms)
		ms.Spec.Engine.ExtraArgs = []string{arg, "1"}
		errs := v1alpha1.Validate(ms)
		got := ""
		if len(errs) == 1 && errs[0].Path == "spec.engine.extraArgs[0]" {
			got = errs[0].Message
		} else if len(errs) > 0 {
			got = errs[0].Error()
		}
		if got != want {
			t.Errorf("%s: got %q, want %q", arg, got, want)
		}
	}
}
