package main

// Parked spine test (P06 K42, the pre-live review's m7) for T23: `git mv` it to
// cmd/podserve/deploy_snapshot_stage_test.go, unchanged. The stage `snapshot` (v0.4) has a line of its own in
// deploy's steps, like every stage (docs/design/cli.md, "Steps"): its text, not the stage's name again.

import (
	"strings"
	"testing"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
)

func TestDeploySnapshotStageLine(t *testing.T) {
	e := newEnv(t, false)
	setPodSnapshots(t, e, "false")
	operatorScript(t, e, "qwen3-8b",
		begin(v1alpha1.PhaseCaching, v1alpha1.StageFetch),
		fetched(v1alpha1.FetchCopied),
		stage(v1alpha1.PhaseDeploying, v1alpha1.StageNode, "", ""),
		stage(v1alpha1.PhaseDeploying, v1alpha1.StageImage, "", ""),
		stage(v1alpha1.PhaseDeploying, v1alpha1.StageLoading, "", ""),
		stage(v1alpha1.PhaseDeploying, v1alpha1.StageSnapshot, "", ""),
		ready(),
	)
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B", "--snapshots"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	out := e.stdout.String()
	if !strings.Contains(out, "[0:00] snapshot  saving a Pod snapshot of the started model\n") {
		t.Errorf("no snapshot stage line with its text in\n%s", out)
	}
	if strings.Contains(out, "snapshot  snapshot") {
		t.Errorf("the snapshot stage printed its own name as its text:\n%s", out)
	}
}
