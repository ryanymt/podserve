package operator_test

// Rules the operator already followed that no test pinned (P06 K32; the T10–T15 review's M3, minors 4 and 6, in
// P06's checkpoint note t10-t15.md). Each case names the mutant it was run against, an exact
// change to the code, and failed there (17 of 17, listed in the checkpoint note). It uses harness_v03_test.go,
// harness_v04_test.go, count_test.go, sleep_test.go and modelcache_test.go.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

// ownStreak is a floor of 2 with one pod Ready: the label's streak runs with a probe of its own at each pass, the
// label known on, the Gateway with its address, and the prober reaching the model.
func ownStreak(t *testing.T) *poolHarness {
	t.Helper()
	p := newPoolHarness(t)
	p.toServing(qwen, qwenSource, autoscaling(2, 3, ""))
	p.reconcile(qwen)
	if err := p.cluster.SetGatewayAddress(ns, platform.GatewayName, gatewayAddr); err != nil {
		t.Fatal(err)
	}
	p.pods(fakekube.StageReady, fakekube.StageLoading)
	p.prober.result = reached
	p.cluster.ClearActions()
	return p
}

func (h *harness) gatewayAddress(addr string) {
	h.t.Helper()
	if err := h.cluster.SetGatewayAddress(ns, platform.GatewayName, addr); err != nil {
		h.t.Fatal(err)
	}
}

// L2 (label.go: LabelStreakSpan → 0): four probes aren't enough; the last must be 15 s after the first.
func TestTheLabelsStreakTakes15Seconds(t *testing.T) {
	p := ownStreak(t)
	for i := 0; i < 6; i++ {
		p.pass(time.Second)
	}
	p.wantPatches("six probes over 5 s")
	p.pass(10 * time.Second)
	p.wantPatches("the seventh, 15 s after the first", "off "+qwen)
}

// L3 (label.go, labelBegins with no Ready pod: the streak's reset removed): a pass with no Ready pod of the newest
// template starts the streak again.
func TestTheLabelsStreakWithoutAReadyPod(t *testing.T) {
	p := ownStreak(t)
	for i := 0; i < 3; i++ {
		p.pass(5 * time.Second)
	}
	p.pods(fakekube.StageLoading, fakekube.StageLoading)
	p.pass(5 * time.Second)
	p.pods(fakekube.StageReady, fakekube.StageLoading)
	p.pass(5 * time.Second)
	p.wantPatches("one probe since a pass with no Ready pod")
	for i := 0; i < 3; i++ {
		p.pass(5 * time.Second)
	}
	p.wantPatches("four probes over 15 s since", "off "+qwen)
}

// L4b (label.go, labelProbes with no address: the reset removed) and R5 (reconcile.go, step 9's route stage with
// no address: only the Ready streak reset): a pass with no gateway address starts the label's streak again.
func TestTheLabelsStreakWithoutAnAddress(t *testing.T) {
	t.Run("its own probe", func(t *testing.T) {
		p := ownStreak(t)
		for i := 0; i < 3; i++ {
			p.pass(5 * time.Second)
		}
		p.gatewayAddress("")
		p.pass(5 * time.Second)
		p.gatewayAddress(gatewayAddr)
		p.pass(5 * time.Second)
		p.wantPatches("one probe since a pass with no address")
		for i := 0; i < 3; i++ {
			p.pass(5 * time.Second)
		}
		p.wantPatches("four probes over 15 s since", "off "+qwen)
	})
	t.Run("step 9's route stage", func(t *testing.T) {
		p := newPoolHarness(t)
		p.toServing(qwen, qwenSource, nil)
		p.reconcile(qwen)
		p.pods(fakekube.StageReady)
		p.gatewayAddress(gatewayAddr)
		p.prober.result = reached
		p.cluster.ClearActions()
		for i := 0; i < 3; i++ {
			p.pass(5 * time.Second)
		}
		p.gatewayAddress("")
		p.pass(5 * time.Second)
		p.gatewayAddress(gatewayAddr)
		p.pass(5 * time.Second)
		p.wantPatches("one probe since a pass with no address")
		for i := 0; i < 3; i++ {
			p.pass(5 * time.Second)
		}
		if st := p.status(qwen); st.Phase != v1alpha1.PhaseReady {
			t.Fatalf("four probes over 15 s since: %s", st.Phase)
		}
		p.wantPatches("Ready", "off "+qwen)
	})
}

// L8 (label.go, setLabel: the key's delete on a failed patch removed): a patch that fails makes the key unknown,
// so the next decision is patched whatever this process thought: here a patch that went through though its
// answer was lost, and a pass with no Ready pod after it, which must put the label back on.
func TestALabelPatchThatFailsMakesTheKeyUnknown(t *testing.T) {
	p := ownStreak(t)
	for i := 0; i < 3; i++ {
		p.pass(5 * time.Second)
	}
	lost := true
	p.cluster.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if !lost {
			return false, nil, nil
		}
		lost = false
		p.setLabel(qwen, false) // the patch went through
		return true, nil, errors.New("the API server timed out")
	})
	p.advance(5 * time.Second)
	if _, err := p.r.Reconcile(context.Background(), qwen); err == nil {
		t.Error("want the patch's error")
	}
	if p.label(qwen) {
		t.Fatal("the patch didn't go through")
	}
	p.pods(fakekube.StageLoading, fakekube.StageLoading)
	p.cluster.ClearActions()
	p.pass(5 * time.Second)
	p.wantPatches("no Ready pod after a patch that failed", "on "+qwen)
	if !p.label(qwen) {
		t.Error("the model has no Ready pod, and its pool has no endpoint")
	}
}

// R14 (reconcile.go, step 8: kube.NewestReady(serving) → len(kube.ReadyPods(serving))): a Ready pod of an older
// template doesn't count; the label stays on, and the pass probes nothing for it.
func TestTheLabelCountsOnlyTheNewestTemplate(t *testing.T) {
	p := newPoolHarness(t)
	p.toServing(qwen, qwenSource, nil)
	p.reconcile(qwen)
	p.gatewayAddress(gatewayAddr)
	p.pods(fakekube.StageReady)
	pod, err := p.cluster.Get(kube.Pods, ns, p.podNames()[0])
	if err != nil {
		t.Fatal(err)
	}
	labels := pod.GetLabels()
	labels["pod-template-hash"] = "older"
	pod.SetLabels(labels)
	if err := p.cluster.Tracker().Update(kube.Pods, pod, ns); err != nil {
		t.Fatal(err)
	}
	p.prober.result = reached
	p.cluster.ClearActions()
	calls := len(p.prober.calls)
	for i := 0; i < 5; i++ {
		p.pass(5 * time.Second)
	}
	p.wantPatches("a Ready pod of an older template")
	if n := len(p.prober.calls) - calls; n != 0 || !p.label(qwen) {
		t.Errorf("a Ready pod of an older template: %d probes, the label on %v; want none, and on", n, p.label(qwen))
	}
}

// P2 and P3b (probe.go: Timeout without written.Load(), or without errors.Is(err, context.DeadlineExceeded)): a
// probe counts as a timeout only when its request was written and its deadline passed.
func TestAProbesTimeoutNeedsBoth(t *testing.T) {
	t.Run("past the deadline, nothing written", func(t *testing.T) {
		client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done() // a Gateway that never takes the connection
			return nil, ctx.Err()
		}}}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		if got := operator.HTTPProber(client).Probe(ctx, gatewayAddr, "text", "Qwen/Qwen3-8B"); got.Timeout || got.Reached {
			t.Errorf("no connection before the deadline: %+v", got)
		}
	})
	t.Run("written, and no answer, before the deadline", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close() // a backend that drops the request
			}
		}))
		defer srv.Close()
		if got := operator.HTTPProber(srv.Client()).Probe(context.Background(), strings.TrimPrefix(srv.URL, "http://"), "text", "Qwen/Qwen3-8B"); got.Timeout || got.Reached {
			t.Errorf("a connection closed without an answer: %+v", got)
		}
	})
}

// C4 (modelcache.go, itemStrength: present and pending swapped): present wins over pending, whichever pod says it.
func TestPresentOverPending(t *testing.T) {
	p := newPoolHarness(t)
	p.toServing(qwen, qwenSource, autoscaling(2, 3, ""))
	p.reconcile(qwen)
	key := p.podCacheKey()
	p.pods(fakekube.StageStarted, fakekube.StageStarted)
	pods := p.podNames()
	for _, c := range [][2]string{{"hit", "miss"}, {"miss", "hit"}} {
		p.launchers.reports = map[string]kube.Report{pods[0]: report(key, c[0], 0, ""), pods[1]: report(key, c[1], 0, "")}
		p.pass(5 * time.Second)
		if got := compile(p.entry(key)); got != "present" {
			t.Errorf("%s and %s: %s, want present", c[0], c[1], got)
		}
	}
}

// C11 (modelcache.go, recordFetch: the weights compared by state alone): weights whose bytes or code change with
// the same state are written.
func TestTheWeightsRewrittenForTheSameState(t *testing.T) {
	for name, c := range map[string]struct {
		was  v1alpha1.CachedWeights
		end  func(*poolHarness) error
		want string
	}{
		"present, then copied with its bytes": {
			v1alpha1.CachedWeights{State: v1alpha1.CachePresent, Bytes: 5},
			func(p *poolHarness) error {
				return p.cluster.CompleteJobWithMessage(ns, platform.FetchJobName("Qwen/Qwen3-8B", sha8), copiedDone)
			},
			"present 16400000000 ",
		},
		"failed, then failed with another code": {
			v1alpha1.CachedWeights{State: v1alpha1.CacheFailed, Code: "NO_CONFIG"},
			func(p *poolHarness) error {
				return p.cluster.FailJob(ns, platform.FetchJobName("Qwen/Qwen3-8B", sha8), `{"event":"error","code":"NO_SAFETENSORS"}`)
			},
			"failed 0 NO_SAFETENSORS",
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPoolHarness(t)
			p.toFetching()
			mc := p.modelCache()
			was := c.was
			mc.Status.Weights = &was
			if _, err := p.r.Kube.UpdateModelCacheStatus(context.Background(), mc); err != nil {
				t.Fatal(err)
			}
			if err := c.end(p); err != nil {
				t.Fatal(err)
			}
			p.pass(5 * time.Second)
			w := p.weights()
			if got := fmt.Sprintf("%s %d %s", w.State, w.Bytes, w.Code); got != c.want {
				t.Errorf("the weights: %q, want %q", got, c.want)
			}
		})
	}
}

// C16 (modelcache.go, recordCaches: the start noted as touched whether or not the write went through) and C9
// (the early return with nothing new removed): a start whose touch couldn't be written is touched by the next
// pass; after it, a pass with nothing new doesn't read the ModelCache.
func TestAStartsTouchThatFails(t *testing.T) {
	p := newPoolHarness(t)
	p.toServing(qwen, qwenSource, nil)
	failing := true
	p.cluster.PrependReactor("update", "modelcaches", func(k8stesting.Action) (bool, runtime.Object, error) {
		return failing, nil, errors.New("the API server timed out")
	})
	p.reconcile(qwen) // the children, and the start's first pass of step 8: its write fails
	key := p.podCacheKey()
	if e := p.modelCache().Status.FindEntry(key); e != nil {
		t.Fatalf("the write failed, yet the entry is there: %+v", e)
	}
	failing = false
	p.pass(5 * time.Second)
	if e := p.modelCache().Status.FindEntry(key); e == nil || !e.LastUsedAt.Time.Equal(p.clock.now) {
		t.Fatalf("the next pass touches the start: %+v", e)
	}
	p.cluster.ClearActions()
	p.pass(5 * time.Second)
	if v := p.verbs("modelcaches", true); len(v) != 0 {
		t.Errorf("a pass with nothing new: %v", v)
	}
}

// I23 (idle.go, cancelDrain: the idle clock kept): a cancelled sleep gives the model its whole idle period again.
func TestACancelledSleepStartsTheIdlePeriodAgain(t *testing.T) {
	p := draining(t)
	p.toDrained()
	p.answers(12, operator.ProbeResult{Status: 503, Message: "the gateway answered 503"}) // past DrainAnswerLimit
	p.wantReady("cancelled")
	p.pass(5 * time.Second)
	if p.goingIdle() {
		t.Fatal("the pass after the cancel: going idle again at once")
	}
	p.pass(10*time.Minute - 10*time.Second)
	if p.goingIdle() {
		t.Fatal("going idle before 10 minutes since the cancel")
	}
	p.pass(10 * time.Second)
	if !p.goingIdle() {
		t.Error("10 minutes since the cancel with nothing to do: want going idle")
	}
}

// I24 (idle.go, backToIdle: the model's memory kept): a recover that runs past its deadline sends a model that may
// sleep back to Idle, and this process forgets what it knew of it. A wake's streaks start again at its first pass
// anyway (step 8 finds no Ready pod), so what shows is the unreadable pod's WARN, logged once per change: after the
// recover, a pod that can't be read is logged again.
func TestBackToIdleForgetsTheModel(t *testing.T) {
	p := newPoolHarness(t)
	p.loads.loads = []kube.Load{{Succeeded: 5}}
	p.toReady(withTimeout("20m", autoscaling(0, 2, "10m")))
	logs := captureLogs(t)
	p.loads.errs = []error{errors.New("timeout")}
	p.pass(30 * time.Second)
	if n := logs.count(`"WARN"`, operator.LogUnreadable, qwen); n != 1 {
		t.Fatalf("a pod that can't be read: logged %d times", n)
	}
	p.pods(fakekube.StageUnscheduled) // the pod is lost: a recover
	p.pass(30 * time.Second)
	p.pass(30 * time.Minute)
	p.wantIdle("a recover past its deadline")
	p.r.Requested(qwen)
	p.pass(0)
	p.pods(fakekube.StageReady)
	p.prober.result = reached
	for i := 0; i < 4; i++ {
		p.pass(5 * time.Second)
	}
	p.wantReady("woken")
	p.pass(30 * time.Second) // still unreadable
	if n := logs.count(`"WARN"`, operator.LogUnreadable, qwen); n != 2 {
		t.Errorf("the pod can't be read after the recover: logged %d times in all, want 2", n)
	}
}
