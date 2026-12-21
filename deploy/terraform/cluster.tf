# The private regional Autopilot cluster (D-006, D-008). Nodes have no public IP; the control plane
# is reached through its DNS endpoint, so there is no public IP to protect and no authorized
# networks to manage. deletion_protection is off so `terraform destroy` works (AC1).

resource "google_container_cluster" "podserve" {
  name     = var.name
  location = var.region

  network    = google_compute_network.podserve.id
  subnetwork = google_compute_subnetwork.podserve.id

  enable_autopilot    = true
  deletion_protection = false

  # GKE cost allocation (P03 D5): billing can break the cluster's cost down by namespace and label.
  cost_management_config {
    enabled = true
  }

  ip_allocation_policy {
    cluster_secondary_range_name  = "pods"
    services_secondary_range_name = "services"
  }

  private_cluster_config {
    enable_private_nodes = true
  }

  control_plane_endpoints_config {
    dns_endpoint_config {
      allow_external_traffic = true
    }
  }

  # Autopilot creates its node pools itself; this is where their service account is set.
  cluster_autoscaling {
    auto_provisioning_defaults {
      service_account = google_service_account.nodes.email
    }
  }

  # The HPA reads a model's queue from its pods through GKE's own metrics adapter, which is GA from
  # GKE 1.37 (P05 D2). This is a minimum: the REGULAR channel still upgrades the cluster. On a
  # cluster that runs 1.36, the next apply upgrades the control plane.
  min_master_version = "1.37"

  release_channel {
    channel = "REGULAR"
  }

  # GKE's managed kube-state-metrics package feeds the capacity dashboard (P05 D11): POD, DEPLOYMENT
  # and HPA are the parts it reads. A list here replaces GKE's own default, so the rest of Autopilot's
  # default is spelled out too.
  monitoring_config {
    enable_components = [
      "SYSTEM_COMPONENTS", "POD", "DEPLOYMENT", "HPA",
      "STATEFULSET", "DAEMONSET", "STORAGE", "JOBSET", "CADVISOR", "KUBELET", "DCGM",
    ]
    managed_prometheus {
      enabled = true
    }
  }

  # GKE Pod snapshots (P06 D2, D8): a model pod can start from a saved copy of its own first start.
  # Switching it on is an update in place. It costs nothing by itself: only a pod that a
  # PodSnapshotPolicy selects, under GKE Sandbox, is ever saved or restored.
  addons_config {
    pod_snapshot_config {
      enabled = true
    }
  }

  depends_on = [google_project_service.services]
}
