package main

// Parked spine test (P03, after T19) for T16b: `git mv` it to cmd/podserve/deploy_fetch_line_test.go,
// unchanged. Found live in T19: the operator writes the fetch's outcome and the next stage in one
// status write, and `deploy` printed the stage's line before the second fetch line
// ("[2:08] node …" then "[2:08] fetch     cached"). And a deploy of a model already Ready printed
// "fetch     done" after its ready line. docs/design/cli.md, "Steps": the second fetch line comes
// before the next stage's line, and "A model already `Ready` for this attempt prints only its
// `ready` line and the endpoint lines."

import (
	"testing"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
)

const (
	nodeLine  = "[0:00] node      waiting for a GPU node (1x nvidia-l4, spot)\n"
	readyTail = "[0:00] ready     qwen3-8b is ready\n" +
		"Endpoint (in the VPC): http://10.10.0.5/v1 (model \"Qwen/Qwen3-8B\")\n" +
		"Try it: podserve port-forward   then   curl localhost:8000/v1/models\n"
)

// fetchedAndOn is one status write that records the fetch's outcome and moves on to the node stage,
// as the operator does (operator.md, step 6 then 7 in one pass).
func fetchedAndOn(outcome v1alpha1.FetchOutcome) step {
	return set(func(st *v1alpha1.ModelServiceStatus) {
		st.Fetch = &v1alpha1.FetchStatus{Outcome: outcome}
		st.Phase, st.Stage, st.Reason, st.ReasonMessage = v1alpha1.PhaseDeploying, v1alpha1.StageNode, "", ""
	})
}

func TestDeployV02SecondFetchLineComesFirst(t *testing.T) {
	for _, c := range []struct {
		outcome v1alpha1.FetchOutcome
		text    string
	}{
		{v1alpha1.FetchCopied, "done"},
		{v1alpha1.FetchCached, "cached"},
		{v1alpha1.FetchReused, "cached"},
	} {
		t.Run(string(c.outcome), func(t *testing.T) {
			e := newEnv(t, false)
			operatorScript(t, e, "qwen3-8b",
				begin(v1alpha1.PhaseCaching, v1alpha1.StageFetch),
				fetchedAndOn(c.outcome),
				ready(),
			)
			if code := e.run("deploy", "hf://Qwen/Qwen3-8B"); code != 0 {
				t.Fatalf("exit %d\n%s", code, e.stderr.String())
			}
			want := plannedLine + recordLine + fetchLine + "[0:00] fetch     " + c.text + "\n" + nodeLine + readyTail
			if e.stdout.String() != want {
				t.Errorf("stdout\n got:\n%s\nwant:\n%s", e.stdout.String(), want)
			}
		})
	}
}

func TestDeployV02AlreadyReadyPrintsOnlyReady(t *testing.T) {
	e := newEnv(t, false)
	operatorScript(t, e, "qwen3-8b",
		begin(v1alpha1.PhaseCaching, v1alpha1.StageFetch),
		fetchedAndOn(v1alpha1.FetchCopied),
		ready(),
	)
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B"); code != 0 {
		t.Fatalf("first deploy: exit %d\n%s", code, e.stderr.String())
	}

	// The same spec again: the model is Ready for this attempt (same generation, no restart), so
	// the first read is the end of it.
	e.onSleep = nil
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B"); code != 0 {
		t.Fatalf("second deploy: exit %d\n%s", code, e.stderr.String())
	}
	if want := plannedLine + recordLine + readyTail; e.stdout.String() != want {
		t.Errorf("stdout\n got:\n%s\nwant:\n%s", e.stdout.String(), want)
	}
}
