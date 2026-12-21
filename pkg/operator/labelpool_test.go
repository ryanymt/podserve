package operator_test

// Parked spine test (P06 T3) for T12: `git mv` it to pkg/operator/labelpool_test.go, unchanged. The label the
// operator's own pod carries for each model (docs/design/operator.md "The label pool"; P06 D16, the route
// review's R4, R5, R12): by the step each pass ends in, after the pass's status write, its own streak, what
// this process knows, and the sweep. It uses harness_v03_test.go and harness_v04_test.go.

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

func (h *harness) wantPatches(when string, want ...string) {
	h.t.Helper()
	if got := strings.Join(h.labelPatches(), ", "); got != strings.Join(want, ", ") {
		h.t.Errorf("%s: the label's patches are [%s], want [%s]", when, got, strings.Join(want, ", "))
	}
}

// wantAfterTheWrite checks that the pass's status write came before its label patch.
func (h *harness) wantAfterTheWrite(when string) {
	h.t.Helper()
	write, patch := h.actionIndex("update", "modelservices/status"), h.actionIndex("patch", "pods")
	if write < 0 || patch < 0 || patch < write {
		h.t.Errorf("%s: the status write is action %d and the label's patch %d: the patch comes last", when, write, patch)
	}
}

func TestTheLabelThroughADeploy(t *testing.T) {
	p := newPoolHarness(t)
	p.toServing(qwen, qwenSource, nil) // the attempt, the plan, and the fetch
	p.wantPatches("Pending and Caching leave it as it is")

	p.cluster.ClearActions()
	p.reconcile(qwen) // the children, and no pod yet
	if st := p.status(qwen); st.Phase != v1alpha1.PhaseDeploying {
		t.Fatalf("after the children: %s", st.Phase)
	}
	p.wantPatches("no Ready pod", "on "+qwen)
	p.wantAfterTheWrite("no Ready pod")
	if !p.label(qwen) {
		t.Error("the operator's pod doesn't carry the label")
	}
	p.cluster.ClearActions()
	p.pass(5 * time.Second)
	p.wantPatches("known on: no patch")

	if err := p.cluster.SetServingPods(ns, qwen, fakekube.StageReady); err != nil {
		t.Fatal(err)
	}
	if err := p.cluster.SetGatewayAddress(ns, platform.GatewayName, gatewayAddr); err != nil {
		t.Fatal(err)
	}
	p.cluster.ClearActions()
	p.prober.result = reached
	calls := len(p.prober.calls)
	p.pass(5 * time.Second)
	p.pass(5 * time.Second)
	p.pass(5 * time.Second)
	if n := len(p.prober.calls) - calls; n != 3 {
		t.Errorf("step 9's probe counts for both streaks: %d probes in three passes, want 3", n)
	}
	p.wantPatches("three probes")
	p.cluster.ClearActions()
	p.pass(5 * time.Second)
	if st := p.status(qwen); st.Phase != v1alpha1.PhaseReady {
		t.Fatalf("four probes over 15 s: %s", st.Phase)
	}
	p.wantPatches("Ready: the probe that completes step 9's streak completes the label's", "off "+qwen)
	p.wantAfterTheWrite("Ready")
	if p.label(qwen) {
		t.Error("a Ready model keeps the operator's pod in its pool")
	}

	p.cluster.ClearActions()
	calls = len(p.prober.calls)
	for i := 0; i < 3; i++ {
		p.pass(30 * time.Second)
	}
	p.wantPatches("a Ready model's passes")
	if len(p.prober.calls) != calls {
		t.Errorf("a Ready model, its label known off, was probed %d times", len(p.prober.calls)-calls)
	}
	p.checkRole()
}

// A floor of 2 with one Ready pod isn't Ready, but its pod serves: the label's own streak takes the operator out.
func TestTheLabelsOwnStreak(t *testing.T) {
	p := newPoolHarness(t)
	p.toServing(qwen, qwenSource, autoscaling(2, 3, ""))
	p.reconcile(qwen)
	if err := p.cluster.SetGatewayAddress(ns, platform.GatewayName, gatewayAddr); err != nil {
		t.Fatal(err)
	}
	p.pods(fakekube.StageReady, fakekube.StageLoading)
	p.cluster.ClearActions()
	calls := len(p.prober.calls)

	// A probe of its own, every 5 s; one that doesn't reach the model starts it again.
	for i, r := range []operator.ProbeResult{reached, reached, noAnswer, reached, reached, reached} {
		p.prober.result = r
		if res := p.pass(5 * time.Second); res.RequeueAfter != operator.RequeueFetch {
			t.Errorf("probe %d: want RequeueAfter 5s, got %+v", i, res)
		}
	}
	if n := len(p.prober.calls) - calls; n != 6 || p.prober.calls[calls] != gatewayAddr+"|Qwen/Qwen3-8B" {
		t.Errorf("%d probes in six passes, the first %v; want six through the Gateway", n, p.prober.calls[calls:])
	}
	p.wantPatches("three in a row over 10 s")
	p.cluster.ClearActions()
	p.pass(5 * time.Second)
	p.wantPatches("four in a row over 15 s", "off "+qwen)
	if st := p.status(qwen); st.Phase != v1alpha1.PhaseDeploying {
		t.Errorf("one Ready pod of a floor of 2: %s", st.Phase)
	}

	// Known off: no more probes for it, and the second pod's Ready is step 9's affair.
	calls = len(p.prober.calls)
	p.cluster.ClearActions()
	p.pass(5 * time.Second)
	if len(p.prober.calls) != calls {
		t.Error("the label is off, but the pass still probes for it")
	}
	p.pods(fakekube.StageReady, fakekube.StageReady)
	p.settle()
	p.wantPatches("the floor Ready")
}

// A Ready model that loses its pods puts the operator back in its pool, and takes it out once a pod serves.
func TestTheLabelThroughARecovery(t *testing.T) {
	p := newPoolHarness(t)
	p.toReady(nil)
	p.pods(fakekube.StageUnscheduled) // the spot node is reclaimed
	p.cluster.ClearActions()
	p.pass(30 * time.Second)
	if st := p.status(qwen); st.Phase != v1alpha1.PhaseDeploying {
		t.Fatalf("its pod went: %s", st.Phase)
	}
	p.wantPatches("its pod went", "on "+qwen)
	p.wantAfterTheWrite("its pod went")

	p.pods(fakekube.StageLoading)
	p.cluster.ClearActions()
	p.pass(time.Minute)
	p.wantPatches("loading")
	p.pods(fakekube.StageReady)
	p.cluster.ClearActions()
	p.settle()
	p.wantPatches("Ready again", "off "+qwen)
}

// A model that stops, or goes, takes its label with it.
func TestTheLabelOfAModelThatGoes(t *testing.T) {
	t.Run("a start that fails", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toServing(qwen, qwenSource, nil)
		p.reconcile(qwen) // the label on
		if err := p.cluster.SetServingPodsFrom(ns, qwen, "../../testdata/kube/failures/crashloop"); err != nil {
			t.Fatal(err)
		}
		p.cluster.ClearActions()
		p.pass(time.Minute)
		if st := p.status(qwen); st.Phase != v1alpha1.PhaseFailed {
			t.Fatalf("a crash loop: %s", st.Phase)
		}
		p.wantPatches("the attempt failed", "off "+qwen)
		p.wantAfterTheWrite("the attempt failed")
		p.cluster.ClearActions()
		p.pass(30 * time.Second)
		p.wantPatches("a Failed model's next pass")
	})
	t.Run("a Failed model this process doesn't know", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toServing(qwen, qwenSource, nil)
		p.reconcile(qwen)
		if err := p.cluster.SetServingPodsFrom(ns, qwen, "../../testdata/kube/failures/crashloop"); err != nil {
			t.Fatal(err)
		}
		p.pass(time.Minute)
		p.setLabel(qwen, true) // as an operator that died before its patch left it
		p.newOperator()
		p.cluster.ClearActions()
		p.pass(30 * time.Second)
		p.wantPatches("unknown counts as differing", "off "+qwen)
		if p.label(qwen) {
			t.Error("the label stays on a Failed model")
		}
	})
	for name, gone := range map[string]func(p *poolHarness){
		"deleted": func(p *poolHarness) {
			if err := p.cluster.Tracker().Delete(kube.ModelServices, ns, qwen); err != nil {
				t.Fatal(err)
			}
		},
		"being deleted": func(p *poolHarness) {
			ms, err := p.cluster.Get(kube.ModelServices, ns, qwen)
			if err != nil {
				t.Fatal(err)
			}
			now := metav1.NewTime(p.clock.now)
			ms.SetDeletionTimestamp(&now)
			ms.SetFinalizers([]string{"foregroundDeletion"})
			if err := p.cluster.Tracker().Update(kube.ModelServices, ms, ns); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPoolHarness(t)
			p.toServing(qwen, qwenSource, nil)
			p.reconcile(qwen)
			gone(p)
			p.cluster.ClearActions()
			if res := p.pass(time.Second); res != (operator.Result{}) {
				t.Errorf("want Result{}, got %+v", res)
			}
			p.wantPatches(name, "off "+qwen)
			if p.label(qwen) {
				t.Error("the label outlives its model")
			}
		})
	}
}

// What this process knows of the label decides whether it patches: a patch that fails is the pass's error, and
// the next pass patches again; a status write that fails comes with no patch.
func TestTheLabelsPatchAndItsErrors(t *testing.T) {
	t.Run("the patch fails", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toServing(qwen, qwenSource, nil)
		failing := true
		p.cluster.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			return failing, nil, errors.New("the API server timed out")
		})
		p.cluster.ClearActions()
		if _, err := p.r.Reconcile(context.Background(), qwen); err == nil {
			t.Error("a patch that failed is the pass's error")
		}
		if st := p.status(qwen); st.Phase != v1alpha1.PhaseDeploying {
			t.Errorf("the status is written before the patch: %s", st.Phase)
		}
		failing = false
		p.cluster.ClearActions()
		p.pass(time.Second)
		p.wantPatches("the next pass", "on "+qwen)
		p.cluster.ClearActions()
		p.pass(5 * time.Second)
		p.wantPatches("and then known")
	})
	t.Run("the status write fails", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toServing(qwen, qwenSource, nil)
		p.reconcile(qwen)
		if err := p.cluster.SetServingPods(ns, qwen, fakekube.StageReady); err != nil {
			t.Fatal(err)
		}
		if err := p.cluster.SetGatewayAddress(ns, platform.GatewayName, gatewayAddr); err != nil {
			t.Fatal(err)
		}
		p.prober.result = reached
		for i := 0; i < 3; i++ {
			p.pass(5 * time.Second)
		}
		failing := true
		p.cluster.PrependReactor("update", "modelservices", func(k8stesting.Action) (bool, runtime.Object, error) {
			return failing, nil, errors.New("the API server timed out")
		})
		p.cluster.ClearActions()
		p.advance(5 * time.Second)
		if _, err := p.r.Reconcile(context.Background(), qwen); err == nil {
			t.Error("want the write's error")
		}
		p.wantPatches("Ready not written")
		if !p.label(qwen) {
			t.Error("the label came off while the status still says the start")
		}
		failing = false
		p.cluster.ClearActions()
		for i := 0; i < 4; i++ { // a Ready that wasn't written takes its streak with it (step 9)
			p.pass(5 * time.Second)
		}
		if st := p.status(qwen); st.Phase != v1alpha1.PhaseReady {
			t.Fatalf("four passes later: %s", st.Phase)
		}
		p.wantPatches("Ready written", "off "+qwen)
	})
}

// restarted is a new operator process whose Hub answers, so a Ready model's pass gets past its plan.
func (p *poolHarness) restarted() {
	p.newOperator()
	p.r.Hubs = func(string) modelservice.Hub { return fixtureHub{} }
}

// A new process knows nothing of the label: its streak runs again, unless the sweep has read the pod.
func TestTheLabelAfterARestart(t *testing.T) {
	t.Run("not swept", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toReady(nil)
		p.restarted()
		p.cluster.ClearActions()
		calls := len(p.prober.calls)
		if res := p.pass(30 * time.Second); res.RequeueAfter != operator.RequeueFetch {
			t.Errorf("unknown: the streak runs, every 5 s; got %+v", res)
		}
		for i := 0; i < 3; i++ {
			p.pass(5 * time.Second)
		}
		if n := len(p.prober.calls) - calls; n != 4 {
			t.Errorf("%d probes, want 4", n)
		}
		p.wantPatches("four probes over 15 s", "off "+qwen)
		calls = len(p.prober.calls)
		if res := p.pass(5 * time.Second); res.RequeueAfter != operator.RequeueReady || len(p.prober.calls) != calls {
			t.Errorf("known off: %+v, %d more probes", res, len(p.prober.calls)-calls)
		}
	})
	t.Run("swept", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toReady(nil)
		p.restarted()
		if err := p.r.SweepPoolLabels(context.Background(), []string{qwen}); err != nil {
			t.Fatal(err)
		}
		p.cluster.ClearActions()
		calls := len(p.prober.calls)
		if res := p.pass(30 * time.Second); res.RequeueAfter != operator.RequeueReady || len(p.prober.calls) != calls {
			t.Errorf("the sweep found no label: %+v, %d probes", res, len(p.prober.calls)-calls)
		}
		p.wantPatches("known off")
	})
	t.Run("swept, the label left on", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toReady(nil)
		p.setLabel(qwen, true)
		p.restarted()
		if err := p.r.SweepPoolLabels(context.Background(), []string{qwen}); err != nil {
			t.Fatal(err)
		}
		p.cluster.ClearActions()
		p.prober.result = reached
		p.pass(30 * time.Second)
		for i := 0; i < 3; i++ {
			p.pass(5 * time.Second)
		}
		p.wantPatches("known on, then the streak", "off "+qwen)
	})
}

// The sweep removes the labels of models that are gone, and nothing else.
func TestTheSweep(t *testing.T) {
	p := newPoolHarness(t)
	for _, m := range []string{qwen, "deleted-while-down", "another-gone"} {
		p.setLabel(m, true)
	}
	p.cluster.ClearActions()
	if err := p.r.SweepPoolLabels(context.Background(), []string{qwen, "still-here"}); err != nil {
		t.Fatal(err)
	}
	got := p.labelPatches()
	sort.Strings(got)
	if strings.Join(got, ", ") != "off another-gone, off deleted-while-down" {
		t.Errorf("the sweep's patches: %v", got)
	}
	pod, _ := p.cluster.Get(kube.Pods, ns, operatorPod)
	if pod.GetLabels()["app.kubernetes.io/name"] != "podserve-operator" || !p.label(qwen) {
		t.Errorf("the sweep touched a label it doesn't own: %v", pod.GetLabels())
	}
	p.cluster.ClearActions()
	if err := p.r.SweepPoolLabels(context.Background(), []string{qwen}); err != nil {
		t.Fatal(err)
	}
	p.wantPatches("nothing stray")
	if v := p.verbs("pods", true); strings.Join(v, ", ") != "get "+operatorPod {
		t.Errorf("a sweep reads the operator's pod once: %v", v)
	}
	p.checkRole()

	t.Run("a later sweep keeps what this process knows", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toReady(nil)         // the label known off
		p.setLabel(qwen, true) // as a sweep that raced the pass's patch would have read it
		if err := p.r.SweepPoolLabels(context.Background(), []string{qwen}); err != nil {
			t.Fatal(err)
		}
		p.cluster.ClearActions()
		calls := len(p.prober.calls)
		if res := p.pass(30 * time.Second); res.RequeueAfter != operator.RequeueReady || len(p.prober.calls) != calls {
			t.Errorf("known off: %+v, %d probes", res, len(p.prober.calls)-calls)
		}
		p.wantPatches("known off")
	})
	t.Run("a read that fails", func(t *testing.T) {
		p := newPoolHarness(t)
		p.cluster.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("the API server timed out")
		})
		if err := p.r.SweepPoolLabels(context.Background(), []string{qwen}); err == nil {
			t.Error("want the read's error")
		}
	})
	t.Run("no pod name", func(t *testing.T) {
		p := newPoolHarness(t)
		p.setLabel("gone", true)
		p.r.PodName = ""
		p.cluster.ClearActions()
		if err := p.r.SweepPoolLabels(context.Background(), nil); err != nil || len(p.cluster.Actions()) != 0 {
			t.Errorf("without its pod's name the sweep does nothing: %v, %d actions", err, len(p.cluster.Actions()))
		}
	})
}

// Without its pod's name the operator patches no label, and probes for none.
func TestNoLabelWithoutThePodsName(t *testing.T) {
	p := newPoolHarness(t)
	p.r.PodName = ""
	p.toServing(qwen, qwenSource, autoscaling(2, 3, ""))
	p.reconcile(qwen)
	if err := p.cluster.SetGatewayAddress(ns, platform.GatewayName, gatewayAddr); err != nil {
		t.Fatal(err)
	}
	p.pods(fakekube.StageReady, fakekube.StageLoading)
	calls := len(p.prober.calls)
	for i := 0; i < 4; i++ {
		if res := p.pass(30 * time.Second); res.RequeueAfter != operator.RequeueFetch {
			t.Errorf("a model at its floor's loading: %+v", res)
		}
	}
	if len(p.prober.calls) != calls || len(p.verbs("pods", false)) != 0 {
		t.Errorf("%d probes, pod actions %v", len(p.prober.calls)-calls, p.verbs("pods", false))
	}
}

// The order of a pass's actions, and what a Ready model's routine pass costs: v0.4 adds nothing to it.
func TestAReadyModelsPassCostsNoMore(t *testing.T) {
	count := func(p *poolHarness) int {
		p.toReady(nil)
		p.pass(30 * time.Second)
		p.cluster.ClearActions()
		p.pass(30 * time.Second)
		return len(p.cluster.Actions())
	}
	v04 := newPoolHarness(t)
	v03 := newPoolHarness(t)
	v03.r.PodName, v03.r.Launchers, v03.r.Kube.Discovery = "", nil, nil
	if a, b := count(v04), count(v03); a != b {
		t.Errorf("a Ready model's pass makes %d API requests, %d without the label pool", a, b)
	}
}

// A busy model keeps a probe past its deadline. The responder answers at once, so a probe that was sent and timed
// out went to a model pod: it counts for the label's streak, and the operator leaves the pool in four probes rather
// than probing a busy model for as long as its load lasts (the T3 review's M3). Step 9's own streak still starts
// again on a timeout, as in v0.3.
func TestTheLabelOfABusyModel(t *testing.T) {
	busy := operator.ProbeResult{Timeout: true, Message: "the gateway didn't answer: context deadline exceeded"}
	t.Run("Ready, the label on", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toReady(nil)
		p.setLabel(qwen, true)
		p.restarted()
		if err := p.r.SweepPoolLabels(context.Background(), []string{qwen}); err != nil {
			t.Fatal(err)
		}
		p.cluster.ClearActions()
		p.prober.result = busy
		calls := len(p.prober.calls)
		p.pass(30 * time.Second)
		for i := 0; i < 3; i++ {
			p.pass(5 * time.Second)
		}
		if n := len(p.prober.calls) - calls; n != 4 {
			t.Errorf("%d probes, want 4", n)
		}
		p.wantPatches("four timeouts over 15 s", "off "+qwen)
		calls = len(p.prober.calls)
		for i := 0; i < 3; i++ {
			if res := p.pass(30 * time.Second); res.RequeueAfter != operator.RequeueReady {
				t.Errorf("the label off: want RequeueAfter 30s, got %+v", res)
			}
		}
		if n := len(p.prober.calls) - calls; n != 0 {
			t.Errorf("a busy Ready model was probed %d more times", n)
		}
		p.wantReady("busy")
	})
	t.Run("a start's route stage", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toServing(qwen, qwenSource, nil)
		p.reconcile(qwen)
		if err := p.cluster.SetServingPods(ns, qwen, fakekube.StageReady); err != nil {
			t.Fatal(err)
		}
		if err := p.cluster.SetGatewayAddress(ns, platform.GatewayName, gatewayAddr); err != nil {
			t.Fatal(err)
		}
		p.prober.result = busy
		p.cluster.ClearActions()
		p.pass(0)
		for i := 0; i < 3; i++ {
			p.pass(5 * time.Second)
		}
		if st := p.status(qwen); st.Phase != v1alpha1.PhaseDeploying || st.Stage != v1alpha1.StageRoute {
			t.Errorf("timeouts don't make it Ready: %s/%s", st.Phase, st.Stage)
		}
		p.wantPatches("four timeouts over 15 s", "off "+qwen)
		p.settle()
		p.wantReady("answered")
	})
}
