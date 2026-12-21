package kube_test

// P06 T2 (spine): kube.Install applies every CRD in the stream crd.All() gives, in order (AC7's
// ModelCache CRD beside ModelService's).

import (
	"context"
	"testing"

	"github.com/ryanymt/podserve/config/crd"
	"github.com/ryanymt/podserve/pkg/kube"
)

func TestInstallAppliesBothCRDs(t *testing.T) {
	h := newHarness()
	data := map[string]string{"project": "p", "region": "r", "bucket": "b", "vllmImage": "v", "fetchImage": "f", "hfTokenSecret": "s"}
	if err := h.client.Install(context.Background(), crd.All(), data); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"modelservices.podserve.dev", "modelcaches.podserve.dev"} {
		if _, err := h.cluster.Get(kube.CRDs, "", name); err != nil {
			t.Errorf("CRD %s not installed: %v", name, err)
		}
	}
}
