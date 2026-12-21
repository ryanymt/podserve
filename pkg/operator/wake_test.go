package operator_test

// Parked spine test (P06 T3) for T12: it replaces pkg/operator/wake_test.go (`git rm` that file, then `git mv`
// this one onto its path, unchanged). A client's request wakes an idle model (docs/design/operator.md "Wake",
// step 3a, "The label pool"; P05 D7, D8; P06 D16): the wake's pass, its start with the route and the pool kept,
// the label through it, and a wake or a recovery that runs out of time. It uses harness_v03_test.go,
// harness_v04_test.go and sleep_test.go.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/profile"
)

const stockout = "Node scale up in zones us-central1-b associated with this pod failed: GCE out of resources. Pod is at risk of not being scheduled."

// asleep is Qwen3-8B asleep, its starts' timeout 20 minutes, at t0 + 1 h. Nothing of the sleep is left in the
// recorder, the launchers or the actions.
func asleep(t *testing.T) *poolHarness {
	t.Helper()
	p := newPoolHarness(t)
	p.loads.loads = []kube.Load{{Succeeded: 5}}
	p.toReady(withTimeout("20m", autoscaling(0, 2, "10m")))
	p.pass(30 * time.Second)
	p.pass(10 * time.Minute)
	p.toIdle()
	p.clock.now = t0.Add(time.Hour)
	p.reconcile(qwen)
	p.rec.calls, p.launchers.calls = nil, nil
	p.cluster.ClearActions()
	return p
}

func TestAWake(t *testing.T) {
	p := asleep(t)
	readyAt := p.status(qwen).Attempt.ReadyAt.Time
	p.r.Requested(qwen)
	if res := p.pass(0); res.RequeueAfter != operator.RequeueFetch {
		t.Errorf("the wake's pass: want RequeueAfter 5s, got %+v", res)
	}
	st := p.status(qwen)
	if st.Phase != v1alpha1.PhaseDeploying || st.Stage != v1alpha1.StageNode || st.Endpoint != "http://10.10.0.5/v1" {
		t.Errorf("woken: %s/%s, endpoint %q", st.Phase, st.Stage, st.Endpoint)
	}
	p.wantStart("woken", "wake@3600 node:-")
	p.wantCounts("woken", 1, 0)
	if replicasOf(t, p.cluster, qwen) != 1 || !hasObject(p.cluster, kube.HPAs, qwen) {
		t.Errorf("one pass raises the count (%d) and applies the children", replicasOf(t, p.cluster, qwen))
	}
	if got := strings.Join(present(p.cluster, qwen), " "); got != strings.Join(allSix(qwen), " ") {
		t.Errorf("the route, the pool and its policies are there all along: %s", got)
	}
	if got := strings.Join(p.rec.calls, ", "); got != "woke "+qwen {
		t.Errorf("the recorder was told %q", got)
	}
	if status, scale := p.actionIndex("update", "modelservices/status"), p.actionIndex("patch", "deployments/scale"); status < 0 || status > scale {
		t.Errorf("the status is written first: it was action %d, the scale %d", status, scale)
	}
	p.wantPatches("the wake: the operator stays in the pool")
	if !p.label(qwen) {
		t.Error("the operator's pod left the pool at the wake")
	}

	// From there it is a start like any other, with its own stages. More requests change nothing.
	p.r.Requested(qwen)
	p.pods(fakekube.StageUnscheduled)
	p.pass(5 * time.Second)
	p.pods(fakekube.StagePulling)
	p.pass(101 * time.Second)
	p.pods(fakekube.StageLoading)
	p.pass(3 * time.Second)
	p.pods(fakekube.StageReady)
	p.r.Requested(qwen)
	p.prober.result = poolAnswer // the load balancer hasn't learnt the pod yet
	p.pass(260 * time.Second)
	p.pass(48 * time.Second)
	p.wantStart("a Ready pod", "wake@3600 node:106 image:3 loading:260 route:-")
	p.wantPatches("the label's streak runs")
	p.advance(5 * time.Second)
	p.pass(0)
	p.advance(5 * time.Second)
	p.cluster.ClearActions()
	p.settle()
	p.wantStart("Ready", "wake@3600 node:106 image:3 loading:260 route:73 ready@4042")
	p.wantPatches("Ready", "off "+qwen)
	p.wantAfterTheWrite("Ready")
	if at := p.status(qwen).Attempt.ReadyAt.Time; !at.Equal(readyAt) {
		t.Errorf("a wake moved attempt.readyAt to %v", at)
	}
	if got := strings.Join(p.rec.calls, ", "); got != "woke "+qwen {
		t.Errorf("one wake, but the recorder was told %q", got)
	}
	if v := p.verbs("jobs", false); len(v) != 0 {
		t.Errorf("a wake fetches nothing: %v", v)
	}

	// Awake for a whole idle period.
	p.pass(30 * time.Second)
	p.pass(10*time.Minute - time.Second)
	if p.goingIdle() {
		t.Error("going idle again before its idle period was over")
	}
	p.pass(time.Second)
	p.pass(5 * time.Second)
	if !p.goingIdle() {
		t.Error("not going idle after its idle period, or cancelled by a request from before the wake was over")
	}
	p.checkRole()
}

func TestNothingElseWakesAModel(t *testing.T) {
	p := asleep(t)
	p.r.Requested("another-model")
	p.r.PoolAnswered(qwen) // a probe, or the endpoint picker's question
	for i := 0; i < 3; i++ {
		p.pass(time.Minute)
	}
	p.wantIdle("no request for it")
	if len(p.rec.calls) != 0 {
		t.Errorf("the recorder was told %v", p.rec.calls)
	}
}

// The request stays recorded until the status says that the model is waking.
func TestAWakeWhoseStatusWriteFails(t *testing.T) {
	p := asleep(t)
	failing := true
	p.cluster.PrependReactor("update", "modelservices", func(k8stesting.Action) (bool, runtime.Object, error) {
		return failing, nil, errors.New("the API server timed out")
	})
	p.r.Requested(qwen)
	if _, err := p.r.Reconcile(context.Background(), qwen); err == nil {
		t.Error("want the write's error")
	}
	p.wantIdle("the status couldn't be written")
	if len(p.rec.calls) != 0 {
		t.Errorf("no wake yet, but the recorder was told %v", p.rec.calls)
	}
	failing = false
	p.pass(time.Second)
	p.wantStart("the next pass", "wake@3601 node:-")
	if replicasOf(t, p.cluster, qwen) != 1 {
		t.Error("the next pass didn't raise the count")
	}
}

// askedHub is the recorded Hub, with the revisions it was asked for.
type askedHub struct{ revisions *[]string }

func (a askedHub) Model(ctx context.Context, repo, revision string) (profile.Model, error) {
	*a.revisions = append(*a.revisions, revision)
	return fixtureHub{}.Model(ctx, repo, revision)
}

// A new operator process plans the wake again, against the revision the model was deployed with.
func TestAWakeAfterARestartOfTheOperator(t *testing.T) {
	p := asleep(t)
	p.newOperator() // its Hub can't be reached
	p.r.Requested(qwen)
	p.pass(0)
	st := p.status(qwen)
	if st.Phase != v1alpha1.PhaseDeploying || st.Reason != operator.ReasonHubUnavailable || replicasOf(t, p.cluster, qwen) != 0 {
		t.Errorf("without the Hub: %s %s at %d replicas", st.Phase, st.Reason, replicasOf(t, p.cluster, qwen))
	}
	var asked []string
	p.r.Hubs = func(string) modelservice.Hub { return askedHub{&asked} }
	p.pass(30 * time.Second)
	if replicasOf(t, p.cluster, qwen) != 1 || !hasObject(p.cluster, kube.HTTPRoutes, qwen) {
		t.Error("the Hub is back, but the wake isn't going on")
	}
	if len(asked) != 1 || asked[0] != sha8 {
		t.Errorf("the Hub was asked for %v, want the deployed revision", asked)
	}
	p.wantStart("from its request", "wake@3600 node:-")
	if !p.label(qwen) {
		t.Error("the operator's pod left the pool")
	}
}

// A wake that runs out of time goes back to sleep, and the next request tries again (D8).
func TestAWakePastItsDeadline(t *testing.T) {
	t.Run("no node", func(t *testing.T) {
		p := asleep(t)
		logs := captureLogs(t)
		p.r.Requested(qwen)
		p.pass(0)
		p.pods(fakekube.StageUnscheduled)
		p.event(0, "FailedScaleUp", stockout, p.clock.now)
		p.pass(20*time.Minute - time.Second)
		if st := p.status(qwen); st.Phase != v1alpha1.PhaseDeploying || st.Reason != "FailedScaleUp" {
			t.Fatalf("within its 20 minutes: %s %s", st.Phase, st.Reason)
		}
		p.cluster.ClearActions()
		res := p.pass(time.Second)
		st := p.wantIdle("20 minutes after the request")
		if want := "not ready after 20m0s (stage: node); last reason: FailedScaleUp: " + stockout; st.Message != want || st.Failure != nil {
			t.Errorf("message\n got %q\nwant %q\nfailure %+v", st.Message, want, st.Failure)
		}
		if st.Reason != "FailedScaleUp" || st.ReasonMessage != stockout || st.Endpoint != "http://10.10.0.5/v1" || res.RequeueAfter != operator.RequeueReady {
			t.Errorf("the reason stays, and the endpoint: %s %q, %q; %+v", st.Reason, st.ReasonMessage, st.Endpoint, res)
		}
		for _, r := range []string{"httproutes", "inferencepools", "healthcheckpolicies", "gcpbackendpolicies"} {
			if v := p.deletes(r); len(v) != 0 {
				t.Errorf("back to Idle: %s %v", r, v)
			}
		}
		p.wantStart("a wake that ran out of time", "wake@3600 node:-")
		if got := strings.Join(p.rec.calls, ", "); got != "woke "+qwen {
			t.Errorf("giving up isn't a sleep: the recorder was told %q", got)
		}
		if logs.count(`"WARN"`, operator.LogWakeTimeout, qwen, "not ready after 20m0s") != 1 {
			t.Errorf("the log has\n%s", logs.buf)
		}
		p.pass(30 * time.Second)
		if st := p.wantIdle("the next pass"); st.Reason != "FailedScaleUp" || st.Message == "" {
			t.Errorf("the next pass lost the reason: %q %q", st.Reason, st.Message)
		}
		p.wantCounts("the next pass", 0, 0)

		p.r.Requested(qwen)
		p.pass(30 * time.Second)
		st = p.status(qwen)
		if st.Phase != v1alpha1.PhaseDeploying || st.Message != "" || replicasOf(t, p.cluster, qwen) != 1 {
			t.Errorf("the next request: %s, message %q, %d replicas", st.Phase, st.Message, replicasOf(t, p.cluster, qwen))
		}
		p.wantStart("the next request", "wake@4860 node:-")
		p.checkRole()
	})
	t.Run("a late node", func(t *testing.T) {
		p := asleep(t)
		p.r.Requested(qwen)
		p.pass(0)
		p.pods(fakekube.StageUnscheduled)
		p.pass(18 * time.Minute)
		p.pods(fakekube.StageLoading)
		p.pass(0)
		p.pass(15*time.Minute - time.Second)
		if st := p.status(qwen); st.Phase != v1alpha1.PhaseDeploying {
			t.Fatalf("within 15 minutes of its node: %s", st.Phase)
		}
		p.pass(time.Second)
		if st := p.wantIdle("15 minutes after its node"); st.Message != "not ready after 33m0s (stage: loading)" {
			t.Errorf("message %q", st.Message)
		}
	})
	t.Run("no answer from the model", func(t *testing.T) {
		p := asleep(t)
		p.r.Requested(qwen)
		p.pass(0)
		p.pods(fakekube.StageReady)
		p.prober.result = poolAnswer
		p.pass(5 * time.Minute)
		p.pass(15 * time.Minute)
		if st := p.wantIdle("not reached in 20 minutes"); !strings.HasPrefix(st.Message, "not ready after 20m0s (stage: route); last reason: RouteNotReady: ") || st.Reason != operator.ReasonRouteNotReady {
			t.Errorf("%s, message %q", st.Reason, st.Message)
		}
	})
	t.Run("the label known off", func(t *testing.T) {
		p := asleep(t)
		p.r.Requested(qwen)
		p.pass(0)
		p.pods(fakekube.StageReady)
		p.prober.result = noAnswer
		p.pass(5 * time.Second)
		p.setLabel(qwen, false) // taken off by hand, and swept
		if err := p.r.SweepPoolLabels(context.Background(), []string{qwen}); err != nil {
			t.Fatal(err)
		}
		p.cluster.ClearActions()
		p.pass(5 * time.Second)
		p.wantPatches("a Ready pod, the label known off")
		p.pass(20 * time.Minute)
		p.wantIdle("past its deadline")
		p.wantPatches("back to Idle: the label on", "on "+qwen)
		p.wantAfterTheWrite("back to Idle")
	})
}

// A model that sleeps and loses its pods has the same deadline, and the same end: it sleeps until it is asked for.
func TestARecoveryPastItsDeadline(t *testing.T) {
	p := newPoolHarness(t)
	p.toReady(withTimeout("20m", autoscaling(0, 1, "1h")))
	p.pods(fakekube.StageUnscheduled)
	p.pass(5 * time.Minute)
	p.wantStart("its pods went", "recover@315 node:-")
	p.pass(20*time.Minute - time.Second)
	if st := p.status(qwen); st.Phase != v1alpha1.PhaseDeploying {
		t.Fatalf("within its 20 minutes: %s", st.Phase)
	}
	p.pass(time.Second)
	if st := p.wantIdle("20 minutes after its pods went"); st.Message != "not ready after 20m0s (stage: node)" {
		t.Errorf("message %q", st.Message)
	}
	p.r.Requested(qwen)
	p.pass(time.Minute)
	if got := strings.Join(p.rec.calls, ", "); got != "woke "+qwen || p.status(qwen).Phase != v1alpha1.PhaseDeploying {
		t.Errorf("the next request: %s, the recorder was told %q", p.status(qwen).Phase, got)
	}
}

// A deploy that runs out of time still fails, also for a model that sleeps.
func TestADeployPastItsDeadlineStillFails(t *testing.T) {
	p := newPoolHarness(t)
	p.toServing(qwen, qwenSource, withTimeout("20m", autoscaling(0, 1, "")))
	p.reconcile(qwen)
	p.pass(20 * time.Minute)
	if st := p.status(qwen); st.Phase != v1alpha1.PhaseFailed || st.Failure == nil || st.Failure.Kind != v1alpha1.FailureTimeout {
		t.Errorf("%s, failure %+v", st.Phase, st.Failure)
	}
	if p.label(qwen) {
		t.Error("a Failed model keeps the operator in its pool")
	}
}

// A model that can't start fails and stops, woken or not.
func TestAWakeThatCantStart(t *testing.T) {
	p := asleep(t)
	p.r.Requested(qwen)
	p.pass(0)
	if err := p.cluster.SetServingPodsFrom(ns, qwen, "../../testdata/kube/failures/crashloop"); err != nil {
		t.Fatal(err)
	}
	p.pass(3 * time.Minute)
	p.pass(time.Second)
	st := p.status(qwen)
	if st.Phase != v1alpha1.PhaseFailed || st.Stage != v1alpha1.StageStopped || st.Failure == nil || st.Failure.Kind != v1alpha1.FailureStartFailed || st.Endpoint != "" {
		t.Errorf("a crash loop: %s/%s, failure %+v, endpoint %q", st.Phase, st.Stage, st.Failure, st.Endpoint)
	}
	if got := startLine(st.LastStart); !strings.HasPrefix(got, "wake@3600 node:180 ") || strings.Contains(got, "ready@") {
		t.Errorf("lastStart %s", got)
	}
	if p.label(qwen) || len(present(p.cluster, qwen)) != 0 {
		t.Errorf("a stopped model: the label %v, gateway objects %v", p.label(qwen), present(p.cluster, qwen))
	}
	p.r.Requested(qwen)
	p.pass(time.Minute)
	if replicasOf(t, p.cluster, qwen) != 0 || strings.Join(p.rec.calls, ", ") != "woke "+qwen {
		t.Errorf("a request doesn't wake a stopped model: %d replicas, %v", replicasOf(t, p.cluster, qwen), p.rec.calls)
	}
	p.checkRole()
}
