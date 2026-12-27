package render

import (
	"fmt"
	"strconv"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/ryanymt/podserve/pkg/platform"
)

// The gateway objects' apiVersions and API groups (v0.2, D11, D19). Their CRDs live on the cluster
// (T9), not as Go types in this module, so every object is built unstructured.
const (
	coreAPIVersion    = "v1"
	appsAPIVersion    = "apps/v1"
	rbacAPIVersion    = "rbac.authorization.k8s.io/v1"
	poolAPIVersion    = "inference.networking.k8s.io/v1" // the InferencePool
	gatewayAPIVersion = "gateway.networking.k8s.io/v1"   // the Gateway and HTTPRoute
	policyAPIVersion  = "networking.gke.io/v1"           // GKE's HealthCheckPolicy, GCPBackendPolicy, GCPRoutingExtension

	coreGroup    = ""                            // core Kubernetes (Services, pods, configmaps)
	poolGroup    = "inference.networking.k8s.io" // the InferencePool, again as an API group
	gatewayGroup = "gateway.networking.k8s.io"   // the Gateway and HTTPRoute, again as an API group
	llmdGroup    = "llm-d.ai"                    // the EPP's InferenceObjective and InferenceModelRewrite
)

// The install-wide Deployments' component values (platform names their objects, not these), and the
// picker pod's shutdown, as T9 ran it.
const (
	operatorComponent  = "operator"
	routerComponent    = "router"
	pickerGraceSeconds = 130 // an ext_proc stream gets time to drain before the picker dies
)

// ModelGateway renders one model's gateway children, each owned by owner and labelled with the
// managed-by and model labels, in this order: the InferencePool, the endpoint picker's Deployment
// and Service (platform.EPPObjectName; its pods carry EndpointPickerLabel, never the model label),
// the pool's HealthCheckPolicy and GCPBackendPolicy, and the HTTPRoute matching the served model
// name (docs/design/platform.md "The gateway"; the manifests are T9's, with podserve's names). For
// a LoRA base (v0.6) the picker takes the ConfigMap with the lora-affinity scorer, and the route a
// second match on the base's header.
func ModelGateway(in Input, owner Owner) ([]*unstructured.Unstructured, error) {
	name, served, refs, err := servedModel(in, owner)
	if err != nil {
		return nil, err
	}
	lora, err := loraOf(in)
	if err != nil {
		return nil, err
	}
	drain, _ := drainSeconds(in.Service)
	return []*unstructured.Unstructured{
		gatewayPool(name, refs),
		gatewayPickerDeployment(name, lora != nil, refs),
		gatewayPickerService(name, refs),
		gatewayPoolHealth(name, refs),
		gatewayPoolBackendPolicy(name, drain, refs),
		gatewayRoute(name, served, lora != nil, refs),
	}, nil
}

// servedModel reads what every model child needs and checks what they all assume: a Service, a
// served name to route on (the spec is not defaulted on the client), and the owner reference to
// build. ModelGateway and ModelRoute share it, so they reject the same Service alike.
func servedModel(in Input, owner Owner) (name, served string, refs []any, err error) {
	if in.Service == nil {
		return "", "", nil, fmt.Errorf("render: nil ModelService")
	}
	name = in.Service.Name
	served = in.Service.Spec.ServedModelName
	if served == "" {
		return "", "", nil, fmt.Errorf("render: %s: spec.servedModelName is empty (the spec is not defaulted)", name)
	}
	refs, err = ownerRefs(owner)
	if err != nil {
		return "", "", nil, fmt.Errorf("render: %s: %w", name, err)
	}
	return name, served, refs, nil
}

// ModelGatewayRefs names the six objects ModelGateway renders for the model called name, in the order
// the operator's stop deletes them (docs/design/operator.md, step 3; P04 D2): the HTTPRoute, so the
// load balancer stops sending to the pool; the HealthCheckPolicy and the GCPBackendPolicy, which
// point at the pool; the InferencePool; then the endpoint picker's Deployment and Service. Each is a
// reference: only apiVersion, kind, metadata.name and metadata.namespace are set. It needs the
// model's name alone, so it also names the objects of a model whose spec doesn't validate.
func ModelGatewayRefs(name string) []*unstructured.Unstructured {
	epp := platform.EPPObjectName(name)
	return []*unstructured.Unstructured{
		gatewayRef(gatewayAPIVersion, "HTTPRoute", name),
		gatewayRef(policyAPIVersion, "HealthCheckPolicy", name),
		gatewayRef(policyAPIVersion, "GCPBackendPolicy", name),
		gatewayRef(poolAPIVersion, "InferencePool", name),
		gatewayRef(appsAPIVersion, "Deployment", epp),
		gatewayRef(coreAPIVersion, "Service", epp),
	}
}

// Install renders the install-wide objects `podserve init` applies after the platform ConfigMap
// (docs/design/platform.md "The operator's install"), in apply order: the operator (ServiceAccount,
// Role, RoleBinding, Deployment, the Services to its gateway proxy, D12, and responder, D19, and
// its PodMonitoring, D10),
// the endpoint pickers' shared ConfigMap, ServiceAccount, Role and RoleBinding, the body-based
// router (ConfigMap, ServiceAccount, Role, RoleBinding, Deployment, Service, HealthCheckPolicy),
// and the Gateway with its GCPRoutingExtension and the catch-all HTTPRoute. Every object is in the
// podserve namespace and labelled managed-by podserve. rules is operator.Rules, passed in so render
// doesn't import the operator. zone is the platform's operatorZone (v0.4, P06 D16): the zone the
// operator's pod prefers, "" for none.
func Install(operatorImage string, rules []rbacv1.PolicyRule, zone string) ([]*unstructured.Unstructured, error) {
	if operatorImage == "" {
		return nil, fmt.Errorf("render: no operator image; re-run `podserve init`")
	}
	ruleList, err := ruleMaps(rules)
	if err != nil {
		return nil, fmt.Errorf("render: the operator's Role: %w", err)
	}
	objs := installOperator(operatorImage, ruleList, zone)
	objs = append(objs, installPickerConfig()...)
	objs = append(objs, installRouter()...)
	return append(objs, installGateway()...), nil
}

// installOperator is the operator's identity, its Role, and the one-replica Recreate Deployment
// with its two Services — the gateway proxy (D12) and the responder (D19) — and the PodMonitoring
// on the metrics port (D10), which no Service fronts. The pod serves the pool's port (v0.4, D16:
// the responder answers there for a model that sleeps), knows its own name (POD_NAME, to patch its
// labels), and isn't moved to save a node — every sleeping model's requests reach it. zone is the
// platform's operatorZone: a preferred node affinity, "" for none.
func installOperator(operatorImage string, rules []any, zone string) []*unstructured.Unstructured {
	podSpec := map[string]any{
		"containers": []any{map[string]any{
			"env":   []any{fieldEnv("POD_NAME", "metadata.name")},
			"image": operatorImage,
			"livenessProbe": map[string]any{
				"httpGet": map[string]any{"path": "/", "port": int64(platform.RespondPort)},
			},
			"name": "operator",
			"ports": []any{
				containerPort(platform.ServingPort, "serving"),
				containerPort(platform.ForwardPort, "forward"),
				containerPort(platform.RespondPort, "respond"),
				containerPort(platform.MetricsPort, "metrics"),
			},
			"readinessProbe": map[string]any{
				"httpGet": map[string]any{"path": "/", "port": int64(platform.RespondPort)},
			},
			"resources": map[string]any{
				"requests": map[string]any{"cpu": "250m", "memory": "256Mi"},
			},
		}},
		"serviceAccountName": platform.OperatorName,
	}
	if zone != "" {
		podSpec["affinity"] = zonePreference(zone)
	}
	return []*unstructured.Unstructured{
		serviceAccount(platform.OperatorName),
		role(platform.OperatorName, rules),
		roleBinding(platform.OperatorName),
		deployment(platform.OperatorName, operatorComponent,
			map[string]any{
				"replicas": int64(1),
				"strategy": map[string]any{"type": "Recreate"},
			},
			podSpec,
			noEvictAnnotations()),
		installService(platform.GatewayProxyName, operatorComponent,
			[]any{servicePort("forward", platform.ForwardPort)}),
		installService(platform.ResponderName, operatorComponent,
			[]any{servicePort("respond", platform.RespondPort)}),
		operatorPodMonitoring(),
	}
}

// operatorPodMonitoring has Cloud Monitoring scrape the operator's own page (D10): port metrics,
// every 15 s. No Service carries the port, so no client of the gateway can reach it.
func operatorPodMonitoring() *unstructured.Unstructured {
	return newObject("monitoring.googleapis.com/v1", "PodMonitoring", metadata(platform.OperatorName, managedLabels(), nil), map[string]any{
		"spec": map[string]any{
			"selector": map[string]any{"matchLabels": componentLabels(operatorComponent)},
			"endpoints": []any{map[string]any{
				"port":     "metrics",
				"path":     "/metrics",
				"interval": "15s",
			}},
		},
	})
}

// installPickerConfig is what every model's picker pod shares: the plugins ConfigMap and the
// ServiceAccount, Role and RoleBinding it runs as (D11).
func installPickerConfig() []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		configMap(platform.EPPName, platform.EPPConfigKey, platform.EPPConfigYAML),
		// A LoRA base's picker mounts this one instead (v0.6, D-121): the same config with the
		// lora-affinity scorer. The other models' pickers keep the shared one.
		configMap(platform.EPPLoRAConfigName, platform.EPPConfigKey, platform.EPPLoRAConfigYAML),
		serviceAccount(platform.EPPName),
		role(platform.EPPName, []any{
			map[string]any{
				"apiGroups": []any{coreGroup},
				"resources": []any{"pods"},
				"verbs":     []any{"get", "list", "watch"},
			},
			map[string]any{
				"apiGroups": []any{poolGroup},
				"resources": []any{"inferencepools"},
				"verbs":     []any{"get", "list", "watch"},
			},
			map[string]any{
				"apiGroups": []any{llmdGroup},
				"resources": []any{"inferenceobjectives", "inferencemodelrewrites"},
				"verbs":     []any{"get", "list", "watch"},
			},
		}),
		roleBinding(platform.EPPName),
	}
}

// installRouter is the body-based router: its config and identity, the Deployment (two replicas,
// rolling one at a time with minReadySeconds platform.RouterMinReady — T9's single pod, once
// replaced, failed every request for minutes), its Service, and its gRPC health check.
func installRouter() []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		configMap(platform.RouterName, platform.RouterConfigKey, platform.RouterConfigYAML),
		serviceAccount(platform.RouterName),
		role(platform.RouterName, []any{map[string]any{
			"apiGroups": []any{coreGroup},
			"resources": []any{"configmaps"},
			"verbs":     []any{"get", "list", "watch"},
		}}),
		roleBinding(platform.RouterName),
		deployment(platform.RouterName, routerComponent,
			map[string]any{
				"minReadySeconds": int64(platform.RouterMinReady),
				"replicas":        int64(platform.RouterReplicas),
				"strategy": map[string]any{
					"rollingUpdate": map[string]any{"maxSurge": int64(1), "maxUnavailable": int64(0)},
					"type":          "RollingUpdate",
				},
			},
			map[string]any{
				"containers": []any{map[string]any{
					"args": []any{
						"--config-file", "/config/" + platform.RouterConfigKey,
						"--v=2",
						"--tracing=false",
					},
					"env":   []any{fieldEnv("NAMESPACE", "metadata.namespace")},
					"image": platform.RouterImage,
					"name":  "router",
					"ports": []any{
						containerPort(platform.RouterPort, "ext-proc"),
						containerPort(platform.RouterHealthPort, "health"),
					},
					"resources": map[string]any{
						// 1Gi from v0.5 (512Mi before): 16 requests of 20 MB at once, as images make
						// them, took 627 MiB (P07 T1).
						"requests": map[string]any{"cpu": "250m", "memory": "1Gi"},
					},
					"volumeMounts": []any{configVolumeMount()},
				}},
				"serviceAccountName":        platform.RouterName,
				"topologySpreadConstraints": []any{routerSpread()},
				"volumes":                   []any{configVolume(platform.RouterName)},
			},
			nil),
		installService(platform.RouterName, routerComponent, []any{map[string]any{
			"appProtocol": "HTTP2",
			"name":        "ext-proc",
			"port":        int64(platform.RouterPort),
			"protocol":    "TCP",
			"targetPort":  int64(platform.RouterPort),
		}}),
		newObject(policyAPIVersion, "HealthCheckPolicy", metadata(platform.RouterName, managedLabels(), nil), map[string]any{
			"spec": map[string]any{
				"default": map[string]any{
					"config": map[string]any{
						"grpcHealthCheck": map[string]any{
							"port":              int64(platform.RouterHealthPort),
							"portSpecification": "USE_FIXED_PORT",
						},
						"type": "GRPC",
					},
					"logConfig": map[string]any{"enabled": true},
				},
				"targetRef": map[string]any{"group": coreGroup, "kind": "Service", "name": platform.RouterName},
			},
		}),
	}
}

// installGateway is the Gateway, the routing extension that attaches the router to it, and the
// catch-all route that hands everything no model route matched to the responder (D19).
func installGateway() []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		newObject(gatewayAPIVersion, "Gateway", metadata(platform.GatewayName, managedLabels(), nil), map[string]any{
			"spec": map[string]any{
				"gatewayClassName": platform.GatewayClass,
				"listeners": []any{map[string]any{
					"name":     "http",
					"port":     int64(platform.GatewayPort),
					"protocol": "HTTP",
				}},
			},
		}),
		newObject(policyAPIVersion, "GCPRoutingExtension", metadata(platform.RouterName, managedLabels(), nil), map[string]any{
			"spec": map[string]any{
				"extensionChains": []any{map[string]any{
					"extensions": []any{map[string]any{
						"authority": "myext.com", // the upstream chart's, as T9 ran it
						"backendRef": map[string]any{
							"group": coreGroup,
							"kind":  "Service",
							"name":  platform.RouterName,
							"port":  int64(platform.RouterPort),
						},
						"name":                "ext1",
						"requestBodySendMode": "FullDuplexStreamed",
						"supportedEvents":     []any{"RequestHeaders", "RequestBody", "RequestTrailers"},
						"timeout":             "1s",
					}},
					"name": "chain1",
				}},
				"targetRefs": []any{gatewayParentRef()},
			},
		}),
		newObject(gatewayAPIVersion, "HTTPRoute", metadata(platform.CatchAllRouteName, managedLabels(), nil), map[string]any{
			"spec": map[string]any{
				"parentRefs": []any{gatewayParentRef()},
				// The adapter endpoints first (v0.6, D-115), so they never reach a model; then
				// everything else, which is the responder's 404.
				"rules": []any{
					blockedPathsRule(),
					map[string]any{
						"backendRefs": []any{map[string]any{"name": platform.ResponderName, "port": int64(platform.RespondPort)}},
						"matches":     []any{pathPrefixMatch()},
					},
				},
			},
		}),
	}
}

// blockedPathsRule is the catch-all route's first rule: vLLM's own adapter endpoints
// (platform.BlockedPaths) and its reads (readPaths), whatever the method, to the responder, which
// answers 404, or its own list of models. A longer path beats every model route's
// PathPrefix / with its header, so one rule covers every model's pods, those of v0.7 and later too.
func blockedPathsRule() map[string]any {
	paths := append(append([]string(nil), platform.BlockedPaths...), readPaths...)
	matches := make([]any, 0, len(paths))
	for _, p := range paths {
		matches = append(matches, map[string]any{"path": map[string]any{"type": "PathPrefix", "value": p}})
	}
	return map[string]any{
		"backendRefs": []any{map[string]any{"name": platform.ResponderName, "port": int64(platform.RespondPort)}},
		"matches":     matches,
	}
}

// readPaths are what a pod says about itself: its metrics, and its own list of models. A request with no body keeps the
// client's routing headers, so a GET of one with a forged header would reach vLLM (v0.6, P08 T1). They aren't in
// platform.BlockedPaths, which the pod's guard refuses too: on port 8000 the PodMonitoring, the picker and the operator read them.
var readPaths = []string{"/metrics", "/v1/models"}

// gatewayPool is the model's InferencePool: its serving pods, selected by the pool label (v0.4, D16 —
// the operator's own pod joins the pool while the model sleeps, and it carries no model label), and
// the picker (its Service on the ext_proc port, FailOpen) that picks among them.
func gatewayPool(name string, refs []any) *unstructured.Unstructured {
	return newObject(poolAPIVersion, "InferencePool", metadata(name, modelLabels(name), refs), map[string]any{
		"spec": map[string]any{
			"appProtocol": "http",
			"endpointPickerRef": map[string]any{
				"failureMode": "FailOpen",
				"name":        platform.EPPObjectName(name),
				"port":        map[string]any{"number": int64(platform.EPPPort)},
			},
			"selector": map[string]any{
				"matchLabels": map[string]any{platform.PoolLabel(name): platform.PoolLabelValue},
			},
			"targetPorts": []any{map[string]any{"number": int64(platform.ServingPort)}},
		},
	})
}

// routerSpread keeps the router's two pods on two nodes, so that one node's pause, drain or loss can't
// take both: every request to every model goes through the router (P05 T19: both sat on one VM when
// Google moved it to another host). minDomains counts a missing second node as an empty one, so a
// cluster with a single node gets another instead of both pods; matchLabelKeys spreads each rollout's
// pods among themselves, not against the pods they replace.
func routerSpread() map[string]any {
	return map[string]any{
		"labelSelector":     map[string]any{"matchLabels": map[string]any{platform.ComponentLabel: routerComponent}},
		"matchLabelKeys":    []any{"pod-template-hash"},
		"maxSkew":           int64(1),
		"minDomains":        int64(platform.RouterReplicas),
		"topologyKey":       "kubernetes.io/hostname",
		"whenUnsatisfiable": "DoNotSchedule",
	}
}

// gatewayPickerDeployment is the model's endpoint picker: one replica, Recreate, with D11's labels
// and llm-d's container `epp`. The autoscaler doesn't move it to save a node (safe-to-evict): when the
// model's only picker changed zones, GKE set its backend up again and the load balancer cut the
// answers it was streaming (P05 T19). A LoRA base's picker (v0.6, D-121) mounts the ConfigMap with
// the lora-affinity scorer instead of the shared one.
func gatewayPickerDeployment(name string, lora bool, refs []any) *unstructured.Unstructured {
	return newObject(appsAPIVersion, "Deployment", metadata(platform.EPPObjectName(name), modelLabels(name), refs), map[string]any{
		"spec": map[string]any{
			"replicas": int64(1),
			"selector": map[string]any{
				"matchLabels": map[string]any{platform.EndpointPickerLabel: name},
			},
			"strategy": map[string]any{"type": "Recreate"},
			"template": map[string]any{
				"metadata": map[string]any{
					"annotations": noEvictAnnotations(),
					// D11: never the model label, or the pool would select the pickers.
					"labels": map[string]any{
						platform.ManagedByLabel:      platform.ManagedByValue,
						platform.EndpointPickerLabel: name,
					},
				},
				"spec": map[string]any{
					"containers": []any{map[string]any{
						"args": []any{
							"--pool-name", name,
							"--pool-namespace", platform.Namespace,
							"--pool-group", poolGroup,
							"--zap-encoder", "json",
							"--config-file", "/config/" + platform.EPPConfigKey,
							"--grpc-health-port", strconv.Itoa(platform.EPPHealthPort),
							"--v=2",
							"--tracing=false",
							"--metrics-endpoint-auth=false",
						},
						"env": []any{
							fieldEnv("NAMESPACE", "metadata.namespace"),
							fieldEnv("POD_NAME", "metadata.name"),
						},
						"image": platform.EPPImage,
						"livenessProbe": map[string]any{
							"grpc":                map[string]any{"port": int64(platform.EPPHealthPort), "service": "liveness"},
							"initialDelaySeconds": int64(5),
							"periodSeconds":       int64(10),
						},
						"name": "epp",
						"ports": []any{
							containerPort(platform.EPPPort, "grpc"),
							containerPort(platform.EPPHealthPort, "grpc-health"),
							containerPort(platform.EPPMetricsPort, "metrics"),
						},
						"readinessProbe": map[string]any{
							"grpc":          map[string]any{"port": int64(platform.EPPHealthPort), "service": "readiness"},
							"periodSeconds": int64(2),
						},
						"resources": map[string]any{
							"requests": map[string]any{"cpu": "500m", "memory": "1Gi"},
						},
						"volumeMounts": []any{configVolumeMount()},
					}},
					"serviceAccountName":            platform.EPPName,
					"terminationGracePeriodSeconds": int64(pickerGraceSeconds),
					"volumes":                       []any{configVolume(pickerConfig(lora))},
				},
			},
		},
	})
}

// gatewayPickerService is the picker's Service: the ext_proc and metrics ports to the pods D11
// selected; no appProtocol, as T9 ran it.
func gatewayPickerService(name string, refs []any) *unstructured.Unstructured {
	return newObject(coreAPIVersion, "Service", metadata(platform.EPPObjectName(name), modelLabels(name), refs), map[string]any{
		"spec": map[string]any{
			"ports": []any{
				map[string]any{"name": "grpc-ext-proc", "port": int64(platform.EPPPort), "protocol": "TCP"},
				map[string]any{"name": "http-metrics", "port": int64(platform.EPPMetricsPort), "protocol": "TCP"},
			},
			"selector": map[string]any{platform.EndpointPickerLabel: name},
			"type":     "ClusterIP",
		},
	})
}

// gatewayPoolHealth is the pool's HealthCheckPolicy: HTTP GET / on the launcher's port (v0.4, D16 —
// it answers while the pod starts and after it was asked to drain, so no request reaches vLLM too
// early or late), every 2 s with a 2 s timeout (T9).
func gatewayPoolHealth(name string, refs []any) *unstructured.Unstructured {
	return newObject(policyAPIVersion, "HealthCheckPolicy", metadata(name, modelLabels(name), refs), map[string]any{
		"spec": map[string]any{
			"default": map[string]any{
				"checkIntervalSec": int64(2),
				"config": map[string]any{
					"httpHealthCheck": map[string]any{
						"port":              int64(platform.LauncherPort),
						"portSpecification": "USE_FIXED_PORT",
						"requestPath":       "/",
					},
					"type": "HTTP",
				},
				"timeoutSec": int64(2),
			},
			"targetRef": map[string]any{"group": poolGroup, "kind": "InferencePool", "name": name},
		},
	})
}

// gatewayPoolBackendPolicy is the pool's GCPBackendPolicy: platform.BackendTimeoutSecs (T9's
// streams stopped at 31 s without it), logging on, and — for a model whose pods drain (D3) — a
// draining timeout as long as vLLM's, so the load balancer keeps a removed pod's connections while
// it finishes instead of closing them.
func gatewayPoolBackendPolicy(name string, drain int64, refs []any) *unstructured.Unstructured {
	def := map[string]any{
		"logging":    map[string]any{"enabled": true},
		"timeoutSec": int64(platform.BackendTimeoutSecs),
	}
	if drain > 0 {
		def["connectionDraining"] = map[string]any{"drainingTimeoutSec": drain}
	}
	return newObject(policyAPIVersion, "GCPBackendPolicy", metadata(name, modelLabels(name), refs), map[string]any{
		"spec": map[string]any{
			"default":   def,
			"targetRef": map[string]any{"group": poolGroup, "kind": "InferencePool", "name": name},
		},
	})
}

// gatewayRoute is the model's HTTPRoute: requests the router marked with the served model name go
// to the model's pool. A LoRA base gets a second match on the base's header (v0.6): its adapters'
// requests come through it, since an adapter has no gateway object of its own.
func gatewayRoute(name, served string, lora bool, refs []any) *unstructured.Unstructured {
	matches := []any{routeMatch(platform.ModelHeader, served)}
	if lora {
		matches = append(matches, routeMatch(platform.BaseModelHeader, served))
	}
	return newObject(gatewayAPIVersion, "HTTPRoute", metadata(name, modelLabels(name), refs), map[string]any{
		"spec": map[string]any{
			"parentRefs": []any{gatewayParentRef()},
			"rules": []any{map[string]any{
				"backendRefs": []any{map[string]any{"group": poolGroup, "kind": "InferencePool", "name": name}},
				"matches":     matches,
			}},
		},
	})
}

// routeMatch is one match of a model's route: the router's header naming the model, exactly equal to
// the served name, and every path. Never a method: gke-l7-rilb refuses such a route (GWCER104), and
// with it every change to the gateway (P08 T14).
func routeMatch(header, served string) map[string]any {
	return map[string]any{
		"headers": []any{map[string]any{"name": header, "type": "Exact", "value": served}},
		"path":    map[string]any{"type": "PathPrefix", "value": "/"},
	}
}

// pickerConfig is the ConfigMap a picker's volume mounts: the pickers' shared one, and for a LoRA
// base the one with the lora-affinity scorer (v0.6, D-121).
func pickerConfig(lora bool) string {
	if lora {
		return platform.EPPLoRAConfigName
	}
	return platform.EPPName
}

// The little builders below keep the objects above readable: everything is a map of JSON-shaped
// values (map[string]any, []any, string, int64, bool), so unstructured.DeepCopy can copy it.

// newObject is an unstructured object of apiVersion and kind, with metadata and the body (a spec,
// data, rules). An empty body adds nothing.
func newObject(apiVersion, kind string, meta map[string]any, body map[string]any) *unstructured.Unstructured {
	o := map[string]any{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata":   meta,
	}
	for k, v := range body {
		o[k] = v
	}
	return &unstructured.Unstructured{Object: o}
}

// metadata is an object's metadata: its name, the podserve namespace, its labels and, for the model
// children, the ModelService owner reference.
func metadata(name string, labels map[string]any, refs []any) map[string]any {
	m := map[string]any{
		"name":      name,
		"namespace": platform.Namespace,
		"labels":    labels,
	}
	if refs != nil {
		m["ownerReferences"] = refs
	}
	return m
}

// gatewayRef is one of ModelGatewayRefs' references: only the name in the podserve namespace, so
// the operator's stop can delete the object by kind and name.
func gatewayRef(apiVersion, kind, name string) *unstructured.Unstructured {
	return newObject(apiVersion, kind, map[string]any{
		"name":      name,
		"namespace": platform.Namespace,
	}, nil)
}

// modelLabels is a model child's labels: managed-by podserve and the model label.
func modelLabels(name string) map[string]any {
	return map[string]any{
		platform.ManagedByLabel: platform.ManagedByValue,
		platform.ModelLabel:     name,
	}
}

// managedLabels is an install-wide object's label: managed-by podserve. Fresh map per call: no
// object shares its labels with another.
func managedLabels() map[string]any {
	return map[string]any{platform.ManagedByLabel: platform.ManagedByValue}
}

// componentLabels adds the component label to the managed-by label: an install-wide Deployment's,
// its selector's and its pods' labels.
func componentLabels(component string) map[string]any {
	l := managedLabels()
	l[platform.ComponentLabel] = component
	return l
}

// ownerRefs is owner as a metadata.ownerReferences entry, converted to JSON-shaped values (a typed
// reference carries *bools, which an unstructured object may not hold).
func ownerRefs(owner Owner) ([]any, error) {
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&owner)
	if err != nil {
		return nil, fmt.Errorf("owner reference: %w", err)
	}
	return []any{m}, nil
}

// ruleMaps converts the operator's Role rules the same way, one map per rule.
func ruleMaps(rules []rbacv1.PolicyRule) ([]any, error) {
	out := make([]any, 0, len(rules))
	for i := range rules {
		m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&rules[i])
		if err != nil {
			return nil, fmt.Errorf("rule %d: %w", i, err)
		}
		out = append(out, m)
	}
	return out, nil
}

// serviceAccount is an install-wide ServiceAccount (the operator's, the pickers', the router's).
func serviceAccount(name string) *unstructured.Unstructured {
	return newObject(coreAPIVersion, "ServiceAccount", metadata(name, managedLabels(), nil), nil)
}

// configMap is an install-wide ConfigMap with a single key (the pickers' plugins.yaml, the router's
// config.yaml).
func configMap(name, key, value string) *unstructured.Unstructured {
	return newObject(coreAPIVersion, "ConfigMap", metadata(name, managedLabels(), nil), map[string]any{
		"data": map[string]any{key: value},
	})
}

// role is an install-wide Role.
func role(name string, rules []any) *unstructured.Unstructured {
	return newObject(rbacAPIVersion, "Role", metadata(name, managedLabels(), nil), map[string]any{
		"rules": rules,
	})
}

// roleBinding binds the Role name to the ServiceAccount name in the podserve namespace.
func roleBinding(name string) *unstructured.Unstructured {
	return newObject(rbacAPIVersion, "RoleBinding", metadata(name, managedLabels(), nil), map[string]any{
		"roleRef": map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": name},
		"subjects": []any{map[string]any{
			"kind":      "ServiceAccount",
			"name":      name,
			"namespace": platform.Namespace,
		}},
	})
}

// deployment is an install-wide Deployment of component: the component and managed-by labels on the
// object, its selector and its pods' labels (they must match). spec carries the Deployment's
// replicas and strategy; podSpec its pod template's spec; annotations its pod template's, nil for
// none.
func deployment(name, component string, spec, podSpec, annotations map[string]any) *unstructured.Unstructured {
	tmplMeta := map[string]any{"labels": componentLabels(component)}
	if annotations != nil {
		tmplMeta["annotations"] = annotations
	}
	s := map[string]any{
		"selector": map[string]any{"matchLabels": componentLabels(component)},
		"template": map[string]any{
			"metadata": tmplMeta,
			"spec":     podSpec,
		},
	}
	for k, v := range spec {
		s[k] = v
	}
	return newObject(appsAPIVersion, "Deployment", metadata(name, componentLabels(component), nil), map[string]any{
		"spec": s,
	})
}

// noEvictAnnotations is the pod-template annotation that asks the autoscaler to leave a pod where it
// is (v0.3, P05 T23; Autopilot honours it for at least 7 days and doesn't charge for it): the
// pickers', whose move cut streaming answers, and the operator's, which every sleeping model's
// requests reach. Fresh map per call: no object shares it with another.
func noEvictAnnotations() map[string]any {
	return map[string]any{"cluster-autoscaler.kubernetes.io/safe-to-evict": "false"}
}

// zonePreference is a preferred node affinity to one zone (v0.4, P06 D16): a new operator pod lands
// in the zone the load balancer has already learned for the pools, and a new zone costs 93 to 151 s
// (T1). A preference, not a rule: with no room there the pod still runs elsewhere.
func zonePreference(zone string) map[string]any {
	return map[string]any{
		"nodeAffinity": map[string]any{
			"preferredDuringSchedulingIgnoredDuringExecution": []any{map[string]any{
				"preference": map[string]any{
					"matchExpressions": []any{map[string]any{
						"key":      "topology.kubernetes.io/zone",
						"operator": "In",
						"values":   []any{zone},
					}},
				},
				"weight": int64(100),
			}},
		},
	}
}

// installService is an install-wide ClusterIP Service to the pods of component (D12's gateway
// proxy, D19's responder, the router's ext_proc).
func installService(name, component string, ports []any) *unstructured.Unstructured {
	return newObject(coreAPIVersion, "Service", metadata(name, managedLabels(), nil), map[string]any{
		"spec": map[string]any{
			"ports":    ports,
			"selector": componentLabels(component),
			"type":     "ClusterIP",
		},
	})
}

// servicePort is a named TCP port to the same-numbered container port.
func servicePort(name string, port int64) map[string]any {
	return map[string]any{"name": name, "port": port, "protocol": "TCP", "targetPort": port}
}

// containerPort is a named container port.
func containerPort(port int64, name string) map[string]any {
	return map[string]any{"containerPort": port, "name": name}
}

// fieldEnv is an env var read from the pod itself (the downward API).
func fieldEnv(name, fieldPath string) map[string]any {
	return map[string]any{
		"name":      name,
		"valueFrom": map[string]any{"fieldRef": map[string]any{"fieldPath": fieldPath}},
	}
}

// configVolumeMount is the half of the /config mount every gateway pod shares (the other half is
// configVolume): the ConfigMap at /config, volume `config`.
func configVolumeMount() map[string]any {
	return map[string]any{"mountPath": "/config", "name": "config"}
}

// configVolume is a ConfigMap as the volume `config` (the pickers' plugins.yaml, the router's
// config.yaml).
func configVolume(name string) map[string]any {
	return map[string]any{"configMap": map[string]any{"name": name}, "name": "config"}
}

// gatewayParentRef is the podserve Gateway as a parentRef or targetRef.
func gatewayParentRef() map[string]any {
	return map[string]any{"group": gatewayGroup, "kind": "Gateway", "name": platform.GatewayName}
}

// pathPrefixMatch is the match-everything path.
func pathPrefixMatch() map[string]any {
	return map[string]any{"path": map[string]any{"type": "PathPrefix", "value": "/"}}
}
