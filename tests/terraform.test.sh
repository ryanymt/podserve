#!/usr/bin/env bash
# `terraform test` for the platform, offline: providers come from the local mirror (P01 T1), and the
# tests use mock providers, so nothing touches GCP. Skipped until the tests are in place (T8).
set -euo pipefail
cd "$(dirname "$0")/../deploy/terraform"
shopt -s nullglob
tests=(tests/*.tftest.hcl)
if (( ${#tests[@]} == 0 )); then
  echo "terraform: no tests in place yet (deploy/terraform/tests/*.tftest.hcl)"
  exit 0
fi
# No token in Terraform's state (P07 D11): it neither reads a secret nor writes a version. `ephemeral` and `data` reads,
# and a secret version resource, are all refused, whatever they are called.
if grep -nE '^[[:space:]]*(data|ephemeral)[[:space:]]+"google_secret_manager|"google_secret_manager_secret_version' ./*.tf; then
  echo "terraform: the lines above would put a secret's value into the state" >&2
  exit 1
fi
mirror="$HOME/.cache/podserve/tf-mirror"
terraform init -backend=false -plugin-dir="$mirror" -input=false -no-color >/dev/null
terraform test -no-color
