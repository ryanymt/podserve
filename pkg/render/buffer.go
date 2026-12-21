package render

// buffer.go renders the warm node's CapacityBuffer (docs/design/platform.md "The warm node"; v0.4,
// P06 D6): an active buffer that names the model's Deployment, so GKE keeps the node the model's
// pods used while the model sleeps. Its CRD lives on the cluster (GKE from 1.37.1-gke.3020000), not
// as a Go type in this module, so the object is built unstructured.

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/platform"
)

const appsGroup = "apps" // the scalableRef's API group: the model's Deployment

// WarmNodeBuffer renders the model's CapacityBuffer, named platform.BufferName(name), owned by owner
// and labelled with the managed-by and model labels: strategy platform.CapacityBufferActive, its
// scalableRef the model's Deployment, and replicas its count. The count is 0 (created, by the
// sleep's last step, while a pod still holds the node) or 1 (raised once the pods are gone); any
// other count is an error. The buffer's pods are fake, so nothing joins the model's pool. Numbers
// are int64, as unstructured objects require (DeepCopy panics on other numeric types).
func WarmNodeBuffer(name string, replicas int32, owner Owner) (*unstructured.Unstructured, error) {
	if replicas != 0 && replicas != 1 {
		return nil, fmt.Errorf("render: %s: a CapacityBuffer holds 0 or 1 replicas, not %d", platform.BufferName(name), replicas)
	}
	refs, err := ownerRefs(owner)
	if err != nil {
		return nil, fmt.Errorf("render: %s: %w", platform.BufferName(name), err)
	}
	return newObject(platform.CapacityBufferAPIVersion, platform.CapacityBufferKind, metadata(platform.BufferName(name), modelLabels(name), refs), map[string]any{
		"spec": map[string]any{
			"provisioningStrategy": platform.CapacityBufferActive,
			"replicas":             int64(replicas),
			"scalableRef": map[string]any{
				"apiGroup": appsGroup,
				"kind":     "Deployment",
				"name":     name,
			},
		},
	}), nil
}

// WarmNodeBufferRef names the model's CapacityBuffer, as ModelRouteRef names its HTTPRoute: only
// apiVersion, kind and metadata.name and metadata.namespace are set. It needs the model's name
// alone, so it also names the buffer of a model whose spec doesn't validate.
func WarmNodeBufferRef(name string) *unstructured.Unstructured {
	return gatewayRef(platform.CapacityBufferAPIVersion, platform.CapacityBufferKind, platform.BufferName(name))
}
