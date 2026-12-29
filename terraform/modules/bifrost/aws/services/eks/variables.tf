# =============================================================================
# AWS EKS Service Module — Variables
# =============================================================================

# --- Infrastructure ---

variable "name_prefix" {
  description = "Prefix for all resource names."
  type        = string
}

variable "region" {
  description = "AWS region."
  type        = string
}

variable "tags" {
  description = "Tags to apply to all resources."
  type        = map(string)
}

# --- Container ---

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

variable "ingress_path" {
  description = "Path prefix the ingress routes to Bifrost; \"/\" owns the whole host. Match server.base_path when serving under a prefix."
  type        = string
  default     = "/"
}

# --- Bifrost config ---

variable "config_json" {
  description = "Complete Bifrost config.json as a string, stored as a Kubernetes secret."
  type        = string
  sensitive   = true
}

# --- Compute ---

variable "desired_count" {
  description = "Number of Kubernetes pod replicas."
  type        = number
}

variable "cpu" {
  description = "CPU allocation in millicores (e.g. 500)."
  type        = number
}

variable "memory" {
  description = "Memory allocation in MB."
  type        = number
}

# --- Networking ---

variable "subnet_ids" {
  description = "Subnet IDs for the EKS cluster."
  type        = list(string)
}

variable "security_group_ids" {
  description = "Security group IDs for the EKS cluster."
  type        = list(string)
}

# --- EKS cluster ---

variable "create_cluster" {
  description = "Create a new EKS cluster. Set to false to use an existing cluster."
  type        = bool
}

variable "kubernetes_namespace" {
  description = "Kubernetes namespace to deploy into."
  type        = string
}

variable "node_count" {
  description = "Number of nodes in the EKS node group."
  type        = number
}

variable "node_machine_type" {
  description = "EC2 instance type for EKS nodes (e.g. t3.medium)."
  type        = string
  default     = null
}

variable "volume_size_gb" {
  description = "Persistent volume size in GB for SQLite storage."
  type        = number
}

# --- Load balancer ---

variable "create_load_balancer" {
  description = "Create an AWS Load Balancer Controller ingress."
  type        = bool
}

# --- Autoscaling ---

variable "enable_autoscaling" {
  description = "Enable horizontal pod autoscaling."
  type        = bool
}

variable "min_capacity" {
  description = "Minimum number of replicas when autoscaling is enabled."
  type        = number
}

variable "max_capacity" {
  description = "Maximum number of replicas when autoscaling is enabled."
  type        = number
}

variable "autoscaling_cpu_threshold" {
  description = "Target CPU utilization percentage for autoscaling."
  type        = number
}

variable "autoscaling_memory_threshold" {
  description = "Target memory utilization percentage for autoscaling."
  type        = number
}

# --- Domain ---

variable "domain_name" {
  description = "Custom domain name for the service (optional). When set, a Kubernetes Ingress is created."
  type        = string
  default     = null
}

variable "certificate_arn" {
  description = "ACM certificate ARN for HTTPS on the ALB. Required when using HTTPS."
  type        = string
  default     = null
}

# --- Extra runtime environment and exposure ---
variable "extra_environment" {
  description = "Additional plain environment variables for the Bifrost container."
  type        = map(string)
  default     = {}
}

variable "extra_secret_environment" {
  description = "Additional environment variables stored in a Kubernetes Secret and injected by key."
  type        = map(string)
  default     = {}
  sensitive   = true
}

variable "service_type" {
  description = "Kubernetes Service type for Bifrost. LoadBalancer provisions a cloud load balancer with a public address."
  type        = string
  default     = "ClusterIP"
  validation {
    condition     = contains(["ClusterIP", "LoadBalancer", "NodePort"], var.service_type)
    error_message = "service_type must be ClusterIP, LoadBalancer or NodePort"
  }
}

variable "allowed_cidr" {
  description = "CIDR allowed to reach a LoadBalancer Service; 0.0.0.0/0 or * leaves loadBalancerSourceRanges unset."
  type        = string
  default     = "0.0.0.0/0"
}

variable "endpoint_public_access" {
  description = "Whether the managed EKS cluster's API endpoint is reachable from the internet. Private endpoint access stays on either way; with false, Terraform and kubectl must run from inside the VPC (or a network peered or connected to it). Ignored when create_cluster is false."
  type        = bool
  default     = true
  nullable    = false
}

variable "public_access_cidrs" {
  description = "IPv4 CIDR blocks allowed to reach the managed EKS cluster's public API endpoint. null keeps the EKS default (0.0.0.0/0). Used only when endpoint_public_access is true and create_cluster is true."
  type        = list(string)
  default     = null
  validation {
    condition = var.public_access_cidrs == null ? true : (
      length(var.public_access_cidrs) > 0 && alltrue([
        for c in var.public_access_cidrs :
        can(regex("^[0-9]{1,3}(\\.[0-9]{1,3}){3}/[0-9]{1,2}$", c)) && try(cidrhost(c, 0) == split("/", c)[0], false)
      ])
    )
    error_message = "public_access_cidrs must be null or a non-empty list of IPv4 network CIDR blocks with a prefix length and no host bits set, such as 203.0.113.0/24 or 198.51.100.7/32."
  }
}
