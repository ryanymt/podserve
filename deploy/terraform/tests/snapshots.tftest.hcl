# Offline Terraform test: what Pod snapshots need from the platform (docs/design/platform.md "Terraform outputs", "IAM", "The levers";
# P06 K34, K35): GKE's two service agents have T1's roles on the snapshot bucket and nothing else does; the
# platform's default is a variable, off unless set; `init` reads it and the bucket's name as string outputs;
# the cluster's Pod snapshot feature is on either way. Applied against a mock google provider, offline
# (tests/terraform.test.sh).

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

run "snapshot_rights" {
  command = apply # mock provider: offline; computed values are generated

  assert {
    condition = toset([for m in google_storage_bucket_iam_member.snapshots : "${m.bucket} ${m.role} ${m.member}"]) == toset([
      "podserve-snapshots-1c7cd944c28c roles/storage.admin serviceAccount:service-123456789012@gcp-sa-gkenode.iam.gserviceaccount.com",
      "podserve-snapshots-1c7cd944c28c roles/storage.objectUser serviceAccount:service-123456789012@container-engine-robot.iam.gserviceaccount.com",
    ])
    error_message = "GKE's own service agents save and restore the snapshots (tokenSource federatedP4SA): storage.admin for gcp-sa-gkenode and storage.objectUser for container-engine-robot on the snapshot bucket, as T1 found (K35)"
  }
  assert {
    condition = alltrue([for m in concat(values(google_storage_bucket_iam_member.workloads), values(google_storage_bucket_iam_member.cache)) :
    m.bucket != google_storage_bucket.snapshots.name])
    error_message = "no workload has a right on the snapshot bucket: model pods never read or write a snapshot (D4)"
  }
}

run "snapshots_off_by_default" {
  command = apply

  assert {
    condition     = output.pod_snapshots == "false"
    error_message = "pod_snapshots is off unless set (K34: the start that takes the snapshot is slower), and the output is the string the ConfigMap reads"
  }
  assert {
    condition     = output.snapshot_bucket == "podserve-snapshots-1c7cd944c28c"
    error_message = "snapshot_bucket is the snapshot bucket's name, which init writes into the storage config"
  }
  assert {
    condition     = one(one(google_container_cluster.podserve.addons_config).pod_snapshot_config).enabled
    error_message = "the cluster's Pod snapshot feature stays on with the default off, so a model can still ask with spec.snapshots"
  }
}

run "snapshots_on" {
  command = apply

  variables {
    pod_snapshots = true
  }

  assert {
    condition     = output.pod_snapshots == "true"
    error_message = "pod_snapshots = true makes snapshots the platform's default"
  }
}
