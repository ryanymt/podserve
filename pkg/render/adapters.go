package render

// adapters.go renders a LoRA base's two ConfigMaps and the list the pods hold (v0.6, P08 D-121;
// docs/design/platform.md "The two ConfigMaps"). Pinned by testdata/render/lora/*.golden.yaml. No
// adapter is named anywhere else, so adding or removing one changes nothing but these.

import (
	"bytes"
	"encoding/json"
	"sort"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/platform"
)

// AdapterList is the list the pods hold as the launcher takes it, from the mounted ConfigMap and at
// /loras/sync: {"adapters":[{"name":...,"uri":...}]}, no spaces, sorted by name, never null. It
// doesn't change held.
func AdapterList(held []HeldAdapter) []byte {
	sorted := append([]HeldAdapter(nil), held...) // never sort the caller's slice
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	if sorted == nil {
		sorted = []HeldAdapter{} // {"adapters":[]}, never null
	}
	return compactJSON(struct {
		Adapters []HeldAdapter `json:"adapters"`
	}{sorted})
}

// AdapterConfigMaps renders a LoRA base's two ConfigMaps, owned by owner and labelled managed-by and with the
// model: platform.AdaptersConfigMap(name) with AdapterList(held), and platform.AdapterRoutesConfigMap(name) with the
// base's served name and routed, sorted, as a JSON list.
func AdapterConfigMaps(name, served string, held []HeldAdapter, routed []string, owner Owner) (list, routes *corev1.ConfigMap) {
	list = &corev1.ConfigMap{
		TypeMeta: configMapType(),
		ObjectMeta: metav1.ObjectMeta{
			Name:      platform.AdaptersConfigMap(name),
			Namespace: platform.Namespace,
			Labels: map[string]string{
				platform.ManagedByLabel: platform.ManagedByValue,
				platform.ModelLabel:     name,
			},
			OwnerReferences: []metav1.OwnerReference{owner},
		},
		Data: map[string]string{platform.AdaptersKey: string(AdapterList(held))},
	}
	routes = &corev1.ConfigMap{
		TypeMeta: configMapType(),
		ObjectMeta: metav1.ObjectMeta{
			Name:      platform.AdapterRoutesConfigMap(name),
			Namespace: platform.Namespace,
			Labels: map[string]string{
				platform.ManagedByLabel:     platform.ManagedByValue,
				platform.RouterManagedLabel: "true", // the router reads the ConfigMaps that carry it
				platform.ModelLabel:         name,
			},
			OwnerReferences: []metav1.OwnerReference{owner},
		},
		Data: map[string]string{
			platform.RoutesBaseModelKey: served,
			platform.RoutesAdaptersKey:  string(adapterNames(routed)),
		},
	}
	return list, routes
}

// AdapterConfigMapRefs names the two, the routes first, so a base that loses spec.lora stops routing first.
func AdapterConfigMapRefs(name string) []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		gatewayRef(coreAPIVersion, "ConfigMap", platform.AdapterRoutesConfigMap(name)),
		gatewayRef(coreAPIVersion, "ConfigMap", platform.AdaptersConfigMap(name)),
	}
}

// adapterNames is routed's served names as the router takes them, in its ConfigMap: a JSON list,
// sorted, no spaces.
func adapterNames(routed []string) []byte {
	sorted := append([]string(nil), routed...) // never sort the caller's slice
	sort.Strings(sorted)
	if sorted == nil {
		sorted = []string{} // [], never null
	}
	return compactJSON(sorted)
}

// compactJSON is v as one line of JSON with no spaces (an Encoder's, not Marshal's) and no HTML
// escaping — a served name's & is the router's, not &amp; — without the newline Encode appends.
func compactJSON(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic("render: adapters: " + err.Error()) // lists of strings: cannot fail
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

// configMapType is a ConfigMap's TypeMeta, as Serving's typed objects carry theirs.
func configMapType() metav1.TypeMeta {
	return metav1.TypeMeta{APIVersion: corev1.SchemeGroupVersion.String(), Kind: "ConfigMap"}
}
