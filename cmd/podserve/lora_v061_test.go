package main

// v0.6.1 (W4): deleting an Adapter whose base ModelService is already gone prints `Deleted <NAME>`
// alone; when the base is still present, or when reading the base fails with any error other than
// NotFound, it prints the longer unload line (docs/design/cli.md).

import (
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

func TestDeleteAdapterWhenBaseIsGone(t *testing.T) {
	t.Run("base missing prints Deleted NAME alone", func(t *testing.T) {
		e := newEnv(t, false)
		seedAdapter(t, e, "owl", "qwen3-8b", v1alpha1.AdapterStatus{
			Phase:  v1alpha1.AdapterPending,
			Reason: v1alpha1.AdapterBaseMissing,
		})
		if code := e.run("delete", "owl"); code != 0 || e.stdout.String() != "Deleted owl\n" || e.stderr.String() != "" {
			t.Errorf("exit %d, stdout %q, stderr %q", code, e.stdout.String(), e.stderr.String())
		}
		if _, err := e.cluster.Get(kube.Adapters, platform.Namespace, "owl"); err == nil {
			t.Error("owl is still there")
		}
	})

	t.Run("base present keeps the unload line", func(t *testing.T) {
		e := newEnv(t, false)
		seedBase(t, e, "qwen3-8b", limits, baseReady)
		seedAdapter(t, e, "owl", "qwen3-8b", v1alpha1.AdapterStatus{Phase: v1alpha1.AdapterReady})
		want := "Deleted owl; qwen3-8b unloads it once its open answers end, within about 5 minutes\n"
		if code := e.run("delete", "owl"); code != 0 || e.stdout.String() != want || e.stderr.String() != "" {
			t.Errorf("exit %d, stdout %q, stderr %q", code, e.stdout.String(), e.stderr.String())
		}
		if _, err := e.cluster.Get(kube.Adapters, platform.Namespace, "owl"); err == nil {
			t.Error("owl is still there")
		}
	})

	t.Run("base read error other than NotFound keeps the unload line", func(t *testing.T) {
		e := newEnv(t, false)
		seedAdapter(t, e, "owl", "qwen3-8b", v1alpha1.AdapterStatus{
			Phase:  v1alpha1.AdapterPending,
			Reason: v1alpha1.AdapterBaseMissing,
		})
		e.cluster.PrependReactor("get", "modelservices", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if ga, ok := action.(k8stesting.GetAction); ok && ga.GetName() == "qwen3-8b" {
				return true, nil, errors.New("the API server timed out")
			}
			return false, nil, nil
		})
		want := "Deleted owl; qwen3-8b unloads it once its open answers end, within about 5 minutes\n"
		if code := e.run("delete", "owl"); code != 0 || e.stdout.String() != want || e.stderr.String() != "" {
			t.Errorf("exit %d, stdout %q, stderr %q", code, e.stdout.String(), e.stderr.String())
		}
		if _, err := e.cluster.Get(kube.Adapters, platform.Namespace, "owl"); err == nil {
			t.Error("owl is still there")
		}
	})
}
