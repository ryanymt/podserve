# Gateway manifests, checked live on GKE Autopilot

These manifests ran on a GKE Autopilot cluster (1.36.4-gke.2377000, us-central1, Gateway API
`CHANNEL_STANDARD`) on 2026-11-29. Two models sat behind one internal Gateway (`gke-l7-rilb`),
routed by the request's `model`. The manifests were rendered by hand from the upstream Helm charts.

| File | What it is | Rendered from |
|---|---|---|
| `10-gateway.yaml` | the internal Gateway, HTTP on 80 | — |
| `20-body-router.yaml` | the body-based router: Deployment, Service, RBAC, `GCPRoutingExtension`, `HealthCheckPolicy` | gateway-api-inference-extension v1.5.0, `config/charts/body-based-routing` (provider `gke`) |
| `30-epp-shared.yaml` | the endpoint pickers' shared service account and Role | the union of the v1.5.0 `inferencepool` chart's Roles |
| `40-pool.yaml.tmpl` | one model's InferencePool, endpoint picker and its `HealthCheckPolicy` (`__NAME__` = the model label's value) | gateway-api-inference-extension v1.5.0, `config/charts/inferencepool` + `epplib` (provider `gke`) |
| `45-backend-timeout.yaml.tmpl` | the `GCPBackendPolicy` that raises the backend timeout from 30 s to 300 s | the same chart's `gke.yaml` |
| `50-route.yaml.tmpl` | one model's HTTPRoute, matching `X-Gateway-Model-Name` (`__SERVED__` = the served model name) | — |
| `60-catch-all.yaml` | a catch-all HTTPRoute to a stand-in responder (agnhost netexec) | — |
| `70-pods.yaml` | test pods: a client, a Workload Identity pod, and a TCP forwarder to the Gateway's address (`PROJECT_ID`, `GATEWAY_IP` are placeholders) | — |
| `llm-d-v1.0.0/` | the same picker and router on the components' new upstream homes, `llm-d-router` and `llm-d-inference-payload-processor` v1.0.0 (`ghcr.io`) | `config/charts/llm-d-router-gateway` + `routerlib`, `config/charts/payload-processor` |

What held live:
- requests routed to each model by `model`;
- streaming;
- a stream over 30 s, once `45-backend-timeout` applied;
- the catch-all taking unknown models and the bodyless `GET /v1/models`;
- bodies up to 16 MB routed;
- the TCP forwarder reached through `kubectl port-forward`.

GKE created the firewall rule for the proxy-only subnet and the health checks itself.
