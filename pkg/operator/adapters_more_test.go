package operator_test

// More tests of the adapters' pass (v0.6, P08 T10), from its review: what the spine's tests didn't pin.

import (
	"strings"
	"testing"
	"time"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
)

// Step 3: a model's served name can't be taken, though its object has another name; its object's name is free to serve as.
func TestAnAdapterCantTakeAModelsServedName(t *testing.T) {
	l := newLoRAHarness(t)
	l.base("base", v1alpha1.PhaseReady, func(ms *v1alpha1.ModelService) { ms.Spec.ServedModelName = "" }) // its repo id
	l.pod("base", "p1")
	l.add("owl", owlRepo, "base", func(a *v1alpha1.Adapter) { a.Spec.ServedModelName = "Qwen/Qwen3-8B" })
	l.add("sydney", sydneyRepo, "base", func(a *v1alpha1.Adapter) { a.Spec.ServedModelName = "base" })
	l.until("base", "sydney", v1alpha1.AdapterReady)
	l.want("the base's own name", "owl", "Failed NAME_TAKEN the name Qwen/Qwen3-8B is taken by the model base")
	l.wantLists("the base's own name", "base", "base", "base")
}

// Step 8: an adapter that comes back while it leaves is routed again, and its next leave waits as long as the first.
func TestAnAdapterThatComesBackLeavesAnew(t *testing.T) {
	l := serving(t, [2]string{"owl", owlRepo})
	l.loads.uses["p1"] = []string{"owl"}
	l.remove("owl")
	l.run("base", sec)
	l.wantLists("leaving", "base", "owl", "")
	l.add("owl", owlRepo, "base", nil)
	l.until("base", "owl", v1alpha1.AdapterReady)
	l.wantLists("back", "base", "owl", "owl")

	l.remove("owl")
	l.run("base", 10*time.Minute)
	l.wantLists("leaving again", "base", "owl", "")
	l.run("base", 10*sec)
	l.wantLists("leaving again, a stream on it", "base", "owl", "")
	l.wantSent("no list without it while it streams")
}

// Steps 12 and 13: a pod that failed an adapter isn't sent it again at once, and the pass looks again in 30 s.
func TestALoadThatFailsIsLeftFor5Minutes(t *testing.T) {
	l := newLoRAHarness(t)
	l.pods.bad = map[string]string{"owl": "no room"}
	l.base("base", v1alpha1.PhaseReady, nil)
	l.pod("base", "p1")
	l.add("owl", owlRepo, "base", nil)
	l.until("base", "owl", v1alpha1.AdapterFailed)
	l.want("the load failed", "owl", "Failed LOAD_FAILED p1: no room")
	l.pods.sent = nil
	for i := 0; i < 9; i++ {
		if res := l.run("base", 30*sec); res.Requeue || res.RequeueAfter != 30*sec {
			t.Fatalf("a failed load: %+v, want 30 s", res)
		}
	}
	l.wantSent("within 5 minutes")
	l.run("base", 60*sec)
	if len(l.pods.sent) != 1 {
		t.Errorf("after 5 minutes: %v", l.pods.sent)
	}
}

// Steps 4 and 10: a refused adapter halfway through its leave when the operator restarts, with the Hub down, isn't
// routed again, nor shown as fetching.
func TestARefusedAdapterStaysOffTheRoutesAfterARestart(t *testing.T) {
	l := serving(t, [2]string{"sydney", sydneyRepo}, [2]string{"owl", owlRepo})
	l.loads.uses["p1"] = []string{"owl"}
	l.apply("base", qwenSource, func(ms *v1alpha1.ModelService) {
		ms.Spec.ServedModelName, ms.Spec.LoRA = "base", &v1alpha1.LoRASpec{MaxLoraRank: 16}
	})
	l.run("base", sec)
	l.run("base", sec)
	l.wantLists("refused", "base", "owl sydney", "sydney")
	if got := l.line("owl"); !strings.HasPrefix(got, "Failed ADAPTER_RANK_TOO_HIGH ") {
		t.Fatalf("a lower limit: %q", got)
	}
	l.down = true
	l.restart()
	l.run("base", sec)
	l.want("not checked yet", "owl", "Pending")
	l.wantLists("not checked yet", "base", "owl sydney", "sydney")
	l.run("base", sec)
	if got := l.line("owl"); !strings.HasPrefix(got, "Pending HubUnavailable ") {
		t.Errorf("the Hub is down: %q", got)
	}
	l.wantLists("the Hub is down", "base", "owl sydney", "sydney")
}

// Step 12: a pod that couldn't unload an adapter's old revision reports it loaded at the old URI: the list goes to it
// again, and the name stays off the routes until the pod holds the new one.
func TestAnOldRevisionThatStaysLoaded(t *testing.T) {
	l := serving(t, [2]string{"owl", owlRepo})
	l.change("owl", func(a *v1alpha1.Adapter) { a.Spec.Revision = "v2" })
	for i := 0; i < 5; i++ {
		l.run("base", 5*sec)
		l.fetched()
	}
	l.pods.held["p1"] = []kube.ReportAdapter{{Name: "owl", URI: uriOf(owlRepo, owlSHA), State: "loaded", Error: "unload failed"}}
	l.pods.sent = nil
	l.run("base", 5*sec)
	l.want("the old one is still loaded", "owl", "Loading")
	l.wantLists("the old one is still loaded", "base", "owl", "")
	l.wantSent("sent again", "p1 "+list([2]string{"owl", uriOf(owlRepo, newSHA)}))
	l.until("base", "owl", v1alpha1.AdapterReady)
}
