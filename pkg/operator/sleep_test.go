package operator_test

// Parked spine test (P05 T3) for T11: `git mv` it to pkg/operator/sleep_test.go, unchanged. A model with
// spec.autoscaling.minReplicas 0 goes to sleep (docs/design/operator.md, "Sleep" and steps 3a, 3b and 9; P05 D5,
// D6): the idle check, going idle, the drain and what cancels it, and an idle model's passes. It uses
// harness_v03_test.go.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
)

// sleeper is a Ready model that sleeps after 10 minutes, has finished 5 requests, and whose metrics have been
// read once, at the clock's time.
func sleeper(t *testing.T) (*harness, *fakeRecorder, *fakeLoads) {
	t.Helper()
	h, rec, loads := newStartHarness(t)
	loads.loads = []kube.Load{{Succeeded: 5}}
	h.toReady(autoscaling(0, 2, "10m"))
	h.pass(30 * time.Second)
	h.cluster.ClearActions()
	return h, rec, loads
}

func (h *harness) goingIdle() bool {
	st := h.status(qwen)
	return st.Phase == v1alpha1.PhaseReady && st.Reason == operator.ReasonGoingIdle
}

// draining is a sleeper whose 10 minutes are over: its route is deleted, 0 s into its drain. The gateway still
// sends requests to the model.
func draining(t *testing.T) (*harness, *fakeRecorder, *fakeLoads) {
	t.Helper()
	h, rec, loads := sleeper(t)
	h.pass(10 * time.Minute)
	if !h.goingIdle() {
		st := h.status(qwen)
		t.Fatalf("10 minutes without a request: %s %q, want Ready and GoingIdle", st.Phase, st.Reason)
	}
	h.cluster.ClearActions()
	return h, rec, loads
}

// routeGone has four drain passes probe the responder, over 15 s from 5 s from now; the sleep's last pass is the
// next.
func (h *harness) routeGone() operator.Result {
	h.t.Helper()
	h.prober.result = responder
	var res operator.Result
	for i := 0; i < 4; i++ {
		res = h.pass(5 * time.Second)
	}
	return res
}

func (h *harness) wantIdle(when string) v1alpha1.ModelServiceStatus {
	h.t.Helper()
	st := h.status(qwen)
	if st.Phase != v1alpha1.PhaseIdle || st.Stage != v1alpha1.StageIdle {
		h.t.Errorf("%s: %s/%s %s, want Idle", when, st.Phase, st.Stage, st.Reason)
	}
	if n := replicasOf(h.t, h.cluster, qwen); n != 0 {
		h.t.Errorf("%s: %d replicas, want 0", when, n)
	}
	if hasObject(h.cluster, kube.HTTPRoutes, qwen) {
		h.t.Errorf("%s: the route is there", when)
	}
	return st
}

func TestAModelGoesIdle(t *testing.T) {
	h, rec, _ := sleeper(t)
	h.pass(10*time.Minute - time.Second)
	if st := h.status(qwen); st.Phase != v1alpha1.PhaseReady || st.Reason != "" || !hasObject(h.cluster, kube.HTTPRoutes, qwen) {
		t.Fatalf("a second before its idle period is over: %s %s", st.Phase, st.Reason)
	}
	res := h.pass(time.Second)
	st := h.status(qwen)
	if st.Phase != v1alpha1.PhaseReady || st.Stage != v1alpha1.StageReady || st.Reason != operator.ReasonGoingIdle ||
		st.ReasonMessage != "no request for 10m; going to sleep" || st.Endpoint != "http://10.10.0.5/v1" {
		t.Errorf("its idle period is over: %s/%s %s %q, endpoint %q", st.Phase, st.Stage, st.Reason, st.ReasonMessage, st.Endpoint)
	}
	if res.RequeueAfter != operator.RequeueFetch {
		t.Errorf("going idle: want RequeueAfter 5s, got %+v", res)
	}
	if got := strings.Join(present(h.cluster, qwen), " "); got != strings.Join(allSix(qwen)[1:], " ") {
		t.Errorf("only the route goes; still there: %s", got)
	}
	if !hasObject(h.cluster, kube.HPAs, qwen) || replicasOf(t, h.cluster, qwen) != 1 {
		t.Error("the HPA and the pod stay while the model drains")
	}
	if len(rec.calls) != 0 {
		t.Errorf("not asleep yet, but the recorder was told %v", rec.calls)
	}
	h.checkRole()
}

func TestTheIdlePeriodsDefault(t *testing.T) {
	h, _, _ := newStartHarness(t)
	h.toReady(autoscaling(0, 1, "")) // as kubectl apply leaves it
	h.pass(30 * time.Second)
	h.pass(15*time.Minute - time.Second)
	if h.goingIdle() {
		t.Error("idle before 15m")
	}
	h.pass(time.Second)
	if st := h.status(qwen); st.ReasonMessage != "no request for 15m; going to sleep" {
		t.Errorf("after 15m: %s %q", st.Reason, st.ReasonMessage)
	}
}

func TestAModelThatNeverSleeps(t *testing.T) {
	for name, scaling := range map[string]func(*v1alpha1.ModelService){"fixed": nil, "a minimum of 1": autoscaling(1, 2, "")} {
		h, _, loads := newStartHarness(t)
		h.toReady(scaling)
		h.pass(30 * time.Second)
		h.pass(48 * time.Hour)
		if st := h.wantReady(name); st.Reason != "" || loads.reads != 0 {
			t.Errorf("%s: reason %q, its pods' metrics read %d times", name, st.Reason, loads.reads)
		}
	}
}

// Whatever moves starts the idle period again.
func TestWhatKeepsAModelAwake(t *testing.T) {
	idle := []kube.Load{{Succeeded: 5}}
	for name, c := range map[string]struct {
		loads []kube.Load
		errs  []error
		then  []kube.Load
	}{
		"a request running":            {[]kube.Load{{Running: 1, Succeeded: 5}}, nil, idle},
		"a request waiting":            {[]kube.Load{{Waiting: 1, Succeeded: 5}}, nil, idle},
		"a request that came and went": {[]kube.Load{{Succeeded: 6}}, nil, []kube.Load{{Succeeded: 6}}},
		"a pod that restarted":         {[]kube.Load{{Succeeded: 0}}, nil, []kube.Load{{Succeeded: 0}}},
		"a pod that can't be read":     {nil, []error{errors.New("timeout")}, idle},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, loads := sleeper(t)
			loads.loads, loads.errs = c.loads, c.errs
			h.pass(9 * time.Minute)
			loads.loads, loads.errs = c.then, nil
			h.pass(30 * time.Second)
			h.pass(9*time.Minute + 29*time.Second)
			if h.goingIdle() {
				t.Fatal("idle 9m59s after something moved")
			}
			h.pass(31 * time.Second)
			if !h.goingIdle() {
				t.Error("not idle 10m after the last movement")
			}
		})
	}
	t.Run("the other pod's request", func(t *testing.T) {
		h, _, loads := sleeper(t)
		_ = h.cluster.SetReplicas(ns, qwen, 2)
		h.pods(fakekube.StageReady, fakekube.StageReady)
		loads.loads = []kube.Load{{Succeeded: 5}, {Running: 1}}
		h.pass(9 * time.Minute)
		h.pass(9 * time.Minute)
		if h.goingIdle() || loads.asked != 2 {
			t.Errorf("going idle %v, %d pods read, want both", h.goingIdle(), loads.asked)
		}
	})
	t.Run("a pod that can't be read and has finished nothing", func(t *testing.T) {
		h, _, loads := sleeper(t)
		loads.loads = nil
		h.pass(30 * time.Second) // nothing finished: the sum is 0, as it is for a pod that can't be read
		loads.errs = []error{errors.New("timeout")}
		h.pass(5 * time.Minute)
		h.pass(5 * time.Minute)
		if h.goingIdle() {
			t.Fatal("a pod nobody can see into was taken for an idle one")
		}
		loads.errs = nil
		h.pass(30 * time.Second)
		h.pass(9*time.Minute + 29*time.Second)
		if h.goingIdle() {
			t.Error("idle 9m59s after it couldn't be read")
		}
	})
	t.Run("only Ready pods are asked", func(t *testing.T) {
		h, _, loads := sleeper(t)
		_ = h.cluster.SetReplicas(ns, qwen, 2)
		h.pods(fakekube.StageReady, fakekube.StageLoading)
		h.pass(30 * time.Second)
		if loads.asked != 1 {
			t.Errorf("%d pods read, want the Ready one", loads.asked)
		}
	})
}

// A pod that can't be read is logged when that begins, not on every pass.
func TestAnUnreadablePodIsLoggedOnce(t *testing.T) {
	h, _, loads := sleeper(t)
	logs := captureLogs(t)
	want := func(when string, n int) {
		t.Helper()
		if got := logs.count(`"WARN"`, operator.LogUnreadable, `"model":"`+qwen+`"`, `"pod":"`+qwen+`-`, "connection refused"); got != n {
			t.Errorf("%s: %d warnings, want %d\n%s", when, got, n, logs.buf)
		}
	}
	loads.errs = []error{errors.New("connection refused")}
	for i := 0; i < 3; i++ {
		h.pass(30 * time.Second)
	}
	want("three passes", 1)
	loads.errs = nil
	h.pass(30 * time.Second)
	want("readable again", 1)
	loads.errs = []error{errors.New("connection refused")}
	h.pass(30 * time.Second)
	want("and not again", 2)
}

// The idle period counts from Ready, whatever the model did before.
func TestTheIdlePeriodStartsAtReady(t *testing.T) {
	h, _, _ := sleeper(t)
	h.pass(9 * time.Minute)
	h.pods(fakekube.StageUnscheduled) // the spot node is reclaimed
	h.pass(30 * time.Second)
	h.pods(fakekube.StageReady)
	h.pass(5 * time.Minute)
	h.settle()
	h.pass(30 * time.Second)
	h.pass(10*time.Minute - time.Second)
	if h.goingIdle() {
		t.Error("idle before 10 minutes after Ready")
	}
	h.pass(time.Second)
	if !h.goingIdle() {
		t.Error("not idle 10 minutes after the first reading since Ready")
	}
}

func TestTheDrainEndsInASleep(t *testing.T) {
	h, rec, _ := draining(t)
	start, calls := startLine(h.status(qwen).LastStart), len(h.prober.calls)

	// The load balancer still has the route: the probe reaches the model, or nothing.
	for _, r := range []operator.ProbeResult{reached, noAnswer, responder, responder, responder, reached, responder, responder, responder,
		{Status: 503, Message: "the gateway answered 503"}} { // the load balancer's own 503
		h.prober.result = r
		if res := h.pass(5 * time.Second); res.RequeueAfter != operator.RequeueFetch {
			t.Errorf("draining: want RequeueAfter 5s, got %+v", res)
		}
		if !h.goingIdle() || replicasOf(t, h.cluster, qwen) != 1 {
			t.Fatalf("the responder hasn't answered four times in a row, but the model is %s at %d replicas", h.status(qwen).Phase, replicasOf(t, h.cluster, qwen))
		}
	}
	if n := len(h.prober.calls) - calls; n != 10 || h.prober.calls[calls] != gatewayAddr+"|Qwen/Qwen3-8B" {
		t.Errorf("%d probes in 10 passes, the first to %s", n, h.prober.calls[calls])
	}

	// Four in a row over 15 s: the route is gone. The next pass, at once, is the last.
	if res := h.routeGone(); !res.Requeue || res.RequeueAfter != 0 {
		t.Errorf("the fourth answer of the responder: want a pass at once, got %+v", res)
	}
	if !h.goingIdle() || replicasOf(t, h.cluster, qwen) != 1 {
		t.Fatal("asleep before the pods were looked at again")
	}
	calls = len(h.prober.calls)
	res := h.pass(0)
	st := h.wantIdle("the route gone, nothing running")
	if st.Reason != "" || st.ReasonMessage != "" || st.Message != "" || st.Endpoint != "http://10.10.0.5/v1" {
		t.Errorf("asleep: reason %q %q, message %q, endpoint %q; want only the endpoint", st.Reason, st.ReasonMessage, st.Message, st.Endpoint)
	}
	if res.RequeueAfter != operator.RequeueReady || len(h.prober.calls) != calls {
		t.Errorf("asleep: %+v after %d more probes", res, len(h.prober.calls)-calls)
	}
	if got := strings.Join(rec.calls, ", "); got != "slept "+qwen {
		t.Errorf("the recorder was told %q", got)
	}

	// No pass of the drain applied anything: it only deleted the route and scaled.
	for _, resource := range []string{"httproutes", "deployments", "services", "inferencepools", "horizontalpodautoscalers"} {
		if v := h.verbs(resource, false); len(v) != 0 {
			t.Errorf("%s: %v", resource, v)
		}
	}
	if v := strings.Join(h.verbs("deployments/scale", false), ", "); v != "patch "+qwen {
		t.Errorf("scaled: %s", v)
	}
	h.pass(30 * time.Second)
	h.wantCounts("asleep", 0, 0)
	h.wantStart("a sleep is no start", start)
	h.checkRole()
}

// Four answers in one second say little: the streak has its span too.
func TestTheDrainsStreakTakes15Seconds(t *testing.T) {
	h, _, _ := draining(t)
	h.prober.result = responder
	for i := 0; i < 6; i++ {
		if res := h.pass(0); res.Requeue {
			t.Errorf("pass %d in the same second: %+v", i, res)
		}
	}
	h.pass(14 * time.Second)
	h.pass(0)
	if !h.goingIdle() {
		t.Fatal("asleep 14 s after the first answer")
	}
	h.pass(time.Second)
	h.pass(0)
	h.wantIdle("15 s after the first")
}

// A route that is there again, or still, goes on the next pass.
func TestEveryDrainPassDeletesTheRoute(t *testing.T) {
	h, _, _ := sleeper(t)
	route, err := h.cluster.Get(kube.HTTPRoutes, ns, qwen)
	if err != nil {
		t.Fatal(err)
	}
	failing := true
	h.cluster.PrependReactor("delete", "httproutes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return failing, nil, errors.New("the API server timed out")
	})
	h.advance(10 * time.Minute)
	if _, err := h.r.Reconcile(context.Background(), qwen); err == nil {
		t.Error("a delete that failed is an error, for the loop to try again")
	}
	if !h.goingIdle() {
		t.Fatalf("the status comes before the delete: %s %q", h.status(qwen).Phase, h.status(qwen).Reason)
	}
	failing = false
	h.pass(time.Second)
	if hasObject(h.cluster, kube.HTTPRoutes, qwen) {
		t.Error("the next pass left the route")
	}
	if err := h.cluster.Tracker().Create(kube.HTTPRoutes, route, ns); err != nil {
		t.Fatal(err)
	}
	h.pass(5 * time.Second)
	if hasObject(h.cluster, kube.HTTPRoutes, qwen) || !h.goingIdle() {
		t.Error("a route that came back is still there")
	}
}

// A request cancels the sleep, whether it reached the model or the responder.
func TestWhatCancelsADrain(t *testing.T) {
	for name, come := range map[string]func(h *harness, loads *fakeLoads){
		"a request running":                func(_ *harness, l *fakeLoads) { l.loads = []kube.Load{{Running: 1, Succeeded: 5}} },
		"a request waiting":                func(_ *harness, l *fakeLoads) { l.loads = []kube.Load{{Waiting: 2, Succeeded: 5}} },
		"a request the responder answered": func(h *harness, _ *fakeLoads) { h.r.Requested(qwen) },
	} {
		t.Run(name, func(t *testing.T) {
			h, rec, loads := draining(t)
			h.routeGone() // even in the last pass
			come(h, loads)
			if res := h.pass(0); !res.Requeue {
				t.Errorf("cancelled: want a pass at once, got %+v", res)
			}
			if st := h.wantReady("cancelled"); st.Reason != "" || st.ReasonMessage != "" {
				t.Errorf("cancelled: %s %q", st.Reason, st.ReasonMessage)
			}
			h.prober.result = reached
			h.pass(0)
			if !hasObject(h.cluster, kube.HTTPRoutes, qwen) {
				t.Error("the next pass didn't bring the route back")
			}
			loads.loads = []kube.Load{{Succeeded: 6}}
			h.pass(30 * time.Second)

			// It stays for a whole idle period, and the next drain starts from nothing.
			h.pass(10*time.Minute - time.Second)
			if h.goingIdle() {
				t.Error("going idle again within its idle period")
			}
			h.pass(time.Second)
			if !h.goingIdle() {
				t.Fatal("not going idle again after its idle period")
			}
			h.prober.result = responder
			for i := 0; i < 3; i++ {
				h.pass(5 * time.Second)
			}
			if !h.goingIdle() || len(rec.calls) != 0 {
				t.Errorf("the second drain counts the first one's probes, or its request: %s, %v", h.status(qwen).Phase, rec.calls)
			}
			h.checkRole()
		})
	}
	t.Run("not the requests that have finished", func(t *testing.T) {
		h, _, loads := draining(t)
		loads.loads = []kube.Load{{Succeeded: 9}} // the drain's own probes reach the model at first
		h.pass(5 * time.Second)
		if !h.goingIdle() {
			t.Error("the drain's own probes cancelled it")
		}
	})
	t.Run("not a request from before it", func(t *testing.T) {
		h, _, _ := sleeper(t)
		h.r.Requested(qwen)
		h.pass(30 * time.Second)
		h.pass(10 * time.Minute)
		h.pass(5 * time.Second)
		if !h.goingIdle() {
			t.Error("a request recorded while the model was Ready cancelled a later drain")
		}
	})
	t.Run("after a status write that failed", func(t *testing.T) {
		h, _, _ := draining(t)
		failing := true
		h.cluster.PrependReactor("update", "modelservices", func(k8stesting.Action) (bool, runtime.Object, error) {
			return failing, nil, errors.New("the API server timed out")
		})
		h.r.Requested(qwen)
		h.advance(5 * time.Second)
		if _, err := h.r.Reconcile(context.Background(), qwen); err == nil {
			t.Error("want the write's error")
		}
		failing = false
		h.pass(time.Second)
		if st := h.wantReady("the next pass"); st.Reason != "" {
			t.Errorf("the request was forgotten: %s", st.Reason)
		}
	})
}

// The drain's limit, for a route that never seems to go.
func TestTheDrainsLimit(t *testing.T) {
	t.Run("nothing running: asleep", func(t *testing.T) {
		h, rec, _ := draining(t)
		logs := captureLogs(t)
		h.pass(10*time.Minute - time.Second)
		if !h.goingIdle() {
			t.Fatal("asleep before the limit")
		}
		h.pass(time.Second)
		h.wantIdle("the route still answers after 10 minutes")
		if logs.count(`"WARN"`, operator.LogDrainLimit, qwen) != 1 || strings.Join(rec.calls, "") != "slept "+qwen {
			t.Errorf("the recorder was told %v, and the log has\n%s", rec.calls, logs.buf)
		}
	})
	t.Run("a pod that can't be read: awake", func(t *testing.T) {
		h, rec, loads := draining(t)
		logs := captureLogs(t)
		loads.errs = []error{errors.New("timeout")}
		h.routeGone()
		if res := h.pass(5 * time.Second); !h.goingIdle() || res.RequeueAfter != operator.RequeueFetch {
			t.Fatalf("the route is gone, but nobody knows whether the pod is busy: %s, %+v", h.status(qwen).Phase, res)
		}
		h.pass(10 * time.Minute)
		if st := h.wantReady("still not readable after 10 minutes"); st.Reason != "" || len(rec.calls) != 0 {
			t.Errorf("%s, the recorder was told %v", st.Reason, rec.calls)
		}
		if logs.count(`"WARN"`, operator.LogDrainGaveUp, qwen) != 1 {
			t.Errorf("the log has\n%s", logs.buf)
		}
	})
	t.Run("readable again: asleep", func(t *testing.T) {
		h, _, loads := draining(t)
		loads.errs = []error{errors.New("timeout")}
		h.routeGone()
		h.pass(5 * time.Second)
		loads.errs = nil
		h.pass(5 * time.Second)
		h.wantIdle("the pod could be read")
	})
}

// The status is all a new operator process needs to go on with a drain, or a sleep.
func TestARestartOfTheOperator(t *testing.T) {
	h, rec, _ := draining(t)
	h.prober.result = responder
	for i := 0; i < 3; i++ {
		h.pass(5 * time.Second)
	}
	h.newOperator()
	h.pass(5 * time.Second)
	h.pass(0)
	if !h.goingIdle() {
		t.Fatal("a new process has its own streak to count")
	}
	for i := 0; i < 3; i++ {
		h.pass(5 * time.Second)
	}
	h.pass(0)
	h.wantIdle("drained by the new process")
	h.newOperator()
	h.pass(30 * time.Second)
	h.wantIdle("kept by another")
	if got := strings.Join(rec.calls, ", "); got != "slept "+qwen {
		t.Errorf("the recorder was told %q", got)
	}
	h.checkRole()
}

// A spot node reclaimed during the drain brings no start, and no GPU back.
func TestADrainWithoutPods(t *testing.T) {
	h, _, _ := draining(t)
	start := startLine(h.status(qwen).LastStart)
	h.pods(fakekube.StageUnscheduled)
	h.pass(5 * time.Second)
	if !h.goingIdle() {
		t.Fatalf("its pod went: %s", h.status(qwen).Phase)
	}
	h.wantCounts("its pod went", 1, 0)
	h.routeGone()
	h.pass(0)
	h.wantIdle("drained without a pod")
	h.wantStart("drained without a pod", start)
}

func TestASleepFromTwoPods(t *testing.T) {
	h, _, loads := sleeper(t)
	_ = h.cluster.SetReplicas(ns, qwen, 2)
	h.pods(fakekube.StageReady, fakekube.StageReady)
	loads.loads = []kube.Load{{Succeeded: 5}, {Succeeded: 2}}
	h.pass(30 * time.Second)
	h.pass(10 * time.Minute)
	if !h.goingIdle() {
		t.Fatal("two idle pods")
	}
	h.routeGone()
	loads.loads[1].Running = 1
	h.pass(0)
	if st := h.status(qwen); st.Phase != v1alpha1.PhaseReady || st.Reason != "" {
		t.Errorf("the second pod is busy: %s %s", st.Phase, st.Reason)
	}
}

// An idle model's pass keeps it idle, with few calls and no plan.
func TestAnIdleModelStaysIdle(t *testing.T) {
	asleep := func(t *testing.T) *harness {
		h, _, _ := draining(t)
		h.routeGone()
		h.pass(0)
		h.wantIdle("setup")
		h.pass(30 * time.Second)
		h.newOperator() // no plan in memory, and no Hub
		h.cluster.ClearActions()
		return h
	}
	t.Run("nothing to do", func(t *testing.T) {
		h := asleep(t)
		for i := 0; i < 3; i++ {
			if res := h.pass(time.Hour); res.Requeue || res.RequeueAfter != operator.RequeueReady {
				t.Errorf("want RequeueAfter 30s, got %+v", res)
			}
		}
		h.wantIdle("hours later")
		for _, a := range h.cluster.Actions() {
			if v := a.GetVerb(); v != "get" || a.GetResource().Resource == "pods" || a.GetResource().Resource == "events" {
				t.Errorf("an idle pass did %s %s", v, a.GetResource().Resource)
			}
		}
		h.checkRole()
	})
	t.Run("a route and a pod that came back", func(t *testing.T) {
		h := asleep(t)
		ms, _ := h.r.Kube.Get(context.Background(), qwen)
		yes := true
		route := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute",
			"metadata": map[string]any{"name": qwen, "namespace": ns}}}
		route.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "podserve.dev/v1alpha1", Kind: v1alpha1.Kind, Name: qwen, UID: ms.UID, Controller: &yes}})
		if err := h.cluster.Add(kube.HTTPRoutes, route); err != nil {
			t.Fatal(err)
		}
		_ = h.cluster.SetReplicas(ns, qwen, 1)
		h.pass(30 * time.Second)
		h.wantIdle("put right")
		h.wantCounts("put right", 0, 0)
		h.checkRole()
	})
	t.Run("another owner's Deployment", func(t *testing.T) {
		h := asleep(t)
		dep, _ := h.cluster.Get(kube.Deployments, ns, qwen)
		dep.SetOwnerReferences(nil)
		_ = h.cluster.Tracker().Update(kube.Deployments, dep, ns)
		_ = h.cluster.SetReplicas(ns, qwen, 3)
		h.pass(30 * time.Second)
		if n := replicasOf(t, h.cluster, qwen); n != 3 {
			t.Errorf("scaled a Deployment the model doesn't control to %d", n)
		}
		h.wantCounts("no Deployment of its own", 0, 0)
	})
	t.Run("the last wake's reason", func(t *testing.T) {
		h := asleep(t)
		h.setStatus(func(st *v1alpha1.ModelServiceStatus) {
			st.Reason, st.ReasonMessage, st.Message = "FailedScaleUp", "no capacity", "not ready after 30m0s (stage: node)"
		})
		h.pass(30 * time.Second)
		if st := h.wantIdle("after a wake that failed"); st.Reason != "FailedScaleUp" || st.ReasonMessage != "no capacity" || st.Message == "" {
			t.Errorf("an idle pass lost why the last wake failed: %+v", st)
		}
	})
	t.Run("a new attempt wakes it", func(t *testing.T) {
		h := asleep(t)
		if err := h.r.Kube.PatchAnnotations(context.Background(), qwen, map[string]string{v1alpha1.AnnotationRestartedAt: "2026-11-30T12:00:00Z"}); err != nil {
			t.Fatal(err)
		}
		h.pass(time.Second)
		if st := h.status(qwen); st.Phase != v1alpha1.PhasePending || st.LastStart == nil || st.LastStart.Kind != v1alpha1.StartRestart {
			t.Errorf("podserve deploy on an idle model: %s, %s", st.Phase, startLine(st.LastStart))
		}
	})
}
