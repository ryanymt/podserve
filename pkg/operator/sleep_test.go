package operator_test

// Parked spine test (P06 T3) for T12: it replaces pkg/operator/sleep_test.go (`git rm` that file, then `git mv`
// this one onto its path, unchanged). A model with spec.autoscaling.minReplicas 0 goes to sleep (docs/design/
// operator.md "Sleep", steps 3a, 3b and 9, "The label pool"; P05 D5, D6; P06 D16): the idle check, going idle
// with the label on and the route kept, the wait, the drain, the operator's answers through the pool, what
// cancels it, and an idle model's passes. It uses harness_v03_test.go and harness_v04_test.go.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
)

// sleeper is a Ready model that sleeps after 10 minutes, has finished 5 requests, and whose metrics have been
// read once, at the clock's time. The operator's pod is out of its pool.
func sleeper(t *testing.T) *poolHarness {
	t.Helper()
	p := newPoolHarness(t)
	p.loads.loads = []kube.Load{{Succeeded: 5}}
	p.toReady(autoscaling(0, 2, "10m"))
	p.pass(30 * time.Second)
	p.cluster.ClearActions()
	return p
}

func (h *harness) goingIdle() bool {
	st := h.status(qwen)
	return st.Phase == v1alpha1.PhaseReady && st.Reason == operator.ReasonGoingIdle
}

// draining is a sleeper whose 10 minutes are over, 0 s into its drain: GoingIdle, the label on, the route there,
// and no answer through the pool in this process's memory, so its wait is PoolWaitNew.
func draining(t *testing.T) *poolHarness {
	t.Helper()
	p := sleeper(t)
	p.pass(10 * time.Minute)
	if !p.goingIdle() {
		st := p.status(qwen)
		t.Fatalf("10 minutes without a request: %s %q, want Ready and GoingIdle", st.Phase, st.Reason)
	}
	p.cluster.ClearActions()
	return p
}

// drains counts the drain calls so far.
func (p *poolHarness) drains() int {
	n := 0
	for _, c := range p.launchers.calls {
		if strings.HasPrefix(c, "drain ") {
			n++
		}
	}
	return n
}

// toDrained runs drain passes, 5 s apart, until one drains: at most PoolWaitNew's worth.
func (p *poolHarness) toDrained() {
	p.t.Helper()
	before := p.drains()
	for i := 0; i <= int(operator.PoolWaitNew/(5*time.Second)); i++ {
		p.pass(5 * time.Second)
		if p.drains() > before {
			return
		}
	}
	p.t.Fatalf("no drain in %s: %s %q, the launchers were asked %v", operator.PoolWaitNew, p.status(qwen).Phase, p.status(qwen).Reason, p.launchers.calls)
}

// answers has n drain passes, 5 s apart, probed with r; it returns the last pass's result.
func (p *poolHarness) answers(n int, r operator.ProbeResult) operator.Result {
	p.t.Helper()
	p.prober.result = r
	var res operator.Result
	for i := 0; i < n; i++ {
		res = p.pass(5 * time.Second)
	}
	return res
}

// toIdle takes a model going idle to sleep: the wait, the drain, and four answers through the pool.
func (p *poolHarness) toIdle() {
	p.t.Helper()
	p.toDrained()
	p.answers(4, poolAnswer)
	p.wantIdle("asleep")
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
	if got := strings.Join(present(h.cluster, qwen), " "); got != strings.Join(allSix(qwen), " ") {
		h.t.Errorf("%s: the route, the pool and its policies stay; there are %s", when, got)
	}
	if !h.label(qwen) {
		h.t.Errorf("%s: an idle model's pool has the operator's pod", when)
	}
	return st
}

func TestAModelGoesIdle(t *testing.T) {
	p := sleeper(t)
	p.pass(10*time.Minute - time.Second)
	if st := p.status(qwen); st.Phase != v1alpha1.PhaseReady || st.Reason != "" {
		t.Fatalf("a second before its idle period is over: %s %s", st.Phase, st.Reason)
	}
	p.cluster.ClearActions()
	res := p.pass(time.Second)
	st := p.status(qwen)
	if st.Phase != v1alpha1.PhaseReady || st.Stage != v1alpha1.StageReady || st.Reason != operator.ReasonGoingIdle ||
		st.ReasonMessage != "no request for 10m; going to sleep" || st.Endpoint != "http://10.10.0.5/v1" {
		t.Errorf("its idle period is over: %s/%s %s %q, endpoint %q", st.Phase, st.Stage, st.Reason, st.ReasonMessage, st.Endpoint)
	}
	if res.RequeueAfter != operator.RequeueFetch {
		t.Errorf("going idle: want RequeueAfter 5s, got %+v", res)
	}
	p.wantPatches("going idle", "on "+qwen)
	p.wantAfterTheWrite("going idle")
	if got := strings.Join(present(p.cluster, qwen), " "); got != strings.Join(allSix(qwen), " ") {
		t.Errorf("nothing is deleted: there are %s", got)
	}
	if !hasObject(p.cluster, kube.HPAs, qwen) || replicasOf(t, p.cluster, qwen) != 1 {
		t.Error("the HPA and the pod stay while the model drains")
	}
	for _, r := range []string{"httproutes", "inferencepools", "deployments", "horizontalpodautoscalers"} {
		if v := p.deletes(r); len(v) != 0 {
			t.Errorf("going idle: %s %v", r, v)
		}
	}
	if len(p.rec.calls) != 0 || len(p.launchers.calls) != 0 {
		t.Errorf("not asleep yet, nor drained: the recorder was told %v, the launchers %v", p.rec.calls, p.launchers.calls)
	}
	p.checkRole()
}

func TestTheIdlePeriodsDefault(t *testing.T) {
	p := newPoolHarness(t)
	p.toReady(autoscaling(0, 1, "")) // as kubectl apply leaves it
	p.pass(30 * time.Second)
	p.pass(15*time.Minute - time.Second)
	if p.goingIdle() {
		t.Error("idle before 15m")
	}
	p.pass(time.Second)
	if st := p.status(qwen); st.ReasonMessage != "no request for 15m; going to sleep" {
		t.Errorf("after 15m: %s %q", st.Reason, st.ReasonMessage)
	}
}

func TestAModelThatNeverSleeps(t *testing.T) {
	for name, scaling := range map[string]func(*v1alpha1.ModelService){"fixed": nil, "a minimum of 1": autoscaling(1, 2, "")} {
		p := newPoolHarness(t)
		p.toReady(scaling)
		p.loads.reads = 0 // the start may read its KV cache (v0.5)
		p.pass(30 * time.Second)
		p.pass(48 * time.Hour)
		if st := p.wantReady(name); st.Reason != "" || p.loads.reads != 0 {
			t.Errorf("%s: reason %q, its pods' metrics read %d times", name, st.Reason, p.loads.reads)
		}
	}
}

// Without its pod's name, or its launchers, the operator can't stand in the pool or drain: no model sleeps.
func TestNoSleepWithoutThePoolsParts(t *testing.T) {
	for name, strip := range map[string]func(r *operator.Reconciler){
		"no pod name":  func(r *operator.Reconciler) { r.PodName = "" },
		"no launchers": func(r *operator.Reconciler) { r.Launchers = nil },
	} {
		t.Run(name, func(t *testing.T) {
			p := newPoolHarness(t)
			strip(p.r)
			p.loads.loads = []kube.Load{{Succeeded: 5}}
			p.toReady(autoscaling(0, 1, "10m"))
			p.loads.reads = 0 // the start may read its KV cache (v0.5)
			for i := 0; i < 3; i++ {
				p.pass(11 * time.Minute)
			}
			if st := p.status(qwen); st.Phase != v1alpha1.PhaseReady || st.Reason != "" || p.loads.reads != 0 {
				t.Errorf("after 33 minutes: %s %s, the metrics read %d times; want Ready, and no idle check", st.Phase, st.Reason, p.loads.reads)
			}
		})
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
			p := sleeper(t)
			p.loads.loads, p.loads.errs = c.loads, c.errs
			p.pass(9 * time.Minute)
			p.loads.loads, p.loads.errs = c.then, nil
			p.pass(30 * time.Second)
			p.pass(9*time.Minute + 29*time.Second)
			if p.goingIdle() {
				t.Fatal("idle 9m59s after something moved")
			}
			p.pass(31 * time.Second)
			if !p.goingIdle() {
				t.Error("not idle 10m after the last movement")
			}
		})
	}
	t.Run("the other pod's request", func(t *testing.T) {
		p := sleeper(t)
		_ = p.cluster.SetReplicas(ns, qwen, 2)
		p.pods(fakekube.StageReady, fakekube.StageReady)
		p.loads.loads = []kube.Load{{Succeeded: 5}, {Running: 1}}
		p.pass(9 * time.Minute)
		p.pass(9 * time.Minute)
		if p.goingIdle() || p.loads.asked != 2 {
			t.Errorf("going idle %v, %d pods read, want both", p.goingIdle(), p.loads.asked)
		}
	})
	t.Run("only Ready pods are asked", func(t *testing.T) {
		p := sleeper(t)
		_ = p.cluster.SetReplicas(ns, qwen, 2)
		p.pods(fakekube.StageReady, fakekube.StageLoading)
		p.pass(30 * time.Second)
		if p.loads.asked != 1 {
			t.Errorf("%d pods read, want the Ready one", p.loads.asked)
		}
	})
}

// A pod that can't be read is logged when that begins, not on every pass.
func TestAnUnreadablePodIsLoggedOnce(t *testing.T) {
	p := sleeper(t)
	logs := captureLogs(t)
	want := func(when string, n int) {
		t.Helper()
		if got := logs.count(`"WARN"`, operator.LogUnreadable, `"model":"`+qwen+`"`, `"pod":"`+qwen+`-`, "connection refused"); got != n {
			t.Errorf("%s: %d warnings, want %d\n%s", when, got, n, logs.buf)
		}
	}
	p.loads.errs = []error{errors.New("connection refused")}
	for i := 0; i < 3; i++ {
		p.pass(30 * time.Second)
	}
	want("three passes", 1)
	p.loads.errs = nil
	p.pass(30 * time.Second)
	want("readable again", 1)
	p.loads.errs = []error{errors.New("connection refused")}
	p.pass(30 * time.Second)
	want("and not again", 2)
}

// The drain waits W from going idle: PoolWaitNew with no answer through the pool in this process's memory,
// PoolWait with one within PoolMemory. Then it asks each pod's launcher to drain, and the pass ends there.
func TestTheWaitBeforeTheDrain(t *testing.T) {
	for name, c := range map[string]struct {
		answered time.Duration // how long before going idle the pool last answered; 0: never
		wait     time.Duration
	}{
		"no answer through the pool":      {0, operator.PoolWaitNew},
		"an answer 5 hours ago":           {5 * time.Hour, operator.PoolWait},
		"an answer more than 6 hours ago": {operator.PoolMemory + time.Minute, operator.PoolWaitNew},
	} {
		t.Run(name, func(t *testing.T) {
			p := sleeper(t)
			if c.answered > 0 {
				p.clock.now = p.clock.now.Add(10*time.Minute - c.answered)
				p.r.PoolAnswered(qwen)
				p.clock.now = p.clock.now.Add(c.answered - 10*time.Minute)
			}
			p.pass(10 * time.Minute)
			if !p.goingIdle() {
				t.Fatal("not going idle")
			}
			calls := len(p.prober.calls)
			for at := 5 * time.Second; at < c.wait; at += 5 * time.Second {
				if res := p.pass(5 * time.Second); res.RequeueAfter != operator.RequeueFetch {
					t.Fatalf("waiting, %s in: %+v", at, res)
				}
			}
			if len(p.launchers.calls) != 0 || len(p.prober.calls) != calls || !p.goingIdle() {
				t.Fatalf("before %s: the launchers were asked %v, %d probes, %s", c.wait, p.launchers.calls, len(p.prober.calls)-calls, p.status(qwen).Phase)
			}
			pod := p.podNames()[0]
			if res := p.pass(5 * time.Second); res.RequeueAfter != operator.RequeueFetch {
				t.Errorf("the drain: %+v", res)
			}
			if got := strings.Join(p.launchers.calls, ", "); got != "drain "+pod {
				t.Errorf("%s after going idle, the launchers were asked: %s", c.wait, got)
			}
			if len(p.prober.calls) != calls {
				t.Error("the pass that drains probes nothing: the next one does")
			}
		})
	}
	t.Run("an answer in an earlier sleep", func(t *testing.T) {
		p := draining(t)
		p.toIdle()
		p.r.Requested(qwen)
		p.pass(time.Minute)
		p.pods(fakekube.StageReady)
		p.settle()
		p.pass(30 * time.Second)
		p.pass(10 * time.Minute)
		if !p.goingIdle() {
			t.Fatal("not going idle again")
		}
		before := p.drains()
		for i := 0; i < 11; i++ {
			p.pass(5 * time.Second)
		}
		if p.drains() != before {
			t.Fatal("drained before PoolWait")
		}
		p.pass(5 * time.Second)
		if p.drains() != before+1 {
			t.Errorf("the pool answered in the last sleep: want the drain %s after going idle", operator.PoolWait)
		}
	})
}

// The drain waits for what it needs: the label known on, and every pod readable and idle.
func TestWhatTheDrainWaitsFor(t *testing.T) {
	t.Run("a pod that can't be read", func(t *testing.T) {
		p := draining(t)
		p.loads.errs = []error{errors.New("timeout")}
		for i := 0; i < 61; i++ {
			p.pass(5 * time.Second)
		}
		if len(p.launchers.calls) != 0 || !p.goingIdle() {
			t.Fatalf("drained a pod nobody can see into: %v", p.launchers.calls)
		}
		p.loads.errs = nil
		p.pass(5 * time.Second)
		if p.drains() != 1 {
			t.Errorf("readable again: the launchers were asked %v", p.launchers.calls)
		}
	})
	t.Run("the label not known on", func(t *testing.T) {
		p := sleeper(t)
		p.cluster.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("the API server timed out")
		})
		p.advance(10 * time.Minute)
		if _, err := p.r.Reconcile(context.Background(), qwen); err == nil {
			t.Error("the label's patch failed: want the pass's error")
		}
		for i := 0; i < 61; i++ {
			p.advance(5 * time.Second)
			_, _ = p.r.Reconcile(context.Background(), qwen)
		}
		if len(p.launchers.calls) != 0 {
			t.Errorf("drained with the operator out of the pool: %v", p.launchers.calls)
		}
	})
	t.Run("a drain that fails", func(t *testing.T) {
		p := draining(t)
		for i := 0; i < 59; i++ {
			p.pass(5 * time.Second)
		}
		p.launchers.drainErr = errors.New("pod qwen3-8b-x: connection refused")
		p.advance(5 * time.Second)
		if _, err := p.r.Reconcile(context.Background(), qwen); err == nil {
			t.Error("a drain that failed is the pass's error")
		}
		p.launchers.drainErr = nil
		p.pass(time.Second)
		if p.drains() != 2 || !p.goingIdle() {
			t.Errorf("the next pass drains again: %v", p.launchers.calls)
		}
	})
	t.Run("only the pool's pods", func(t *testing.T) {
		p := sleeper(t)
		_ = p.cluster.SetReplicas(ns, qwen, 2)
		p.pods(fakekube.StageReady, fakekube.StageReady)
		p.loads.loads = []kube.Load{{Succeeded: 5}, {Succeeded: 2}}
		pods := p.podNames()
		pod, err := p.cluster.Get(kube.Pods, ns, pods[1])
		if err != nil {
			t.Fatal(err)
		}
		labels := pod.GetLabels()
		delete(labels, "pool.podserve.dev/"+qwen) // a v0.3 pod: no launcher
		pod.SetLabels(labels)
		if err := p.cluster.Tracker().Update(kube.Pods, pod, ns); err != nil {
			t.Fatal(err)
		}
		p.pass(30 * time.Second)
		p.pass(10 * time.Minute)
		p.toDrained()
		if got := strings.Join(p.launchers.calls, ", "); got != "drain "+pods[0] {
			t.Errorf("the launchers were asked %s", got)
		}
	})
}

func TestTheDrainEndsInASleep(t *testing.T) {
	p := draining(t)
	start := startLine(p.status(qwen).LastStart)
	p.toDrained()
	calls := len(p.prober.calls)
	p.cluster.ClearActions()

	// The load balancer learns: the model's answer, none, the catch-all's, its own 503, then the pool's. Any
	// answer of the operator's counts, and anything else starts the streak again.
	for _, r := range []operator.ProbeResult{reached, noAnswer, responder, responder, reached, poolAnswer,
		{Status: 503, Message: "the gateway answered 503"}} {
		p.prober.result = r
		if res := p.pass(5 * time.Second); res.RequeueAfter != operator.RequeueFetch {
			t.Errorf("draining: want RequeueAfter 5s, got %+v", res)
		}
		if !p.goingIdle() || replicasOf(t, p.cluster, qwen) != 1 {
			t.Fatalf("no four answers in a row, but the model is %s at %d replicas", p.status(qwen).Phase, replicasOf(t, p.cluster, qwen))
		}
	}
	if n := len(p.prober.calls) - calls; n != 7 || p.prober.calls[calls] != gatewayAddr+"|Qwen/Qwen3-8B" {
		t.Errorf("%d probes in 7 passes, the first %v", n, p.prober.calls[calls:])
	}
	for i, r := range []operator.ProbeResult{responder, poolAnswer, poolAnswer} {
		p.prober.result = r
		p.pass(5 * time.Second)
		if !p.goingIdle() {
			t.Fatalf("asleep after %d answers", i+1)
		}
	}

	// The fourth over 15 s: this pass is the sleep's last.
	p.prober.result = responder
	res := p.pass(5 * time.Second)
	st := p.wantIdle("four answers of the operator's, nothing running")
	if st.Reason != "" || st.ReasonMessage != "" || st.Message != "" || st.Endpoint != "http://10.10.0.5/v1" {
		t.Errorf("asleep: reason %q %q, message %q, endpoint %q; want only the endpoint", st.Reason, st.ReasonMessage, st.Message, st.Endpoint)
	}
	if res.RequeueAfter != operator.RequeueReady {
		t.Errorf("asleep: want RequeueAfter 30s, got %+v", res)
	}
	if got := strings.Join(p.rec.calls, ", "); got != "slept "+qwen {
		t.Errorf("the recorder was told %q", got)
	}
	if v := strings.Join(p.verbs("deployments/scale", false), ", "); v != "patch "+qwen {
		t.Errorf("scaled: %s", v)
	}
	if _, ok := p.buffer(qwen); ok {
		t.Error("a model without a warm node has a buffer")
	}
	p.wantPatches("the label is on all along")

	// No pass of the drain applied or deleted anything but the count.
	for _, resource := range []string{"httproutes", "inferencepools", "healthcheckpolicies", "gcpbackendpolicies", "deployments", "services", "horizontalpodautoscalers"} {
		if v := p.verbs(resource, false); len(v) != 0 {
			t.Errorf("%s: %v", resource, v)
		}
	}
	if got := strings.Join(p.launchers.calls, ", "); strings.Contains(got, "undrain") {
		t.Errorf("a sleep undrains nothing: %s", got)
	}
	p.checkRole()
	p.pass(30 * time.Second)
	p.wantCounts("asleep", 0, 0)
	p.wantStart("a sleep is no start", start)
}

// Four answers in one second say little: the streak has its span too.
func TestTheDrainsStreakTakes15Seconds(t *testing.T) {
	p := draining(t)
	p.toDrained()
	p.prober.result = poolAnswer
	for i := 0; i < 6; i++ {
		p.pass(0)
	}
	p.pass(14 * time.Second)
	if !p.goingIdle() {
		t.Fatal("asleep 14 s after the first answer")
	}
	p.pass(time.Second)
	p.wantIdle("15 s after the first")
}

// The operator's answers must come through the pool within DrainAnswerLimit of the drain, or the model stays up.
func TestAPoolThatDoesntAnswer(t *testing.T) {
	p := draining(t)
	logs := captureLogs(t)
	p.toDrained()
	pod := p.podNames()[0]
	p.answers(11, operator.ProbeResult{Status: 503, Message: "the gateway answered 503"}) // 55 s
	if !p.goingIdle() {
		t.Fatalf("55 s after the drain: %s %s", p.status(qwen).Phase, p.status(qwen).Reason)
	}
	p.cluster.ClearActions()
	res := p.pass(5 * time.Second)
	if st := p.wantReady("60 s after the drain"); st.Reason != "" || st.ReasonMessage != "" {
		t.Errorf("cancelled: %s %q", st.Reason, st.ReasonMessage)
	}
	if res.RequeueAfter != operator.RequeueFetch {
		t.Errorf("cancelled: want RequeueAfter 5s, got %+v", res)
	}
	if got := strings.Join(p.launchers.calls, ", "); got != "drain "+pod+", undrain "+pod {
		t.Errorf("the launchers were asked %s", got)
	}
	if got := strings.Join(p.rec.calls, ", "); got != "pool-silent "+qwen {
		t.Errorf("the recorder was told %q", got)
	}
	if logs.count(`"WARN"`, operator.LogPoolSilent, `"model":"`+qwen+`"`) != 1 {
		t.Errorf("the log has\n%s", logs.buf)
	}
	p.wantPatches("the label stays on until its streak")
	if replicasOf(t, p.cluster, qwen) != 1 {
		t.Error("the model stays up")
	}
}

// A request cancels the sleep, whether it reached the model or the operator, before the drain or after it.
func TestWhatCancelsADrain(t *testing.T) {
	type phase struct {
		name    string
		drained bool
	}
	for _, at := range []phase{{"waiting", false}, {"drained", true}} {
		for name, come := range map[string]func(p *poolHarness){
			"a request running":               func(p *poolHarness) { p.loads.loads = []kube.Load{{Running: 1, Succeeded: 5}} },
			"a request waiting":               func(p *poolHarness) { p.loads.loads = []kube.Load{{Waiting: 2, Succeeded: 5}} },
			"a request the operator answered": func(p *poolHarness) { p.r.Requested(qwen) },
		} {
			t.Run(at.name+", "+name, func(t *testing.T) {
				p := draining(t)
				p.pass(5 * time.Second)
				if at.drained {
					p.toDrained()
					p.answers(3, poolAnswer)
				}
				pod := p.podNames()[0]
				p.launchers.calls = nil
				come(p)
				p.cluster.ClearActions()
				if res := p.pass(5 * time.Second); res.RequeueAfter != operator.RequeueFetch {
					t.Errorf("cancelled: want RequeueAfter 5s, got %+v", res)
				}
				if st := p.wantReady("cancelled"); st.Reason != "" || st.ReasonMessage != "" {
					t.Errorf("cancelled: %s %q", st.Reason, st.ReasonMessage)
				}
				if got := strings.Join(p.launchers.calls, ", "); got != "undrain "+pod {
					t.Errorf("the launchers were asked %q", got)
				}
				p.wantPatches("the cancel")
				if len(p.rec.calls) != 0 {
					t.Errorf("the recorder was told %v", p.rec.calls)
				}

				// The label's streak takes the operator out of the pool again.
				p.loads.loads = []kube.Load{{Succeeded: 6}}
				p.prober.result = reached
				p.cluster.ClearActions()
				for i := 0; i < 4; i++ {
					p.pass(5 * time.Second)
				}
				p.wantPatches("four probes over 15 s", "off "+qwen)

				// It stays for a whole idle period, and the next drain starts from nothing: its own wait.
				p.loads.loads = []kube.Load{{Succeeded: 7}}
				p.pass(30 * time.Second)
				p.pass(10*time.Minute - time.Second)
				if p.goingIdle() {
					t.Error("going idle again within its idle period")
				}
				p.pass(time.Second)
				if !p.goingIdle() {
					t.Fatal("not going idle again after its idle period")
				}
				drains := p.drains()
				p.answers(11, poolAnswer)
				if !p.goingIdle() || p.drains() != drains || len(p.rec.calls) != 0 {
					t.Errorf("the second drain went on from the first: %s, the launchers %v, the recorder %v", p.status(qwen).Phase, p.launchers.calls, p.rec.calls)
				}
				p.checkRole()
			})
		}
	}
	t.Run("a request that came and went, before the drain", func(t *testing.T) {
		p := draining(t)
		p.pass(5 * time.Second)
		p.loads.loads = []kube.Load{{Succeeded: 6}}
		p.pass(5 * time.Second)
		if p.goingIdle() {
			t.Error("the model answered a request after it went idle, and the sleep went on")
		}
	})
	t.Run("not the requests that finish after the drain", func(t *testing.T) {
		p := draining(t)
		p.toDrained()
		p.loads.loads = []kube.Load{{Succeeded: 9}} // the load balancer's last requests, and the first probes
		p.answers(4, poolAnswer)
		p.wantIdle("drained, the finished requests don't count")
	})
	t.Run("not a request from before it", func(t *testing.T) {
		p := sleeper(t)
		p.r.Requested(qwen)
		p.pass(30 * time.Second)
		p.pass(10 * time.Minute)
		p.pass(5 * time.Second)
		if !p.goingIdle() {
			t.Error("a request recorded while the model was Ready cancelled a later drain")
		}
	})
	t.Run("after a status write that failed", func(t *testing.T) {
		p := draining(t)
		failing := true
		p.cluster.PrependReactor("update", "modelservices", func(k8stesting.Action) (bool, runtime.Object, error) {
			return failing, nil, errors.New("the API server timed out")
		})
		p.r.Requested(qwen)
		p.advance(5 * time.Second)
		if _, err := p.r.Reconcile(context.Background(), qwen); err == nil {
			t.Error("want the write's error")
		}
		failing = false
		p.pass(time.Second)
		if st := p.wantReady("the next pass"); st.Reason != "" {
			t.Errorf("the request was forgotten: %s", st.Reason)
		}
	})
	t.Run("an undrain that fails", func(t *testing.T) {
		p := draining(t)
		logs := captureLogs(t)
		p.toDrained()
		p.launchers.undrainErr = errors.New("connection refused")
		p.r.Requested(qwen)
		if res := p.pass(5 * time.Second); res.RequeueAfter != operator.RequeueFetch {
			t.Errorf("want RequeueAfter 5s, got %+v", res)
		}
		if st := p.wantReady("cancelled all the same"); st.Reason != "" {
			t.Errorf("cancelled: %s", st.Reason)
		}
		if logs.count(`"WARN"`, `"model":"`+qwen+`"`, "connection refused") != 1 {
			t.Errorf("the undrain's error is logged at WARN:\n%s", logs.buf)
		}
	})
}

// The drain's limit, for a model whose pods can't be read.
func TestTheDrainsLimit(t *testing.T) {
	t.Run("never drained", func(t *testing.T) {
		p := draining(t)
		logs := captureLogs(t)
		p.loads.errs = []error{errors.New("timeout")}
		p.pass(10*time.Minute - time.Second)
		if !p.goingIdle() || len(p.launchers.calls) != 0 {
			t.Fatalf("before the limit: %s, %v", p.status(qwen).Phase, p.launchers.calls)
		}
		res := p.pass(time.Second)
		if st := p.wantReady("10 minutes into the drain"); st.Reason != "" || len(p.rec.calls) != 0 || res.RequeueAfter != operator.RequeueFetch {
			t.Errorf("%s, the recorder was told %v, %+v", st.Reason, p.rec.calls, res)
		}
		if logs.count(`"WARN"`, operator.LogDrainGaveUp, qwen) != 1 {
			t.Errorf("the log has\n%s", logs.buf)
		}
	})
	t.Run("answered, but a pod can't be read", func(t *testing.T) {
		p := draining(t)
		p.toDrained()
		p.loads.errs = []error{errors.New("timeout")}
		p.answers(4, poolAnswer)
		if !p.goingIdle() {
			t.Fatalf("the operator answers, but nobody knows whether the pod is busy: %s", p.status(qwen).Phase)
		}
		p.answers(20, poolAnswer) // past DrainAnswerLimit: the answers came
		if !p.goingIdle() {
			t.Fatalf("the pool answered: no reason to cancel yet, %s", p.status(qwen).Phase)
		}
		p.loads.errs = nil
		p.pass(5 * time.Second)
		p.wantIdle("the pod could be read")
	})
}

// The status is all a new operator process needs to go on with a drain, or a sleep.
func TestARestartOfTheOperator(t *testing.T) {
	p := draining(t)
	p.toDrained()
	p.answers(3, poolAnswer)
	p.newOperator()
	p.cluster.ClearActions()
	p.pass(5 * time.Second)
	if !p.goingIdle() {
		t.Fatal("a new process has its own streak to count")
	}
	p.wantPatches("a new process puts the label on what it knows", "on "+qwen)
	p.toDrained() // its own wait, from its first drain pass: PoolWaitNew, since it has no memory of the pool
	p.answers(4, poolAnswer)
	p.wantIdle("drained by the new process")
	if p.drains() != 2 {
		t.Errorf("each process drains: %v", p.launchers.calls)
	}
	p.newOperator()
	p.pass(30 * time.Second)
	p.wantIdle("kept by another")
	if got := strings.Join(p.rec.calls, ", "); got != "slept "+qwen {
		t.Errorf("the recorder was told %q", got)
	}
	p.checkRole()
}

// A spot node reclaimed during the drain brings no start, and no GPU back.
func TestADrainWithoutPods(t *testing.T) {
	p := draining(t)
	start := startLine(p.status(qwen).LastStart)
	p.pods(fakekube.StageUnscheduled)
	p.pass(5 * time.Second)
	if !p.goingIdle() {
		t.Fatalf("its pod went: %s", p.status(qwen).Phase)
	}
	p.wantCounts("its pod went", 1, 0)
	for i := 0; i < 60; i++ {
		p.pass(5 * time.Second)
	}
	p.answers(4, responder)
	p.wantIdle("drained without a pod")
	p.wantStart("drained without a pod", start)
	if len(p.launchers.calls) != 0 {
		t.Errorf("no pod to drain, but the launchers were asked %v", p.launchers.calls)
	}
}

func TestASleepFromTwoPods(t *testing.T) {
	p := sleeper(t)
	_ = p.cluster.SetReplicas(ns, qwen, 2)
	p.pods(fakekube.StageReady, fakekube.StageReady)
	p.loads.loads = []kube.Load{{Succeeded: 5}, {Succeeded: 2}}
	p.pass(30 * time.Second)
	p.pass(10 * time.Minute)
	if !p.goingIdle() {
		t.Fatal("two idle pods")
	}
	pods := p.podNames()
	p.toDrained()
	if got := strings.Join(p.launchers.calls, ", "); got != fmt.Sprintf("drain %s, drain %s", pods[0], pods[1]) {
		t.Errorf("the launchers were asked %s", got)
	}
	p.answers(3, poolAnswer)
	p.loads.loads[1].Running = 1
	p.pass(5 * time.Second)
	if st := p.status(qwen); st.Phase != v1alpha1.PhaseReady || st.Reason != "" {
		t.Errorf("the second pod is busy: %s %s", st.Phase, st.Reason)
	}
}

// A model going idle at the upgrade from v0.3 has no route and v0.3 pods: nothing to drain, and the catch-all's
// answers count (the route review's R7, choice a).
func TestADrainFromV03(t *testing.T) {
	p := sleeper(t)
	p.v03Pods()
	if err := p.cluster.Tracker().Delete(kube.HTTPRoutes, ns, qwen); err != nil {
		t.Fatal(err)
	}
	p.setStatus(func(st *v1alpha1.ModelServiceStatus) {
		st.Reason, st.ReasonMessage = operator.ReasonGoingIdle, "no request for 10m; going to sleep"
	})
	p.newOperator()
	for i := 0; i < 61; i++ {
		p.pass(5 * time.Second)
	}
	p.answers(4, responder)
	st := p.status(qwen)
	if st.Phase != v1alpha1.PhaseIdle || replicasOf(t, p.cluster, qwen) != 0 {
		t.Errorf("a v0.3 drain: %s at %d replicas", st.Phase, replicasOf(t, p.cluster, qwen))
	}
	if len(p.launchers.calls) != 0 || hasObject(p.cluster, kube.HTTPRoutes, qwen) {
		t.Errorf("the launchers were asked %v; the route is back: %v", p.launchers.calls, hasObject(p.cluster, kube.HTTPRoutes, qwen))
	}
	p.pass(30 * time.Second)
	if hasObject(p.cluster, kube.HTTPRoutes, qwen) {
		t.Error("an idle pass applies nothing")
	}
}

// An idle model's pass keeps it idle, with few calls and no plan.
func TestAnIdleModelStaysIdle(t *testing.T) {
	asleep := func(t *testing.T) *poolHarness {
		p := draining(t)
		p.toIdle()
		p.pass(30 * time.Second)
		p.newOperator() // no plan in memory, and no Hub
		p.pass(30 * time.Second)
		p.cluster.ClearActions()
		return p
	}
	t.Run("nothing to do", func(t *testing.T) {
		p := asleep(t)
		for i := 0; i < 3; i++ {
			if res := p.pass(time.Hour); res.Requeue || res.RequeueAfter != operator.RequeueReady {
				t.Errorf("want RequeueAfter 30s, got %+v", res)
			}
		}
		p.wantIdle("hours later")
		for _, a := range p.cluster.Actions() {
			if v := a.GetVerb(); v != "get" || a.GetResource().Resource == "pods" || a.GetResource().Resource == "events" {
				t.Errorf("an idle pass did %s %s", v, a.GetResource().Resource)
			}
		}
		p.checkRole()
	})
	t.Run("the label after a restart", func(t *testing.T) {
		p := draining(t)
		p.toIdle()
		p.newOperator()
		p.cluster.ClearActions()
		p.pass(30 * time.Second)
		p.wantPatches("unknown", "on "+qwen)
	})
	t.Run("a pod that came back", func(t *testing.T) {
		p := asleep(t)
		_ = p.cluster.SetReplicas(ns, qwen, 1)
		p.pass(30 * time.Second)
		p.wantIdle("put right")
		p.wantCounts("put right", 0, 0)
		p.checkRole()
	})
	t.Run("another owner's Deployment", func(t *testing.T) {
		p := asleep(t)
		dep, _ := p.cluster.Get(kube.Deployments, ns, qwen)
		dep.SetOwnerReferences(nil)
		_ = p.cluster.Tracker().Update(kube.Deployments, dep, ns)
		_ = p.cluster.SetReplicas(ns, qwen, 3)
		p.pass(30 * time.Second)
		if n := replicasOf(t, p.cluster, qwen); n != 3 {
			t.Errorf("scaled a Deployment the model doesn't control to %d", n)
		}
		p.wantCounts("no Deployment of its own", 0, 0)
	})
	t.Run("the last wake's reason", func(t *testing.T) {
		p := asleep(t)
		p.setStatus(func(st *v1alpha1.ModelServiceStatus) {
			st.Reason, st.ReasonMessage, st.Message = "FailedScaleUp", "no capacity", "not ready after 30m0s (stage: node)"
		})
		p.pass(30 * time.Second)
		if st := p.wantIdle("after a wake that failed"); st.Reason != "FailedScaleUp" || st.ReasonMessage != "no capacity" || st.Message == "" {
			t.Errorf("an idle pass lost why the last wake failed: %+v", st)
		}
	})
	t.Run("a new attempt wakes it", func(t *testing.T) {
		p := asleep(t)
		if err := p.r.Kube.PatchAnnotations(context.Background(), qwen, map[string]string{v1alpha1.AnnotationRestartedAt: "2026-11-30T12:00:00Z"}); err != nil {
			t.Fatal(err)
		}
		p.pass(time.Second)
		if st := p.status(qwen); st.Phase != v1alpha1.PhasePending || st.LastStart == nil || st.LastStart.Kind != v1alpha1.StartRestart {
			t.Errorf("podserve deploy on an idle model: %s, %s", st.Phase, startLine(st.LastStart))
		}
	})
}

// Step 8 undrains a pod a sleep left drained: a started pod of the model's pool that isn't Ready. A cancel whose
// undrain failed, an operator restart mid-drain and a new attempt each leave one; an error doesn't stop the pass,
// and the next pass asks again (the T3 review's M1).
func TestAPodLeftDrained(t *testing.T) {
	t.Run("a cancel whose undrain failed", func(t *testing.T) {
		p := draining(t)
		p.pass(5 * time.Second)
		p.toDrained()
		p.answers(2, poolAnswer)
		pod := p.podNames()[0]
		p.launchers.undrainErr = errors.New("connection refused")
		p.launchers.calls = nil
		p.r.Requested(qwen)
		p.pass(5 * time.Second)
		p.wantReady("cancelled, the undrain failed")
		if got := strings.Join(p.launchers.calls, ", "); got != "undrain "+pod {
			t.Errorf("the cancel asked %q", got)
		}

		// The pod stays drained: it has started, and isn't Ready.
		p.pods(fakekube.StageStarted)
		for i := 0; i < 2; i++ {
			p.launchers.calls = nil
			p.pass(5 * time.Second) // fails the test if the pass returns an error
			if got := strings.Join(p.launchers.calls, ", "); got != "undrain "+pod {
				t.Errorf("pass %d: the launchers were asked %q, want the drained pod's undrain", i+1, got)
			}
		}
		p.launchers.undrainErr = nil
		p.launchers.calls = nil
		p.pass(5 * time.Second)
		p.pods(fakekube.StageReady)
		p.launchers.calls = nil
		p.prober.result = reached
		for i := 0; i < 4; i++ {
			p.pass(5 * time.Second)
		}
		if len(p.launchers.calls) != 0 {
			t.Errorf("a Ready pod was asked %v", p.launchers.calls)
		}
		p.wantReady("undrained")
	})
	t.Run("which pods are asked", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toServing(qwen, qwenSource, nil)
		p.reconcile(qwen)
		for _, c := range []struct {
			name  string
			stage fakekube.Stage
			v03   bool
			want  bool
		}{
			{"a pod that hasn't started", fakekube.StageLoading, false, false},
			{"a started pod that isn't Ready", fakekube.StageStarted, false, true},
			{"a v0.3 pod, without the pool label", fakekube.StageStarted, true, false},
			{"a Ready pod", fakekube.StageReady, false, false},
		} {
			p.pods(c.stage)
			if c.v03 {
				p.v03Pods()
			}
			p.launchers.calls = nil
			p.pass(5 * time.Second)
			want := ""
			if c.want {
				want = "undrain " + p.podNames()[0]
			}
			if got := strings.Join(p.launchers.calls, ", "); got != want {
				t.Errorf("%s: the launchers were asked %q, want %q", c.name, got, want)
			}
		}
	})
	t.Run("a new attempt on a drained model", func(t *testing.T) {
		p := draining(t)
		p.pass(5 * time.Second)
		p.toDrained()
		pod := p.podNames()[0]
		p.pods(fakekube.StageStarted) // drained
		// A change outside the pod template (the idle period): a new attempt, and no new pods.
		p.apply(qwen, qwenSource, autoscaling(0, 2, "20m"))
		p.launchers.calls = nil
		for i := 0; i < 3; i++ { // the attempt, the plan, then the fetch (reused) with the children
			p.reconcile(qwen)
		}
		if got := strings.Join(p.launchers.calls, ", "); got != "undrain "+pod {
			t.Errorf("the new attempt asked %q, want the drained pod's undrain", got)
		}
		if p.podNames()[0] != pod {
			t.Fatalf("a new pod %s: the template changed", p.podNames()[0])
		}
	})
}

// Before the drain, a finished-request sum that falls (a pod's container restarted, or the pod went) answered
// nothing: the drain goes on, and the sum it counts from falls with it, so the next request still cancels.
func TestAFinishedSumThatFalls(t *testing.T) {
	p := draining(t)
	p.pass(5 * time.Second)
	p.loads.loads = []kube.Load{{Succeeded: 0}} // the container restarted
	p.pass(5 * time.Second)
	if !p.goingIdle() {
		t.Fatalf("a sum that fell cancelled the drain: %s %q", p.status(qwen).Phase, p.status(qwen).Reason)
	}
	p.loads.loads = []kube.Load{{Succeeded: 1}}
	p.pass(5 * time.Second)
	if p.goingIdle() {
		t.Error("a request after the restart didn't cancel the drain")
	}
}

// A model asleep at the upgrade from v0.3 has no route, and a pool that selects its model label: its first wake's
// step 7 applies the route, the pool and its policies (the route review's R7, choice a).
func TestTheFirstWakeAfterTheUpgrade(t *testing.T) {
	p := sleeper(t)
	p.v03Pods()
	if err := p.cluster.Tracker().Delete(kube.HTTPRoutes, ns, qwen); err != nil {
		t.Fatal(err)
	}
	p.setStatus(func(st *v1alpha1.ModelServiceStatus) {
		st.Reason, st.ReasonMessage = operator.ReasonGoingIdle, "no request for 10m; going to sleep"
	})
	p.restarted()
	for i := 0; i < 61; i++ {
		p.pass(5 * time.Second)
	}
	p.answers(4, responder)
	if st := p.status(qwen); st.Phase != v1alpha1.PhaseIdle || hasObject(p.cluster, kube.HTTPRoutes, qwen) {
		t.Fatalf("asleep at the upgrade: %s, the route %v", st.Phase, hasObject(p.cluster, kube.HTTPRoutes, qwen))
	}
	p.r.Requested(qwen)
	p.pass(0)
	if st := p.status(qwen); st.Phase != v1alpha1.PhaseDeploying {
		t.Errorf("the wake: %s", st.Phase)
	}
	if got := strings.Join(present(p.cluster, qwen), " "); got != strings.Join(allSix(qwen), " ") {
		t.Errorf("the first wake applies the route, the pool and its policies: there are %s", got)
	}
}
