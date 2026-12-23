# --- Infrastructure ---
variable "name_prefix" {
  description = "Prefix for all resource names."
  type        = string
}

variable "region" {
  description = "Azure region."
  type        = string
}

variable "resource_group_name" {
  description = "Azure resource group name."
  type        = string
}

variable "tags" {
  description = "Tags to apply to all resources."
  type        = map(string)
}

# --- Bifrost config ---
variable "config_json" {
  description = "Complete Bifrost config.json as a string."
  type        = string
  sensitive   = true
}

# --- Image ---
variable "image" {
  description = "Full Docker image reference (repository:tag)."
  type        = string
}

# --- Container ---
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

# --- Compute ---
variable "desired_count" {
  description = "Number of K8s pod replicas."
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
  description = "Subnet IDs for the AKS cluster."
  type        = list(string)
}

# --- Optional features ---
variable "create_load_balancer" {
  description = "Create a Kubernetes Ingress for external access."
  type        = bool
}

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

variable "domain_name" {
  description = "Custom domain name for the Ingress (optional)."
  type        = string
  default     = null
}

# --- K8s-specific ---
variable "create_cluster" {
  description = "Create a new AKS cluster. Set to false to use an existing cluster."
  type        = bool
}

variable "kubernetes_namespace" {
  description = "Kubernetes namespace to deploy into."
  type        = string
}

variable "node_count" {
  description = "Number of nodes in the AKS default node pool."
  type        = number
}

variable "node_machine_type" {
  description = "VM size for AKS nodes (e.g. Standard_D2s_v3)."
  type        = string
  default     = null
}

variable "volume_size_gb" {
  description = "Persistent volume size in GB for SQLite storage."
  type        = number
}

# --- Identity ---
variable "identity_id" {
  description = "User assigned identity resource ID for the AKS cluster identity_ids block (ARM resource path)."
  type        = string
}

variable "identity_principal_id" {
  description = "Object ID (UUID) of the user assigned identity, used as principal_id in RBAC role assignments."
  type        = string
}

variable "create_subnet_role" {
  description = "Whether to create the Network Contributor role assignment on the subnet. Must be a plan-time-known bool (not derived from computed subnet IDs)."
  type        = bool
  default     = false
}

variable "api_server_authorized_ip_ranges" {
  description = "IP ranges authorized to access the AKS API server."
  type        = list(string)
  default     = ["0.0.0.0/0"]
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

variable "ingress_cidr_enforced_by_caller" {
  description = "Set to true when allowed_cidr is narrow and you enforce it yourself: the module writes no ingress-nginx allowlist (for a controller that sees node addresses, or one other than ingress-nginx) and accepts a service tag on the Ingress."
  type        = bool
  default     = false
  nullable    = false
}

variable "allowed_cidr" {
  description = "Source range allowed to reach a LoadBalancer Service (loadBalancerSourceRanges; a service tag is left to the subnet NSG) and the Ingress (the ingress-nginx allowlist annotation; a service tag fails the plan unless ingress_cidr_enforced_by_caller). * and 0.0.0.0/0 mean no restriction; ::/0 stays an IPv6 source range on the Service and writes no allowlist on the Ingress; a bare address is written as a /32 or /128."
  type        = string
  default     = "0.0.0.0/0"
  nullable    = false
  validation {
    condition     = var.allowed_cidr == "*" || can(cidrhost(var.allowed_cidr, 0)) || can(cidrhost("${var.allowed_cidr}/32", 0)) || can(cidrhost("${var.allowed_cidr}/128", 0)) || can(regex("^[A-Za-z][A-Za-z0-9]*([.-][A-Za-z0-9]+)*$", var.allowed_cidr))
    error_message = "allowed_cidr must be *, an IPv4 or IPv6 CIDR block or address, or (Azure only) a service tag such as Internet."
  }
}

variable "network_policy" {
  description = "AKS only. Kubernetes network policy engine for a cluster the module creates: azure or calico. null (the default) sends none. Turning it on for a cluster that has none updates the cluster in place; changing or removing a policy the cluster already has replaces the cluster, with its nodes and workloads, so check the plan before applying."
  type        = string
  default     = null
  validation {
    condition     = var.network_policy == null ? true : contains(["azure", "calico"], var.network_policy)
    error_message = "network_policy must be null, \"azure\" or \"calico\"."
  }
}
