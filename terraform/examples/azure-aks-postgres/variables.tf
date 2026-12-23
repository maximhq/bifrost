variable "region" {
  description = "Azure region to deploy into."
  type        = string
  default     = "eastus"
}

variable "image_repository" {
  description = "Bifrost image repository. Enterprise: the registry path issued for your organization."
  type        = string
  default     = "maximhq/bifrost"
}

variable "image_tag" {
  description = "Bifrost image tag. Pin a released version for production."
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
  description = "Existing resource group to deploy into. Null creates <name_prefix>-rg."
  type        = string
  default     = null
}

variable "kubeconfig_path" {
  description = "Kubeconfig the kubernetes provider reads. deploy/aks/deploy.sh writes it with az aks get-credentials after the cluster exists."
  type        = string
  default     = "~/.kube/config"
}

variable "kubeconfig_context" {
  description = "Kubeconfig context to use. Null uses the current context."
  type        = string
  default     = null
}

# --- Cluster ---

variable "node_count" {
  description = "Nodes in the default node pool."
  type        = number
  default     = 2
}

variable "node_machine_type" {
  description = "VM size for the node pool."
  type        = string
  default     = "Standard_D2s_v3"
}

# --- Database ---

variable "database_instance_class" {
  description = "Flexible Server SKU."
  type        = string
  default     = "B_Standard_B1ms"
}

variable "database_storage_gb" {
  description = "Flexible Server storage in GB (minimum 32)."
  type        = number
  default     = 32
}

variable "database_deletion_protection" {
  description = "Put a CanNotDelete lock on the database."
  type        = bool
  default     = false
}

# --- Access ---

variable "enforce_auth_on_inference" {
  description = "Require a virtual key on inference routes. Keep true while the load balancer is public."
  type        = bool
  default     = true
}

variable "allowed_cidr" {
  description = "CIDR allowed to reach the Bifrost Service: applied as loadBalancerSourceRanges on the public load balancer and as the subnet NSG rule for the Service port. Narrow this for production."
  type        = string
  default     = "*"
}

variable "providers_config" {
  description = "Optional LLM provider configuration written to config.json."
  type        = any
  default     = null
  sensitive   = true
}

# --- Compute ---

variable "service_type" {
  description = "Kubernetes Service type for Bifrost. The default ClusterIP has no public address: reach the dashboard with the kubectl port-forward line the deploy script prints. LoadBalancer exposes a public Azure load balancer on plain HTTP; narrow allowed_cidr and put TLS in front before using it. Switching an existing deployment from LoadBalancer to ClusterIP removes its external IP on the next apply."
  type        = string
  default     = "ClusterIP"

  validation {
    condition     = contains(["ClusterIP", "LoadBalancer", "NodePort"], var.service_type)
    error_message = "service_type must be ClusterIP, LoadBalancer or NodePort."
  }
}

variable "cpu" {
  description = "CPU request in millicores."
  type        = number
  default     = 1000
}

variable "memory" {
  description = "Memory request in MB."
  type        = number
  default     = 2048
}

variable "tags" {
  description = "Tags applied to every resource."
  type        = map(string)
  default     = { app = "bifrost" }
}

variable "network_policy" {
  description = "AKS network policy engine (azure or calico). null sends none. Turning it on for a cluster that has none updates it in place. WARNING: changing or removing a policy the cluster already has replaces the cluster, with its nodes and workloads; check the plan before applying."
  type        = string
  default     = null
}
