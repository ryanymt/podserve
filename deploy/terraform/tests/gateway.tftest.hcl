# Offline Terraform test: the v0.2 platform additions (docs/design/platform.md "Network (v0.2)" and "IAM"; D9,
# D11): the proxy-only subnet the internal Gateway needs, the Network Services API its routing
# extension needs (found missing in T9), and the operator's two Workload Identity grants. Terraform
# makes no firewall rule: GKE makes the Gateway's own (T9). Planned against a mock google provider,
# offline (tests/terraform.test.sh).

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

run "gateway" {
  command = apply # mock provider: offline; computed values are generated

  assert {
    condition = (google_compute_subnetwork.proxy_only.name == "podserve-proxy-only"
      && google_compute_subnetwork.proxy_only.purpose == "REGIONAL_MANAGED_PROXY"
      && google_compute_subnetwork.proxy_only.role == "ACTIVE"
      && google_compute_subnetwork.proxy_only.ip_cidr_range == "10.11.0.0/23"
      && google_compute_subnetwork.proxy_only.region == "us-central1"
    && google_compute_subnetwork.proxy_only.network == google_compute_network.podserve.id)
    error_message = "google_compute_subnetwork.proxy_only must be the REGIONAL_MANAGED_PROXY subnet podserve-proxy-only, ACTIVE, 10.11.0.0/23, in the platform network and region"
  }
  assert {
    condition     = contains(keys(google_project_service.services), "networkservices.googleapis.com")
    error_message = "google_project_service.services must include networkservices.googleapis.com (the Gateway's routing extension)"
  }
  assert {
    condition     = google_secret_manager_secret_iam_member.operator.role == "roles/secretmanager.secretAccessor" && google_secret_manager_secret_iam_member.operator.member == "principal://iam.googleapis.com/projects/123456789012/locations/global/workloadIdentityPools/my-project.svc.id.goog/subject/ns/podserve/sa/podserve-operator"
    error_message = "podserve-operator must be able to read the HF token secret (D9)"
  }
  assert {
    condition     = google_project_iam_member.operator_logging.project == "my-project" && google_project_iam_member.operator_logging.role == "roles/logging.viewer" && google_project_iam_member.operator_logging.member == "principal://iam.googleapis.com/projects/123456789012/locations/global/workloadIdentityPools/my-project.svc.id.goog/subject/ns/podserve/sa/podserve-operator"
    error_message = "podserve-operator must be able to read the autoscaler's visibility log: roles/logging.viewer on the project (D9, D16)"
  }
}
