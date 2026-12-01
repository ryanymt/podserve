# Quota fixtures (P03 T1)

What `gcloud` prints for the quota check (docs/design/cli.md, `plan` "Quota"), recorded and then
varied. `pkg/quota` parses them; the CLI's test harness answers `gcloud` with them.

| File | What it is |
|---|---|
| `regions-us-central1.json` | `gcloud compute regions describe us-central1 --format=json` on the dev project, 2026-11-29 |
| `project-info.json` | `gcloud compute project-info describe --format=json` on the dev project, 2026-11-29 |
| `regions-short.json` | synthetic: the recording with `PREEMPTIBLE_NVIDIA_L4_GPUS` 15 of 16 in use, `NVIDIA_L4_GPUS` 16 of 16 |
| `regions-zero.json` | synthetic: the recording with both L4 limits at 0 |
| `regions-missing.json` | synthetic: the recording without the two L4 metrics |
| `regions-preemptible-zero.json` | synthetic: the recording with `PREEMPTIBLE_NVIDIA_L4_GPUS` at limit 0 and `NVIDIA_L4_GPUS` at 16, as T19's B7 read it under a consumer override (P03 T19 finding 5: spot then runs on the standard quota) |

**Redaction.** Only `name` and `quotas` are kept. The rest of the output carries the project ID in
`selfLink`s, and project-info carries the default compute service account's email and the project
metadata. project-info's `name` (the project ID) is replaced by `my-project`. Neither file holds the
project number.

## What the recording settled

Read on 2026-11-29 from the dev project, with the Cloud Quotas API
(`gcloud beta quotas info list --service=compute.googleapis.com`) as a cross-check.

- **The metrics per GPU type** (now in `catalog/gpus.yaml`):

  | Type | On-demand | Spot | Listed by `regions describe` in us-central1 |
  |---|---|---|---|
  | `nvidia-l4` | `NVIDIA_L4_GPUS` | `PREEMPTIBLE_NVIDIA_L4_GPUS` | both, 16 and 16 |
  | `nvidia-tesla-a100` | `NVIDIA_A100_GPUS` | `PREEMPTIBLE_NVIDIA_A100_GPUS` | both, 16 and 64 |
  | `nvidia-a100-80gb` | `NVIDIA_A100_80GB_GPUS` | `PREEMPTIBLE_NVIDIA_A100_80GB_GPUS` | both, 0 and 0 |
  | `nvidia-h100-80gb` | `NVIDIA_H100_GPUS` | `PREEMPTIBLE_NVIDIA_H100_GPUS` | neither |

- **H100.** The Cloud Quotas API has `PREEMPTIBLE_NVIDIA_H100_GPUS` (64 per region) but no on-demand
  `NVIDIA_H100_GPUS` at all: on-demand A3 High capacity comes through reservations. `regions
  describe` lists neither, so the check says "not checked" for H100. `NVIDIA_H100_GPUS` is the
  documented on-demand name.
- **No g2 CPU quota.** Neither listing has a `G2_CPUS` metric, and a g2 VM's vCPUs don't count
  against `CPUS` (P02 measured that). The A100 machines have `A2_CPUS` (192); podserve doesn't
  check it, since A100 isn't deployable.
- **No project-wide GPU quota through `project-info`.** The Cloud Quotas API has
  `GPUS_ALL_REGIONS` (3000, global), but `project-info describe` doesn't list it, so podserve can't
  read it with the call it uses. It isn't checked.
- **Zonal limits** for L4 are -1 (none) in the Cloud Quotas API, so the regional limit is the one
  that counts.
- **Numbers** are JSON floats (`16.0`). Unlimited `COMMITTED_*` metrics read `9.223372036854776e+18`.
