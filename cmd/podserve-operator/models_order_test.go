package main

import (
	"context"
	"testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
)

// Two ModelServices can have the same served name. The responder answers for, and wakes, the first one it is given, so
// the order must be the same for every request. A cache has none of its own (found in the review of P05 T22).
func TestTheModelsComeInTheOrderOfTheirNames(t *testing.T) {
	kc := &kube.Client{Dynamic: fakekube.New()}
	for _, name := range []string{"c", "a", "d", "b"} {
		store(t, kc, name, "the/same", v1alpha1.ModelServiceStatus{})
	}
	list := models(context.Background(), cached(t, kc))
	for i := 0; i < 50; i++ {
		got := ""
		for _, m := range list() {
			got += m.Name
		}
		if got != "abcd" {
			t.Fatalf("request %d got the models in the order %s, want abcd", i, got)
		}
	}
}
