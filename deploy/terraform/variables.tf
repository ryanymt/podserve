# Inputs. Copy terraform.tfvars.example to terraform.tfvars and set project_id (docs/quickstart.md).

variable "project_id" {
  description = "The user's own GCP project, where everything is created."
  type        = string
}

variable "region" {
  description = "Region of the cluster, bucket, Artifact Registry and Cloud NAT."
  type        = string
  default     = "us-central1"
}

variable "name" {
  description = "Short name that prefixes the cluster, repositories and service accounts."
  type        = string
  default     = "podserve"
}

# v0.4's levers (P06 D3, D4, D11, D15; docs/design/platform.md "The levers"): platform settings whose
# value reaches a model at its next render, since the pod's template changes. `podserve init` copies
# the outputs of the same meaning into the platform ConfigMap, so the validations are its rules.

variable "compile_cache" {
  description = "Keep vLLM's compile cache per cache key in the cache bucket; off, vLLM compiles at every start."
  type        = bool
  default     = true
}

variable "streamer_concurrency" {
  description = "Threads the Run:ai Model Streamer reads the weights with; 0 is vLLM's own default."
  type        = number
  default     = 16

  validation {
    condition     = var.streamer_concurrency == floor(var.streamer_concurrency) && var.streamer_concurrency >= 0 && var.streamer_concurrency <= 256
    error_message = "streamer_concurrency must be a whole number from 0 to 256."
  }
}

variable "cuda_graph_sizes" {
  description = "vLLM's CUDA graph capture sizes, ascending; none for vLLM's own 51 sizes."
  type        = list(number)
  default     = [1, 2, 4, 8, 16, 32, 48, 64, 96, 128, 192, 256, 384, 512]

  validation {
    condition     = alltrue([for i, s in var.cuda_graph_sizes : s == floor(s) && s > 0 && (i == 0 || s > var.cuda_graph_sizes[i - 1])])
    error_message = "cuda_graph_sizes must be whole numbers above 0, strictly ascending."
  }
}

variable "read_ahead" {
  description = "Read the image's small files before vLLM starts (the launcher's --read-ahead)."
  type        = bool
  default     = true
}

variable "pod_snapshots" {
  description = "Start a model's pods from a Pod snapshot of their first start (one GPU only). Off because the start that takes the snapshot runs slower (K34); a model can still ask with spec.snapshots."
  type        = bool
  default     = false
}

variable "operator_zone" {
  description = "Zone the operator's pod prefers; empty means the cluster's first zone, and no preference when the cluster has none."
  type        = string
  default     = ""
}
