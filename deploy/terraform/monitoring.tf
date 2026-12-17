# The model-service dashboard (dashboards/model-service.json, T9's data), so the user can watch
# tokens per second, KV-cache pressure and errors without building charts by hand.

resource "google_monitoring_dashboard" "model_service" {
  dashboard_json = file("${path.module}/../../dashboards/model-service.json")

  depends_on = [google_project_service.services]
}

# The capacity dashboard (dashboards/capacity.json, P05 T17): how many pods were asked for and how
# many serve, what the HPA wants, what is pending, how long nodes take to start, what spot reclaims,
# and when models wake and sleep.

resource "google_monitoring_dashboard" "capacity" {
  dashboard_json = file("${path.module}/../../dashboards/capacity.json")

  depends_on = [google_project_service.services]
}

# The cold-start dashboard (dashboards/cold-start.json, P05 T17): how long each stage of a model's
# latest start took, with the model picked from the dashboard's filter.

resource "google_monitoring_dashboard" "cold_start" {
  dashboard_json = file("${path.module}/../../dashboards/cold-start.json")

  depends_on = [google_project_service.services]
}
