variable "project_id" {
  description = "GCP project ID."
  type        = string
}

variable "region" {
  description = "GCP region to deploy into."
  type        = string
  default     = "us-central1"
}

variable "image_repository" {
  description = "Bifrost image repository. Enterprise: the Artifact Registry path issued for your organization."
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

variable "kubeconfig_path" {
  description = "Kubeconfig the kubernetes provider reads. deploy/gke/deploy.sh writes it with gcloud container clusters get-credentials after the cluster exists."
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
  description = "Nodes in the node pool (per zone for a regional cluster)."
  type        = number
  default     = 1
}

variable "node_machine_type" {
  description = "Machine type for the node pool."
  type        = string
  default     = "e2-standard-2"
}

# --- Database ---

variable "database_instance_class" {
  description = "Cloud SQL tier."
  type        = string
  default     = "db-custom-1-3840"
}

variable "database_storage_gb" {
  description = "Cloud SQL disk size in GB."
  type        = number
  default     = 20
}

variable "database_deletion_protection" {
  description = "Enable Cloud SQL deletion protection."
  type        = bool
  default     = false
}

# --- Access ---

variable "enforce_auth_on_inference" {
  description = "Require a virtual key on inference routes. Keep true while the load balancer is public."
  type        = bool
  default     = true
}

variable "providers_config" {
  description = "Optional LLM provider configuration written to config.json."
  type        = any
  default     = null
  sensitive   = true
}

# --- Compute ---

variable "service_type" {
  description = "Kubernetes Service type for Bifrost. The default ClusterIP has no public address: reach the dashboard with the kubectl port-forward line the deploy script prints. LoadBalancer exposes a public TCP load balancer on plain HTTP; narrow allowed_cidr and put TLS in front before using it. Switching an existing deployment from LoadBalancer to ClusterIP removes its external IP on the next apply."
  type        = string
  default     = "ClusterIP"

  validation {
    condition     = contains(["ClusterIP", "LoadBalancer", "NodePort"], var.service_type)
    error_message = "service_type must be ClusterIP, LoadBalancer or NodePort."
  }
}

variable "allowed_cidr" {
  description = "CIDR allowed to reach the Bifrost Service (loadBalancerSourceRanges on the public load balancer) and the VPC ingress firewall rule. It does not restrict the GKE control plane endpoint; narrow this for production."
  type        = string
  default     = "0.0.0.0/0"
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
  description = "Labels applied to every resource."
  type        = map(string)
  default     = { app = "bifrost" }
}
