variable "project_id" {
  description = "GCP project ID."
  type        = string
}

variable "region" {
  description = "GCP region to deploy into."
  type        = string
  default     = "us-central1"
}

variable "image_tag" {
  description = "Bifrost Docker image tag."
  type        = string
  default     = "latest"
}

variable "image_digest" {
  description = "Image digest (sha256:<64 hex>). When set, the image is pinned as <image_repository>@<image_digest> and image_tag is ignored. Use the digest of the multi-arch index so every node architecture resolves."
  type        = string
  default     = null
  validation {
    condition     = var.image_digest == null || can(regex("^sha256:[0-9a-f]{64}$", var.image_digest))
    error_message = "image_digest must be null or sha256: followed by 64 lowercase hex characters."
  }
}

variable "name_prefix" {
  description = "Prefix for all resource names."
  type        = string
  default     = "bifrost"
}

# --- Config: file-based ---

variable "config_json_file" {
  description = "Path to a Bifrost config.json file. Variables below override matching keys."
  type        = string
  default     = null
}

# --- Config: variable-based overrides ---

variable "config_store" {
  description = "Config store configuration (type: sqlite/postgres)."
  type        = any
  default     = null
}

variable "logs_store" {
  description = "Logs store configuration (type: sqlite/postgres)."
  type        = any
  default     = null
}

variable "providers_config" {
  description = "LLM provider configurations (openai, anthropic, vertex, etc.)."
  type        = any
  default     = null
}

# --- Compute ---

variable "desired_count" {
  description = "Number of Kubernetes pods."
  type        = number
  default     = 1
}

variable "cpu" {
  description = "CPU in millicores for each pod."
  type        = number
  default     = 500
}

variable "memory" {
  description = "Memory in MB for each pod."
  type        = number
  default     = 1024
}

# --- Cluster ---

variable "create_cluster" {
  description = "Create a new GKE cluster. Set to false to use an existing cluster."
  type        = bool
  default     = true
}

variable "node_count" {
  description = "Number of nodes in the GKE node pool."
  type        = number
  default     = 3
}

variable "create_load_balancer" {
  description = "Create a public load balancer via Kubernetes Ingress (plain HTTP). Off by default: reach the dashboard with kubectl port-forward, or turn it on with a narrow allowed_cidr and TLS in front. Turning it off on an existing deployment removes its external IP on the next apply."
  type        = bool
  default     = false
}

variable "allowed_cidr" {
  description = "Source range allowed to reach Bifrost: the node firewall and a LoadBalancer Service. A narrow range with create_load_balancer fails at plan unless ingress_cidr_enforced_by_caller states that a Cloud Armor policy you attach to the Ingress backend enforces it."
  type        = string
  default     = "0.0.0.0/0"
}

variable "ingress_cidr_enforced_by_caller" {
  description = "Set to true when a Cloud Armor security policy you attach to the Ingress backend enforces a narrow allowed_cidr; the GCE Ingress has no source-range setting the module can write."
  type        = bool
  default     = false
}

# --- Autoscaling ---

variable "enable_autoscaling" {
  description = "Enable Horizontal Pod Autoscaler."
  type        = bool
  default     = false
}

variable "min_capacity" {
  description = "Minimum number of pods when autoscaling is enabled."
  type        = number
  default     = 1
}

variable "max_capacity" {
  description = "Maximum number of pods when autoscaling is enabled."
  type        = number
  default     = 10
}
