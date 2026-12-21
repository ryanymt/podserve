package main

// Parked spine test (P06 T20) for T21b: `git mv` it to cmd/podserve/deploy_snapshots_test.go, unchanged.
// deploy's --snapshots, its --dry-run's PodSnapshotPolicy, the refusals of a model on more than one GPU,
// and status's engine (docs/design/cli.md "podserve deploy", "--dry-run", "podserve status";
// modelservice.md rule 7; P06 D2, D8, K34, K35).

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

// --snapshots sets spec.snapshots only when it is given: unset, the model takes the platform's default.
func TestDeploySnapshotsFlag(t *testing.T) {
	yes, no := true, false
	for name, c := range map[string]struct {
		args []string
		want *bool
	}{
		"asked for":    {[]string{"--snapshots"}, &yes},
		"turned off":   {[]string{"--snapshots=false"}, &no},
		"not given":    {nil, nil},
		"with scaling": {[]string{"--min-replicas", "0", "--max-replicas", "1", "--snapshots=true"}, &yes},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, false)
			readyScript(t, e, "qwen3-8b")
			if code := e.run(append([]string{"deploy", "hf://Qwen/Qwen3-8B"}, c.args...)...); code != 0 {
				t.Fatalf("exit %d\n%s", code, e.stderr.String())
			}
			got := modelOf(t, e, "qwen3-8b").Spec.Snapshots
			if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
				t.Errorf("spec.snapshots = %v, want %v", deref(got), deref(c.want))
			}
		})
	}
}

func deref(b *bool) string {
	if b == nil {
		return "unset"
	}
	if *b {
		return "true"
	}
	return "false"
}

func TestDeploySnapshotsRefused(t *testing.T) {
	for name, c := range map[string]struct {
		args []string
		code int
		want string
	}{
		"with -f": {[]string{"-f", "model.yaml", "--snapshots"}, 2,
			"podserve: -f FILE cannot be combined with SOURCE or spec flags\n"},
		"two GPUs asked for": {[]string{"hf://Qwen/Qwen3-8B", "--gpu", "nvidia-l4", "--gpus", "2", "--snapshots"}, 2,
			"podserve: invalid spec: spec.snapshots: needs one GPU: GKE can't snapshot a model on more than one (spec.accelerator.count is 2)\n"},
		"two GPUs planned": {[]string{"hf://Qwen/Qwen3-14B", "--snapshots"}, 3,
			"podserve: cannot serve Qwen/Qwen3-14B: spec.snapshots: GKE can't snapshot a model on more than one GPU, and the plan puts this one on 2 (SNAPSHOTS_NEED_ONE_GPU)\n"},
		"two GPUs planned, dry run": {[]string{"hf://Qwen/Qwen3-14B", "--snapshots", "--dry-run"}, 3,
			"podserve: cannot serve Qwen/Qwen3-14B: spec.snapshots: GKE can't snapshot a model on more than one GPU, and the plan puts this one on 2 (SNAPSHOTS_NEED_ONE_GPU)\n"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, false)
			if code := e.run(append([]string{"deploy"}, c.args...)...); code != c.code || e.stderr.String() != c.want {
				t.Errorf("exit %d stderr\n got: %q\nwant: %d, %q", code, e.stderr.String(), c.code, c.want)
			}
			if len(e.outputs) != 0 {
				t.Errorf("refused before the preflight, but gcloud ran %v", e.outputs)
			}
			if _, err := e.cluster.Get(kube.ModelServices, platform.Namespace, "qwen3-14b"); err == nil {
				t.Error("the refused model was written to the cluster")
			}
		})
	}
}

// Without the flag, Qwen3-14B on two GPUs deploys as before: the platform's default is off, and a
// default never refuses (modelservice.md rule 7).
func TestDeployTwoGPUsWithoutSnapshots(t *testing.T) {
	e := newEnv(t, false)
	setPodSnapshots(t, e, "true")
	if code := e.run("deploy", "hf://Qwen/Qwen3-14B", "--dry-run"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	if kinds := dryRunKinds(t, e.stdout.String()); strings.Contains(strings.Join(kinds, " "), "PodSnapshotPolicy") {
		t.Errorf("two GPUs with the platform's default on: %v, want no PodSnapshotPolicy", kinds)
	}
}

// setPodSnapshots turns the platform's default on or off in the seeded ConfigMap.
func setPodSnapshots(t *testing.T, e *env, v string) {
	t.Helper()
	cm, err := e.cluster.Get(kube.ConfigMaps, platform.Namespace, platform.ConfigMapName)
	if err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(cm.Object, v, "data", platform.KeyPodSnapshots); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cluster.Resource(kube.ConfigMaps).Namespace(platform.Namespace).Update(context.Background(), cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// dryRunKinds are the kinds of the --dry-run's documents, in order.
func dryRunKinds(t *testing.T, out string) []string {
	t.Helper()
	var kinds []string
	for _, doc := range strings.Split(out, "\n---\n") {
		var o struct{ Kind string }
		if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
			t.Fatalf("a document that isn't YAML: %v\n%s", err, doc)
		}
		kinds = append(kinds, o.Kind)
	}
	return kinds
}

// The --dry-run lists the model's PodSnapshotPolicy after the fetch Job when its snapshots are on:
// asked for, or the platform's default; never when they are off.
func TestDeploySnapshotsDryRun(t *testing.T) {
	for name, c := range map[string]struct {
		args     []string
		platform string
		policy   bool
	}{
		"asked for":                {[]string{"--snapshots"}, "", true},
		"the platform's default":   {nil, "true", true},
		"turned off on a platform": {[]string{"--snapshots=false"}, "true", false},
		"neither":                  {nil, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, false)
			if c.platform != "" {
				setPodSnapshots(t, e, c.platform)
			}
			if code := e.run(append([]string{"deploy", "hf://Qwen/Qwen3-8B", "--dry-run"}, c.args...)...); code != 0 {
				t.Fatalf("exit %d\n%s", code, e.stderr.String())
			}
			kinds := dryRunKinds(t, e.stdout.String())
			want := []string{"ModelService", "Job", "Deployment"}
			if c.policy {
				want = []string{"ModelService", "Job", "PodSnapshotPolicy", "Deployment"}
			}
			if len(kinds) < len(want) || strings.Join(kinds[:len(want)], " ") != strings.Join(want, " ") {
				t.Fatalf("kinds %v, want them to start %v", kinds, want)
			}
			if strings.Count(strings.Join(kinds, " "), "PodSnapshotPolicy") > 1 {
				t.Errorf("kinds %v: more than one PodSnapshotPolicy", kinds)
			}
			if !c.policy {
				return
			}
			doc := strings.Split(e.stdout.String(), "\n---\n")[2]
			for _, s := range []string{"name: qwen3-8b", "namespace: podserve", "storageConfigName: podserve",
				"uid: 00000000-0000-0000-0000-000000000000", platform.SnapshotGroupLabel} {
				if !strings.Contains(doc, s) {
					t.Errorf("the policy has no %q:\n%s", s, doc)
				}
			}
			dep := strings.Split(e.stdout.String(), "\n---\n")[3]
			if !strings.Contains(dep, "runtimeClassName: gvisor") {
				t.Errorf("the Deployment of a model with snapshots on runs under gVisor:\n%s", dep)
			}
		})
	}
}

// A finished start whose lastStart.engine is set shows it after its time; an unfinished one doesn't,
// and the json's lastStart carries it (docs/design/cli.md, "podserve status").
func TestStatusShowsTheEngine(t *testing.T) {
	stages := []any{v1alpha1.StageNode, 5, v1alpha1.StageImage, 2, v1alpha1.StageLoading, 24, v1alpha1.StageRoute, 20}
	for _, c := range []struct {
		name   string
		ready  bool
		engine v1alpha1.StartEngine
		want   string
	}{
		{"restored", true, v1alpha1.EngineRestored, "wake, 0:51, restored (node 0:05, image 0:02, loading 0:24, route 0:20)"},
		{"cold", true, v1alpha1.EngineCold, "wake, 0:51, cold (node 0:05, image 0:02, loading 0:24, route 0:20)"},
		{"no engine: before v0.4", true, "", "wake, 0:51 (node 0:05, image 0:02, loading 0:24, route 0:20)"},
		{"not finished", false, v1alpha1.EngineRestored, "wake, not ready yet (node 0:05, image 0:02, loading 0:24, route 0:20)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, false)
			ls := startOf(v1alpha1.StartWake, c.ready, stages...)
			ls.Engine = c.engine
			phase := v1alpha1.PhaseReady
			if !c.ready {
				phase = v1alpha1.PhaseDeploying
			}
			seedScaling(t, e, "m", nil, v1alpha1.ModelServiceStatus{Phase: phase, Stage: v1alpha1.StageReady,
				ResolvedRevision: sha8, Profile: profile8, Replicas: 1, ReadyReplicas: 1, LastStart: ls})
			if code := e.run("status", "m"); code != 0 {
				t.Fatalf("exit %d\n%s", code, e.stderr.String())
			}
			if want := "\nStart:     " + c.want + "\n"; !strings.Contains(e.stdout.String(), want) {
				t.Errorf("status\n got:\n%s\nwant a line %q", e.stdout.String(), strings.TrimSpace(want))
			}
			if code := e.run("status", "m", "-o", "json"); code != 0 {
				t.Fatalf("json: exit %d", code)
			}
			if c.engine != "" && !strings.Contains(e.stdout.String(), `"engine": "`+string(c.engine)+`"`) {
				t.Errorf("json: no engine %q in\n%s", c.engine, e.stdout.String())
			}
		})
	}
}
