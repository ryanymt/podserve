package operator_test

// Parked spine test (P05 T3) for T12: `git mv` it to pkg/operator/wake_test.go, unchanged. A client's request
// wakes an idle model (docs/design/operator.md, "Wake" and step 3a; P05 D7, D8): the wake's pass, its start, and a
// wake or a recovery that runs out of time. It uses harness_v03_test.go and sleep_test.go.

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
// recorder or the actions.
func asleep(t *testing.T) (*harness, *fakeRecorder, *fakeLoads) {
	t.Helper()
	h, rec, loads := newStartHarness(t)
	loads.loads = []kube.Load{{Succeeded: 5}}
	h.toReady(withTimeout("20m", autoscaling(0, 2, "10m")))
	h.pass(30 * time.Second)
	h.pass(10 * time.Minute)
	h.routeGone()
	h.pass(0)
	h.wantIdle("setup")
	h.clock.now = t0.Add(time.Hour)
	h.reconcile(qwen)
	rec.calls = nil
	h.cluster.ClearActions()
	return h, rec, loads
}

// firstAction is the index of the first action on a resource that isn't a read, -1 for none.
func (h *harness) firstAction(resource string) int {
	for i, a := range h.cluster.Actions() {
		res := a.GetResource().Resource
		if sub := a.GetSubresource(); sub != "" {
			res += "/" + sub
		}
		if res == resource && a.GetVerb() != "get" && a.GetVerb() != "list" {
			return i
		}
	}
	return -1
}

func TestAWake(t *testing.T) {
	h, rec, _ := asleep(t)
	readyAt := h.status(qwen).Attempt.ReadyAt.Time
	h.r.Requested(qwen)
	if res := h.pass(0); res.RequeueAfter != operator.RequeueFetch {
		t.Errorf("the wake's pass: want RequeueAfter 5s, got %+v", res)
	}
	st := h.status(qwen)
	if st.Phase != v1alpha1.PhaseDeploying || st.Stage != v1alpha1.StageNode || st.Endpoint != "http://10.10.0.5/v1" {
		t.Errorf("woken: %s/%s, endpoint %q", st.Phase, st.Stage, st.Endpoint)
	}
	h.wantStart("woken", "wake@3600 node:-")
	h.wantCounts("woken", 1, 0)
	if replicasOf(t, h.cluster, qwen) != 1 || !hasObject(h.cluster, kube.HTTPRoutes, qwen) || !hasObject(h.cluster, kube.HPAs, qwen) {
		t.Errorf("one pass raises the count (%d) and applies the route (%v)", replicasOf(t, h.cluster, qwen), hasObject(h.cluster, kube.HTTPRoutes, qwen))
	}
	if got := strings.Join(rec.calls, ", "); got != "woke "+qwen {
		t.Errorf("the recorder was told %q", got)
	}
	status, route, scale := h.firstAction("modelservices/status"), h.firstAction("httproutes"), h.firstAction("deployments/scale")
	if status < 0 || status > route || status > scale {
		t.Errorf("the status is written first: it was action %d, the route %d, the scale %d", status, route, scale)
	}

	// From there it is a start like any other, with its own stages. More requests change nothing.
	h.r.Requested(qwen)
	h.pods(fakekube.StageUnscheduled)
	h.pass(5 * time.Second)
	h.pods(fakekube.StagePulling)
	h.pass(101 * time.Second)
	h.pods(fakekube.StageLoading)
	h.pass(3 * time.Second)
	h.pods(fakekube.StageReady)
	h.r.Requested(qwen)
	h.pass(260 * time.Second)
	h.pass(48 * time.Second)
	h.wantStart("a Ready pod", "wake@3600 node:106 image:3 loading:260 route:-")
	h.advance(5 * time.Second)
	h.prober.result = responder // the load balancer hasn't the route yet
	h.pass(0)
	h.advance(5 * time.Second)
	h.settle()
	h.wantStart("Ready", "wake@3600 node:106 image:3 loading:260 route:73 ready@4042")
	if at := h.status(qwen).Attempt.ReadyAt.Time; !at.Equal(readyAt) {
		t.Errorf("a wake moved attempt.readyAt to %v", at)
	}
	if got := strings.Join(rec.calls, ", "); got != "woke "+qwen {
		t.Errorf("one wake, but the recorder was told %q", got)
	}
	if v := h.verbs("jobs", false); len(v) != 0 {
		t.Errorf("a wake fetches nothing: %v", v)
	}

	// Awake for a whole idle period.
	h.pass(30 * time.Second)
	h.pass(10*time.Minute - time.Second)
	if h.goingIdle() {
		t.Error("going idle again before its idle period was over")
	}
	h.pass(time.Second)
	h.pass(5 * time.Second)
	if !h.goingIdle() {
		t.Error("not going idle after its idle period, or cancelled by a request from before the wake was over")
	}
	h.checkRole()
}

func TestNothingElseWakesAModel(t *testing.T) {
	h, rec, _ := asleep(t)
	h.r.Requested("another-model")
	for i := 0; i < 3; i++ {
		h.pass(time.Minute)
	}
	h.wantIdle("no request for it")
	if len(rec.calls) != 0 {
		t.Errorf("the recorder was told %v", rec.calls)
	}
}

// The request stays recorded until the status says that the model is waking.
func TestAWakeWhoseStatusWriteFails(t *testing.T) {
	h, rec, _ := asleep(t)
	failing := true
	h.cluster.PrependReactor("update", "modelservices", func(k8stesting.Action) (bool, runtime.Object, error) {
		return failing, nil, errors.New("the API server timed out")
	})
	h.r.Requested(qwen)
	if _, err := h.r.Reconcile(context.Background(), qwen); err == nil {
		t.Error("want the write's error")
	}
	h.wantIdle("the status couldn't be written")
	if len(rec.calls) != 0 {
		t.Errorf("no wake yet, but the recorder was told %v", rec.calls)
	}
	failing = false
	h.pass(time.Second)
	h.wantStart("the next pass", "wake@3601 node:-")
	if replicasOf(t, h.cluster, qwen) != 1 {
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
	h, _, _ := asleep(t)
	h.newOperator() // its Hub can't be reached
	h.r.Requested(qwen)
	h.pass(0)
	st := h.status(qwen)
	if st.Phase != v1alpha1.PhaseDeploying || st.Reason != operator.ReasonHubUnavailable || replicasOf(t, h.cluster, qwen) != 0 {
		t.Errorf("without the Hub: %s %s at %d replicas", st.Phase, st.Reason, replicasOf(t, h.cluster, qwen))
	}
	var asked []string
	h.r.Hubs = func(string) modelservice.Hub { return askedHub{&asked} }
	h.pass(30 * time.Second)
	if replicasOf(t, h.cluster, qwen) != 1 || !hasObject(h.cluster, kube.HTTPRoutes, qwen) {
		t.Error("the Hub is back, but the wake isn't going on")
	}
	if len(asked) != 1 || asked[0] != sha8 {
		t.Errorf("the Hub was asked for %v, want the deployed revision", asked)
	}
	h.wantStart("from its request", "wake@3600 node:-")
}

// A wake that runs out of time goes back to sleep, and the next request tries again (D8).
func TestAWakePastItsDeadline(t *testing.T) {
	t.Run("no node", func(t *testing.T) {
		h, rec, _ := asleep(t)
		logs := captureLogs(t)
		h.r.Requested(qwen)
		h.pass(0)
		h.pods(fakekube.StageUnscheduled)
		h.event(0, "FailedScaleUp", stockout, h.clock.now)
		h.pass(20*time.Minute - time.Second)
		if st := h.status(qwen); st.Phase != v1alpha1.PhaseDeploying || st.Reason != "FailedScaleUp" {
			t.Fatalf("within its 20 minutes: %s %s", st.Phase, st.Reason)
		}
		res := h.pass(time.Second)
		st := h.wantIdle("20 minutes after the request")
		if want := "not ready after 20m0s (stage: node); last reason: FailedScaleUp: " + stockout; st.Message != want || st.Failure != nil {
			t.Errorf("message\n got %q\nwant %q\nfailure %+v", st.Message, want, st.Failure)
		}
		if st.Reason != "FailedScaleUp" || st.ReasonMessage != stockout || st.Endpoint != "http://10.10.0.5/v1" || res.RequeueAfter != operator.RequeueReady {
			t.Errorf("the reason stays, and the endpoint: %s %q, %q; %+v", st.Reason, st.ReasonMessage, st.Endpoint, res)
		}
		h.wantStart("a wake that ran out of time", "wake@3600 node:-")
		if got := strings.Join(rec.calls, ", "); got != "woke "+qwen {
			t.Errorf("giving up isn't a sleep: the recorder was told %q", got)
		}
		if logs.count(`"WARN"`, operator.LogWakeTimeout, qwen, "not ready after 20m0s") != 1 {
			t.Errorf("the log has\n%s", logs.buf)
		}
		h.pass(30 * time.Second)
		if st := h.wantIdle("the next pass"); st.Reason != "FailedScaleUp" || st.Message == "" {
			t.Errorf("the next pass lost the reason: %q %q", st.Reason, st.Message)
		}
		h.wantCounts("the next pass", 0, 0)

		h.r.Requested(qwen)
		h.pass(30 * time.Second)
		st = h.status(qwen)
		if st.Phase != v1alpha1.PhaseDeploying || st.Message != "" || replicasOf(t, h.cluster, qwen) != 1 {
			t.Errorf("the next request: %s, message %q, %d replicas", st.Phase, st.Message, replicasOf(t, h.cluster, qwen))
		}
		h.wantStart("the next request", "wake@4860 node:-")
		h.checkRole()
	})
	t.Run("a late node", func(t *testing.T) {
		h, _, _ := asleep(t)
		h.r.Requested(qwen)
		h.pass(0)
		h.pods(fakekube.StageUnscheduled)
		h.pass(18 * time.Minute)
		h.pods(fakekube.StageLoading)
		h.pass(0)
		h.pass(15*time.Minute - time.Second)
		if st := h.status(qwen); st.Phase != v1alpha1.PhaseDeploying {
			t.Fatalf("within 15 minutes of its node: %s", st.Phase)
		}
		h.pass(time.Second)
		if st := h.wantIdle("15 minutes after its node"); st.Message != "not ready after 33m0s (stage: loading)" {
			t.Errorf("message %q", st.Message)
		}
	})
	t.Run("no route", func(t *testing.T) {
		h, _, _ := asleep(t)
		h.r.Requested(qwen)
		h.pass(0)
		h.pods(fakekube.StageReady)
		h.prober.result = responder
		h.pass(5 * time.Minute)
		h.pass(15 * time.Minute)
		if st := h.wantIdle("no route in 20 minutes"); !strings.HasPrefix(st.Message, "not ready after 20m0s (stage: route); last reason: RouteNotReady: ") || st.Reason != operator.ReasonRouteNotReady {
			t.Errorf("%s, message %q", st.Reason, st.Message)
		}
	})
}

// A model that sleeps and loses its pods has the same deadline, and the same end: it sleeps until it is asked for.
func TestARecoveryPastItsDeadline(t *testing.T) {
	h, rec, _ := newStartHarness(t)
	h.toReady(withTimeout("20m", autoscaling(0, 1, "1h")))
	h.pods(fakekube.StageUnscheduled)
	h.pass(5 * time.Minute)
	h.wantStart("its pods went", "recover@315 node:-")
	h.pass(20*time.Minute - time.Second)
	if st := h.status(qwen); st.Phase != v1alpha1.PhaseDeploying {
		t.Fatalf("within its 20 minutes: %s", st.Phase)
	}
	h.pass(time.Second)
	if st := h.wantIdle("20 minutes after its pods went"); st.Message != "not ready after 20m0s (stage: node)" {
		t.Errorf("message %q", st.Message)
	}
	h.r.Requested(qwen)
	h.pass(time.Minute)
	if got := strings.Join(rec.calls, ", "); got != "woke "+qwen || h.status(qwen).Phase != v1alpha1.PhaseDeploying {
		t.Errorf("the next request: %s, the recorder was told %q", h.status(qwen).Phase, got)
	}
}

// A deploy that runs out of time still fails, also for a model that sleeps.
func TestADeployPastItsDeadlineStillFails(t *testing.T) {
	h, _, _ := newStartHarness(t)
	h.toServing(qwen, qwenSource, withTimeout("20m", autoscaling(0, 1, "")))
	h.reconcile(qwen)
	h.pass(20 * time.Minute)
	if st := h.status(qwen); st.Phase != v1alpha1.PhaseFailed || st.Failure == nil || st.Failure.Kind != v1alpha1.FailureTimeout {
		t.Errorf("%s, failure %+v", st.Phase, st.Failure)
	}
}

// A model that can't start fails and stops, woken or not.
func TestAWakeThatCantStart(t *testing.T) {
	h, rec, _ := asleep(t)
	h.r.Requested(qwen)
	h.pass(0)
	if err := h.cluster.SetServingPodsFrom(ns, qwen, "../../testdata/kube/failures/crashloop"); err != nil {
		t.Fatal(err)
	}
	h.pass(3 * time.Minute)
	h.pass(time.Second)
	st := h.status(qwen)
	if st.Phase != v1alpha1.PhaseFailed || st.Stage != v1alpha1.StageStopped || st.Failure == nil || st.Failure.Kind != v1alpha1.FailureStartFailed || st.Endpoint != "" {
		t.Errorf("a crash loop: %s/%s, failure %+v, endpoint %q", st.Phase, st.Stage, st.Failure, st.Endpoint)
	}
	if got := startLine(st.LastStart); !strings.HasPrefix(got, "wake@3600 node:180 ") || strings.Contains(got, "ready@") {
		t.Errorf("lastStart %s", got)
	}
	h.r.Requested(qwen)
	h.pass(time.Minute)
	if replicasOf(t, h.cluster, qwen) != 0 || strings.Join(rec.calls, ", ") != "woke "+qwen {
		t.Errorf("a request doesn't wake a stopped model: %d replicas, %v", replicasOf(t, h.cluster, qwen), rec.calls)
	}
	h.checkRole()
}
