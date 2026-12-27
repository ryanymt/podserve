package operator_test

// Spine test (P08 T3) for T10: `git mv` it to pkg/operator/adapters_test.go, unchanged. The pass of a base's adapters
// (docs/design/operator.md "Adapters"), on adapters_harness_test.go.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/dynamicinformer"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

const sec = time.Second

// Steps 4, 6, 9 to 13: checked and fetched, on the held list and pushed, and routed only once every Ready pod holds it.
func TestAnAdapterIsAdded(t *testing.T) {
	l := newLoRAHarness(t)
	l.base("base", v1alpha1.PhaseReady, nil)
	l.pod("base", "p1")
	l.pod("base", "p2")
	l.run("base", 0)
	l.wantLists("no adapters yet", "base", "", "")
	if b := l.lists("base"); !b.HasList || !b.HasRoutes || b.BaseModel != "base" {
		t.Errorf("both ConfigMaps are there from the first pass: %+v", b)
	}

	l.add("owl", owlRepo, "base", nil)
	if res := l.run("base", sec); res.RequeueAfter != 5*sec {
		t.Errorf("caching: %+v", res)
	}
	l.want("the first pass", "owl", "Caching")
	st := l.adapter("owl").Status
	if st.ResolvedRevision != owlSHA || st.Rank != 32 || st.SizeBytes == 0 || st.ObservedGeneration != 1 {
		t.Errorf("checked: %+v", st)
	}
	l.wantLists("caching", "base", "", "")
	l.wantSent("caching")

	l.fetched()
	l.pods.slow = true
	if res := l.run("base", 5*sec); res.RequeueAfter != 5*sec {
		t.Errorf("loading: %+v", res)
	}
	l.want("fetched", "owl", "Loading")
	l.wantLists("fetched", "base", "owl", "")
	owl := list([2]string{"owl", uriOf(owlRepo, owlSHA)})
	l.wantSent("fetched", "p1 "+owl, "p2 "+owl)

	l.pods.load("p1", []byte(owl))
	l.run("base", 5*sec)
	l.wantSent("both have the list")
	l.pods.held["p1"][0].State = "loaded"
	l.run("base", 5*sec)
	l.want("one of two pods holds it", "owl", "Loading")
	l.wantLists("one of two pods holds it", "base", "owl", "")
	if p := l.adapter("owl").Status.Pods; !slices.Equal(p, []string{"p1"}) {
		t.Errorf("pods: %v", p)
	}

	l.pods.held["p2"][0].State = "loaded"
	if res := l.run("base", 5*sec); res.RequeueAfter != 30*sec || res.Requeue {
		t.Errorf("served: %+v", res)
	}
	l.want("both hold it", "owl", "Ready")
	l.wantLists("both hold it", "base", "owl", "owl")
	if p := l.adapter("owl").Status.Pods; !slices.Equal(p, []string{"p1", "p2"}) {
		t.Errorf("pods: %v", p)
	}

	l.run("base", 30*sec)
	for _, a := range l.cluster.Actions() {
		if v := a.GetVerb(); v != "get" && v != "list" {
			t.Errorf("a pass with nothing to do did a %s of %s", v, a.GetResource().Resource)
		}
	}
	if len(l.asked) != 1 {
		t.Errorf("the Hub was asked %v: one check holds", l.asked)
	}
}

// Step 8: off the routes, the routers' wait, its requests, and only then off the list and the pods.
func TestAnAdapterIsRemoved(t *testing.T) {
	l := serving(t, [2]string{"owl", owlRepo}, [2]string{"sydney", sydneyRepo})
	l.loads.uses["p1"] = []string{"owl"}
	l.remove("owl")
	if res := l.run("base", 30*sec); res.RequeueAfter != 5*sec {
		t.Errorf("leaving: %+v", res)
	}
	l.wantLists("at once", "base", "owl sydney", "sydney")
	l.run("base", 4*sec)
	if l.loads.read != 0 {
		t.Error("the metrics are read only after the routers' wait")
	}
	for _, d := range []time.Duration{sec, 100 * sec, 100 * sec} {
		l.run("base", d)
		l.wantLists("a request runs on it", "base", "owl sydney", "sydney")
	}
	l.loads.uses["p1"], l.loads.errs["p1"] = nil, errors.New("no answer")
	l.run("base", 5*sec)
	l.wantLists("the metrics can't be read", "base", "owl sydney", "sydney")
	l.wantSent("nothing is unloaded yet")
	delete(l.loads.errs, "p1")
	l.run("base", 5*sec)
	l.wantLists("nothing uses it", "base", "sydney", "sydney")
	l.wantSent("nothing uses it", "p1 "+list([2]string{"sydney", uriOf(sydneyRepo, sydneySHA)}))
	l.want("the other", "sydney", "Ready")
}

func TestALeavingAdapterWaitsNoLongerThanTheLimit(t *testing.T) {
	l := serving(t, [2]string{"owl", owlRepo})
	l.loads.uses["p1"] = []string{"owl"}
	l.remove("owl")
	l.run("base", 0)
	l.run("base", operator.RouterWait+operator.LeaveLimit-sec)
	l.wantLists("a second before the limit", "base", "owl", "")
	l.run("base", sec)
	l.wantLists("at the limit", "base", "", "")
	l.wantSent("at the limit", "p1 "+list())
}

// The routers' wait counts from a write that went through.
func TestARouteThatCouldntBeTakenOff(t *testing.T) {
	l := serving(t, [2]string{"owl", owlRepo})
	failing := true
	l.cluster.PrependReactor("patch", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return failing, nil, errors.New("the API server timed out")
	})
	l.remove("owl")
	if _, err := l.r.ReconcileAdapters(context.Background(), "base"); err == nil {
		t.Error("want the write's error")
	}
	failing = false
	l.run("base", 10*sec)
	l.wantLists("off the routes only now", "base", "owl", "")
	l.run("base", 5*sec)
	l.wantLists("5 s later", "base", "", "")
}

// The routes are written before the held list, so they never name an adapter the list doesn't.
func TestTheRoutesAreWrittenFirst(t *testing.T) {
	l := serving(t, [2]string{"owl", owlRepo})
	if err := l.cluster.Tracker().Delete(kube.Pods, ns, "p1"); err != nil {
		t.Fatal(err)
	}
	l.remove("owl")
	l.run("base", sec)
	l.wantLists("no pod to wait for", "base", "", "")
	if got := l.verbs("configmaps", false); !slices.Equal(got, []string{"patch " + platform.AdapterRoutesConfigMap("base"), "patch " + platform.AdaptersConfigMap("base")}) {
		t.Errorf("written: %v", got)
	}
}

// No finalizer: a delete made while the operator was down, or a restart halfway, is the same difference.
func TestARemovalOutlivesTheOperator(t *testing.T) {
	l := serving(t, [2]string{"owl", owlRepo})
	l.remove("owl")
	l.restart()
	l.run("base", 0)
	l.wantLists("the new operator's first pass", "base", "owl", "")
	l.restart()
	l.run("base", 4*sec)
	l.run("base", 4*sec)
	l.wantLists("4 s since this process saw it off the routes", "base", "owl", "")
	l.run("base", sec)
	l.wantLists("5 s", "base", "", "")
	l.wantSent("5 s", "p1 "+list())

	// The list was written and the push was lost: the pod's report still differs.
	l.pods.load("p1", []byte(list([2]string{"owl", uriOf(owlRepo, owlSHA)})))
	l.restart()
	l.run("base", 0)
	l.wantSent("a pod that still holds it", "p1 "+list())
}

// Steps 6 and 10 with no Ready pod: an added adapter doesn't wake its base, and is routed so that a request can.
func TestAnIdleBaseIsntWoken(t *testing.T) {
	l := newLoRAHarness(t)
	l.base("base", v1alpha1.PhaseIdle, nil)
	l.add("owl", owlRepo, "base", nil)
	l.until("base", "owl", v1alpha1.AdapterIdle)
	l.wantLists("Idle means routed: from here on a request wakes the base", "base", "owl", "owl")
	if res := l.run("base", 5*sec); res != (operator.Result{}) {
		t.Errorf("nothing left to do: %+v", res)
	}
	if ms, err := l.r.Kube.Get(context.Background(), "base"); err != nil || ms.Status.Phase != v1alpha1.PhaseIdle {
		t.Errorf("the base: %+v, %v", ms, err)
	}

	// The wake: its pod loads the list before it turns Ready, and the adapter follows its base.
	l.setPhase("base", v1alpha1.PhaseDeploying)
	l.run("base", sec)
	l.want("waking", "owl", "Pending BaseNotReady its base base isn't up yet (Deploying)")
	l.wantLists("waking", "base", "owl", "owl")
	l.pod("base", "p1")
	l.setPhase("base", v1alpha1.PhaseReady)
	l.run("base", sec)
	l.want("woken", "owl", "Ready")
	l.wantSent("woken")
	l.setPhase("base", v1alpha1.PhaseFailed)
	l.run("base", sec)
	l.want("the base stopped", "owl", "Pending BaseNotReady its base base isn't up yet (Failed)")
}

// Steps 1 to 5: who is refused, and in which words.
func TestRefusals(t *testing.T) {
	served := func(name string) func(*v1alpha1.Adapter) {
		return func(a *v1alpha1.Adapter) { a.Spec.ServedModelName = name }
	}
	for name, c := range map[string]struct {
		set  func(*loraHarness)
		want string // owl's line; a trailing * stands for the rest
	}{
		"no base": {func(l *loraHarness) { l.add("owl", owlRepo, "nobody", nil) }, "Pending BaseMissing no model named nobody"},
		"a base without spec.lora": {func(l *loraHarness) {
			l.base("plain", v1alpha1.PhaseReady, func(ms *v1alpha1.ModelService) { ms.Spec.LoRA = nil })
			l.add("owl", owlRepo, "plain", nil)
		}, "Failed BASE_NO_LORA its base plain serves no adapters; deploy the base again with --lora (spec.lora)"},
		"an invalid spec": {func(l *loraHarness) {
			l.add("owl", owlRepo, "base", func(a *v1alpha1.Adapter) { a.Spec.Source = "owl" })
		}, "Failed INVALID_SPEC spec.source: *"},
		"the base's served name": {func(l *loraHarness) { l.add("owl", owlRepo, "base", served("base")) },
			"Failed NAME_TAKEN the name base is taken by the model base"},
		"a younger model's object name": {func(l *loraHarness) {
			l.add("owl", owlRepo, "base", served("wise"))
			l.base("owl", v1alpha1.PhaseFailed, func(ms *v1alpha1.ModelService) { ms.Spec.ServedModelName = "other" })
		}, "Failed NAME_TAKEN the name owl is taken by the model owl"},
		"an older adapter's served name, on another base": {func(l *loraHarness) {
			l.add("sydney", sydneyRepo, "elsewhere", served("wise"))
			l.add("owl", owlRepo, "base", served("wise"))
		}, "Failed NAME_TAKEN the name wise is taken by the adapter sydney"},
		"a younger adapter's served name": {func(l *loraHarness) {
			l.add("owl", owlRepo, "base", served("wise"))
			l.add("a", sydneyRepo, "base", served("wise"))
		}, "Caching"},
		"a rank above the base's": {func(l *loraHarness) { l.add("owl", hipRepo, "base", nil) }, "Failed ADAPTER_RANK_TOO_HIGH *"},
		"a repo that isn't there": {func(l *loraHarness) { l.add("owl", "nobody/nothing", "base", nil) },
			"Failed NOT_FOUND nobody/nothing@main not found on the Hugging Face Hub"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLoRAHarness(t)
			l.base("base", v1alpha1.PhaseReady, nil)
			c.set(l)
			base := l.adapter("owl").Spec.Base
			for i := 0; i < 3; i++ {
				l.run(base, sec)
			}
			got := l.line("owl")
			if want, rest := strings.CutSuffix(c.want, "*"); got != want && (!rest || !strings.HasPrefix(got, want)) {
				t.Errorf("got %q, want %q", got, c.want)
			}
			if st := l.adapter("owl").Status; st.ObservedGeneration != 1 {
				t.Errorf("observedGeneration %d", st.ObservedGeneration)
			}
		})
	}
}

// Step 4: the check doesn't wait for the base's start, and what follows waits for its end.
func TestABaseThatIsntUp(t *testing.T) {
	l := newLoRAHarness(t)
	l.base("base", v1alpha1.PhaseDeploying, nil)
	l.add("owl", owlRepo, "base", nil)
	l.add("hip", hipRepo, "base", nil)
	if res := l.run("base", 0); !res.Requeue {
		t.Errorf("a check is left: %+v", res)
	}
	if len(l.asked) != 1 || !strings.HasPrefix(l.asked[0], owlRepo) {
		t.Errorf("one check a pass, the oldest first: %v", l.asked)
	}
	l.run("base", 0)
	l.want("checked", "owl", "Pending BaseNotReady its base base isn't up yet (Deploying)")
	if got := l.line("hip"); !strings.HasPrefix(got, "Failed ADAPTER_RANK_TOO_HIGH ") {
		t.Errorf("refused before the base is up: %q", got)
	}
	if v := l.verbs("jobs", false); len(v) != 0 {
		t.Errorf("nothing is fetched yet: %v", v)
	}
}

// Step 5: the oldest have the places; a freed one goes to the next.
func TestPlaces(t *testing.T) {
	l := newLoRAHarness(t)
	one := int32(1)
	l.base("base", v1alpha1.PhaseReady, func(ms *v1alpha1.ModelService) { ms.Spec.LoRA = &v1alpha1.LoRASpec{MaxLoras: one, MaxCPULoras: one} })
	l.pod("base", "p1")
	l.add("hip", hipRepo, "base", nil) // refused: it takes no place
	l.add("owl", owlRepo, "base", nil)
	l.add("sydney", sydneyRepo, "base", nil)
	l.until("base", "owl", v1alpha1.AdapterReady)
	l.want("no place", "sydney", "Failed TOO_MANY_ADAPTERS its base base takes 1 adapters (maxCpuLoras) and has them already")
	l.remove("owl")
	l.pods.sent = nil
	l.run("base", 0)
	l.fetched()
	l.run("base", sec)
	l.want("fetched, and owl still leaving", "sydney", "Loading")
	l.wantLists("owl still leaving", "base", "owl", "")
	l.until("base", "sydney", v1alpha1.AdapterReady)
	l.wantLists("the place freed", "base", "sydney", "sydney")
	for _, s := range l.pods.sent {
		if strings.Contains(s, "owl") && strings.Contains(s, "sydney") {
			t.Errorf("a list of two for a base that takes one: %s", s)
		}
	}
}

// Step 6's failures: this status's own Job ends it, until restarted-at; an earlier one's is deleted.
func TestAFetchThatFails(t *testing.T) {
	l := newLoRAHarness(t)
	l.base("base", v1alpha1.PhaseReady, nil)
	l.pod("base", "p1")
	l.add("owl", owlRepo, "base", nil)
	l.run("base", 0)
	job := platform.FetchJobName(owlRepo, owlSHA)
	if err := l.cluster.FailJob(ns, job, `{"event":"error","code":"NO_SPACE"}`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		l.run("base", 5*sec)
		l.want("failed", "owl", "Failed FETCH_FAILED fetch job failed: NO_SPACE")
	}
	l.restart()
	l.run("base", 5*sec)
	l.want("a new operator", "owl", "Failed FETCH_FAILED fetch job failed: NO_SPACE")

	l.change("owl", func(a *v1alpha1.Adapter) { a.Annotations = map[string]string{v1alpha1.AnnotationRestartedAt: "again"} })
	if res := l.run("base", sec); res.RequeueAfter != sec {
		t.Errorf("an earlier Job deleted: %+v", res)
	}
	if hasObject(l.cluster, kube.Jobs, job) {
		t.Error("the earlier Job is still there")
	}
	if st := l.adapter("owl").Status; st.RestartedAt != "again" {
		t.Errorf("the status describes %q", st.RestartedAt)
	}
	l.until("base", "owl", v1alpha1.AdapterReady)
}

// A Job that failed before this Adapter's status saw it running is an earlier one's: it is deleted, and fetched again.
func TestAnEarlierFetchsFailure(t *testing.T) {
	l := newLoRAHarness(t)
	l.base("base", v1alpha1.PhaseDeploying, nil)
	l.pod("base", "p1")
	l.base("gone", v1alpha1.PhaseReady, nil)
	l.add("first", owlRepo, "gone", nil)
	l.run("gone", 0)
	job := platform.FetchJobName(owlRepo, owlSHA)
	if err := l.cluster.FailJob(ns, job, `{"event":"error","code":"NO_SPACE"}`); err != nil {
		t.Fatal(err)
	}
	l.remove("first")
	l.add("owl", owlRepo, "base", nil)
	l.run("base", 0) // checked, its revision in the status, and waiting for its base
	l.setPhase("base", v1alpha1.PhaseReady)
	l.run("base", 0)
	l.want("an earlier failure", "owl", "Caching")
	if hasObject(l.cluster, kube.Jobs, job) {
		t.Error("the earlier Job is still there")
	}
	l.until("base", "owl", v1alpha1.AdapterReady)
}

// LOAD_FAILED: off the routes, kept on the list, and tried again every LoadRetry.
func TestALoadThatFails(t *testing.T) {
	l := serving(t, [2]string{"owl", owlRepo})
	l.pod("base", "p2") // a scale-out, whose pod couldn't load it
	l.pods.bad["owl"] = "no room"
	l.pods.held["p2"] = []kube.ReportAdapter{{Name: "owl", URI: uriOf(owlRepo, owlSHA), State: "failed", Error: "no room"}}
	owl := list([2]string{"owl", uriOf(owlRepo, owlSHA)})
	l.run("base", 30*sec)
	l.want("failed on one of two", "owl", "Failed LOAD_FAILED p2: no room")
	l.wantLists("failed on one of two", "base", "owl", "")
	l.wantSent("asked again at once", "p2 "+owl)
	l.run("base", 30*sec)
	l.run("base", operator.LoadRetry-31*sec)
	l.wantSent("before LoadRetry")
	l.pods.bad = nil
	l.run("base", sec)
	l.wantSent("after LoadRetry", "p2 "+owl)
	l.run("base", 5*sec)
	l.want("loaded", "owl", "Ready")
	l.wantLists("loaded", "base", "owl", "owl")

	// podserve deploy on a failed one: at once.
	l.pods.bad = map[string]string{"owl": "no room"}
	l.pods.held["p2"][0].State = "failed"
	l.run("base", 5*sec)
	l.pods.sent = nil
	l.change("owl", func(a *v1alpha1.Adapter) { a.Annotations = map[string]string{v1alpha1.AnnotationRestartedAt: "again"} })
	l.run("base", sec)
	l.wantSent("restarted-at", "p2 "+owl)
}

// Step 12: the list goes to every Ready pod that differs, and to no pod without the report's part.
func TestThePush(t *testing.T) {
	l := serving(t, [2]string{"owl", owlRepo})
	owl := list([2]string{"owl", uriOf(owlRepo, owlSHA)})
	l.pod("base", "p2")
	l.pods.held["p2"] = []kube.ReportAdapter{} // it read an older list at its start
	l.run("base", 30*sec)
	l.wantSent("a pod that turned Ready with an older list", "p2 "+owl)
	l.wantLists("until it has loaded it", "base", "owl", "")
	l.run("base", 5*sec)
	l.wantLists("loaded", "base", "owl", "owl")

	l.pods.load("p1", []byte(list([2]string{"owl", uriOf(owlRepo, owlSHA)}, [2]string{"stranger", uriOf(sydneyRepo, sydneySHA)})))
	l.pods.err = errors.New("pod p1: HTTP 500")
	logs := captureLogs(t)
	if res := l.run("base", 5*sec); res.RequeueAfter != 5*sec {
		t.Errorf("a push that failed: %+v", res)
	}
	if logs.count(`"WARN"`, operator.LogSyncFailed, `"base"`, "HTTP 500") != 1 {
		t.Error("a push that failed is logged once")
	}
	l.pods.err, l.pods.sent = nil, nil
	l.run("base", 5*sec)
	l.wantSent("sent again", "p1 "+owl)

	delete(l.pods.held, "p2") // a pod from before spec.lora
	l.run("base", 5*sec)
	l.wantSent("a pod that takes no list")
	l.wantLists("a Ready pod that can't hold it", "base", "owl", "")
}

// Step 10: a report that can't be read moves nothing.
func TestAReportThatCantBeRead(t *testing.T) {
	l := serving(t, [2]string{"owl", owlRepo})
	l.pods.errs["p1"] = errors.New("no answer")
	l.add("sydney", sydneyRepo, "base", nil)
	for i := 0; i < 4; i++ {
		l.run("base", 5*sec)
		l.fetched()
	}
	l.wantLists("unread", "base", "owl sydney", "owl")
	l.wantSent("unread")
	delete(l.pods.errs, "p1")
	l.until("base", "sydney", v1alpha1.AdapterReady)
	l.wantLists("read again", "base", "owl sydney", "owl sydney")
}

// A new revision: the old one serves until the new one is fetched, then leaves, and its place is the new one's.
func TestANewRevision(t *testing.T) {
	l := serving(t, [2]string{"owl", owlRepo})
	l.change("owl", func(a *v1alpha1.Adapter) { a.Spec.Revision = "v2" })
	l.run("base", sec)
	l.want("fetching", "owl", "Caching")
	l.wantLists("fetching", "base", "owl", "owl")
	if st := l.adapter("owl").Status; st.ResolvedRevision != newSHA || st.ObservedGeneration != 2 {
		t.Errorf("the status: %+v", st)
	}
	l.fetched()
	l.run("base", 5*sec)
	l.want("fetched", "owl", "Loading")
	l.wantLists("fetched", "base", "owl", "")
	l.run("base", 4*sec)
	if uri := l.lists("base").Held["owl"]; uri != uriOf(owlRepo, owlSHA) {
		t.Errorf("replaced before the routers' wait: %s", uri)
	}
	l.wantSent("before the routers' wait")
	l.run("base", sec)
	l.wantSent("replaced", "p1 "+list([2]string{"owl", uriOf(owlRepo, newSHA)}))
	l.until("base", "owl", v1alpha1.AdapterReady)
	l.wantLists("the new one", "base", "owl", "owl")
}

// Step 4: a served adapter outlives a Hub that doesn't answer; a new operator asks once; a new limit asks again.
func TestTheCheckAgain(t *testing.T) {
	l := serving(t, [2]string{"owl", owlRepo})
	l.down = true
	l.add("sydney", sydneyRepo, "base", nil)
	l.restart()
	res := l.run("base", 0)
	l.want("the Hub is down", "owl", "Ready")
	if !res.Requeue {
		t.Errorf("another check is left: %+v", res)
	}
	l.run("base", 0)
	if got := l.line("sydney"); !strings.HasPrefix(got, "Pending HubUnavailable ") {
		t.Errorf("a new adapter while the Hub is down: %q", got)
	}
	l.asked = nil
	l.run("base", 29*sec)
	if len(l.asked) != 0 {
		t.Errorf("asked again within 30 s: %v", l.asked)
	}
	l.wantLists("the Hub is down", "base", "owl", "owl")
	l.down = false
	l.until("base", "sydney", v1alpha1.AdapterReady)
	if want := []string{owlRepo + "@" + owlSHA, sydneyRepo + "@main"}; !slices.Equal(l.asked, want) {
		t.Errorf("asked %v, want %v: the revision once resolved stays", l.asked, want)
	}

	l.apply("base", qwenSource, func(ms *v1alpha1.ModelService) {
		ms.Spec.ServedModelName, ms.Spec.LoRA = "base", &v1alpha1.LoRASpec{MaxLoraRank: 16}
	})
	l.run("base", sec)
	l.run("base", sec)
	if got := l.line("owl"); !strings.HasPrefix(got, "Failed ADAPTER_RANK_TOO_HIGH ") {
		t.Errorf("a lower limit: %q", got)
	}
	l.wantLists("a lower limit", "base", "owl sydney", "sydney")
	l.run("base", 5*sec)
	l.wantLists("a lower limit, the wait over", "base", "sydney", "sydney")
}

// The router keeps one map for all bases: a name enters one base's routes only RouterWait after it left another's.
func TestANameMovesBetweenBases(t *testing.T) {
	l := serving(t, [2]string{"owl", owlRepo})
	l.base("other", v1alpha1.PhaseIdle, nil)
	l.remove("owl")
	l.add("owl", owlRepo, "other", nil)
	for i := 0; i < 3; i++ {
		l.run("other", 5*sec)
		l.fetched()
	}
	l.wantLists("still routed to base", "other", "owl", "")
	l.run("base", 0)
	l.wantLists("off base's routes", "base", "owl", "")
	l.run("other", 4*sec)
	l.wantLists("within the routers' wait", "other", "owl", "")
	l.run("other", sec)
	l.wantLists("after it", "other", "owl", "owl")
}

// The base's own changes: spec.lora gone takes the ConfigMaps, the routes first; the base gone leaves the Adapter.
func TestTheBaseChanges(t *testing.T) {
	l := serving(t, [2]string{"owl", owlRepo})
	l.apply("base", qwenSource, func(ms *v1alpha1.ModelService) { ms.Spec.ServedModelName = "base" })
	l.run("base", 0)
	l.want("spec.lora gone", "owl", "Failed BASE_NO_LORA its base base serves no adapters; deploy the base again with --lora (spec.lora)")
	if got := l.verbs("configmaps", false); !slices.Equal(got, []string{"delete " + platform.AdapterRoutesConfigMap("base"), "delete " + platform.AdaptersConfigMap("base")}) {
		t.Errorf("deleted: %v", got)
	}
	l.run("base", sec)
	if got := l.verbs("configmaps", true); len(got) != 1 {
		t.Errorf("a second pass only lists them: %v", got)
	}

	l.base("base", v1alpha1.PhaseReady, nil)
	l.until("base", "owl", v1alpha1.AdapterReady)
	if err := l.cluster.Resource(kube.ModelServices).Namespace(ns).Delete(context.Background(), "base", deleteNow); err != nil {
		t.Fatal(err)
	}
	if _, err := l.cluster.Get(kube.ConfigMaps, ns, platform.AdaptersConfigMap("base")); !apierrors.IsNotFound(err) {
		t.Errorf("the ConfigMaps go with their owner: %v", err)
	}
	if res := l.run("base", sec); res != (operator.Result{}) {
		t.Errorf("no base: %+v", res)
	}
	l.want("the base gone", "owl", "Pending BaseMissing no model named base")
}

// The queue: an Adapter's event starts its base's pass, and a name that frees reaches the other bases.
func TestTheLoopRunsTheAdapters(t *testing.T) {
	if operator.AdaptersKey("base") != "adapters/base" {
		t.Errorf("the key is %q", operator.AdaptersKey("base"))
	}
	l := newLoRAHarness(t)
	l.base("base", v1alpha1.PhaseIdle, nil)
	l.base("other", v1alpha1.PhaseIdle, nil)
	wise := func(a *v1alpha1.Adapter) { a.Spec.ServedModelName = "wise" }
	l.add("owl", owlRepo, "base", wise)
	l.add("sydney", sydneyRepo, "other", wise)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- operator.Run(ctx, l.r, dynamicinformer.NewFilteredDynamicSharedInformerFactory(l.cluster, 0, ns, nil))
	}()
	waitFor := func(name, prefix string) {
		t.Helper()
		got := ""
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			a, err := l.r.Kube.GetAdapter(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			if got = strings.TrimSpace(fmt.Sprintf("%s %s", a.Status.Phase, a.Status.Reason)); strings.HasPrefix(got, prefix) {
				return
			}
		}
		t.Errorf("%s: %q after 10 s, want %q", name, got, prefix)
	}
	waitFor("owl", "Pending BaseNotReady") // the models' own passes have begun an attempt of each base
	waitFor("sydney", "Failed NAME_TAKEN")
	time.Sleep(500 * time.Millisecond) // the bases fetch by now, and nothing but the next event starts a pass
	if err := l.r.Kube.DeleteAdapter(ctx, "owl"); err != nil {
		t.Fatal(err)
	}
	waitFor("sydney", "Pending")
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}
