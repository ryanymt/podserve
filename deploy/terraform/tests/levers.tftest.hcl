# Offline Terraform test: what v0.4's levers need from the platform (docs/design/platform.md "Terraform outputs", "The levers",
# "IAM"): a model pod may read and create compile-cache archives but not replace or delete them; the model
# bucket drops a multipart upload a killed fetch left behind; the levers and the operator's zone are
# variables, and `init` reads them, with the cache bucket's name, as string outputs. Applied against a mock
# google provider, offline (tests/terraform.test.sh).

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

# The cluster's zones, as GKE reports them for a regional cluster (live, P06 T2: a, b, c and f).
override_resource {
  target = google_container_cluster.podserve
  values = {
    node_locations = ["us-central1-f", "us-central1-b", "us-central1-a", "us-central1-c"]
  }
}

run "cache_rights" {
  command = apply # mock provider: offline; computed values are generated

  assert {
    condition = toset([for m in google_storage_bucket_iam_member.cache : "${m.bucket} ${m.role} ${m.member}"]) == toset([
      "podserve-cache-1c7cd944c28c roles/storage.objectViewer principal://iam.googleapis.com/projects/123456789012/locations/global/workloadIdentityPools/my-project.svc.id.goog/subject/ns/podserve/sa/podserve-model",
      "podserve-cache-1c7cd944c28c roles/storage.objectCreator principal://iam.googleapis.com/projects/123456789012/locations/global/workloadIdentityPools/my-project.svc.id.goog/subject/ns/podserve/sa/podserve-model",
    ])
    error_message = "podserve-model reads and creates compile-cache archives and nothing more: objectViewer and objectCreator on the cache bucket (D4), so no pod can replace or delete an archive another pod runs"
  }
  assert {
    condition     = alltrue([for m in google_storage_bucket_iam_member.workloads : m.bucket == google_storage_bucket.models.name])
    error_message = "the model bucket's rights stay on the model bucket"
  }
}

run "multipart_uploads_expire" {
  command = apply

  assert {
    condition = anytrue([for r in google_storage_bucket.models.lifecycle_rule :
    one(r.action).type == "AbortIncompleteMultipartUpload" && one(r.condition).age == 1])
    error_message = "the fetch uploads large files in parts (P06 T8); a fetch killed mid-file leaves parts that bill until aborted, so the model bucket aborts incomplete multipart uploads after a day"
  }
}

run "levers_by_default" {
  command = apply

  assert {
    condition     = output.cache_bucket == "podserve-cache-1c7cd944c28c"
    error_message = "cache_bucket is the compile cache's bucket"
  }
  assert {
    condition     = output.compile_cache == "true" && output.streamer_concurrency == "16" && output.read_ahead == "true"
    error_message = "by default the compile cache is on, the streamer reads with 16 threads and the read-ahead is on (T1 part B: 178 s to 148 s on a new L4), each output a string"
  }
  assert {
    condition     = output.cuda_graph_sizes == "1 2 4 8 16 32 48 64 96 128 192 256 384 512"
    error_message = "by default the 14 graph sizes T1 measured, ascending and joined by single spaces"
  }
  assert {
    condition     = output.operator_zone == "us-central1-a"
    error_message = "with no operator_zone given, the operator prefers the first of the cluster's zones in sorted order"
  }
}

run "levers_off" {
  command = apply

  variables {
    compile_cache        = false
    streamer_concurrency = 0
    cuda_graph_sizes     = []
    read_ahead           = false
    operator_zone        = "us-central1-c"
  }

  assert {
    condition = (output.compile_cache == "false" && output.streamer_concurrency == "0" && output.cuda_graph_sizes == "" &&
    output.read_ahead == "false" && output.operator_zone == "us-central1-c")
    error_message = "each lever can be turned off (vLLM's own default), and a zone given is the zone written"
  }
  assert {
    condition     = output.cache_bucket == "podserve-cache-1c7cd944c28c"
    error_message = "the cache bucket is written with the compile cache off too"
  }
}

run "streamer_out_of_range" {
  command = plan

  variables {
    streamer_concurrency = 257
  }
  expect_failures = [var.streamer_concurrency]
}

run "streamer_not_whole" {
  command = plan

  variables {
    streamer_concurrency = 1.5
  }
  expect_failures = [var.streamer_concurrency]
}

run "graph_sizes_not_ascending" {
  command = plan

  variables {
    cuda_graph_sizes = [1, 4, 2]
  }
  expect_failures = [var.cuda_graph_sizes]
}

run "graph_size_zero" {
  command = plan

  variables {
    cuda_graph_sizes = [0, 1]
  }
  expect_failures = [var.cuda_graph_sizes]
}
