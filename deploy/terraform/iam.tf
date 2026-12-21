# IAM (D-013, D-023). Workloads are Workload Identity Federation principals — the Kubernetes service
# accounts podserve/podserve-fetch, podserve/podserve-model and podserve/podserve-operator — with no
# Google service account and no key. Two Google service accounts remain, for infrastructure only: the
# GKE node account and Cloud Build's. `roles/storage.legacyBucketReader` on the model bucket is
# required: Run:ai's GCS client calls get_bucket() before listing files, which no object role allows
# (found live in T0).

# --- Workload Identity Federation principals ------------------------------------------------

resource "google_storage_bucket_iam_member" "workloads" {
  for_each = {
    fetch-admin  = { member = "${local.wif}/podserve-fetch", role = "roles/storage.objectAdmin" }
    fetch-reader = { member = "${local.wif}/podserve-fetch", role = "roles/storage.legacyBucketReader" }
    model-viewer = { member = "${local.wif}/podserve-model", role = "roles/storage.objectViewer" }
    model-reader = { member = "${local.wif}/podserve-model", role = "roles/storage.legacyBucketReader" }
  }

  bucket = google_storage_bucket.models.name
  role   = each.value.role
  member = each.value.member

  depends_on = [google_project_service.services]
}

# The cache bucket's rights (v0.4, D4): a model pod reads a compile-cache archive and creates one,
# but cannot replace or delete one, so every key is written once — a second create gets 412, and an
# overwrite or a delete 403 (T1 checked it live).
resource "google_storage_bucket_iam_member" "cache" {
  for_each = {
    cache-viewer  = { member = "${local.wif}/podserve-model", role = "roles/storage.objectViewer" }
    cache-creator = { member = "${local.wif}/podserve-model", role = "roles/storage.objectCreator" }
  }

  bucket = google_storage_bucket.cache.name
  role   = each.value.role
  member = each.value.member

  depends_on = [google_project_service.services]
}

# The snapshot bucket's rights (v0.4, P06 K35): GKE's own service agents save and restore the Pod
# snapshots — the node agent writes and reads them with storage.admin, the cluster agent creates
# the objects with objectUser. They are the project's numbered agents (service-<NUMBER>@...), not
# Workload Identity principals, and model pods get no right on this bucket: the storage config's
# tokenSource is federatedP4SA, GKE's own identity, so no snapshot ever reaches a pod's rights.
resource "google_storage_bucket_iam_member" "snapshots" {
  for_each = {
    gkenode = { member = "serviceAccount:service-${data.google_project.this.number}@gcp-sa-gkenode.iam.gserviceaccount.com", role = "roles/storage.admin" }
    robot   = { member = "serviceAccount:service-${data.google_project.this.number}@container-engine-robot.iam.gserviceaccount.com", role = "roles/storage.objectUser" }
  }

  bucket = google_storage_bucket.snapshots.name
  role   = each.value.role
  member = each.value.member

  depends_on = [google_project_service.services]
}

resource "google_secret_manager_secret_iam_member" "fetch" {
  secret_id = google_secret_manager_secret.hf_token.id
  role      = "roles/secretmanager.secretAccessor"
  member    = "${local.wif}/podserve-fetch"

  depends_on = [google_project_service.services]
}

# The operator reads the HF token itself, to plan gated models against the Hub; the fetch Job reads
# the secret independently under podserve-fetch (v0.2, D9).
resource "google_secret_manager_secret_iam_member" "operator" {
  secret_id = google_secret_manager_secret.hf_token.id
  role      = "roles/secretmanager.secretAccessor"
  member    = "${local.wif}/podserve-operator"

  depends_on = [google_project_service.services]
}

# The operator reads the autoscaler's visibility log, to explain scale-ups in the status (v0.2, D9, D16).
resource "google_project_iam_member" "operator_logging" {
  project = var.project_id
  role    = "roles/logging.viewer"
  member  = "${local.wif}/podserve-operator"

  depends_on = [google_project_service.services]
}

# --- The node service account -----------------------------------------------------------------

resource "google_service_account" "nodes" {
  account_id   = "${var.name}-nodes"
  display_name = "podserve GKE nodes"

  depends_on = [google_project_service.services]
}

resource "google_project_iam_member" "nodes" {
  for_each = toset([
    "roles/container.defaultNodeServiceAccount",
    "roles/logging.logWriter",
    "roles/monitoring.metricWriter",
    "roles/monitoring.viewer",
    "roles/autoscaling.metricsWriter",
  ])

  project = var.project_id
  role    = each.key
  member  = "serviceAccount:${google_service_account.nodes.email}"

  depends_on = [google_project_service.services]
}

resource "google_artifact_registry_repository_iam_member" "nodes_reader" {
  for_each = {
    dockerhub = google_artifact_registry_repository.dockerhub.repository_id
    images    = google_artifact_registry_repository.images.repository_id
  }

  location   = var.region
  repository = each.value
  role       = "roles/artifactregistry.reader"
  member     = "serviceAccount:${google_service_account.nodes.email}"

  depends_on = [google_project_service.services]
}

# --- Cloud Build (D-023) ------------------------------------------------------------------------

resource "google_service_account" "build" {
  account_id   = "${var.name}-build"
  display_name = "podserve Cloud Build"

  depends_on = [google_project_service.services]
}

resource "google_project_iam_member" "build_logs" {
  project = var.project_id
  role    = "roles/logging.logWriter"
  member  = "serviceAccount:${google_service_account.build.email}"

  depends_on = [google_project_service.services]
}

resource "google_artifact_registry_repository_iam_member" "build_writer" {
  location   = var.region
  repository = google_artifact_registry_repository.images.repository_id
  role       = "roles/artifactregistry.writer"
  member     = "serviceAccount:${google_service_account.build.email}"

  depends_on = [google_project_service.services]
}

# For the `_build/` source staging and logs prefix.
resource "google_storage_bucket_iam_member" "build" {
  bucket = google_storage_bucket.models.name
  role   = "roles/storage.objectAdmin"
  member = "serviceAccount:${google_service_account.build.email}"

  depends_on = [google_project_service.services]
}

# `gcloud builds submit --gcs-source-staging-dir` also needs storage.buckets.get on the staging
# bucket, which no object role grants (found live in P01 T11, like Run:ai's get_bucket in T0).
resource "google_storage_bucket_iam_member" "build_bucket_reader" {
  bucket = google_storage_bucket.models.name
  role   = "roles/storage.legacyBucketReader"
  member = "serviceAccount:${google_service_account.build.email}"

  depends_on = [google_project_service.services]
}
