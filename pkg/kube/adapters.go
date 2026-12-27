package kube

// adapters.go is the Adapter record's reads and writes (v0.6, P08 T9; pkg/kube/types.go), each the
// twin of its ModelService method in kube.go: server-side apply with podserve's field manager, the
// read back, status through /status. BaseAdapters reads every LoRA base's two ConfigMaps in one list
// (docs/design/platform.md, "The two ConfigMaps").

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/platform"
)

// GetAdapter returns one Adapter, or ErrNotFound: also for a cluster whose init predates v0.6, which
// doesn't serve the resource at all.
func (c *Client) GetAdapter(ctx context.Context, name string) (*v1alpha1.Adapter, error) {
	u, err := c.adapters().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%s/%s: %w", platform.Namespace, name, ErrNotFound)
		}
		return nil, err
	}
	return AsAdapter(u)
}

// ListAdapters returns every Adapter in the podserve namespace, sorted by name. A cluster whose init
// predates v0.6 serves none: an empty list, and no error.
func (c *Client) ListAdapters(ctx context.Context) ([]v1alpha1.Adapter, error) {
	list, err := c.adapters().List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return []v1alpha1.Adapter{}, nil
		}
		return nil, err
	}
	out := make([]v1alpha1.Adapter, 0, len(list.Items))
	for i := range list.Items {
		a, err := AsAdapter(&list.Items[i])
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ApplyAdapter server-side applies an Adapter's metadata and spec, never its status, and returns the
// object read back. The status is the operator's, through /status.
func (c *Client) ApplyAdapter(ctx context.Context, a *v1alpha1.Adapter) (*v1alpha1.Adapter, error) {
	u, err := toUnstructured(a)
	if err != nil {
		return nil, err
	}
	u.SetAPIVersion(v1alpha1.GroupVersion.String())
	u.SetKind(v1alpha1.AdapterKind)
	if _, err := c.apply(ctx, Adapters, platform.Namespace, u); err != nil {
		return nil, err
	}
	got, err := c.adapters().Get(ctx, u.GetName(), metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return AsAdapter(got)
}

// UpdateAdapterStatus writes an Adapter's status through the /status subresource. A missing Adapter —
// or a missing resource, on a cluster whose init predates v0.6 — is ErrNotFound.
func (c *Client) UpdateAdapterStatus(ctx context.Context, name string, status v1alpha1.AdapterStatus) error {
	u, err := c.adapters().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("%s/%s: %w", platform.Namespace, name, ErrNotFound)
		}
		return err
	}
	st, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&status)
	if err != nil {
		return err
	}
	u.Object["status"] = st
	_, err = c.adapters().UpdateStatus(ctx, u, metav1.UpdateOptions{})
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("%s/%s: %w", platform.Namespace, name, ErrNotFound)
	}
	return err
}

// DeleteAdapter deletes one Adapter; it waits for nothing. A missing one is ErrNotFound.
func (c *Client) DeleteAdapter(ctx context.Context, name string) error {
	err := c.adapters().Delete(ctx, name, deleteBackground())
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("%s/%s: %w", platform.Namespace, name, ErrNotFound)
	}
	return err
}

// AsAdapter converts an object of the kind Adapter, such as the informer's.
func AsAdapter(u *unstructured.Unstructured) (*v1alpha1.Adapter, error) {
	a := &v1alpha1.Adapter{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, a); err != nil {
		return nil, err
	}
	return a, nil
}

// adapters is the podserve namespace's Adapters.
func (c *Client) adapters() dynamic.ResourceInterface {
	return c.Dynamic.Resource(Adapters).Namespace(platform.Namespace)
}

// BaseAdapters reads every LoRA base's two ConfigMaps in one list, by the model's label, and returns
// what they say by the base's name (docs/design/platform.md, "The two ConfigMaps"). A ConfigMap whose
// data can't be read is there and empty; any other ConfigMap with the label is passed over.
func (c *Client) BaseAdapters(ctx context.Context) (map[string]BaseAdapters, error) {
	// One list, as the contract asks: the fake ignores the selector, so which ConfigMap is whose base's
	// is decided here, from the label and the name.
	list, err := c.configMaps().List(ctx, metav1.ListOptions{LabelSelector: platform.ModelLabel})
	if err != nil {
		return nil, err
	}
	out := map[string]BaseAdapters{}
	for i := range list.Items {
		cm := &list.Items[i]
		base := cm.GetLabels()[platform.ModelLabel]
		if base == "" {
			continue // not podserve's: a base's ConfigMaps carry its label
		}
		b, seen := out[base]
		if !seen {
			b.Held = map[string]string{} // never nil, whatever of the two the base has
		}
		switch cm.GetName() {
		case platform.AdaptersConfigMap(base): // the held list, which the launcher mounts
			b.HasList = true
			if held, ok := heldAdapters(cm); ok {
				b.Held = held
			}
		case platform.AdapterRoutesConfigMap(base): // the routes, which the router reads
			b.HasRoutes = true
			data, _, _ := unstructured.NestedStringMap(cm.Object, "data")
			b.BaseModel = data[platform.RoutesBaseModelKey]
			b.Routed = routedAdapters(cm)
		default:
			continue // another ConfigMap with the label
		}
		out[base] = b
	}
	return out, nil
}

// heldAdapters is a base's held list from its NAME-adapters ConfigMap: the URI of each served name.
// Data that can't be read says nothing (ok false), which BaseAdapters records as empty.
func heldAdapters(cm *unstructured.Unstructured) (map[string]string, bool) {
	data, _, _ := unstructured.NestedStringMap(cm.Object, "data")
	var list struct {
		Adapters []struct {
			Name string `json:"name"`
			URI  string `json:"uri"`
		} `json:"adapters"`
	}
	if err := json.Unmarshal([]byte(data[platform.AdaptersKey]), &list); err != nil {
		return nil, false
	}
	held := make(map[string]string, len(list.Adapters))
	for _, a := range list.Adapters {
		held[a.Name] = a.URI
	}
	return held, true
}

// routedAdapters is a base's routes from its NAME-adapter-routes ConfigMap: its adapters' served
// names, a JSON list, sorted. Data that can't be read says nothing.
func routedAdapters(cm *unstructured.Unstructured) []string {
	data, _, _ := unstructured.NestedStringMap(cm.Object, "data")
	var routed []string
	if err := json.Unmarshal([]byte(data[platform.RoutesAdaptersKey]), &routed); err != nil {
		return nil
	}
	sort.Strings(routed)
	return routed
}
