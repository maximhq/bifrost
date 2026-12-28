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
  description = "Protect the database from terraform destroy. Set true once the deployment carries real traffic."
  type        = bool
  default     = false
}

# --- Access ---

variable "enforce_auth_on_inference" {
  description = "Require a virtual key on inference routes. Keep true while the service is public."
  type        = bool
  default     = true
}

variable "providers_config" {
  description = "Optional LLM provider configuration written to config.json. Leave null and add providers in the dashboard."
  type        = any
  default     = null
  sensitive   = true
}

# --- Compute ---

variable "min_instances" {
  description = "Minimum Cloud Run instances. 1 keeps the gateway warm; 0 scales to zero between requests."
  type        = number
  default     = 1
}

variable "max_instances" {
  description = "Maximum Cloud Run instances. Keep 1 for OSS: instances do not share live configuration."
  type        = number
  default     = 1
}

variable "cpu" {
  description = "CPU in millicores (1000 = 1 vCPU)."
  type        = number
  default     = 1000
}

variable "memory" {
  description = "Memory in MB."
  type        = number
  default     = 2048
}

variable "tags" {
  description = "Labels applied to every resource."
  type        = map(string)
  default     = { app = "bifrost" }
}

variable "allowed_cidr" {
  description = "Source range for the network firewall the module creates. It does not restrict the Cloud Run URL: a narrow value fails the plan unless ingress_cidr_enforced_by_caller is true. Use cloud_run_ingress and cloud_run_invoker_members to control who reaches the service."
  type        = string
  default     = "0.0.0.0/0"
}

variable "ingress_cidr_enforced_by_caller" {
  description = "Set to true with a narrow allowed_cidr to state that you enforce that range yourself (for example a load balancer in front with cloud_run_ingress = INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER)."
  type        = bool
  default     = false
}

variable "cloud_run_allow_unauthenticated" {
  description = "Grant allUsers roles/run.invoker, so anyone can call the URL without a Google identity; Bifrost authenticates these callers only while enforce_auth_on_inference is on (the default for a new deployment; an existing one keeps its stored value). True keeps the one-click stack public; false leaves only cloud_run_invoker_members."
  type        = bool
  default     = true
}

variable "cloud_run_ingress" {
  description = "Which networks can reach the service: INGRESS_TRAFFIC_ALL (default), INGRESS_TRAFFIC_INTERNAL_ONLY or INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER."
  type        = string
  default     = "INGRESS_TRAFFIC_ALL"
}

variable "cloud_run_invoker_members" {
  description = "IAM members granted roles/run.invoker, such as serviceAccount:caller@project.iam.gserviceaccount.com. Values must be known at plan time."
  type        = list(string)
  default     = []
}
