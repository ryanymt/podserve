package operator_test

// Parked spine test (P06, after the T10–T15 review) for T22: `git mv` it to pkg/operator/bufferfix_test.go,
// unchanged. A buffer error never ends a pass (docs/design/operator.md "The warm node"; the review's M1 and M2),
// and a present report without bytes keeps the bytes the item had (operator.md "ModelCache"; the review's minor 5).
// It uses harness_v03_test.go, harness_v04_test.go, sleep_test.go, warmnode_test.go and modelcache_test.go.

import (
	"context"
	"errors"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

// M1: a sleeping model's operator pod is new (it carries no label), and its buffer is missing and can't be read
// or applied. The idle pass still writes the status and puts the label on: the pool's only endpoint while the
// model sleeps is the operator's pod, and a request must be able to wake the model.
func TestAnIdlePassWhoseBufferFails(t *testing.T) {
	for name, verb := range map[string]string{"the read": "get", "the apply": "patch"} {
		t.Run(name, func(t *testing.T) {
			p := warmDraining(t)
			p.toIdle()
			if err := p.cluster.Tracker().Delete(kube.CapacityBuffers, ns, platform.BufferName(qwen)); err != nil {
				t.Fatal(err)
			}
			p.setLabel(qwen, false) // a new pod has no labels
			p.restarted()
			if err := p.r.SweepPoolLabels(context.Background(), []string{qwen}); err != nil {
				t.Fatal(err)
			}
			failing := true
			p.cluster.PrependReactor(verb, "capacitybuffers", func(k8stesting.Action) (bool, runtime.Object, error) {
				return failing, nil, errors.New(`admission webhook "x" denied the request`)
			})
			logs := captureLogs(t)
			p.pass(30 * time.Second) // the harness fails the test on an error from Reconcile
			if !p.label(qwen) {
				t.Error("the label is off after the idle pass: the sleeping model's pool has no endpoint")
			}
			p.wantIdle("an idle pass whose buffer failed")
			if n := logs.count(`"WARN"`, operator.LogBufferFailed, qwen); n != 1 {
				t.Errorf("LogBufferFailed logged %d times, want once", n)
			}
			failing = false
			p.pass(30 * time.Second)
			p.wantBuffer("the next idle pass", 0)
		})
	}
}

// M2: a buffer that can't be deleted doesn't stop a wake. The wake still raises the count, each later pass deletes
// again, and the wake's deadline still sends the model back to Idle.
func TestABufferThatCantBeDeleted(t *testing.T) {
	p := newPoolHarness(t)
	p.loads.loads = []kube.Load{{Succeeded: 5}}
	p.toReady(withTimeout("20m", warmNode(0, 1, "10m")))
	p.pass(30 * time.Second)
	p.pass(10 * time.Minute)
	if !p.goingIdle() {
		t.Fatal("not going idle")
	}
	p.toIdle()
	p.pass(30 * time.Second)
	p.wantBuffer("asleep", 1)
	p.cluster.PrependReactor("delete", "capacitybuffers", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New(`capacitybuffers.autoscaling.x-k8s.io "qwen3-8b" is forbidden`)
	})
	logs := captureLogs(t)
	p.r.Requested(qwen)
	p.pass(time.Minute) // the wake's pass: no error
	if n := replicasOf(t, p.cluster, qwen); n != 1 {
		t.Errorf("the wake's pass with a buffer it can't delete: %d replicas, want 1", n)
	}
	if n := logs.count(`"WARN"`, operator.LogBufferFailed, qwen); n < 1 {
		t.Error("the failed delete wasn't logged")
	}
	p.cluster.ClearActions()
	p.pass(5 * time.Second)
	if d := p.deletes("capacitybuffers"); len(d) != 1 {
		t.Errorf("the next pass deletes again: %v", d)
	}
	p.pass(20 * time.Minute)
	p.wantIdle("past the wake's deadline, its buffer never deleted")
}

// Minor 5: a present report without bytes (a hit that didn't count them) keeps the bytes the item had, and so
// writes nothing.
func TestAPresentReportWithoutBytes(t *testing.T) {
	p := newPoolHarness(t)
	p.toServing(qwen, qwenSource, nil)
	p.reconcile(qwen)
	key := p.podCacheKey()
	p.pods(fakekube.StageStarted)
	pod := p.podNames()[0]
	p.launchers.reports = map[string]kube.Report{pod: report(key, "stored", 734003200, "")}
	p.pass(5 * time.Second)
	if got := compile(p.entry(key)); got != "present 734003200" {
		t.Fatalf("stored: %s", got)
	}
	for _, state := range []string{"hit", "exists"} {
		p.launchers.reports = map[string]kube.Report{pod: report(key, state, 0, "")}
		p.cluster.ClearActions()
		p.pass(5 * time.Second)
		if got := compile(p.entry(key)); got != "present 734003200" {
			t.Errorf("%s without bytes: %s, want the bytes kept", state, got)
		}
		if w := p.cacheWrites(); len(w) != 0 {
			t.Errorf("%s without bytes changed nothing, but the ModelCache was written: %v", state, w)
		}
	}
}
