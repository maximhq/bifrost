# --- Bifrost ---
variable "service_name" {
  description = "Name for the Bifrost Kubernetes service/deployment."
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

variable "ingress_path" {
  description = "Path prefix the ingress routes to Bifrost; \"/\" owns the whole host. Match server.base_path when serving under a prefix."
  type        = string
  default     = "/"
}

# --- Naming ---
variable "name_prefix" {
  description = "Prefix for all resource names."
  type        = string
}

variable "tags" {
  description = "Labels to apply to all resources."
  type        = map(string)
}

# --- Compute ---
variable "desired_count" {
  description = "Number of pod replicas."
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

# --- Kubernetes ---
variable "kubernetes_namespace" {
  description = "Kubernetes namespace to deploy into."
  type        = string
}

variable "volume_size_gb" {
  description = "Persistent volume claim size in GB."
  type        = number
}

variable "storage_class_name" {
  description = "Kubernetes StorageClass name for dynamic PVC provisioning (e.g. standard, gp2, premium-rwo)."
  type        = string
  default     = "standard"
}

# --- Optional features ---
variable "create_load_balancer" {
  description = "Create a Kubernetes Ingress resource."
  type        = bool
}

variable "enable_autoscaling" {
  description = "Enable Horizontal Pod Autoscaler."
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
  description = "Custom domain name for the Ingress host rule (optional)."
  type        = string
  default     = null
}

# --- Ingress ---
variable "ingress_class_name" {
  description = "Ingress class name (e.g. nginx, traefik, haproxy)."
  type        = string
  default     = "nginx"
}

variable "ingress_annotations" {
  description = "Annotations to add to the Ingress resource."
  type        = map(string)
  default     = {}
}

variable "allowed_cidr" {
  description = "Source range allowed to reach the Ingress. Narrower than 0.0.0.0/0, ::/0 or *, it sets the ingress-nginx annotation nginx.ingress.kubernetes.io/whitelist-source-range on an Ingress of class nginx; any other class needs ingress_cidr_enforced_by_caller. The allowlist compares the address the controller sees, so behind a load balancer the controller Service needs externalTrafficPolicy: Local or proxy protocol. The allowlist is only as strong as the controller's real-IP settings: with use-forwarded-headers or a wide proxy-real-ip-cidr it takes the client address from X-Forwarded-For, so forwarded headers from the internet must not be trusted. *, 0.0.0.0/0 and ::/0 mean no restriction; a service tag fails the plan on an Ingress the module narrows."
  type        = string
  default     = "0.0.0.0/0"
  nullable    = false
  validation {
    condition     = var.allowed_cidr == "*" || can(cidrhost(var.allowed_cidr, 0)) || can(cidrhost("${var.allowed_cidr}/32", 0)) || can(cidrhost("${var.allowed_cidr}/128", 0)) || can(regex("^[A-Za-z][A-Za-z0-9]*([.-][A-Za-z0-9]+)*$", var.allowed_cidr))
    error_message = "allowed_cidr must be *, an IPv4 or IPv6 CIDR block or address, or (Azure only) a service tag such as Internet."
  }
}

variable "ingress_cidr_enforced_by_caller" {
  description = "Set to true when allowed_cidr is narrow on an Ingress class other than nginx, or on a class named nginx that is not ingress-nginx (the F5 NGINX controller ignores the annotation), to state that your own ingress_annotations or the controller enforce the range. Without it a plan with another class fails."
  type        = bool
  default     = false
  nullable    = false
}

