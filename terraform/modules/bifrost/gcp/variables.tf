# --- Deployment target ---
variable "service" {
  description = "GCP service to deploy on (gke or cloud-run)."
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

# --- GCP project ---
variable "project_id" {
  description = "GCP project ID."
  type        = string
}

# --- Infrastructure ---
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

# --- Compute ---
variable "desired_count" {
  description = "Number of replicas (K8s pods / Cloud Run instances)."
  type        = number
}

variable "cpu" {
  description = "CPU allocation (K8s: millicores, Cloud Run: vCPUs as millicores)."
  type        = number
}

variable "memory" {
  description = "Memory allocation in MB."
  type        = number
}

# --- Networking ---
variable "allowed_cidr" {
  description = "Source range allowed to reach the service: the node firewall and a GKE LoadBalancer Service. It does not reach Cloud Run: a narrow range there fails the plan unless ingress_cidr_enforced_by_caller is set. A GKE Ingress is not narrowed by it: with create_load_balancer and a narrow range the plan fails unless ingress_cidr_enforced_by_caller states that a Cloud Armor policy you attach enforces it. * means every source and is written as 0.0.0.0/0; ::/0 stays the IPv6 range it names in the firewall and on a LoadBalancer Service, and is open only for the Ingress; a bare address is written as a /32 or /128. Service tags are refused."
  type        = string
  default     = "0.0.0.0/0"
  nullable    = false
  validation {
    condition     = var.allowed_cidr == "*" || can(cidrhost(var.allowed_cidr, 0)) || can(cidrnetmask("${var.allowed_cidr}/32")) || can(cidrhost("${var.allowed_cidr}/128", 0))
    error_message = "allowed_cidr must be * or an IPv4 or IPv6 CIDR block or address; a service tag applies only on Azure."
  }
}

variable "ingress_cidr_enforced_by_caller" {
  description = "Set to true when allowed_cidr is narrow and you enforce it yourself: on GKE with create_load_balancer, a Cloud Armor security policy you attach to the Ingress backend (the GCE Ingress has no source-range setting the module can write); on Cloud Run, which allowed_cidr does not reach, a load balancer of yours in front that enforces it (for example with a Cloud Armor policy), with the service's ingress limited to internal and Cloud Load Balancing, which blocks direct internet access to the run.app URL (internal sources that setting admits, such as VPC, Shared VPC, VPN or Interconnect networks, can still reach the URL directly and skip the load balancer's policy) (ingress settings and invoker IAM do not filter by source address). Without it such a plan fails."
  type        = bool
  default     = false
  nullable    = false
}

variable "gke_master_authorized_cidr" {
  description = "GKE only. CIDR block allowed to reach the cluster's control-plane endpoint."
  type        = string
  default     = "0.0.0.0/0"
  nullable    = false
  validation {
    condition     = can(cidrnetmask(var.gke_master_authorized_cidr))
    error_message = "gke_master_authorized_cidr must be an IPv4 CIDR block such as 203.0.113.0/24."
  }
}

variable "existing_vpc_id" {
  description = "Existing VPC network self_link. If null, a new VPC will be created."
  type        = string
  default     = null
}

variable "existing_subnet_ids" {
  description = "Existing subnet self_links. If null, new subnets will be created. Must be provided together with existing_vpc_id."
  type        = list(string)
  default     = null

  validation {
    # Terraform evaluates both operands of ||, so length(null) must never run.
    condition     = var.existing_subnet_ids == null ? true : length(var.existing_subnet_ids) > 0
    error_message = "existing_subnet_ids must be null or a non-empty list."
  }
}

# --- Optional features ---
variable "create_load_balancer" {
  description = "GKE: create an Ingress in front of the Service. Not read by Cloud Run, which serves its own HTTPS URL; public Cloud Run access is cloud_run_allow_unauthenticated."
  type        = bool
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

variable "domain_name" {
  description = "Custom domain name for the service (optional)."
  type        = string
  default     = null
}

# --- K8s-specific (GKE) ---
variable "create_cluster" {
  description = "Create a new GKE cluster. Set to false to use an existing cluster."
  type        = bool
}

variable "kubernetes_namespace" {
  description = "Kubernetes namespace to deploy into."
  type        = string
}

variable "node_count" {
  description = "Number of nodes in the GKE node pool."
  type        = number
}

variable "node_machine_type" {
  description = "Machine type for GKE nodes (e.g. e2-standard-4)."
  type        = string
  default     = null
}

variable "volume_size_gb" {
  description = "Persistent volume size in GB for SQLite storage."
  type        = number
}

# --- Managed database and generated secrets (Cloud Run only) ---
variable "create_database" {
  description = "Provision a Cloud SQL PostgreSQL 16 instance and wire PG_* into the Cloud Run service over the Cloud SQL unix socket."
  type        = bool
  default     = false
}

variable "database_name" {
  description = "Database name created on the Cloud SQL instance."
  type        = string
  default     = "bifrost"
}

variable "database_user" {
  description = "Application user created on the Cloud SQL instance."
  type        = string
  default     = "bifrost"
}

variable "database_instance_class" {
  description = "Cloud SQL tier. Defaults to db-custom-1-3840 (1 vCPU, 3.75 GB)."
  type        = string
  default     = null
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

variable "generate_secrets" {
  description = "Generate BIFROST_ENCRYPTION_KEY and BIFROST_SETUP_TOKEN in Secret Manager and inject them into the Cloud Run service."
  type        = bool
  default     = false
}

variable "setup_token" {
  description = "Bootstrap token for the first admin account. The root bifrost module inserts this value into config_json automatically; direct callers of this sub-module must include it in config_json themselves — this sub-module does not modify config_json. When set, no token is generated or stored in Secret Manager. When null and generate_secrets is true, a token is generated, stored in Secret Manager as BIFROST_SETUP_TOKEN, and returned in the output."
  type        = string
  default     = null
  sensitive   = true
}

variable "service_type" {
  description = "Kubernetes Service type for GKE (ClusterIP, LoadBalancer, NodePort)."
  type        = string
  default     = "ClusterIP"
}

variable "create_private_services_connection" {
  description = "Create the private services connection (VPC peering range + servicenetworking connection) required for Cloud SQL on GKE. Set to false when the VPC already has a peering to servicenetworking.googleapis.com; GCP allows only one per VPC and returns an error if a second is created."
  type        = bool
  default     = true
}

variable "cloud_run_allow_unauthenticated" {
  description = "Cloud Run only. Grant allUsers roles/run.invoker so anyone can call the service URL without a Google identity. Off by default: only the members in cloud_run_invoker_members (and project principals that hold run.invoker) can call it. Bifrost authenticates these callers only while enforce_auth_on_inference is on, the default for a new deployment; an existing deployment keeps its stored value, so check it first."
  type        = bool
  default     = false
  nullable    = false
}

variable "cloud_run_ingress" {
  description = "Cloud Run only. Which networks can reach the service: INGRESS_TRAFFIC_ALL, INGRESS_TRAFFIC_INTERNAL_ONLY or INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER."
  type        = string
  default     = "INGRESS_TRAFFIC_ALL"
  nullable    = false
  validation {
    condition     = contains(["INGRESS_TRAFFIC_ALL", "INGRESS_TRAFFIC_INTERNAL_ONLY", "INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER"], var.cloud_run_ingress)
    error_message = "cloud_run_ingress must be INGRESS_TRAFFIC_ALL, INGRESS_TRAFFIC_INTERNAL_ONLY or INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER."
  }
}

variable "cloud_run_invoker_members" {
  description = "Cloud Run only. IAM members granted roles/run.invoker on the service, such as serviceAccount:caller@project.iam.gserviceaccount.com or group:team@example.com. allUsers and allAuthenticatedUsers are refused here: name the principals that need access. cloud_run_allow_unauthenticated grants allUsers, which admits callers without a Google identity, and is only for a deliberately public service. Each member gets one grant keyed by the member, so a duplicate is one grant and removing, adding or reordering entries changes no other member's grant. The members must be known at plan time: a principal created in the same configuration needs an apply of its own first (or -target)."
  type        = list(string)
  default     = []
  nullable    = false
  validation {
    condition     = alltrue([for m in var.cloud_run_invoker_members : !contains(["allUsers", "allAuthenticatedUsers"], m)])
    error_message = "cloud_run_invoker_members cannot hold allUsers or allAuthenticatedUsers: name the principals that need access. cloud_run_allow_unauthenticated = true grants allUsers, which admits callers without a Google identity."
  }
}
