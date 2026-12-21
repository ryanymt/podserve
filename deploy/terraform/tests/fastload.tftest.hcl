# What v0.4's fast loading needs from the platform (P06 T1; D2, D4): GKE Pod snapshots switched on, and
# a bucket each for the snapshots and for vLLM's compile cache. Planned against a mock google provider,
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

run "snapshots" {
  command = plan

  assert {
    condition     = google_container_cluster.podserve.addons_config[0].pod_snapshot_config[0].enabled == true
    error_message = "the cluster must have Pod snapshots switched on (D2)"
  }
  assert {
    condition     = google_storage_bucket.snapshots.name == "podserve-snapshots-1c7cd944c28c" && !strcontains(google_storage_bucket.snapshots.name, var.project_id)
    error_message = "the snapshots' bucket must be named podserve-snapshots-<first 12 hex of sha256(project_id)> (D-031)"
  }
  assert {
    condition     = google_storage_bucket.snapshots.hierarchical_namespace[0].enabled == true && google_storage_bucket.snapshots.uniform_bucket_level_access == true
    error_message = "GKE stores snapshots only in a bucket with a hierarchical namespace, which needs uniform bucket-level access"
  }
}

run "cache" {
  command = plan

  assert {
    condition     = google_storage_bucket.cache.name == "podserve-cache-1c7cd944c28c" && !strcontains(google_storage_bucket.cache.name, var.project_id)
    error_message = "the compile cache's bucket must be named podserve-cache-<first 12 hex of sha256(project_id)> (D-031)"
  }
}

run "both_buckets" {
  command = plan

  assert {
    condition = alltrue([for b in [google_storage_bucket.snapshots, google_storage_bucket.cache] :
    b.force_destroy && b.public_access_prevention == "enforced" && b.location == google_storage_bucket.models.location])
    error_message = "both buckets go with terraform destroy, can't be made public, and sit in the cluster's region"
  }
  assert {
    condition = alltrue([for b in [google_storage_bucket.snapshots, google_storage_bucket.cache] :
    b.soft_delete_policy[0].retention_duration_seconds == 0])
    error_message = "deleted snapshots and caches must not keep billing: soft delete must be off on both buckets"
  }
}
