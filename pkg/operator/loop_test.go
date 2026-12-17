package operator_test

// The loop and the requests for sleeping models (spine, P05 T3; docs/design/operator.md, "Runtime" and "Wake").

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"k8s.io/client-go/dynamic/dynamicinformer"

	"github.com/ryanymt/podserve/pkg/operator"
)

// A request that the responder reports starts a pass of its model: nothing else would look at a sleeping model
// for up to 30 seconds.
func TestARequestStartsAPass(t *testing.T) {
	h := newHarness(t)
	passes := make(chan string, 100)
	h.cluster.PrependReactor("get", "modelservices", func(a k8stesting.Action) (bool, runtime.Object, error) {
		passes <- a.(k8stesting.GetAction).GetName()
		return false, nil, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- operator.Run(ctx, h.r, dynamicinformer.NewFilteredDynamicSharedInformerFactory(h.cluster, 0, ns, nil))
	}()
	// A request from before the loop has its queue is only recorded, so this one is repeated, as a client's is.
	tick, give := time.NewTicker(50*time.Millisecond), time.After(10*time.Second)
	defer tick.Stop()
	for waiting := true; waiting; {
		select {
		case name := <-passes:
			if name != "a-sleeping-model" {
				t.Errorf("a pass of %q", name)
			}
			waiting = false
		case <-tick.C:
			h.r.Requested("a-sleeping-model")
		case <-give:
			t.Fatal("no pass in 10 s")
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}
