# Weights live in GCS, containers in Artifact Registry. The Docker Hub mirror caches vLLM's public
# images so no node ever pulls from Docker Hub directly. The HF-token secret is created empty: the
# user adds the token out of band (D-014), so no token ever lands in state or logs — unless
# hf_token_secret_name names one the user keeps (v0.5, P07 D11), which Terraform only grants access
# to, and never deletes.

resource "google_storage_bucket" "models" {
  # D-031: vLLM shows its --model path, gs://BUCKET/..., as "root" in /v1/models, so every API client
  # can read the bucket name. It must not reveal the project ID: it is the platform name, "models" and
  # the first 12 hex characters of sha256(project_id) — fixed per project, so a re-apply keeps the
  # bucket (e.g. podserve-models-1c7cd944c28c for my-project).
  name          = "${var.name}-models-${substr(sha256(var.project_id), 0, 12)}"
  location      = var.region
  force_destroy = true # AC1: terraform destroy removes the weights too

  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"

  # A fetch uploads a large file in parts; one killed mid-file leaves parts that bill until aborted (D12).
  lifecycle_rule {
    condition {
      age = 1
    }
    action {
      type = "AbortIncompleteMultipartUpload"
    }
  }

  soft_delete_policy {
    retention_duration_seconds = 0 # deleted weights must not keep billing
  }

  depends_on = [google_project_service.services]
}

# Pod snapshots (P06 D2): GKE writes each one here, about 19 GiB for an 8B model on an L4. GKE asks for
# a hierarchical namespace and no soft delete. The bucket is separate from the weights and from the
# compile cache, so that no right on those reaches a snapshot (D4). Named as the model bucket is (D-031).
resource "google_storage_bucket" "snapshots" {
  name          = "${var.name}-snapshots-${substr(sha256(var.project_id), 0, 12)}"
  location      = var.region
  force_destroy = true # AC1: terraform destroy removes the snapshots too

  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"

  hierarchical_namespace {
    enabled = true
  }

  soft_delete_policy {
    retention_duration_seconds = 0 # GKE's parallel uploads delete their parts, which must not keep billing
  }

  depends_on = [google_project_service.services]
}

# vLLM's compile cache (P06 D4): one archive per cache key, written once by a model pod and read by the
# next ones. The cache is code that vLLM runs, so it has a bucket of its own, where a model pod may read
# and create but not replace or delete. Named as the model bucket is (D-031).
resource "google_storage_bucket" "cache" {
  name          = "${var.name}-cache-${substr(sha256(var.project_id), 0, 12)}"
  location      = var.region
  force_destroy = true # AC1: terraform destroy removes the cache too

  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"

  soft_delete_policy {
    retention_duration_seconds = 0 # a deleted cache must not keep billing
  }

  depends_on = [google_project_service.services]
}

resource "google_artifact_registry_repository" "dockerhub" {
  location      = var.region
  repository_id = "${var.name}-dockerhub"
  format        = "DOCKER"
  mode          = "REMOTE_REPOSITORY"

  remote_repository_config {
    docker_repository {
      public_repository = "DOCKER_HUB"
    }
  }

  depends_on = [google_project_service.services]
}

resource "google_artifact_registry_repository" "images" {
  location      = var.region
  repository_id = var.name
  format        = "DOCKER"
  mode          = "STANDARD_REPOSITORY"

  depends_on = [google_project_service.services]
}

# Created only when hf_token_secret_name is unset; the user's own secret is never created nor deleted
# (v0.5, P07 D11).
resource "google_secret_manager_secret" "hf_token" {
  count = var.hf_token_secret_name == "" ? 1 : 0

  secret_id = "podserve-hf-token"

  replication {
    auto {}
  }

  depends_on = [google_project_service.services]
}

# An upgrade from v0.4 keeps the secret: the resource above gains its count, and this takes the
# existing one to its new address, so nothing is replaced.
moved {
  from = google_secret_manager_secret.hf_token
  to   = google_secret_manager_secret.hf_token[0]
}

# The secret the fetch Job and the operator read: the one created above, or the user's own, by its
# full name since it isn't ours to name (v0.5, P07 D11).
locals {
  hf_token_secret = var.hf_token_secret_name == "" ? google_secret_manager_secret.hf_token[0].id : "projects/${var.project_id}/secrets/${var.hf_token_secret_name}"
}
