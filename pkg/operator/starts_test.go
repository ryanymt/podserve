package operator_test

// Parked spine test (P05 T3) for T9: `git mv` it to pkg/operator/starts_test.go, unchanged. What a start
// records, when it is over, and when it has taken too long (docs/design/operator.md, steps 1 to 3, 8 and 9, "The
// deadline", "The start record"; P05 D9, D12, D13, W11, W13). It uses harness_v03_test.go.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

func TestStartRecordOfADeploy(t *testing.T) {
	h, rec, _ := newStartHarness(t)
	h.apply(qwen, qwenSource, nil)
	h.reconcile(qwen)
	h.wantStart("a new attempt", "deploy@0 fetch:-")
	h.reconcile(qwen) // the plan
	h.reconcile(qwen) // the fetch Job
	h.pass(5 * time.Second)
	h.wantStart("while fetching", "deploy@0 fetch:-")
	h.wantCounts("before there is a Deployment", 0, 0)

	if err := h.cluster.CompleteJobWithMessage(ns, platform.FetchJobName("Qwen/Qwen3-8B", sha8), `{"event":"done"}`); err != nil {
		t.Fatal(err)
	}
	h.clock.now = t0.Add(7 * time.Minute)
	h.reconcile(qwen)
	h.wantStart("the fetch done", "deploy@0 fetch:420 node:-")
	h.wantCounts("no pod yet", 1, 0)
	h.pods(fakekube.StageUnscheduled)
	h.pass(50 * time.Second)
	h.wantStart("still waiting for the node", "deploy@0 fetch:420 node:-")
	h.pods(fakekube.StagePulling)
	h.pass(56 * time.Second)
	h.pods(fakekube.StageLoading)
	h.pass(4 * time.Second)
	h.wantStart("the weights loading", "deploy@0 fetch:420 node:106 image:4 loading:-")
	h.pods(fakekube.StageReady)
	h.pass(255 * time.Second)
	h.wantStart("a Ready pod, no route", "deploy@0 fetch:420 node:106 image:4 loading:255 route:-")
	h.wantCounts("a Ready pod", 1, 1)
	_ = h.cluster.SetGatewayAddress(ns, platform.GatewayName, gatewayAddr)
	h.advance(45 * time.Second)
	h.settle()
	const done = "deploy@0 fetch:420 node:106 image:4 loading:255 route:60 ready@845"
	h.wantStart("Ready", done)
	st := h.status(qwen)
	if at := st.Attempt.ReadyAt; at == nil || !at.Time.Equal(t0.Add(845*time.Second)) {
		t.Errorf("attempt.readyAt %v, want t0+845s", at)
	}

	// The recorder is told the start as the status has it, on every pass; a pass that changes nothing writes
	// nothing.
	before, seen := statusUpdates(h.cluster), rec.seen
	h.pass(30 * time.Second)
	if got := startLine(rec.start); got != done || rec.seen != seen+1 {
		t.Errorf("the recorder saw %s (%d calls in one pass)", got, rec.seen-seen)
	}
	if after := statusUpdates(h.cluster); after != before {
		t.Errorf("a pass on an unchanged Ready model wrote its status %d time(s)", after-before)
	}
	if len(rec.calls) != 0 {
		t.Errorf("a deploy is neither a wake nor a sleep: %v", rec.calls)
	}
	h.checkRole()
}

func TestStartRecordOfARestartAndANewSpec(t *testing.T) {
	h, _, _ := newStartHarness(t)
	h.toReady(nil)
	h.advance(time.Hour)
	if err := h.r.Kube.PatchAnnotations(context.Background(), qwen, map[string]string{v1alpha1.AnnotationRestartedAt: "2026-11-30T10:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	h.reconcile(qwen)
	h.wantStart("a new restarted-at", "restart@3615 fetch:-")
	h.pass(time.Second) // the plan
	h.pass(time.Second)
	h.wantStart("its weights are there", "restart@3615 fetch:2 route:-") // the fake's pods are still Ready

	h.advance(time.Hour)
	h.apply(qwen, qwenSource, func(ms *v1alpha1.ModelService) { ms.Spec.Engine.MaxModelLen = 4096 })
	h.reconcile(qwen)
	h.wantStart("a new generation", "deploy@7217 fetch:-")
}

func TestStartRecordOfARecover(t *testing.T) {
	h, _, _ := newStartHarness(t)
	h.toReady(nil)
	h.advance(3 * time.Hour)
	h.pods(fakekube.StageUnscheduled) // the spot node reclaimed
	h.reconcile(qwen)
	h.wantStart("its pods went", "recover@10815 node:-")
	if st := h.status(qwen); st.Phase != v1alpha1.PhaseDeploying || st.Stage != v1alpha1.StageNode {
		t.Errorf("its pods went: %s/%s", st.Phase, st.Stage)
	}
	h.wantCounts("its pods went", 1, 0)
	h.pods(fakekube.StageLoading)
	h.pass(100 * time.Second)
	h.pods(fakekube.StageUnscheduled) // and the next node too
	h.pass(50 * time.Second)
	h.wantStart("back to a stage it has been at", "recover@10815 node:100 loading:50 node:-")
	h.pods(fakekube.StageReady)
	h.pass(5 * time.Hour) // however long it takes
	h.settle()
	h.wantStart("Ready again", "recover@10815 node:100 loading:50 node:18000 route:15 ready@28980")
	if at := h.status(qwen).Attempt.ReadyAt; !at.Time.Equal(t0.Add(15 * time.Second)) {
		t.Errorf("attempt.readyAt moved: %v", at)
	}
}

func TestStartRecordIsBounded(t *testing.T) {
	h, _, _ := newStartHarness(t)
	h.toReady(nil)
	one := int64(1)
	h.setStatus(func(st *v1alpha1.ModelServiceStatus) {
		st.Phase, st.Stage = v1alpha1.PhaseDeploying, v1alpha1.StageImage
		st.LastStart = &v1alpha1.LastStart{Kind: v1alpha1.StartRecover, StartedAt: metav1.NewTime(t0)}
		for i := 0; i < v1alpha1.MaxStartStages; i++ {
			s := v1alpha1.StartStage{Stage: v1alpha1.StageNode, StartedAt: metav1.NewTime(t0.Add(time.Duration(i) * time.Second)), Seconds: &one}
			if i%2 == 1 {
				s.Stage = v1alpha1.StageImage
			}
			st.LastStart.Stages = append(st.LastStart.Stages, s)
		}
		st.LastStart.Stages[v1alpha1.MaxStartStages-1].Seconds = nil
	})
	h.pods(fakekube.StageLoading)
	h.pass(5 * time.Second)
	s := h.status(qwen).LastStart.Stages
	if len(s) != v1alpha1.MaxStartStages || s[0].Stage != v1alpha1.StageImage || s[len(s)-1].Stage != v1alpha1.StageLoading || s[len(s)-2].Seconds == nil {
		t.Errorf("a 21st stage drops the oldest: %d stages, %s ... %s", len(s), s[0].Stage, s[len(s)-1].Stage)
	}
}

// A status that v0.2.1's operator wrote has no lastStart.
func TestStartRecordAfterAnUpgrade(t *testing.T) {
	old := func(st *v1alpha1.ModelServiceStatus) {
		st.LastStart, st.Replicas, st.ReadyReplicas = nil, 0, 0
	}
	t.Run("mid-start", func(t *testing.T) {
		for kind, restartedAt := range map[string]string{"deploy": "", "restart": "2026-11-30T08:59:00Z"} {
			h, _, _ := newStartHarness(t)
			h.toServing(qwen, qwenSource, func(ms *v1alpha1.ModelService) {
				ms.Annotations = map[string]string{v1alpha1.AnnotationStartTimeout: "10m"}
				if restartedAt != "" {
					ms.Annotations[v1alpha1.AnnotationRestartedAt] = restartedAt
				}
			})
			h.pass(2 * time.Minute) // servingSince
			h.setStatus(old)
			h.pods(fakekube.StageLoading)
			h.pass(3 * time.Minute)
			h.wantStart("the first pass of this operator", kind+"@0 loading:-")
			h.wantCounts("the first pass of this operator", 1, 0)
			h.pass(7*time.Minute - time.Second)
			if st := h.status(qwen); st.Phase != v1alpha1.PhaseDeploying {
				t.Errorf("%s: the deadline still counts from servingSince: %s %q", kind, st.Phase, st.Message)
			}
			h.pass(time.Second)
			if st := h.status(qwen); st.Phase != v1alpha1.PhaseFailed || st.Message != "not ready after 10m0s (stage: loading)" {
				t.Errorf("%s: 10 minutes after servingSince: %s %q", kind, st.Phase, st.Message)
			}
		}
	})
	t.Run("while fetching", func(t *testing.T) {
		h, _, _ := newStartHarness(t)
		h.apply(qwen, qwenSource, nil)
		for i := 0; i < 3; i++ {
			h.reconcile(qwen)
		}
		h.setStatus(old)
		h.pass(5 * time.Second)
		h.wantStart("the first pass of this operator", "deploy@0 fetch:-")
	})
	t.Run("Ready", func(t *testing.T) {
		h, rec, _ := newStartHarness(t)
		h.toReady(nil)
		h.setStatus(old)
		h.pass(time.Hour)
		h.wantStart("a Ready model gets none", "none")
		h.wantCounts("a Ready model", 1, 1)
		if rec.start != nil {
			t.Errorf("the recorder saw %s", startLine(rec.start))
		}
		h.pods(fakekube.StageUnscheduled)
		h.pass(time.Hour)
		h.wantStart("until its pods go", "recover@7215 node:-")
	})
}

// What each kind of start counts from, and how long it gets. The timeout ends a deploy as Failed; a wake goes
// back to Idle (T12). Both put the message in status.message, and neither is Deploying.
func TestDeadlineOfEachKind(t *testing.T) {
	yes, no := true, false
	const timeout = 10 * time.Minute
	began := t0.Add(2 * time.Hour)
	for name, c := range map[string]struct {
		kind    v1alpha1.StartKind
		scaling func(*v1alpha1.ModelService)
		ready   bool      // the attempt has been Ready
		from    time.Time // zero: no deadline
	}{
		"deploy, from servingSince":            {v1alpha1.StartDeploy, nil, no, t0.Add(time.Minute)},
		"restart, from servingSince":           {v1alpha1.StartRestart, nil, no, t0.Add(time.Minute)},
		"deploy of a model that sleeps":        {v1alpha1.StartDeploy, autoscaling(0, 1, ""), no, t0.Add(time.Minute)},
		"wake, from its own start":             {v1alpha1.StartWake, autoscaling(0, 1, ""), yes, began},
		"recover of a model that sleeps":       {v1alpha1.StartRecover, autoscaling(0, 1, ""), yes, began},
		"recover of a fixed model: none":       {v1alpha1.StartRecover, nil, yes, time.Time{}},
		"recover with a minimum of 1: none":    {v1alpha1.StartRecover, autoscaling(1, 2, ""), yes, time.Time{}},
		"wake of a model that never was Ready": {v1alpha1.StartWake, autoscaling(0, 1, ""), no, began},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, _ := newStartHarness(t)
			h.toServing(qwen, qwenSource, withTimeout("10m", c.scaling))
			h.pass(time.Minute) // servingSince = t0+1m
			h.pods(fakekube.StageLoading)
			start := metav1.NewTime(began)
			if c.kind == v1alpha1.StartDeploy || c.kind == v1alpha1.StartRestart {
				start = metav1.NewTime(t0)
			}
			h.setStatus(func(st *v1alpha1.ModelServiceStatus) {
				st.Phase, st.Stage = v1alpha1.PhaseDeploying, v1alpha1.StageLoading
				st.LastStart = &v1alpha1.LastStart{Kind: c.kind, StartedAt: start,
					Stages: []v1alpha1.StartStage{{Stage: v1alpha1.StageLoading, StartedAt: start}}}
				if c.ready {
					at := metav1.NewTime(t0.Add(5 * time.Minute))
					st.Attempt.ReadyAt = &at
				}
			})
			if c.from.IsZero() {
				h.clock.now = began.Add(24 * time.Hour)
				h.reconcile(qwen)
				if st := h.status(qwen); st.Phase != v1alpha1.PhaseDeploying {
					t.Errorf("a day later: %s %q", st.Phase, st.Message)
				}
				return
			}
			h.clock.now = c.from.Add(timeout - time.Second)
			h.reconcile(qwen)
			if st := h.status(qwen); st.Phase != v1alpha1.PhaseDeploying {
				t.Errorf("a second before its deadline: %s %q", st.Phase, st.Message)
			}
			h.pass(time.Second)
			st := h.status(qwen)
			if st.Phase == v1alpha1.PhaseDeploying || st.Message != "not ready after 10m0s (stage: loading)" {
				t.Errorf("at its deadline: %s %q", st.Phase, st.Message)
			}
			if st.LastStart == nil || st.LastStart.ReadyAt != nil || len(st.LastStart.Stages) != 1 || st.LastStart.Stages[0].Seconds != nil {
				t.Errorf("a start that ran out of time has no readyAt, and its last stage no seconds: %s", startLine(st.LastStart))
			}
		})
	}
}

// A node that comes late leaves the start 15 minutes (D13).
func TestDeadlineAfterALateNode(t *testing.T) {
	start := func(t *testing.T) *harness {
		h, _, _ := newStartHarness(t)
		h.toServing(qwen, qwenSource, nil) // the default timeout, 30m
		h.reconcile(qwen)                  // servingSince = t0, stage node
		h.pods(fakekube.StageUnscheduled)
		h.pass(28 * time.Minute)
		return h
	}
	t.Run("gets 15 minutes", func(t *testing.T) {
		h := start(t)
		h.pods(fakekube.StagePulling)
		h.reconcile(qwen) // the node came at 28m
		h.pods(fakekube.StageLoading)
		h.pass(time.Minute)
		h.pass(14*time.Minute - time.Second)
		if st := h.status(qwen); st.Phase != v1alpha1.PhaseDeploying {
			t.Fatalf("14m59s after the node: %s %q", st.Phase, st.Message)
		}
		h.pass(time.Second)
		if st := h.status(qwen); st.Phase != v1alpha1.PhaseFailed || st.Message != "not ready after 43m0s (stage: loading)" {
			t.Errorf("15 minutes after the node: %s %q, want the time the start was given", st.Phase, st.Message)
		}
	})
	t.Run("not while there is no node", func(t *testing.T) {
		h := start(t)
		h.pass(2 * time.Minute)
		if st := h.status(qwen); st.Phase != v1alpha1.PhaseFailed || !strings.HasPrefix(st.Message, "not ready after 30m0s (stage: node)") {
			t.Errorf("no node after 30 minutes: %s %q", st.Phase, st.Message)
		}
	})
	t.Run("not once the node has gone again", func(t *testing.T) {
		h := start(t)
		h.pods(fakekube.StagePulling)
		h.reconcile(qwen)
		h.pods(fakekube.StageUnscheduled)
		h.pass(3 * time.Minute)
		if st := h.status(qwen); st.Phase != v1alpha1.PhaseFailed || !strings.HasPrefix(st.Message, "not ready after 30m0s (stage: node)") {
			t.Errorf("waiting for a second node at 31 minutes: %s %q", st.Phase, st.Message)
		}
	})
	t.Run("an early one changes nothing", func(t *testing.T) {
		h, _, _ := newStartHarness(t)
		h.toServing(qwen, qwenSource, nil)
		h.reconcile(qwen)
		h.pods(fakekube.StageLoading)
		h.pass(2 * time.Minute)
		h.pass(28 * time.Minute)
		if st := h.status(qwen); st.Phase != v1alpha1.PhaseFailed || st.Message != "not ready after 30m0s (stage: loading)" {
			t.Errorf("30 minutes: %s %q", st.Phase, st.Message)
		}
	})
}

// Ready takes four probes in a row over at least 15 seconds (D12, W11).
func TestReadyAfterAStreakOfProbes(t *testing.T) {
	ready := func(h *harness) bool { return h.status(qwen).Phase == v1alpha1.PhaseReady }
	routing := func(t *testing.T) *harness {
		h, _, _ := newStartHarness(t)
		h.toServing(qwen, qwenSource, nil)
		h.reconcile(qwen)
		h.pods(fakekube.StageReady)
		_ = h.cluster.SetGatewayAddress(ns, platform.GatewayName, gatewayAddr)
		h.prober.result = reached
		return h
	}
	t.Run("a status that changes brings the passes at once", func(t *testing.T) {
		h := routing(t)
		for i := 0; i < 6; i++ {
			if res := h.reconcile(qwen); res.RequeueAfter != operator.RequeueFetch {
				t.Errorf("pass %d: want RequeueAfter 5s, got %+v", i, res)
			}
		}
		st := h.status(qwen)
		if st.Phase != v1alpha1.PhaseDeploying || st.Stage != v1alpha1.StageRoute || st.Reason != operator.ReasonRouteNotReady ||
			st.ReasonMessage != operator.MsgSettling || st.Endpoint != "" || st.Attempt.ReadyAt != nil {
			t.Fatalf("six probes in the same second: %s/%s %s %q", st.Phase, st.Stage, st.Reason, st.ReasonMessage)
		}
		h.pass(14 * time.Second)
		if ready(h) {
			t.Fatal("Ready 14 s after the first probe")
		}
		if res := h.pass(time.Second); !ready(h) || res.RequeueAfter != operator.RequeueReady {
			t.Errorf("15 s after the first probe: %s, %+v", h.status(qwen).Phase, res)
		}
		if st := h.status(qwen); st.Reason != "" || st.ReasonMessage != "" || st.Endpoint != "http://10.10.0.5/v1" {
			t.Errorf("Ready: %s %q, endpoint %q", st.Reason, st.ReasonMessage, st.Endpoint)
		}
	})
	t.Run("three aren't enough, however long they take", func(t *testing.T) {
		h := routing(t)
		for i := 0; i < 3; i++ {
			h.pass(20 * time.Second)
		}
		if ready(h) {
			t.Error("Ready after three probes")
		}
		if h.pass(5 * time.Second); !ready(h) {
			t.Error("not Ready after four")
		}
	})
	for name, miss := range map[string]func(h *harness){
		"a probe that the responder answers": func(h *harness) { h.prober.result = responder; h.pass(5 * time.Second); h.prober.result = reached },
		"a probe without an answer":          func(h *harness) { h.prober.result = noAnswer; h.pass(5 * time.Second); h.prober.result = reached },
		"a pod that isn't ready": func(h *harness) {
			h.pods(fakekube.StageLoading)
			h.pass(5 * time.Second)
			h.pods(fakekube.StageReady)
		},
	} {
		t.Run(name+" starts it again", func(t *testing.T) {
			h := routing(t)
			for i := 0; i < 3; i++ {
				h.pass(6 * time.Second)
			}
			miss(h)
			for i := 0; i < 3; i++ {
				if h.pass(5 * time.Second); ready(h) {
					t.Fatalf("Ready %d probe(s) after the miss", i+1)
				}
			}
			if h.pass(5 * time.Second); !ready(h) {
				t.Error("not Ready after four probes over 15 s since the miss")
			}
		})
	}
	t.Run("a new attempt starts it again", func(t *testing.T) {
		h := routing(t)
		for i := 0; i < 3; i++ {
			h.pass(6 * time.Second)
		}
		h.restart(qwen, h.clock.now.Add(5*time.Second)) // its third pass is the first probe
		for i := 0; i < 2; i++ {
			if h.pass(5 * time.Second); ready(h) {
				t.Fatal("Ready on probes from before the restart")
			}
		}
		if h.pass(5 * time.Second); !ready(h) {
			t.Error("not Ready after four probes over 15 s since the restart")
		}
	})
	t.Run("a Ready model isn't probed", func(t *testing.T) {
		h, _, _ := newStartHarness(t)
		h.toReady(nil)
		calls := len(h.prober.calls)
		h.prober.result = noAnswer // too busy to answer a probe in 10 s
		for i := 0; i < 3; i++ {
			if res := h.pass(30 * time.Second); res.RequeueAfter != operator.RequeueReady {
				t.Errorf("want RequeueAfter 30s, got %+v", res)
			}
		}
		if !ready(h) || len(h.prober.calls) != calls {
			t.Errorf("phase %s after %d probes", h.status(qwen).Phase, len(h.prober.calls)-calls)
		}
	})
}

// A stopped model has no endpoint and no pods, whichever operator stopped it.
func TestStopClearsTheEndpointAndTheCounts(t *testing.T) {
	h, _, _ := newStartHarness(t)
	h.toReady(nil)
	if err := h.cluster.SetServingPodsFrom(ns, qwen, "../../testdata/kube/failures/crashloop"); err != nil {
		t.Fatal(err)
	}
	h.pass(time.Hour) // the failure and the stop
	h.pass(time.Second)
	st := h.status(qwen)
	if st.Phase != v1alpha1.PhaseFailed || st.Stage != v1alpha1.StageStopped || st.Endpoint != "" {
		t.Errorf("stopped: %s/%s, endpoint %q", st.Phase, st.Stage, st.Endpoint)
	}
	h.wantCounts("stopped", 0, 0)
	if got := startLine(st.LastStart); !strings.HasPrefix(got, "recover@3615 ") || strings.Contains(got, "ready@") {
		t.Errorf("a Ready model that failed: lastStart %s", got)
	}

	h.setStatus(func(st *v1alpha1.ModelServiceStatus) { st.Endpoint = "http://10.10.0.5/v1" }) // v0.2.1 kept it
	h.pass(time.Second)
	if e := h.status(qwen).Endpoint; e != "" {
		t.Errorf("a model stopped by v0.2.1's operator keeps its endpoint %q", e)
	}
}

// A pass that a delete overtakes ends quietly (W13); another not-found is an error.
func TestADeleteDuringAPass(t *testing.T) {
	notFound := func(kind string) error {
		return apierrors.NewNotFound(schema.GroupResource{Resource: kind}, qwen)
	}
	t.Run("the ModelService is gone", func(t *testing.T) {
		h, rec, _ := newStartHarness(t)
		h.toServing(qwen, qwenSource, nil)
		h.cluster.PrependReactor("patch", "httproutes", func(k8stesting.Action) (bool, runtime.Object, error) {
			_ = h.cluster.Tracker().Delete(kube.ModelServices, ns, qwen)
			return false, nil, nil
		})
		res, err := h.r.Reconcile(context.Background(), qwen) // its status can't be written any more
		if err != nil || res != (operator.Result{}) {
			t.Errorf("want Result{} and no error, got %+v, %v", res, err)
		}
		if got := strings.Join(rec.calls, ", "); got != "gone "+qwen {
			t.Errorf("the recorder was told %q", got)
		}
	})
	t.Run("the ModelService is being deleted", func(t *testing.T) {
		h, _, _ := newStartHarness(t)
		h.toServing(qwen, qwenSource, nil)
		h.cluster.PrependReactor("patch", "httproutes", func(k8stesting.Action) (bool, runtime.Object, error) {
			u, err := h.cluster.Get(kube.ModelServices, ns, qwen)
			if err != nil {
				t.Fatal(err)
			}
			at := metav1.NewTime(t0)
			u.SetDeletionTimestamp(&at)
			_ = h.cluster.Tracker().Update(kube.ModelServices, u, ns)
			return true, nil, notFound("httproutes")
		})
		if res, err := h.r.Reconcile(context.Background(), qwen); err != nil || res != (operator.Result{}) {
			t.Errorf("want Result{} and no error, got %+v, %v", res, err)
		}
	})
	t.Run("the model is there", func(t *testing.T) {
		h, rec, _ := newStartHarness(t)
		h.toServing(qwen, qwenSource, nil)
		h.cluster.PrependReactor("patch", "httproutes", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, notFound("httproutes") // a CRD that isn't installed answers the same
		})
		if _, err := h.r.Reconcile(context.Background(), qwen); err == nil || errors.Is(err, kube.ErrNotFound) {
			t.Errorf("want the not-found as an error, got %v", err)
		}
		if len(rec.calls) != 0 {
			t.Errorf("the recorder was told %v", rec.calls)
		}
	})
	t.Run("the model was gone before", func(t *testing.T) {
		h, rec, _ := newStartHarness(t)
		h.reconcile(qwen)
		if got := strings.Join(rec.calls, ", "); got != "gone "+qwen || rec.seen != 0 {
			t.Errorf("the recorder was told %q and saw %d starts", got, rec.seen)
		}
	})
}
