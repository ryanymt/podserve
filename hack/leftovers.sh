#!/usr/bin/env bash
# List what's left in a GCP project after `terraform destroy` (the AC1 leftover check).
#
#   bash hack/leftovers.sh PROJECT [REGION]
#
# Expected by design: the Terraform state bucket <PROJECT>-podserve-tfstate (D-016), the project's
# enabled APIs, the budget (D-020; it lives on the billing account and isn't listed here), and the
# Hugging Face token secret of the user's own — the one hf_token_secret_name names (v0.5, P07 D11),
# which Terraform never deletes. podserve-hf-token, podserve's own secret, is a leftover: destroy
# deleted it with the token in it.
# Anything else is a leftover. Output is redacted for the record: project numbers and emails are
# replaced, and service accounts are listed by display name.
#
# The load-balancer lines are what a v0.2 Gateway leaves behind if it wasn't deleted and waited for
# before `terraform destroy`: GKE makes the forwarding rule, target proxy, URL map, backend services,
# health checks, NEGs, lb-route/lb-traffic extensions and firewall rule itself, and takes about three
# minutes more than the Gateway object to remove them (docs/design/platform.md, "Teardown order").
set -uo pipefail
P=${1:?usage: hack/leftovers.sh PROJECT [REGION]}
R=${2:-us-central1}
NUM=$(gcloud projects describe "$P" --format='value(projectNumber)' 2>/dev/null || true)

redact() {
  if [ -n "$NUM" ]; then sed -E -e "s/$NUM/PROJECT_NUMBER/g"; else cat; fi |
    sed -E -e 's/[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[a-z]{2,}/REDACTED_EMAIL/g' -e 's/^/  /'
}
run() { echo "\$ $*"; "$@" 2>&1 | redact; }

run gcloud container clusters list --project "$P" --format='value(name,location,status)'
run gcloud compute instances list --project "$P" --format='value(name,zone)'
run gcloud compute disks list --project "$P" --format='value(name,zone,sizeGb)'
run gcloud compute addresses list --project "$P" --format='value(name,region,address)'
run gcloud compute networks list --project "$P" --format='value(name)'
run gcloud compute routers list --project "$P" --format='value(name,region)'
run gcloud compute firewall-rules list --project "$P" --format='value(name,network)'
run gcloud storage buckets list --project "$P" --format='value(name)'
run gcloud artifacts repositories list --project "$P" --location "$R" --format='value(name)'
run gcloud secrets list --project "$P" --format='value(name)'
run gcloud iam service-accounts list --project "$P" --format='value(displayName)' --filter='email~^podserve'
run gcloud monitoring dashboards list --project "$P" --format='value(displayName)'
run gcloud compute forwarding-rules list --project "$P" --regions "$R" --format='value(name)'
run gcloud compute target-http-proxies list --project "$P" --regions "$R" --format='value(name)'
run gcloud compute url-maps list --project "$P" --regions "$R" --format='value(name)'
run gcloud compute backend-services list --project "$P" --regions "$R" --format='value(name)'
run gcloud compute health-checks list --project "$P" --regions "$R" --format='value(name)'
run gcloud compute network-endpoint-groups list --project "$P" --format='value(name,zone.basename())'
run gcloud compute networks subnets list --project "$P" --regions "$R" --filter='network~/podserve$' --format='value(name)'
run gcloud service-extensions lb-route-extensions list --project "$P" --location "$R" --format='value(name.basename())'
run gcloud service-extensions lb-traffic-extensions list --project "$P" --location "$R" --format='value(name.basename())'
n=$(gcloud projects get-iam-policy "$P" --format=json 2>/dev/null |
  jq '[.bindings[].members[] | select(test("podserve"))] | length')
echo "\$ project IAM policy: members mentioning podserve = ${n:-?}"
