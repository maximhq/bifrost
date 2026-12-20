variable "region" {
  description = "Azure region to deploy into."
  type        = string
  default     = "eastus"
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

variable "resource_group_name" {
  description = "Azure resource group name. If null, a new one will be created."
  type        = string
  default     = null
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
  description = "LLM provider configurations (openai, anthropic, azure, etc.)."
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
  description = "Create a new AKS cluster. Set to false to use an existing cluster."
  type        = bool
  default     = true
}

variable "node_count" {
  description = "Number of nodes in the AKS node pool."
  type        = number
  default     = 3
}

variable "create_load_balancer" {
  description = "Create a public load balancer via Kubernetes Ingress (plain HTTP). Off by default: reach the dashboard with kubectl port-forward, or turn it on with a narrow allowed_cidr and TLS in front. Turning it off on an existing deployment removes the Bifrost Ingress on the next apply; the ingress controller you installed, and its load balancer, stay."
  type        = bool
  default     = false
}

variable "domain_name" {
  description = "Host name the Ingress answers for. The Ingress is created only when create_load_balancer is true and this is set."
  type        = string
  default     = null
}

variable "ingress_cidr_enforced_by_caller" {
  description = "Set to true when allowed_cidr is narrow and you enforce it on the Ingress yourself: the module then writes no ingress-nginx allowlist and accepts a service tag there. Use it when the controller sees node addresses (externalTrafficPolicy: Cluster) or allowed_cidr is a service tag; you are then responsible for admitting only that range, for example with your own NSG or controller policy."
  type        = bool
  default     = false
}

variable "allowed_cidr" {
  description = "Source range allowed to reach Bifrost: the subnet NSG, a LoadBalancer Service, and on the Ingress (create_load_balancer) the ingress-nginx allowlist annotation."
  type        = string
  default     = "0.0.0.0/0"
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

variable "network_policy" {
  description = "AKS network policy engine (azure or calico). null sends none. Turning it on for a cluster that has none updates it in place. WARNING: changing or removing a policy the cluster already has replaces the cluster, with its nodes and workloads; check the plan before applying."
  type        = string
  default     = null
}
