#!/usr/bin/env bash
# Cost attribution (AC4, D5), checked offline. Terraform's mock provider doesn't show
# default_labels, so terraform test can't (P03 red team R6); the live run shows the labels with
# gcloud. It checks that:
#   1. the google provider in deploy/terraform/main.tf sets default_labels with
#      "managed-by" = "podserve" and "podserve-install" = var.name;
#   2. the GKE cluster in deploy/terraform/cluster.tf turns on GKE cost allocation:
#      cost_management_config { enabled = true }.
set -euo pipefail
cd "$(dirname "$0")/.."
python3 -I - deploy/terraform/main.tf deploy/terraform/cluster.tf <<'PY'
import re
import sys


def block(text, header):
    """The body of the first HCL block whose opening line matches header, by brace counting."""
    m = re.search(header + r"\s*\{", text)
    if not m:
        return None
    depth, i = 1, m.end()
    while depth and i < len(text):
        depth += {"{": 1, "}": -1}.get(text[i], 0)
        i += 1
    return text[m.end():i - 1]


def strip_comments(text):
    return "\n".join(re.sub(r"\s*(#|//).*$", "", line) for line in text.splitlines())


main_tf, cluster_tf = (strip_comments(open(p).read()) for p in sys.argv[1:3])
fail = []

provider = block(main_tf, r'provider\s+"google"')
labels = block(provider or "", r"default_labels\s*=")
if labels is None:
    fail.append('main.tf: provider "google" has no default_labels = { ... }')
else:
    if not re.search(r'"managed-by"\s*=\s*"podserve"', labels):
        fail.append('main.tf: default_labels lacks "managed-by" = "podserve"')
    if not re.search(r'"podserve-install"\s*=\s*var\.name\b', labels):
        fail.append('main.tf: default_labels lacks "podserve-install" = var.name')

cluster = block(cluster_tf, r'resource\s+"google_container_cluster"\s+"podserve"')
cost = block(cluster or "", r"cost_management_config")
if cost is None or not re.search(r"\benabled\s*=\s*true\b", cost):
    fail.append("cluster.tf: the cluster lacks cost_management_config { enabled = true }")

for f in fail:
    print("labels: " + f)
sys.exit(1 if fail else 0)
PY
echo "labels: default_labels and GKE cost allocation are set"
