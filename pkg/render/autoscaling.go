package render

// autoscaling.go renders what a model that scales with its traffic needs beyond v0.2's objects
// (docs/design/platform.md "Autoscaling"; P05 D3, D6, D15): the AutoscalingMetric and the HPA, and the
// model's HTTPRoute on its own, which a sleep deletes and a wake applies. Pinned by
// testdata/render/autoscaling/*.golden.yaml.

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/platform"
)

// The autoscaling objects' apiVersions. Their CRDs live on the cluster (T9's install and GKE's
// adapter), not as Go types in this module, so every object is built unstructured.
const (
	metricAPIVersion = "autoscaling.gke.io/v1beta1" // the AutoscalingMetric
	hpaAPIVersion    = "autoscaling/v2"             // the HorizontalPodAutoscaler
)

// Autoscaling renders the objects that scale one model out, each named after the model, owned by owner
// and labelled with the managed-by and model labels, in this order: the AutoscalingMetric, which has
// GKE's adapter read vllm:num_requests_waiting from the model's pods — and vllm:kv_cache_usage_perc
// too, for a model with a KV cache (T1) — and the HorizontalPodAutoscaler on the gauges it published,
// from v1alpha1.Floor to v1alpha1.Ceiling. The first asks for a pod; the second keeps one that is
// still needed. It returns none, and no error, for a model that doesn't scale out (v1alpha1.ScalesOut).
func Autoscaling(in Input, owner Owner) ([]*unstructured.Unstructured, error) {
	if in.Service == nil {
		return nil, fmt.Errorf("render: nil ModelService")
	}
	ms := in.Service
	if !v1alpha1.ScalesOut(ms) {
		return nil, nil
	}
	refs, err := ownerRefs(owner)
	if err != nil {
		return nil, fmt.Errorf("render: %s: %w", ms.Name, err)
	}
	return []*unstructured.Unstructured{
		metric(ms.Name, in.Profile.NoKVCache, refs),
		hpa(ms, in.Profile.NoKVCache, refs),
	}, nil
}

// AutoscalingRefs names the two objects Autoscaling renders for the model called name, the HPA first, so
// that a delete never leaves an HPA without its metric. References only, as ModelGatewayRefs' are.
func AutoscalingRefs(name string) []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		gatewayRef(hpaAPIVersion, "HorizontalPodAutoscaler", name),
		gatewayRef(metricAPIVersion, "AutoscalingMetric", name),
	}
}

// ModelRoute renders the model's HTTPRoute alone: the same object ModelGateway gives last.
func ModelRoute(in Input, owner Owner) (*unstructured.Unstructured, error) {
	name, served, refs, err := servedModel(in, owner)
	if err != nil {
		return nil, err
	}
	lora, err := loraOf(in)
	if err != nil {
		return nil, err
	}
	return gatewayRoute(name, served, lora != nil, refs), nil
}

// ModelRouteRef names the model's HTTPRoute, as ModelGatewayRefs' first reference does.
func ModelRouteRef(name string) *unstructured.Unstructured {
	return gatewayRef(gatewayAPIVersion, "HTTPRoute", name)
}

// metric is the AutoscalingMetric: GKE's adapter scrapes the model's pods (selected by the model
// label) on the serving port's /metrics and publishes the gauges under autoscaling.gke.io|NAME|<name>:
// the queue that asks for a pod, and for a model with a KV cache the usage that keeps one (T1). An
// encoder has no cache to fill (v0.5, NoKVCache), so its usage gauge would say nothing about a pod
// that is still needed and stays out.
func metric(name string, noKVCache bool, refs []any) *unstructured.Unstructured {
	gauges := []any{gauge("requests-waiting", "vllm:num_requests_waiting")}
	if !noKVCache {
		gauges = append(gauges, gauge("kv-cache-usage", "vllm:kv_cache_usage_perc"))
	}
	return newObject(metricAPIVersion, "AutoscalingMetric", metadata(name, modelLabels(name), refs), map[string]any{
		"spec": map[string]any{
			"metrics": []any{map[string]any{
				"pod": map[string]any{
					"containers": []any{map[string]any{
						"endpoint": map[string]any{"path": "/metrics", "port": int64(platform.ServingPort)},
						"metrics":  gauges,
					}},
					"selector": map[string]any{
						"matchLabels": map[string]any{platform.ModelLabel: name},
					},
				},
			}},
		},
	})
}

// gauge is one metric the adapter reads from vLLM's page and republishes under podserve's name.
func gauge(name, prometheus string) map[string]any {
	return map[string]any{"gauge": map[string]any{"name": name, "prometheusMetricName": prometheus}}
}

// hpa is the HorizontalPodAutoscaler on the metric's gauges, from v1alpha1.Floor to v1alpha1.Ceiling:
// the queue's target asks for a pod above 2 waiting, and for a model with a KV cache the usage's keeps
// one above 90 %; the HPA takes the larger count. Scale up at once; scale down only on what the last
// five minutes needed.
func hpa(ms *v1alpha1.ModelService, noKVCache bool, refs []any) *unstructured.Unstructured {
	name := ms.Name
	metrics := []any{podsMetric("autoscaling.gke.io|"+name+"|requests-waiting", "2")}
	if !noKVCache {
		metrics = append(metrics, podsMetric("autoscaling.gke.io|"+name+"|kv-cache-usage", "900m"))
	}
	return newObject(hpaAPIVersion, "HorizontalPodAutoscaler", metadata(name, modelLabels(name), refs), map[string]any{
		"spec": map[string]any{
			"behavior": map[string]any{
				"scaleDown": map[string]any{"stabilizationWindowSeconds": int64(300)},
				"scaleUp":   map[string]any{"stabilizationWindowSeconds": int64(0)},
			},
			"maxReplicas": int64(v1alpha1.Ceiling(ms)),
			"metrics":     metrics,
			"minReplicas": int64(v1alpha1.Floor(ms)),
			"scaleTargetRef": map[string]any{
				"apiVersion": appsAPIVersion,
				"kind":       "Deployment",
				"name":       name,
			},
		},
	})
}

// podsMetric is one Pods metric with an AverageValue target: the value is a quantity string, "2"
// pods waiting or 900m of KV cache.
func podsMetric(name, value string) map[string]any {
	return map[string]any{
		"pods": map[string]any{
			"metric": map[string]any{"name": name},
			"target": map[string]any{"averageValue": value, "type": "AverageValue"},
		},
		"type": "Pods",
	}
}
