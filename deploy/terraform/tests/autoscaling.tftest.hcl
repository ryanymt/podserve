# What v0.3's autoscaling and dashboards need from the cluster (P05 T1; D2, D11): GKE 1.37 as the
# minimum on the REGULAR channel, and the managed kube-state-metrics parts the capacity dashboard
# reads. Planned against a mock google provider, offline (tests/terraform.test.sh).

mock_provider "google" {
  mock_data "google_project" {
    defaults = {
      number = "123456789012"
    }
  }
}

variables {
  project_id = "my-project"
  region     = "us-central1"
}

run "autoscaling" {
  command = plan

  assert {
    condition     = google_container_cluster.podserve.min_master_version == "1.37" && google_container_cluster.podserve.release_channel[0].channel == "REGULAR"
    error_message = "the cluster must ask for GKE 1.37 or later on the REGULAR channel (D2)"
  }
  assert {
    condition = alltrue([for c in ["SYSTEM_COMPONENTS", "POD", "DEPLOYMENT", "HPA"] :
    contains(google_container_cluster.podserve.monitoring_config[0].enable_components, c)])
    error_message = "monitoring_config must switch on the managed kube-state-metrics package: POD, DEPLOYMENT and HPA, beside SYSTEM_COMPONENTS (D11)"
  }
  assert {
    condition     = google_container_cluster.podserve.monitoring_config[0].managed_prometheus[0].enabled == true
    error_message = "managed Prometheus must stay on: a monitoring_config block replaces GKE's default (D11)"
  }
}
