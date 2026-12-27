package main

// Parked spine test (P05 T2) for T15: `git mv` it to cmd/podserve/status_v03_test.go, unchanged.
// `podserve status` with the replicas and the last start, `status -o json`'s three new keys, and
// `podserve list` with REPLICAS and an Idle model (docs/design/cli.md "podserve list", "podserve
// status"; P05 AC3, AC5).

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

var startT0 = time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)

// startOf is a lastStart whose stages follow each other from startT0. A stage of -1 seconds is the
// one the start is still at.
func startOf(kind v1alpha1.StartKind, ready bool, stages ...any) *v1alpha1.LastStart {
	ls := &v1alpha1.LastStart{Kind: kind, StartedAt: metav1.NewTime(startT0)}
	at := startT0
	for i := 0; i < len(stages); i += 2 {
		s := v1alpha1.StartStage{Stage: stages[i].(v1alpha1.Stage), StartedAt: metav1.NewTime(at)}
		if sec := int64(stages[i+1].(int)); sec >= 0 {
			s.Seconds = &sec
			at = at.Add(time.Duration(sec) * time.Second)
		}
		ls.Stages = append(ls.Stages, s)
	}
	if ready {
		r := metav1.NewTime(at)
		ls.ReadyAt = &r
	}
	return ls
}

// seedScaling is seedStatus for a model with spec.autoscaling (nil for a fixed one).
func seedScaling(t *testing.T, e *env, name string, a *v1alpha1.AutoscalingSpec, st v1alpha1.ModelServiceStatus) {
	t.Helper()
	spot, one := true, int32(1)
	ms := &v1alpha1.ModelService{}
	ms.APIVersion, ms.Kind = "podserve.dev/v1alpha1", "ModelService"
	ms.Name, ms.Namespace = name, platform.Namespace
	ms.Spec = v1alpha1.ModelServiceSpec{Model: v1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-8B", Revision: "main"},
		Accelerator: v1alpha1.AcceleratorSpec{Type: "auto", Spot: &spot}, Replicas: &one, Autoscaling: a}
	ms.Status = st
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(ms)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.cluster.Add(kube.ModelServices, &unstructured.Unstructured{Object: u}); err != nil {
		t.Fatal(err)
	}
}

func TestStatusV03ReplicasAndStart(t *testing.T) {
	n := func(v int32) *int32 { return &v }
	sleeps := &v1alpha1.AutoscalingSpec{MinReplicas: n(0), MaxReplicas: 3, IdleAfter: "5m"}
	st := func(phase v1alpha1.Phase, stage v1alpha1.Stage, replicas, ready int32, ls *v1alpha1.LastStart) v1alpha1.ModelServiceStatus {
		return v1alpha1.ModelServiceStatus{Phase: phase, Stage: stage, ResolvedRevision: sha8, Profile: profile8,
			Replicas: replicas, ReadyReplicas: ready, LastStart: ls}
	}
	for _, c := range []struct {
		name            string
		auto            *v1alpha1.AutoscalingSpec
		st              v1alpha1.ModelServiceStatus
		replicas, start string
	}{
		{"a fixed model", nil,
			st(v1alpha1.PhaseReady, v1alpha1.StageReady, 2, 2, startOf(v1alpha1.StartDeploy, true, v1alpha1.StageFetch, 131, v1alpha1.StageNode, 106, v1alpha1.StageImage, 3, v1alpha1.StageLoading, 260, v1alpha1.StageRoute, 63)),
			"2 ready of 2", "deploy, 9:23 (fetch 2:11, node 1:46, image 0:03, loading 4:20, route 1:03)"},
		{"woken", sleeps,
			st(v1alpha1.PhaseReady, v1alpha1.StageReady, 1, 1, startOf(v1alpha1.StartWake, true, v1alpha1.StageNode, 106, v1alpha1.StageImage, 3, v1alpha1.StageLoading, 260, v1alpha1.StageRoute, 63)),
			"1 ready of 1 (autoscaling 0-3, idle after 5m)", "wake, 7:12 (node 1:46, image 0:03, loading 4:20, route 1:03)"},
		{"scaled out, no idle period in the spec", &v1alpha1.AutoscalingSpec{MinReplicas: n(0), MaxReplicas: 8},
			st(v1alpha1.PhaseReady, v1alpha1.StageReady, 3, 1, startOf(v1alpha1.StartRecover, true, v1alpha1.StageNode, 3723)),
			"1 ready of 3 (autoscaling 0-8, idle after 15m)", "recover, 62:03 (node 62:03)"},
		{"a minimum of 2", &v1alpha1.AutoscalingSpec{MinReplicas: n(2), MaxReplicas: 4},
			st(v1alpha1.PhaseReady, v1alpha1.StageReady, 2, 2, nil), "2 ready of 2 (autoscaling 2-4)", "-"},
		{"still starting, after a reclaim", sleeps,
			st(v1alpha1.PhaseDeploying, v1alpha1.StageNode, 1, 0, startOf(v1alpha1.StartWake, false, v1alpha1.StageNode, 60, v1alpha1.StageLoading, 20, v1alpha1.StageNode, -1)),
			"0 ready of 1 (autoscaling 0-3, idle after 5m)", "wake, not ready yet (node 1:00, loading 0:20, node)"},
		{"a start with no stage yet", sleeps,
			st(v1alpha1.PhaseDeploying, v1alpha1.StageNode, 1, 0, startOf(v1alpha1.StartWake, false)),
			"0 ready of 1 (autoscaling 0-3, idle after 5m)", "wake, not ready yet"},
		{"asleep", sleeps,
			st(v1alpha1.PhaseIdle, v1alpha1.StageIdle, 0, 0, startOf(v1alpha1.StartDeploy, true, v1alpha1.StageNode, 60)),
			"0 ready of 0 (autoscaling 0-3, idle after 5m)", "deploy, 1:00 (node 1:00)"},
		{"fetching: no Deployment yet", sleeps,
			st(v1alpha1.PhaseCaching, v1alpha1.StageFetch, 0, 0, startOf(v1alpha1.StartDeploy, false, v1alpha1.StageFetch, -1)),
			"-", "deploy, not ready yet (fetch)"},
		{"no status yet", nil, v1alpha1.ModelServiceStatus{}, "-", "-"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, false)
			seedScaling(t, e, "m", c.auto, c.st)
			if code := e.run("status", "m"); code != 0 {
				t.Fatalf("exit %d\n%s", code, e.stderr.String())
			}
			want := "Replicas:  " + c.replicas + "\nStart:     " + c.start + "\n"
			if _, after, ok := strings.Cut(e.stdout.String(), "Endpoint:"); !ok || !strings.HasSuffix(after, "\n"+want) || strings.Count(after, "\n") != 3 {
				t.Errorf("the lines after Endpoint\n got:\n%s\nwant it to end:\n%s", e.stdout.String(), want)
			}

			if code := e.run("status", "m", "-o", "json"); code != 0 {
				t.Fatalf("json: exit %d", code)
			}
			var got struct {
				Replicas, ReadyReplicas *int32
				LastStart               *v1alpha1.LastStart
			}
			var keys map[string]json.RawMessage
			if err := json.Unmarshal(e.stdout.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			_ = json.Unmarshal(e.stdout.Bytes(), &keys)
			if _, ok := keys["lastStart"]; !ok || got.Replicas == nil || *got.Replicas != c.st.Replicas ||
				got.ReadyReplicas == nil || *got.ReadyReplicas != c.st.ReadyReplicas {
				t.Errorf("json: every key is always present, with the status's counts:\n%s", e.stdout.String())
			}
			a, _ := json.Marshal(got.LastStart)
			b, _ := json.Marshal(c.st.LastStart)
			if string(a) != string(b) {
				t.Errorf("json lastStart\n got: %s\nwant: %s", a, b)
			}
		})
	}
}

// A model going to sleep is still Ready, and its reason shows.
func TestStatusV03GoingIdleShowsItsReason(t *testing.T) {
	e := newEnv(t, false)
	zero := int32(0)
	seedScaling(t, e, "m", &v1alpha1.AutoscalingSpec{MinReplicas: &zero, MaxReplicas: 1}, v1alpha1.ModelServiceStatus{
		Phase: v1alpha1.PhaseReady, Stage: v1alpha1.StageReady, Reason: v1alpha1.ReasonGoingIdle, ReasonMessage: "no requests for 15m0s"})
	if code := e.run("status", "m"); code != 0 || !strings.Contains(e.stdout.String(), "\nReason:    GoingIdle: no requests for 15m0s\n") {
		t.Errorf("exit %d\n%s", code, e.stdout.String())
	}
}

func TestListV03(t *testing.T) {
	e := newEnv(t, false)
	zero := int32(0)
	auto := &v1alpha1.AutoscalingSpec{MinReplicas: &zero, MaxReplicas: 3}
	add := func(name string, a *v1alpha1.AutoscalingSpec, phase v1alpha1.Phase, stage v1alpha1.Stage, replicas, ready int32, endpoint string) {
		seedScaling(t, e, name, a, v1alpha1.ModelServiceStatus{Phase: phase, Stage: stage, ResolvedRevision: sha8, Profile: profile8,
			Replicas: replicas, ReadyReplicas: ready, Endpoint: endpoint})
	}
	add("asleep", auto, v1alpha1.PhaseIdle, v1alpha1.StageIdle, 0, 0, "http://10.10.0.5/v1")
	add("busy", auto, v1alpha1.PhaseReady, v1alpha1.StageReady, 3, 1, "http://10.10.0.5/v1")
	add("fetching", nil, v1alpha1.PhaseCaching, v1alpha1.StageFetch, 0, 0, "")
	add("stopped", nil, v1alpha1.PhaseFailed, v1alpha1.StageStopped, 0, 0, "")
	seedScaling(t, e, "new", nil, v1alpha1.ModelServiceStatus{})

	if code := e.run("list"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	want := "NAME      MODEL               KIND  REVISION      GPU           REPLICAS  PHASE    ENDPOINT\n" +
		"asleep    hf://Qwen/Qwen3-8B  text  b968826d9c46  1x nvidia-l4  0/0       Idle     http://10.10.0.5/v1\n" +
		"busy      hf://Qwen/Qwen3-8B  text  b968826d9c46  1x nvidia-l4  1/3       Ready    http://10.10.0.5/v1\n" +
		"fetching  hf://Qwen/Qwen3-8B  text  b968826d9c46  1x nvidia-l4  -         Caching  -\n" +
		"new       hf://Qwen/Qwen3-8B  -     -             -             -         -        -\n" +
		"stopped   hf://Qwen/Qwen3-8B  text  b968826d9c46  1x nvidia-l4  0/0       Failed   -\n"
	if e.stdout.String() != want {
		t.Errorf("list\n got:\n%s\nwant:\n%s", e.stdout.String(), want)
	}

	if code := e.run("list", "-o", "json"); code != 0 {
		t.Fatalf("json: exit %d", code)
	}
	var rows []map[string]any
	if err := json.Unmarshal(e.stdout.Bytes(), &rows); err != nil || len(rows) != 5 {
		t.Fatalf("json: %v, %d rows", err, len(rows))
	}
	wantRow := map[string]any{"name": "busy", "base": "", "source": "hf://Qwen/Qwen3-8B", "kind": "text", "quantization": "", "toolCallParser": "", "revision": "b968826d9c46", "gpuType": "nvidia-l4",
		"gpuCount": 1.0, "replicas": 3.0, "readyReplicas": 1.0, "phase": "Ready", "endpoint": "http://10.10.0.5/v1"}
	if !reflect.DeepEqual(rows[1], wantRow) {
		t.Errorf("json row\n got: %v\nwant: %v", rows[1], wantRow)
	}
}
