package main

// How run() puts v0.4's parts together (spine, P06 T3; docs/design/operator.md "Runtime", "The label pool"): the
// reconciler has its pod's name from POD_NAME and the launchers over HTTP, as newReconciler gives them.

import (
	"testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
)

func TestTheReconcilerHasItsV04Parts(t *testing.T) {
	t.Setenv("POD_NAME", "podserve-operator-6c9d7f5b8-x2k4q")
	r := newReconciler(&kube.Client{Dynamic: fakekube.New()}, operator.NewMetrics())
	if r.PodName != "podserve-operator-6c9d7f5b8-x2k4q" {
		t.Errorf("PodName is %q: no label would go on the operator's pod", r.PodName)
	}
	if _, ok := r.Launchers.(*kube.HTTPLaunchers); !ok {
		t.Errorf("Launchers is %T: no model would drain, and no report be read", r.Launchers)
	}
	t.Setenv("POD_NAME", "")
	if r := newReconciler(&kube.Client{Dynamic: fakekube.New()}, operator.NewMetrics()); r.PodName != "" {
		t.Errorf("without POD_NAME: %q", r.PodName)
	}
}
