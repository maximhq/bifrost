# --- Bifrost ---
variable "service_name" {
  description = "Name for the Cloud Run service."
  type        = string
}

variable "config_json" {
  description = "Complete Bifrost config.json as a string."
  type        = string
  sensitive   = true
}

variable "image" {
  description = "Full Docker image reference (repository:tag)."
  type        = string
}

variable "container_port" {
  description = "Port the Bifrost container listens on."
  type        = number
}

variable "health_check_path" {
  description = "HTTP path for health checks."
  type        = string
}

# --- GCP ---
variable "project_id" {
  description = "GCP project ID."
  type        = string
}

variable "region" {
  description = "GCP region."
  type        = string
}

variable "name_prefix" {
  description = "Prefix for all resource names."
  type        = string
}

variable "tags" {
  description = "Labels to apply to all resources."
  type        = map(string)
}

variable "service_account" {
  description = "GCP service account email for the Cloud Run service."
  type        = string
}

variable "secret_id" {
  description = "Secret Manager secret ID containing config.json."
  type        = string
}

variable "secret_version" {
  description = "Secret Manager secret version for config.json."
  type        = string
}

# --- Networking ---
variable "vpc_id" {
  description = "VPC network self_link (used for VPC connector if needed)."
  type        = string
}

# --- Compute ---
variable "desired_count" {
  description = "Minimum number of Cloud Run instances."
  type        = number
}

variable "cpu" {
  description = "CPU allocation in millicores (e.g. 1000 = 1 vCPU)."
  type        = number
}

variable "memory" {
  description = "Memory allocation in MB."
  type        = number
}

# --- Scaling ---
variable "max_capacity" {
  description = "Maximum number of Cloud Run instances."
  type        = number
}

# --- Optional features ---
variable "create_load_balancer" {
  description = "Not read by Cloud Run, which serves its own HTTPS URL; kept for the shared platform interface. Public access is allow_unauthenticated."
  type        = bool
}

variable "allow_unauthenticated" {
  description = "Grant allUsers roles/run.invoker so anyone can call the service URL without a Google identity. Off by default: only the members in invoker_members (and project principals that hold run.invoker) can call it. Bifrost authenticates these callers only while enforce_auth_on_inference is on, the default for a new deployment; an existing deployment keeps its stored value, so check it first."
  type        = bool
  default     = false
  nullable    = false
}

variable "ingress" {
  description = "Which networks can reach the service: INGRESS_TRAFFIC_ALL, INGRESS_TRAFFIC_INTERNAL_ONLY or INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER."
  type        = string
  default     = "INGRESS_TRAFFIC_ALL"
  nullable    = false
  validation {
    condition     = contains(["INGRESS_TRAFFIC_ALL", "INGRESS_TRAFFIC_INTERNAL_ONLY", "INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER"], var.ingress)
    error_message = "ingress must be INGRESS_TRAFFIC_ALL, INGRESS_TRAFFIC_INTERNAL_ONLY or INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER."
  }
}

variable "invoker_members" {
  description = "IAM members granted roles/run.invoker on the service, such as serviceAccount:caller@project.iam.gserviceaccount.com or group:team@example.com. allUsers and allAuthenticatedUsers are refused here: name the principals that need access. allow_unauthenticated grants allUsers, which admits callers without a Google identity, and is only for a deliberately public service. Each member gets one grant keyed by the member, so a duplicate is one grant and removing, adding or reordering entries changes no other member's grant. The members must be known at plan time: a principal created in the same configuration needs an apply of its own first (or -target)."
  type        = list(string)
  default     = []
  nullable    = false
  validation {
    condition     = alltrue([for m in var.invoker_members : !contains(["allUsers", "allAuthenticatedUsers"], m)])
    error_message = "invoker_members cannot hold allUsers or allAuthenticatedUsers: name the principals that need access. allow_unauthenticated = true grants allUsers, which admits callers without a Google identity."
  }
}


variable "domain_name" {
  description = "Custom domain name for the service (optional)."
  type        = string
  default     = null
}

# --- Managed database and extra runtime environment ---
variable "cloud_sql_connection_name" {
  description = "Cloud SQL instance connection name to mount under /cloudsql. Null disables the mount."
  type        = string
  default     = null
}

variable "extra_environment" {
  description = "Additional plain environment variables for the Bifrost container (name/value)."
  type = list(object({
    name  = string
    value = string
  }))
  default = []
}

variable "extra_secret_environment" {
  description = "Additional environment variables sourced from Secret Manager (name/secret id). The latest version is used."
  type = list(object({
    name   = string
    secret = string
  }))
  default = []
}
