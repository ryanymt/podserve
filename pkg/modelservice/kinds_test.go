package modelservice_test

// Parked spine test (P07 T2) for T6: `git mv` it to pkg/modelservice/kinds_test.go, unchanged. What the CLI
// and the operator share about a model's kind (docs/design/modelservice.md "Kinds"): the request carries the
// task and leaves the parser alone when the spec sets one, the status keeps the kind, the format and the
// parser, and snapshots asked for on another kind are refused.

import (
	"testing"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/profile"
)

func TestRequestCarriesTheTask(t *testing.T) {
	for _, task := range []v1alpha1.ModelTask{v1alpha1.TaskAuto, v1alpha1.TaskGenerate, v1alpha1.TaskEmbed, v1alpha1.TaskRerank} {
		ms := &v1alpha1.ModelService{}
		ms.Spec.Model.Task = task
		if got := modelservice.RequestFor(ms, true); got.Task != string(task) || got.NoToolParser || !got.HasToken {
			t.Errorf("task %q: request %+v", task, got)
		}
	}
}

// Every form validation.go accepts for a tool-calling flag turns podserve's own choice off.
func TestRequestLeavesToolCallingToTheSpec(t *testing.T) {
	for _, args := range [][]string{
		{"--tool-call-parser=hermes"},
		{"--tool-call-parser", "hermes"},
		{"--enable-auto-tool-choice"},
		{"--seed=1", "--enable-auto-tool-choice", "--tool-call-parser=pythonic"},
	} {
		ms := &v1alpha1.ModelService{}
		ms.Spec.Engine.ExtraArgs = args
		if !modelservice.RequestFor(ms, false).NoToolParser {
			t.Errorf("%q: podserve would still choose a parser", args)
		}
	}
	ms := &v1alpha1.ModelService{}
	ms.Spec.Engine.ExtraArgs = []string{"--seed=1", "--max-num-seqs", "32"}
	if modelservice.RequestFor(ms, false).NoToolParser {
		t.Error("arguments that set no tool calling turned podserve's choice off")
	}
}

func TestStatusKeepsTheKind(t *testing.T) {
	got := modelservice.ProfileStatus(profile.Result{Kind: profile.KindText, Quantization: "awq 4-bit", ToolParser: "hermes"})
	if got.Kind != "text" || got.Quantization != "awq 4-bit" || got.ToolCallParser != "hermes" {
		t.Errorf("text: %+v", got)
	}
	got = modelservice.ProfileStatus(profile.Result{Kind: profile.KindEmbed})
	if got.Kind != "embed" || got.Quantization != "" || got.ToolCallParser != "" {
		t.Errorf("embed: %+v", got)
	}
}

func TestSnapshotsAreForTextOnly(t *testing.T) {
	on := true
	asked, unset := &v1alpha1.ModelService{}, &v1alpha1.ModelService{}
	asked.Spec.Snapshots = &on
	for _, kind := range []profile.Kind{profile.KindVision, profile.KindEmbed, profile.KindRerank} {
		// Two GPUs as well: the kind is what the user hears about first.
		for _, gpus := range []int{1, 2} {
			res := profile.Result{Kind: kind, GPUType: "nvidia-l4", GPUCount: gpus, TensorParallelSize: gpus, Deployable: true}
			r := modelservice.SnapshotsRefusal(asked, res)
			want := "cannot serve o/m: spec.snapshots: podserve snapshots text-generation models only, and this one is served as " +
				string(kind) + " (SNAPSHOTS_TEXT_ONLY)"
			if r == nil || r.Line("o/m") != want || r.Code != modelservice.SnapshotsTextOnlyCode {
				t.Errorf("%s on %d: %+v, want %q", kind, gpus, r, want)
			}
			if r := modelservice.SnapshotsRefusal(unset, res); r != nil {
				t.Errorf("%s on %d, not asked for: refused, %+v", kind, gpus, r)
			}
		}
	}
	if r := modelservice.SnapshotsRefusal(asked, profile.Result{Kind: profile.KindText, GPUCount: 1, TensorParallelSize: 1}); r != nil {
		t.Errorf("text on one GPU: refused, %+v", r)
	}
}
