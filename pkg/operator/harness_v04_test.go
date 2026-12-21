package operator_test

// What P06's operator tests share (spine, P06 T3), on the v0.3 harness: the operator's own pod in the
// cluster, the model pods' launchers and discovery faked, and readers for the label pool's patches, the warm
// node's buffer and the ModelCache (docs/design/operator.md "The label pool", "Sleep", "The warm node",
// "ModelCache"). Not to be edited by a build task.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

// operatorPod is the operator's own pod, as POD_NAME names it.
const operatorPod = "podserve-operator-6c9d7f5b8-x2k4q"

// poolAnswer is a probe the operator's responder answered through the model's pool (header value "pool").
var poolAnswer = operator.ProbeResult{Responder: true, Pool: true, Status: 503, Message: fmt.Sprintf(operator.MsgResponderHit, 503)}

// fakeLaunchers is the model pods' launchers: each pod's report, or why it can't be read, and every drain and
// undrain asked for, in order.
type fakeLaunchers struct {
	reports    map[string]kube.Report // by pod name; a pod with none reports the zero Report
	errs       map[string]error       // by pod name: the report can't be read
	drainErr   error                  // what POST /drain answers, for every pod
	undrainErr error                  // what POST /undrain answers, for every pod
	calls      []string               // "drain POD", "undrain POD"
	read       [][]string             // the pods of each Reports call
}

func (f *fakeLaunchers) Reports(_ context.Context, pods []unstructured.Unstructured) []kube.PodReport {
	names := make([]string, len(pods))
	out := make([]kube.PodReport, len(pods))
	for i, p := range pods {
		names[i], out[i].Pod = p.GetName(), p.GetName()
		if err := f.errs[p.GetName()]; err != nil {
			out[i].Err = err
		} else {
			out[i].Report = f.reports[p.GetName()]
		}
	}
	f.read = append(f.read, names)
	return out
}

func (f *fakeLaunchers) Drain(_ context.Context, pods []unstructured.Unstructured, drain bool) error {
	verb, err := "undrain", f.undrainErr
	if drain {
		verb, err = "drain", f.drainErr
	}
	for _, p := range pods {
		f.calls = append(f.calls, verb+" "+p.GetName())
	}
	if len(pods) == 0 {
		return nil
	}
	return err
}

// fakeDiscovery serves the resources of served, by group version; any other group version is not found.
type fakeDiscovery struct {
	served map[string][]string
	err    error    // every question fails with it
	asked  []string // the group versions asked for
}

func (d *fakeDiscovery) ServerResourcesForGroupVersion(gv string) (*metav1.APIResourceList, error) {
	d.asked = append(d.asked, gv)
	if d.err != nil {
		return nil, d.err
	}
	names, ok := d.served[gv]
	if !ok {
		return nil, apierrors.NewNotFound(schema.GroupResource{Group: gv}, "")
	}
	list := &metav1.APIResourceList{GroupVersion: gv}
	for _, n := range names {
		list.APIResources = append(list.APIResources, metav1.APIResource{Name: n})
	}
	return list, nil
}

// allServed is a v0.4 cluster: GKE's CapacityBuffers and Pod snapshots, and podserve's ModelCaches beside
// its ModelServices.
func allServed() *fakeDiscovery {
	return &fakeDiscovery{served: map[string][]string{
		kube.CapacityBuffers.GroupVersion().String(): {"capacitybuffers", "capacitybuffers/status"},
		kube.ModelCaches.GroupVersion().String():     {"modelservices", "modelservices/status", "modelcaches", "modelcaches/status"},
		kube.PodSnapshots.GroupVersion().String():    {"podsnapshots", "podsnapshots/status", "podsnapshotpolicies", "podsnapshotstorageconfigs"},
	}}
}

// poolHarness is a v0.4 operator: the v0.3 harness with its own pod in the cluster, its pod's name, the
// launchers, and a cluster that serves CapacityBuffers and ModelCaches.
type poolHarness struct {
	*harness
	rec       *fakeRecorder
	loads     *fakeLoads
	launchers *fakeLaunchers
	disco     *fakeDiscovery
}

func newPoolHarness(t *testing.T) *poolHarness {
	t.Helper()
	h, rec, loads := newStartHarness(t)
	p := &poolHarness{harness: h, rec: rec, loads: loads, launchers: &fakeLaunchers{}, disco: allServed()}
	if err := h.cluster.Add(kube.Pods, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": operatorPod, "namespace": ns,
			"labels": map[string]any{"app.kubernetes.io/name": "podserve-operator"}},
		"status": map[string]any{"phase": "Running", "podIP": "10.0.200.7"},
	}}); err != nil {
		t.Fatal(err)
	}
	h.r.PodName, h.r.Launchers, h.r.Kube.Discovery = operatorPod, p.launchers, p.disco
	h.cluster.ClearActions()
	return p
}

// label says whether the operator's pod carries the model's pool label now.
func (h *harness) label(model string) bool {
	h.t.Helper()
	pod, err := h.cluster.Get(kube.Pods, ns, operatorPod)
	if err != nil {
		h.t.Fatal(err)
	}
	return pod.GetLabels()[platform.PoolLabel(model)] == platform.PoolLabelValue
}

// setLabel puts the model's pool label on the operator's pod, or takes it off, as another process left it.
func (h *harness) setLabel(model string, on bool) {
	h.t.Helper()
	pod, err := h.cluster.Get(kube.Pods, ns, operatorPod)
	if err != nil {
		h.t.Fatal(err)
	}
	labels := pod.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	if on {
		labels[platform.PoolLabel(model)] = platform.PoolLabelValue
	} else {
		delete(labels, platform.PoolLabel(model))
	}
	pod.SetLabels(labels)
	if err := h.cluster.Tracker().Update(kube.Pods, pod, ns); err != nil {
		h.t.Fatal(err)
	}
}

// labelPatches are the pool-label patches since the last ClearActions, in order: "on NAME" or "off NAME". Each
// must be a JSON merge patch of one pool label on the operator's own pod (the route review's R12): any other
// patch of a pod fails the test.
func (h *harness) labelPatches() []string {
	h.t.Helper()
	var out []string
	for _, a := range h.cluster.Actions() {
		if a.GetResource().Resource != "pods" || a.GetVerb() != "patch" {
			continue
		}
		p := a.(k8stesting.PatchAction)
		if p.GetName() != operatorPod || p.GetPatchType() != types.MergePatchType {
			h.t.Errorf("a %s patch of pod %s: only the operator's own pod is patched, with a merge patch", p.GetPatchType(), p.GetName())
			continue
		}
		var body struct {
			Metadata struct {
				Labels map[string]*string `json:"labels"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(p.GetPatch(), &body); err != nil || len(body.Metadata.Labels) != 1 || strings.Count(string(p.GetPatch()), ":") != 3 {
			h.t.Errorf("the patch %s: want {\"metadata\":{\"labels\":{KEY:VALUE}}}, one key", p.GetPatch())
			continue
		}
		for k, v := range body.Metadata.Labels {
			name, ok := strings.CutPrefix(k, platform.PoolLabelPrefix)
			switch {
			case !ok:
				h.t.Errorf("the patch %s: a key that isn't a pool label", p.GetPatch())
			case v == nil:
				out = append(out, "off "+name)
			case *v == platform.PoolLabelValue:
				out = append(out, "on "+name)
			default:
				h.t.Errorf("the patch %s: the value is %q", p.GetPatch(), *v)
			}
		}
	}
	return out
}

// actionIndex is the index of the first action with this verb on this resource ("modelservices/status" for a
// subresource), -1 for none.
func (h *harness) actionIndex(verb, resource string) int {
	for i, a := range h.cluster.Actions() {
		res := a.GetResource().Resource
		if sub := a.GetSubresource(); sub != "" {
			res += "/" + sub
		}
		if res == resource && a.GetVerb() == verb {
			return i
		}
	}
	return -1
}

// buffer is the model's warm-node buffer's spec.replicas, and whether it is there.
func (h *harness) buffer(model string) (int64, bool) {
	h.t.Helper()
	b, err := h.cluster.Get(kube.CapacityBuffers, ns, platform.BufferName(model))
	if apierrors.IsNotFound(err) {
		return 0, false
	}
	if err != nil {
		h.t.Fatal(err)
	}
	n, _, _ := unstructured.NestedInt64(b.Object, "spec", "replicas")
	return n, true
}

// modelCache is Qwen3-8B's ModelCache at sha8, nil when there is none.
func (h *harness) modelCache() *v1alpha1.ModelCache {
	h.t.Helper()
	mc, err := h.r.Kube.GetModelCache(context.Background(), platform.ModelCacheName("Qwen/Qwen3-8B", sha8))
	if err != nil {
		h.t.Fatal(err)
	}
	return mc
}

// podNames are the model's pods, in kube.Serving's order.
func (h *harness) podNames() []string {
	h.t.Helper()
	s, err := h.r.Kube.Serving(context.Background(), qwen)
	if err != nil {
		h.t.Fatal(err)
	}
	var out []string
	for _, p := range s.Pods {
		out = append(out, p.GetName())
	}
	return out
}

// v03Pods takes the pool label off the model's pods, as v0.3 rendered them: no launcher and no pool.
func (h *harness) v03Pods() {
	h.t.Helper()
	s, err := h.r.Kube.Serving(context.Background(), qwen)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, p := range s.Pods {
		labels := p.GetLabels()
		delete(labels, platform.PoolLabel(qwen))
		p.SetLabels(labels)
		if err := h.cluster.Tracker().Update(kube.Pods, &p, ns); err != nil {
			h.t.Fatal(err)
		}
	}
	h.cluster.ClearActions()
}

func warmNode(min, max int32, idleAfter string) func(*v1alpha1.ModelService) {
	return func(ms *v1alpha1.ModelService) {
		autoscaling(min, max, idleAfter)(ms)
		ms.Spec.Autoscaling.WarmNode = true
	}
}

// deletes is the pass's deletes of a resource, as verbs lists them: step 7 applies the children on every
// pass that reaches it, so a pass that keeps them is one that deletes none.
func (h *harness) deletes(resource string) []string {
	var out []string
	for _, v := range h.verbs(resource, false) {
		if strings.HasPrefix(v, "delete") {
			out = append(out, v)
		}
	}
	return out
}
