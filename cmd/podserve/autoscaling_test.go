package main

// Parked spine test (P05 T2) for T15: `git mv` it to cmd/podserve/autoscaling_test.go, unchanged.
// `podserve deploy` on a model that scales with its traffic (docs/design/cli.md "The autoscaling
// flags", "Quota preflight", "Deploying a model that sleeps"; P05 AC1, D4, D17), and T16b's edge: a
// first read at stage `fetch` whose fetch is already final.

import (
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
)

// The three flags go into spec.autoscaling, with Default's values for the ones left out.
func TestDeployAutoscalingFlags(t *testing.T) {
	n := func(v int32) *int32 { return &v }
	for name, c := range map[string]struct {
		args []string
		want *v1alpha1.AutoscalingSpec
	}{
		"none":               {nil, nil},
		"all three":          {[]string{"--min-replicas", "0", "--max-replicas", "3", "--idle-after", "5m"}, &v1alpha1.AutoscalingSpec{MinReplicas: n(0), MaxReplicas: 3, IdleAfter: "5m"}},
		"sleep, default 15m": {[]string{"--min-replicas", "0", "--max-replicas", "1"}, &v1alpha1.AutoscalingSpec{MinReplicas: n(0), MaxReplicas: 1, IdleAfter: "15m"}},
		"a maximum only":     {[]string{"--max-replicas", "4"}, &v1alpha1.AutoscalingSpec{MinReplicas: n(1), MaxReplicas: 4}},
		"two to four":        {[]string{"--min-replicas", "2", "--max-replicas", "4"}, &v1alpha1.AutoscalingSpec{MinReplicas: n(2), MaxReplicas: 4}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, false)
			readyScript(t, e, "qwen3-8b")
			if code := e.run(append([]string{"deploy", "hf://Qwen/Qwen3-8B"}, c.args...)...); code != 0 {
				t.Fatalf("exit %d\n%s", code, e.stderr.String())
			}
			got := modelOf(t, e, "qwen3-8b").Spec.Autoscaling
			if c.want == nil {
				if got != nil {
					t.Errorf("spec.autoscaling is %+v without any of its flags", got)
				}
				return
			}
			if got == nil || got.MinReplicas == nil || *got.MinReplicas != *c.want.MinReplicas ||
				got.MaxReplicas != c.want.MaxReplicas || got.IdleAfter != c.want.IdleAfter {
				t.Errorf("spec.autoscaling is %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestDeployAutoscalingFlagsRefused(t *testing.T) {
	const both = "podserve: --replicas sets a fixed count; it cannot be combined with --min-replicas, --max-replicas, --idle-after or --warm-node\n"
	const file = "podserve: -f FILE cannot be combined with SOURCE or spec flags\n"
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"--replicas with a maximum":     {[]string{"hf://Qwen/Qwen3-8B", "--replicas", "1", "--max-replicas", "3"}, both},
		"--replicas with a minimum":     {[]string{"hf://Qwen/Qwen3-8B", "--replicas", "2", "--min-replicas", "0"}, both},
		"--replicas with an idle time":  {[]string{"hf://Qwen/Qwen3-8B", "--replicas", "2", "--idle-after", "5m"}, both},
		"-f with a minimum":             {[]string{"-f", "model.yaml", "--min-replicas", "0"}, file},
		"-f with a maximum":             {[]string{"-f", "model.yaml", "--max-replicas", "3"}, file},
		"-f with an idle time":          {[]string{"-f", "model.yaml", "--idle-after", "5m"}, file},
		"a minimum without its maximum": {[]string{"hf://Qwen/Qwen3-8B", "--min-replicas", "0"}, "podserve: invalid spec: spec.autoscaling.maxReplicas: required, between 1 and 8\n"},
		"an idle time that isn't one": {[]string{"hf://Qwen/Qwen3-8B", "--min-replicas", "0", "--max-replicas", "3", "--idle-after", "soon"},
			"podserve: invalid spec: spec.autoscaling.idleAfter: must be a duration from 5m to 24h, such as 15m\n"},
		"a reserved name": {[]string{"hf://Qwen/Qwen3-8B", "--name", "podserve-router"},
			"podserve: invalid spec: metadata.name: must not start with \"podserve-\" (podserve's own objects use those names)\n"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, false)
			if code := e.run(append([]string{"deploy"}, c.args...)...); code != 2 || e.stderr.String() != c.want {
				t.Errorf("exit %d stderr\n got: %q\nwant: %q", code, e.stderr.String(), c.want)
			}
			if len(e.outputs) != 0 {
				t.Errorf("refused before anything else runs, but it ran %v", e.outputs)
			}
		})
	}
}

// The quota counts the most GPUs the model can use: its maximum, not spec.replicas. The fixture's spot
// L4 limit is the same TestDeployQuotaPreflightV02 uses.
func TestDeployQuotaCountsTheMaximum(t *testing.T) {
	e := newEnv(t, false)
	e.output = func(string, ...string) ([]byte, []byte, error) {
		return []byte(`{"quotas":[{"metric":"PREEMPTIBLE_NVIDIA_L4_GPUS","limit":4.0,"usage":2.0},{"metric":"NVIDIA_L4_GPUS","limit":4.0,"usage":0.0}]}`), nil, nil
	}
	readyScript(t, e, "qwen3-8b")
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B", "--min-replicas", "0", "--max-replicas", "3"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	want := "warning: quota: spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-project: limit 4, in use 2, free 2, need 3 (short by 1)\n"
	if !strings.Contains(e.stdout.String(), want) {
		t.Errorf("stdout has no %q:\n%s", want, e.stdout.String())
	}
}

// kindsOf lists a --dry-run's documents as Kind/name.
func kindsOf(t *testing.T, out string) []string {
	t.Helper()
	_, docs, ok := strings.Cut(out, "\n") // after the Planned: line
	if !ok {
		t.Fatalf("no documents in %q", out)
	}
	var kinds []string
	for _, doc := range strings.Split(docs, "\n---\n") {
		var o struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(strings.TrimPrefix(doc, "---\n")), &o); err != nil {
			t.Fatal(err)
		}
		if o.Kind != "" {
			kinds = append(kinds, o.Kind+"/"+o.Metadata.Name)
		}
	}
	return kinds
}

func TestDeployDryRunPrintsTheAutoscalingObjects(t *testing.T) {
	const scaling = "PodMonitoring/qwen3-8b AutoscalingMetric/qwen3-8b HorizontalPodAutoscaler/qwen3-8b InferencePool/qwen3-8b"
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"scales out":             {[]string{"--min-replicas", "0", "--max-replicas", "3"}, scaling},
		"sleeps, at most one":    {[]string{"--min-replicas", "0", "--max-replicas", "1"}, "PodMonitoring/qwen3-8b InferencePool/qwen3-8b"},
		"a fixed count":          {nil, "PodMonitoring/qwen3-8b InferencePool/qwen3-8b"},
		"a maximum at its floor": {[]string{"--min-replicas", "2", "--max-replicas", "2"}, "PodMonitoring/qwen3-8b InferencePool/qwen3-8b"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, false)
			if code := e.run(append([]string{"deploy", "hf://Qwen/Qwen3-8B", "--dry-run"}, c.args...)...); code != 0 {
				t.Fatalf("exit %d\n%s", code, e.stderr.String())
			}
			if got := strings.Join(kindsOf(t, e.stdout.String()), " "); !strings.Contains(got, c.want) {
				t.Errorf("documents\n got: %s\nwant: … %s …", got, c.want)
			}
		})
	}
}

// deploy means "make it serve": an unchanged spec restarts a sleeping model (D17).
func TestDeployStartsASleepingModel(t *testing.T) {
	args := []string{"deploy", "hf://Qwen/Qwen3-8B", "--min-replicas", "0", "--max-replicas", "3"}
	for name, c := range map[string]struct {
		asleep   step
		restarts bool
	}{
		"Idle":       {stage(v1alpha1.PhaseIdle, v1alpha1.StageIdle, "", ""), true},
		"going idle": {stage(v1alpha1.PhaseReady, v1alpha1.StageReady, v1alpha1.ReasonGoingIdle, "no requests for 15m"), true},
		"Ready":      {stage(v1alpha1.PhaseReady, v1alpha1.StageReady, "", ""), false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, false)
			e.advance = true
			readyScript(t, e, "qwen3-8b")
			if code := e.run(args...); code != 0 {
				t.Fatalf("first deploy: exit %d\n%s", code, e.stderr.String())
			}
			e.sleeps = 0
			operatorScript(t, e, "qwen3-8b", c.asleep)
			e.deps().Sleep(time.Second)
			gen := modelOf(t, e, "qwen3-8b").Generation

			e.sleeps = 0
			readyScript(t, e, "qwen3-8b")
			if code := e.run(args...); code != 0 {
				t.Fatalf("redeploy: exit %d\n%s", code, e.stderr.String())
			}
			ms := modelOf(t, e, "qwen3-8b")
			if got := ms.Annotations[v1alpha1.AnnotationRestartedAt] != ""; got != c.restarts {
				t.Errorf("restarted-at set: %v, want %v", got, c.restarts)
			}
			if ms.Generation != gen {
				t.Errorf("an unchanged spec keeps the generation: %d -> %d", gen, ms.Generation)
			}
			if !strings.Contains(e.stdout.String(), "qwen3-8b is ready\nEndpoint (in the VPC): ") {
				t.Errorf("it follows the model to Ready:\n%s", e.stdout.String())
			}
		})
	}
}

// deploy of a model that is already waking follows the wake; one that runs out of time ends Idle.
func TestDeployFollowsAWakeThatTimesOut(t *testing.T) {
	for name, c := range map[string]struct{ reason, message, want string }{
		"with a reason": {"FailedScaleUp", "GCE out of resources",
			"podserve: qwen3-8b went back to sleep: it was not ready in time (FailedScaleUp: GCE out of resources); run podserve deploy again to start it\n"},
		"without one": {"", "",
			"podserve: qwen3-8b went back to sleep: it was not ready in time; run podserve deploy again to start it\n"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, false)
			e.advance = true
			operatorScript(t, e, "qwen3-8b",
				begin(v1alpha1.PhaseDeploying, v1alpha1.StageNode),
				stage(v1alpha1.PhaseIdle, v1alpha1.StageIdle, c.reason, c.message))
			code := e.run("deploy", "hf://Qwen/Qwen3-8B", "--min-replicas", "0", "--max-replicas", "3")
			if code != 5 || e.stderr.String() != c.want {
				t.Errorf("exit %d stderr\n got: %q\nwant: %q", code, e.stderr.String(), c.want)
			}
		})
	}
}

// T16b's edge: deploy's first read of the model is at stage `fetch` with the fetch already final. Both
// fetch lines print, in order, before the next stage's.
func TestDeployFirstReadAtAFinishedFetch(t *testing.T) {
	for outcome, text := range map[v1alpha1.FetchOutcome]string{
		v1alpha1.FetchCopied: "done", v1alpha1.FetchCached: "cached", v1alpha1.FetchReused: "cached",
	} {
		t.Run(string(outcome), func(t *testing.T) {
			e := newEnv(t, false)
			operatorScript(t, e, "qwen3-8b",
				func(ms *v1alpha1.ModelService, attempt func() *v1alpha1.Attempt) {
					begin(v1alpha1.PhaseCaching, v1alpha1.StageFetch)(ms, attempt)
					ms.Status.Fetch = &v1alpha1.FetchStatus{Outcome: outcome}
				},
				stage(v1alpha1.PhaseDeploying, v1alpha1.StageNode, "", ""),
				ready(),
			)
			if code := e.run("deploy", "hf://Qwen/Qwen3-8B"); code != 0 {
				t.Fatalf("exit %d\n%s", code, e.stderr.String())
			}
			want := plannedLine + recordLine + fetchLine + "[0:00] fetch     " + text + "\n" + nodeLine + readyTail
			if e.stdout.String() != want {
				t.Errorf("stdout\n got:\n%s\nwant:\n%s", e.stdout.String(), want)
			}
		})
	}
}

// A Ready model's status can carry a reason: that of a pod above its floor. deploy prints none of it: the
// model serves, and the reason is not what deploy was waiting for.
func TestDeployDoesNotPrintAReadyModelsReason(t *testing.T) {
	e := newEnv(t, false)
	operatorScript(t, e, "qwen3-8b",
		begin(v1alpha1.PhaseDeploying, v1alpha1.StageRoute),
		func(ms *v1alpha1.ModelService, attempt func() *v1alpha1.Attempt) {
			ready()(ms, attempt)
			ms.Status.Reason = "NotTriggerScaleUp"
			ms.Status.ReasonMessage = "Pod didn't trigger scale-up: 3 in backoff after failed scale-up"
		})
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B", "--min-replicas", "1", "--max-replicas", "3"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	out := e.stdout.String()
	if strings.Contains(out, "NotTriggerScaleUp") || !strings.Contains(out, "qwen3-8b is ready\nEndpoint (in the VPC): ") {
		t.Errorf("want the ready line, then the endpoint, with no reason between them:\n%s", out)
	}
}
