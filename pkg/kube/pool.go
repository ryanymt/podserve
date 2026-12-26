package kube

// pool.go is what v0.4's operator reads and writes for the label pool, the warm node and ModelCache
// (docs/design/operator.md "The label pool", "The warm node", "ModelCache"; P06 D6, D7, D16): one label on
// the operator's own pod, whether the cluster serves a kind, the newest template's Ready pods, and a
// revision's ModelCache.

import (
	"context"
	"encoding/json"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/platform"
)

// PodLabels reads one pod's labels in the namespace: the operator's own, by POD_NAME.
func (c *Client) PodLabels(ctx context.Context, pod string) (map[string]string, error) {
	got, err := c.Dynamic.Resource(Pods).Namespace(platform.Namespace).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("reading pod %s: %w", pod, err)
	}
	return got.GetLabels(), nil
}

// PatchPodLabel sets or removes one label on one pod with a JSON merge patch of that key alone (D16, the
// route review's R12): {"metadata":{"labels":{KEY:"true"}}} to set it, {KEY:null} to remove it. A label
// already as asked is no error, nor is removing one that isn't there.
func (c *Client) PatchPodLabel(ctx context.Context, pod, key string, on bool) error {
	var value any // nil: JSON null, which removes the key
	if on {
		value = platform.PoolLabelValue
	}
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": map[string]any{key: value}}})
	if err != nil {
		return err
	}
	if _, err := c.Dynamic.Resource(Pods).Namespace(platform.Namespace).Patch(ctx, pod, types.MergePatchType, body, metav1.PatchOptions{FieldManager: platform.FieldManager}); err != nil {
		return fmt.Errorf("labelling pod %s (%s): %w", pod, key, err)
	}
	return nil
}

// Serves says whether the cluster serves gvr's resource, from discovery (the route review's R4#3: the
// condition that matters, not a version number). A group version the cluster doesn't know is no error:
// it serves nothing there. With no Discovery, nothing is served.
func (c *Client) Serves(gvr schema.GroupVersionResource) (bool, error) {
	if c.Discovery == nil {
		return false, nil
	}
	list, err := c.Discovery.ServerResourcesForGroupVersion(gvr.GroupVersion().String())
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("discovery of %s: %w", gvr.GroupVersion(), err)
	}
	for _, r := range list.APIResources {
		if r.Name == gvr.Resource {
			return true, nil
		}
	}
	return false, nil
}

// NewestReadyPods are s's Ready pods of the newest pod template that aren't being deleted, the ones
// NewestReady counts (v0.5, P07 T9: the KV cache is read from their metrics). A Deployment whose
// template has no ReplicaSet yet has none.
func NewestReadyPods(s Serving) []unstructured.Unstructured {
	if newestTemplateDiffers(s) {
		return nil
	}
	live, _ := newestPods(s)
	var out []unstructured.Unstructured
	for _, p := range live {
		if conditionStatus(p.Object, "Ready") == "True" {
			out = append(out, *p)
		}
	}
	return out
}

// NewestReady counts s's Ready pods of the newest pod template that aren't being deleted (D16: the
// label pool's "no Ready pod of its newest template" is NewestReady 0). A Deployment whose template has
// no ReplicaSet yet has none.
func NewestReady(s Serving) int {
	return len(NewestReadyPods(s))
}

// GetModelCache reads one ModelCache by name; nil and no error when there is none.
func (c *Client) GetModelCache(ctx context.Context, name string) (*v1alpha1.ModelCache, error) {
	got, err := c.Dynamic.Resource(ModelCaches).Namespace(platform.Namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading ModelCache %s: %w", name, err)
	}
	return asModelCache(got)
}

// ListModelCaches reads every ModelCache in the namespace, in the API server's order.
func (c *Client) ListModelCaches(ctx context.Context) ([]v1alpha1.ModelCache, error) {
	list, err := c.Dynamic.Resource(ModelCaches).Namespace(platform.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing ModelCaches: %w", err)
	}
	out := make([]v1alpha1.ModelCache, 0, len(list.Items))
	for i := range list.Items {
		mc, err := asModelCache(&list.Items[i])
		if err != nil {
			return nil, err
		}
		out = append(out, *mc)
	}
	return out, nil
}

// CreateModelCache creates mc (its spec; a status given here is dropped by the API server, which keeps
// it a subresource) and returns what the API server stored. One that is already there is the error
// apierrors.IsAlreadyExists says.
func (c *Client) CreateModelCache(ctx context.Context, mc *v1alpha1.ModelCache) (*v1alpha1.ModelCache, error) {
	u, err := modelCacheObject(mc)
	if err != nil {
		return nil, err
	}
	got, err := c.Dynamic.Resource(ModelCaches).Namespace(platform.Namespace).Create(ctx, u, metav1.CreateOptions{FieldManager: platform.FieldManager})
	if err != nil {
		return nil, fmt.Errorf("creating ModelCache %s: %w", mc.Name, err)
	}
	return asModelCache(got)
}

// UpdateModelCacheStatus writes mc's status through the status subresource, against mc's
// resourceVersion: a conflict is the error apierrors.IsConflict says, and the caller reads again.
func (c *Client) UpdateModelCacheStatus(ctx context.Context, mc *v1alpha1.ModelCache) (*v1alpha1.ModelCache, error) {
	u, err := modelCacheObject(mc)
	if err != nil {
		return nil, err
	}
	got, err := c.Dynamic.Resource(ModelCaches).Namespace(platform.Namespace).UpdateStatus(ctx, u, metav1.UpdateOptions{FieldManager: platform.FieldManager})
	if err != nil {
		return nil, fmt.Errorf("writing ModelCache %s's status: %w", mc.Name, err)
	}
	return asModelCache(got)
}

func modelCacheObject(mc *v1alpha1.ModelCache) (*unstructured.Unstructured, error) {
	cp := mc.DeepCopy()
	cp.APIVersion, cp.Kind = v1alpha1.GroupVersion.String(), v1alpha1.ModelCacheKind
	if cp.Namespace == "" {
		cp.Namespace = platform.Namespace
	}
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(cp)
	if err != nil {
		return nil, fmt.Errorf("ModelCache %s: %w", mc.Name, err)
	}
	return &unstructured.Unstructured{Object: obj}, nil
}

func asModelCache(u *unstructured.Unstructured) (*v1alpha1.ModelCache, error) {
	var mc v1alpha1.ModelCache
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &mc); err != nil {
		return nil, fmt.Errorf("ModelCache %s: %w", u.GetName(), err)
	}
	return &mc, nil
}

// RunningPods are s's pods that run and can be reached: phase Running, a status.podIP, and not being
// deleted, Ready or not, in s's order. A pod the sleep has drained isn't Ready (its launcher fails the
// readiness probe), yet its requests and its launcher are still there to ask (D16).
func RunningPods(s Serving) []unstructured.Unstructured {
	var out []unstructured.Unstructured
	for _, p := range s.Pods {
		phase, _, _ := unstructured.NestedString(p.Object, "status", "phase")
		ip, _, _ := unstructured.NestedString(p.Object, "status", "podIP")
		if p.GetDeletionTimestamp() == nil && phase == "Running" && ip != "" {
			out = append(out, p)
		}
	}
	return out
}

// InPool says whether pod carries model's pool label (platform.PoolLabel): a v0.4 pod, with a launcher.
// A v0.3 pod has neither.
func InPool(pod unstructured.Unstructured, model string) bool {
	return pod.GetLabels()[platform.PoolLabel(model)] == platform.PoolLabelValue
}

// PodReady says whether pod's Ready condition is True.
func PodReady(pod unstructured.Unstructured) bool {
	return conditionStatus(pod.Object, "Ready") == "True"
}

// PodStarted says whether every container of pod has started (status.containerStatuses[].started, which
// the kubelet sets once the startup probe passed). A pod with no container status hasn't.
func PodStarted(pod unstructured.Unstructured) bool {
	statuses, _, _ := unstructured.NestedSlice(pod.Object, "status", "containerStatuses")
	if len(statuses) == 0 {
		return false
	}
	for _, s := range statuses {
		cs, ok := s.(map[string]any)
		if !ok {
			return false
		}
		if started, _ := cs["started"].(bool); !started {
			return false
		}
	}
	return true
}

// ModelPods lists the model's pods by its model label (platform.ModelLabel), Ready or not, in the API
// server's order, leaving out those that have finished (phase Succeeded or Failed: evicted, or stopped by
// a node's shutdown, and kept until they are garbage-collected), which hold no node: the warm node's idle
// pass, which needs to know only whether any is left (D6; the T3 review).
func (c *Client) ModelPods(ctx context.Context, name string) ([]unstructured.Unstructured, error) {
	list, err := c.pods().List(ctx, metav1.ListOptions{LabelSelector: platform.ModelLabel + "=" + name})
	if err != nil {
		return nil, fmt.Errorf("listing the pods of %s: %w", name, err)
	}
	out := make([]unstructured.Unstructured, 0, len(list.Items))
	for _, p := range list.Items {
		switch phase, _, _ := unstructured.NestedString(p.Object, "status", "phase"); phase {
		case "Succeeded", "Failed":
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

// CapacityBuffer reads the model's warm-node buffer (platform.BufferName); nil and no error when there
// is none.
func (c *Client) CapacityBuffer(ctx context.Context, model string) (*unstructured.Unstructured, error) {
	got, err := c.Dynamic.Resource(CapacityBuffers).Namespace(platform.Namespace).Get(ctx, platform.BufferName(model), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading CapacityBuffer %s: %w", platform.BufferName(model), err)
	}
	return got, nil
}
