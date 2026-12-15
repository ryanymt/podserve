package kube_test

// Parked spine test (P04 T1) for P04 T2: `git mv` it to pkg/kube/delete_owned_test.go, unchanged.
// kube.Client.DeleteOwned, on internal/fakekube: it deletes objects by kind and name, in order, only
// when the ModelService with the given UID is their controlling owner (docs/design/operator.md, step
// 3; D2).

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

const doOwner = types.UID("aaaaaaaa-0000-0000-0000-000000000001")

var doAPIVersions = map[string]string{
	"HTTPRoute": "gateway.networking.k8s.io/v1", "HealthCheckPolicy": "networking.gke.io/v1",
	"GCPBackendPolicy": "networking.gke.io/v1", "InferencePool": "inference.networking.k8s.io/v1",
	"Deployment": "apps/v1", "Service": "v1",
}

func doRef(kind, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": doAPIVersions[kind], "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": platform.Namespace}}}
}

// doRefs is a model's six gateway objects, in the stop's order.
func doRefs() []*unstructured.Unstructured {
	return []*unstructured.Unstructured{doRef("HTTPRoute", "m"), doRef("HealthCheckPolicy", "m"),
		doRef("GCPBackendPolicy", "m"), doRef("InferencePool", "m"), doRef("Deployment", "m-epp"), doRef("Service", "m-epp")}
}

func doControlledBy(uid types.UID) []metav1.OwnerReference {
	yes := true
	return []metav1.OwnerReference{{APIVersion: "podserve.dev/v1alpha1", Kind: "ModelService", Name: "m", UID: uid, Controller: &yes}}
}

func doAdd(t *testing.T, c *fakekube.Cluster, ref *unstructured.Unstructured, owners []metav1.OwnerReference) {
	t.Helper()
	gvr, ok := kube.ResourceFor(ref.GetKind())
	if !ok {
		t.Fatalf("unknown kind %s", ref.GetKind())
	}
	u := ref.DeepCopy()
	u.SetOwnerReferences(owners)
	if err := c.Add(gvr, u); err != nil {
		t.Fatal(err)
	}
}

func doExists(t *testing.T, c *fakekube.Cluster, ref *unstructured.Unstructured) bool {
	t.Helper()
	gvr, _ := kube.ResourceFor(ref.GetKind())
	_, err := c.Get(gvr, platform.Namespace, ref.GetName())
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

// doDeletes lists the deletes the cluster saw, as resource/name, and checks each one's propagation:
// background, so the picker's pods go with its Deployment.
func doDeletes(t *testing.T, c *fakekube.Cluster) []string {
	t.Helper()
	var out []string
	for _, a := range c.Actions() {
		d, ok := a.(k8stesting.DeleteAction)
		if !ok {
			continue
		}
		out = append(out, a.GetResource().Resource+"/"+d.GetName())
		if a.GetNamespace() != platform.Namespace {
			t.Errorf("%s: deleted in namespace %q, want podserve", d.GetName(), a.GetNamespace())
		}
		if p := d.GetDeleteOptions().PropagationPolicy; p == nil || *p != metav1.DeletePropagationBackground {
			t.Errorf("%s: want background propagation, got %v", d.GetName(), p)
		}
	}
	return out
}

func TestDeleteOwnedDeletesInOrder(t *testing.T) {
	c := fakekube.New()
	for _, r := range doRefs() {
		doAdd(t, c, r, doControlledBy(doOwner))
	}
	if err := (&kube.Client{Dynamic: c}).DeleteOwned(context.Background(), doOwner, doRefs()...); err != nil {
		t.Fatal(err)
	}
	want := []string{"httproutes/m", "healthcheckpolicies/m", "gcpbackendpolicies/m", "inferencepools/m", "deployments/m-epp", "services/m-epp"}
	if got := doDeletes(t, c); !reflect.DeepEqual(got, want) {
		t.Errorf("deletes:\n got %v\nwant %v", got, want)
	}
	for _, r := range doRefs() {
		if doExists(t, c, r) {
			t.Errorf("%s %s is still there", r.GetKind(), r.GetName())
		}
	}
}

func TestDeleteOwnedNothingThere(t *testing.T) {
	c := fakekube.New()
	if err := (&kube.Client{Dynamic: c}).DeleteOwned(context.Background(), doOwner, doRefs()...); err != nil {
		t.Errorf("objects that aren't there count as done: %v", err)
	}
	if got := doDeletes(t, c); len(got) != 0 {
		t.Errorf("nothing to delete, got %v", got)
	}

	// Gone between the read and the delete: also done, and the rest still goes.
	c = fakekube.New()
	for _, r := range doRefs() {
		doAdd(t, c, r, doControlledBy(doOwner))
	}
	c.PrependReactor("delete", "httproutes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: "gateway.networking.k8s.io", Resource: "httproutes"}, "m")
	})
	if err := (&kube.Client{Dynamic: c}).DeleteOwned(context.Background(), doOwner, doRefs()...); err != nil {
		t.Errorf("a delete that finds nothing counts as done: %v", err)
	}
	if doExists(t, c, doRef("Service", "m-epp")) {
		t.Error("the objects after it must still be deleted")
	}
}

func TestDeleteOwnedLeavesOthersObjects(t *testing.T) {
	c := fakekube.New()
	no := false
	refs := doRefs()
	doAdd(t, c, refs[0], nil)                                                                      // no owner, as the install's own objects
	doAdd(t, c, refs[1], doControlledBy("bbbbbbbb-0000-0000-0000-000000000002"))                   // another ModelService's
	doAdd(t, c, refs[2], []metav1.OwnerReference{{Kind: "ModelService", Name: "m", UID: doOwner}}) // ours, but not as controller
	doAdd(t, c, refs[3], []metav1.OwnerReference{{Kind: "ModelService", Name: "m", UID: doOwner, Controller: &no}})
	doAdd(t, c, refs[4], doControlledBy(doOwner))
	doAdd(t, c, refs[5], doControlledBy(doOwner))
	if err := (&kube.Client{Dynamic: c}).DeleteOwned(context.Background(), doOwner, refs...); err != nil {
		t.Fatalf("an object this ModelService doesn't control counts as done: %v", err)
	}
	for i, r := range refs {
		if left, want := doExists(t, c, r), i < 4; left != want {
			t.Errorf("%s %s: left %v, want %v", r.GetKind(), r.GetName(), left, want)
		}
	}
}

func TestDeleteOwnedStopsAtTheFirstError(t *testing.T) {
	boom := errors.New("the API server timed out")
	for _, verb := range []string{"get", "delete"} {
		t.Run(verb, func(t *testing.T) {
			c := fakekube.New()
			for _, r := range doRefs() {
				doAdd(t, c, r, doControlledBy(doOwner))
			}
			c.PrependReactor(verb, "gcpbackendpolicies", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, boom })
			err := (&kube.Client{Dynamic: c}).DeleteOwned(context.Background(), doOwner, doRefs()...)
			if !errors.Is(err, boom) || !strings.HasPrefix(err.Error(), "deleting GCPBackendPolicy m: ") {
				t.Errorf("want the API's error, naming the object, got %v", err)
			}
			// The route and the first policy are gone; the pool and the picker wait for the next try.
			for i, r := range doRefs() {
				if left, want := doExists(t, c, r), i >= 2; left != want {
					t.Errorf("%s %s: left %v, want %v", r.GetKind(), r.GetName(), left, want)
				}
			}
		})
	}
}

func TestDeleteOwnedUnknownKind(t *testing.T) {
	c := fakekube.New()
	err := (&kube.Client{Dynamic: c}).DeleteOwned(context.Background(), doOwner, doRef("Widget", "m"))
	if want := `kube: podserve does not manage kind "Widget"`; err == nil || err.Error() != want {
		t.Errorf("a kind podserve doesn't manage: got %v, want %s", err, want)
	}
}
