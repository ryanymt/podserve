# The Hugging Face token's secret (docs/design/platform.md "Terraform variables"; P07 D11): podserve's own by default,
# or one the user keeps, which Terraform neither creates nor reads. Applied against a mock google provider, offline
# (tests/terraform.test.sh).

mock_provider "google" {
  mock_data "google_project" {
    defaults = {
      number = "123456789012"
    }
  }
  mock_resource "google_secret_manager_secret" {
    defaults = {
      id = "projects/my-project/secrets/podserve-hf-token"
    }
  }
}

variables {
  project_id = "my-project"
  region     = "us-central1"
}

run "podserves_own_secret" {
  command = apply

  assert {
    condition     = one(google_secret_manager_secret.hf_token).secret_id == "podserve-hf-token"
    error_message = "unset, Terraform creates podserve-hf-token, as in v0.4"
  }
  assert {
    condition     = output.hf_token_secret == "projects/my-project/secrets/podserve-hf-token"
    error_message = "unset, the output is podserve-hf-token"
  }
  assert {
    condition = alltrue([for m in [google_secret_manager_secret_iam_member.fetch, google_secret_manager_secret_iam_member.operator] :
    m.secret_id == "projects/my-project/secrets/podserve-hf-token" && m.role == "roles/secretmanager.secretAccessor"])
    error_message = "unset, the fetch Job and the operator may read podserve-hf-token"
  }
}

run "the_users_secret" {
  command = apply

  variables {
    hf_token_secret_name = "my-own_token"
  }

  assert {
    condition     = length(google_secret_manager_secret.hf_token) == 0
    error_message = "with a secret of the user's, Terraform creates none"
  }
  assert {
    condition     = output.hf_token_secret == "projects/my-project/secrets/my-own_token"
    error_message = "the output, which init writes for the operator and the fetch Job, is the user's secret"
  }
  assert {
    condition = alltrue([for m in [google_secret_manager_secret_iam_member.fetch, google_secret_manager_secret_iam_member.operator] :
    m.secret_id == "projects/my-project/secrets/my-own_token" && m.role == "roles/secretmanager.secretAccessor"])
    error_message = "the fetch Job and the operator may read the user's secret, by a grant on it alone"
  }
  assert {
    condition = (endswith(google_secret_manager_secret_iam_member.fetch.member, "/subject/ns/podserve/sa/podserve-fetch") &&
    endswith(google_secret_manager_secret_iam_member.operator.member, "/subject/ns/podserve/sa/podserve-operator"))
    error_message = "the grants are the fetch Job's and the operator's own"
  }
}

run "a_full_resource_name_is_refused" {
  command = plan

  variables {
    hf_token_secret_name = "projects/my-project/secrets/my-own_token"
  }

  expect_failures = [var.hf_token_secret_name]
}

run "a_name_with_a_space_is_refused" {
  command = plan

  variables {
    hf_token_secret_name = "my token"
  }

  expect_failures = [var.hf_token_secret_name]
}
