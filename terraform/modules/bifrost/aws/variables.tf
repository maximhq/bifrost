# --- Deployment target ---
variable "service" {
  description = "AWS service to deploy on (ecs or eks)."
  type        = string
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

variable "ingress_path" {
  description = "Path prefix the Kubernetes ingress routes to Bifrost; \"/\" owns the whole host."
  type        = string
  default     = "/"
}

variable "health_check_path" {
  description = "HTTP path for health checks."
  type        = string
}

# --- Infrastructure ---
variable "region" {
  description = "AWS region."
  type        = string
}

variable "name_prefix" {
  description = "Prefix for all resource names."
  type        = string
}

variable "tags" {
  description = "Tags to apply to all resources."
  type        = map(string)
}

# --- Compute ---
variable "desired_count" {
  description = "Number of replicas (ECS tasks / K8s pods)."
  type        = number
}

variable "cpu" {
  description = "CPU allocation (ECS: CPU units 256-4096, K8s: millicores)."
  type        = number
}

variable "memory" {
  description = "Memory allocation in MB."
  type        = number
}

# --- Networking ---
variable "existing_vpc_id" {
  description = "Existing VPC ID. If null, a new VPC will be created."
  type        = string
  default     = null
}

variable "existing_subnet_ids" {
  description = "Existing subnet IDs. If null, new subnets will be created."
  type        = list(string)
  default     = null

  validation {
    # Terraform evaluates both operands of ||, so length(null) must never run.
    condition     = var.existing_subnet_ids == null ? true : length(var.existing_subnet_ids) > 0
    error_message = "existing_subnet_ids must be null or a non-empty list."
  }
}

variable "allowed_cidr" {
  description = "Source range allowed to reach the service: the security groups (cidr_ipv4 or cidr_ipv6 by family), and on EKS the LoadBalancer Service's loadBalancerSourceRanges and the ALB's inbound-cidrs (an IPv6 range needs a dualstack ALB). * means every source and is written as 0.0.0.0/0; ::/0 stays the IPv6 range it names; a bare address is written as a /32 or /128. An IPv6 range is refused on ECS (its load balancer and tasks are IPv4) and on the subnets the module creates (IPv4 only). Service tags are refused."
  type        = string
  default     = "0.0.0.0/0"
  nullable    = false
  validation {
    condition     = var.allowed_cidr == "*" || can(cidrhost(var.allowed_cidr, 0)) || can(cidrnetmask("${var.allowed_cidr}/32")) || can(cidrhost("${var.allowed_cidr}/128", 0))
    error_message = "allowed_cidr must be * or an IPv4 or IPv6 CIDR block or address; a service tag applies only on Azure."
  }
}

variable "ingress_cidr_enforced_by_caller" {
  description = "EKS only. Set to true when allowed_cidr is narrow and you enforce it on the ALB yourself (for example with your own security groups in ingress_annotations, which make the controller ignore inbound-cidrs). The module then writes no inbound-cidrs; without it such a plan fails."
  type        = bool
  default     = false
  nullable    = false
}

variable "existing_security_group_ids" {
  description = "Existing security group IDs. If null, a new one will be created."
  type        = list(string)
  default     = null
}

# --- Optional features ---
variable "create_load_balancer" {
  description = "Create an Application Load Balancer."
  type        = bool
}

variable "assign_public_ip" {
  description = "Assign a public IP to the ECS Fargate task. Set to false for private subnet deployments."
  type        = bool
  default     = true
}

variable "enable_autoscaling" {
  description = "Enable autoscaling for the service."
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

variable "secret_recovery_window_days" {
  description = "Number of days to retain deleted secrets before permanent deletion. Defaults to 7 so the encryption key is recoverable as long as a final RDS snapshot may be needed. Set to 0 only for dev/testing environments where secrets can be force-deleted immediately."
  type        = number
  default     = 7
}

variable "domain_name" {
  description = "Custom domain name for the service (optional)."
  type        = string
  default     = null
}

variable "certificate_arn" {
  description = "ACM certificate ARN for HTTPS: the ALB Ingress (EKS), or the ALB's HTTPS listener (ECS, only when ecs_enable_https is true)."
  type        = string
  default     = null
}

# --- K8s-specific (EKS) ---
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

# --- Managed database and generated secrets (ECS only) ---
variable "create_database" {
  description = "Provision an RDS PostgreSQL 16 instance and wire PG_* into the ECS task."
  type        = bool
  default     = false
}

variable "database_name" {
  description = "Database name created on the RDS instance."
  type        = string
  default     = "bifrost"
}

variable "database_user" {
  description = "Master user created on the RDS instance."
  type        = string
  default     = "bifrost"
}

variable "database_instance_class" {
  description = "RDS instance class. Defaults to db.t4g.small."
  type        = string
  default     = null
}

variable "database_storage_gb" {
  description = "RDS allocated storage in GB."
  type        = number
  default     = 20
}

variable "database_deletion_protection" {
  description = "Enable RDS deletion protection. Flip it back to false and apply before terraform destroy."
  type        = bool
  default     = false
}

variable "database_skip_final_snapshot" {
  description = "Skip the final RDS snapshot on destroy. Set false to keep one named <name_prefix>-db-final; that name must not already exist, so delete or rename the previous snapshot before destroying again."
  type        = bool
  default     = true
}

variable "generate_secrets" {
  description = "Generate BIFROST_ENCRYPTION_KEY and BIFROST_SETUP_TOKEN in Secrets Manager and inject them into the ECS task."
  type        = bool
  default     = false
}

variable "setup_token" {
  description = "Bootstrap token for the first admin account. When set, it is used as-is in config_json and no token is generated or stored in Secrets Manager. When null and generate_secrets is true, a token is generated, stored in Secrets Manager as BIFROST_SETUP_TOKEN, and returned in the output."
  type        = string
  default     = null
  sensitive   = true
}

variable "service_type" {
  description = "Kubernetes Service type for EKS (ClusterIP, LoadBalancer, NodePort)."
  type        = string
  default     = "ClusterIP"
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

variable "ecs_enable_https" {
  description = "ECS only. Add an HTTPS listener on port 443 to the ALB with certificate_arn, add a rule that redirects every request on port 80 to it, admit allowed_cidr on 443, and build service_url and health_check_url from ecs_https_hostname. Requires a non-blank certificate_arn (it may be created in the same apply), ecs_https_hostname and create_load_balancer. Caller-supplied security groups are not changed and must admit 443 themselves."
  type        = bool
  default     = false
  nullable    = false
}

variable "ecs_https_hostname" {
  description = "ECS only. Bare DNS name covered by certificate_arn that points at the ALB (a CNAME or alias record you manage to the alb_dns_name output); the port 80 redirect and the HTTPS service URLs use it when ecs_enable_https is true."
  type        = string
  default     = null
  validation {
    condition     = var.ecs_https_hostname == null ? true : can(regex("^([A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?\\.)+[A-Za-z]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$", var.ecs_https_hostname))
    error_message = "ecs_https_hostname must be null or a bare DNS name such as bifrost.example.com: no scheme, port, path, wildcard or whitespace."
  }
}

variable "restrict_load_balancer_egress" {
  description = "ECS only. Scope the egress of the ALB security group the module creates to the task security group on container_port (requests and target health checks) instead of all traffic to anywhere. Has no effect on caller-supplied security groups."
  type        = bool
  default     = false
  nullable    = false
}

variable "ingress_annotations" {
  description = "EKS only. Annotations added to the ALB Ingress (create_load_balancer); see the eks module."
  type        = map(string)
  default     = {}
  nullable    = false
}
