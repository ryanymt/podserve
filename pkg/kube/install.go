package kube

// install.go sets the platform up (podserve init) and reads its settings back.

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	"sigs.k8s.io/yaml"

	"github.com/ryanymt/podserve/pkg/platform"
)

// Install server-side applies, in order: the CRDs (crdYAML, one or more YAML documents separated by
// "---" lines, in order: crd.All() gives ModelService's and, from v0.4, ModelCache's), the podserve
// namespace, the podserve-fetch and podserve-model service accounts, the podserve-platform ConfigMap
// with data, and then objs in order (v0.2: the operator's, the pickers', the router's and the Gateway's
// install objects, rendered by pkg/render; docs/design/platform.md). Each of objs must be a kind
// ResourceFor knows, in the podserve namespace.
func (c *Client) Install(ctx context.Context, crdYAML []byte, data map[string]string, objs ...*unstructured.Unstructured) error {
	r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(crdYAML)))
	for {
		doc, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if len(bytes.TrimSpace(doc)) == 0 || string(bytes.TrimSpace(doc)) == "---" {
			continue
		}
		crd := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(doc, &crd.Object); err != nil {
			return err
		}
		if len(crd.Object) == 0 {
			continue
		}
		if _, err := c.apply(ctx, CRDs, "", crd); err != nil {
			return err
		}
	}
	if _, err := c.apply(ctx, Namespaces, "", coreObject("v1", "Namespace", platform.Namespace, "")); err != nil {
		return err
	}
	for _, sa := range []string{platform.FetchSA, platform.ModelSA} {
		if _, err := c.apply(ctx, ServiceAccts, platform.Namespace, coreObject("v1", "ServiceAccount", sa, platform.Namespace)); err != nil {
			return err
		}
	}
	cm := coreObject("v1", "ConfigMap", platform.ConfigMapName, platform.Namespace)
	if len(data) > 0 {
		cm.Object["data"] = data
	}
	if _, err := c.apply(ctx, ConfigMaps, platform.Namespace, cm); err != nil {
		return err
	}
	for _, u := range objs {
		gvr, ok := ResourceFor(u.GetKind())
		if !ok {
			return fmt.Errorf("kube: podserve does not install kind %q", u.GetKind())
		}
		ns := platform.Namespace
		if clusterScoped(u.GetKind()) {
			ns = ""
		}
		if _, err := c.apply(ctx, gvr, ns, u); err != nil {
			return err
		}
	}
	return nil
}

// clusterScoped says whether Install applies an object of this kind without a namespace: init's
// PodSnapshotStorageConfig (v0.4, P06 K35). Every other kind it installs lives in the podserve
// namespace.
func clusterScoped(kind string) bool {
	return kind == platform.PodSnapshotStorageConfigKind
}

// coreObject is a core/v1 object with podserve's managed-by label, in ns ("" for a cluster-scoped
// object).
func coreObject(apiVersion, kind, name, ns string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata": map[string]any{
			"name":   name,
			"labels": map[string]any{platform.ManagedByLabel: platform.ManagedByValue},
		},
	}}
	if ns != "" {
		u.SetNamespace(ns)
	}
	return u
}

// OperatorReady reports whether the operator's Deployment (podserve/podserve-operator) runs a
// Ready pod of its current template: status.observedGeneration >= metadata.generation, and
// status.updatedReplicas and status.readyReplicas both >= 1. A missing Deployment is not ready
// (false, nil); any other read error is returned.
func (c *Client) OperatorReady(ctx context.Context) (bool, error) {
	dep, err := c.deployments().Get(ctx, platform.OperatorName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	generation, _, _ := unstructured.NestedInt64(dep.Object, "metadata", "generation")
	observed, _, _ := unstructured.NestedInt64(dep.Object, "status", "observedGeneration")
	updated, _, _ := unstructured.NestedInt64(dep.Object, "status", "updatedReplicas")
	ready, _, _ := unstructured.NestedInt64(dep.Object, "status", "readyReplicas")
	return observed >= generation && updated >= 1 && ready >= 1, nil
}

// PlatformData returns the podserve/podserve-platform ConfigMap's data, or
// ErrPlatformNotInitialised.
func (c *Client) PlatformData(ctx context.Context) (map[string]string, error) {
	cm, err := c.configMaps().Get(ctx, platform.ConfigMapName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, ErrPlatformNotInitialised
		}
		return nil, err
	}
	data, _, err := unstructured.NestedStringMap(cm.Object, "data")
	if err != nil {
		return nil, err
	}
	if data == nil {
		data = map[string]string{}
	}
	return data, nil
}
