# Outputs consumed by `podserve init --config` (docs/design/platform.md "Terraform outputs"): it
# reads `terraform output -json` and fills the podserve-platform ConfigMap from these.

output "project_id" {
  description = "The project everything was created in."
  value       = var.project_id
}

output "region" {
  description = "The region the cluster, bucket and repositories live in."
  value       = var.region
}

output "model_bucket" {
  description = "The GCS bucket holding the fetched weights."
  value       = google_storage_bucket.models.name
}

output "dockerhub_mirror" {
  description = "The Docker Hub mirror; pull vLLM from here."
  value       = "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.dockerhub.repository_id}"
}

output "images_repo" {
  description = "The repository podserve's own images are pushed to."
  value       = "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.images.repository_id}"
}

output "hf_token_secret" {
  description = "The HF-token secret, with no version; the user adds the token (D-014), in podserve's own secret or theirs (P07 D11)."
  value       = local.hf_token_secret
}

output "build_service_account" {
  description = "The service account Cloud Build builds the fetch image with (D-023)."
  value       = google_service_account.build.email
}

output "cluster_name" {
  description = "The GKE cluster to point kubectl at."
  value       = google_container_cluster.podserve.name
}

# v0.4's outputs (P06 D11), each a string: `podserve init` writes them into the platform ConfigMap
# as the levers, so a lever that is off (`false`, 0, no sizes) has no key there.

output "cache_bucket" {
  description = "The GCS bucket holding the compile cache."
  value       = google_storage_bucket.cache.name
}

output "compile_cache" {
  description = "Whether the compile cache is on, as the ConfigMap reads it."
  value       = var.compile_cache ? "true" : "false"
}

output "streamer_concurrency" {
  description = "The streamer's threads, as text."
  value       = tostring(var.streamer_concurrency)
}

output "cuda_graph_sizes" {
  description = "The CUDA graph sizes joined by single spaces, \"\" for vLLM's own."
  value       = join(" ", [for s in var.cuda_graph_sizes : tostring(s)])
}

output "read_ahead" {
  description = "Whether the launcher reads the image ahead, as the ConfigMap reads it."
  value       = var.read_ahead ? "true" : "false"
}

output "operator_zone" {
  description = "The zone the operator's pod prefers: the variable, or the cluster's first zone in sorted order."
  value       = var.operator_zone != "" ? var.operator_zone : try(sort(google_container_cluster.podserve.node_locations)[0], "")
}

output "snapshot_bucket" {
  description = "The GCS bucket holding the Pod snapshots, which init names in the storage config."
  value       = google_storage_bucket.snapshots.name
}

output "pod_snapshots" {
  description = "Whether Pod snapshots are the platform's default, as the ConfigMap reads it."
  value       = var.pod_snapshots ? "true" : "false"
}
