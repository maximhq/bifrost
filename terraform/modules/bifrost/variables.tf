# --- Deployment target ---
variable "cloud_provider" {
  description = "Cloud provider to deploy on"
  type        = string
  validation {
    condition     = contains(["aws", "gcp", "azure", "kubernetes"], var.cloud_provider)
    error_message = "cloud_provider must be one of: aws, gcp, azure, kubernetes"
  }
}

variable "service" {
  description = "Cloud service to deploy on. AWS: ecs, eks. GCP: gke, cloud-run. Azure: aks, aci. Kubernetes: deployment."
  type        = string
  validation {
    condition     = contains(["ecs", "eks", "gke", "cloud-run", "aks", "aci", "deployment"], var.service)
    error_message = "service must be one of: ecs, eks, gke, cloud-run, aks, aci, deployment"
  }
}

# --- Config: bring your own ---
variable "config_json" {
  description = "Complete Bifrost config.json as a string. Can be combined with individual config variables (variables override matching keys)."
  type        = string
  default     = null
  sensitive   = true
}

variable "config_json_file" {
  description = "Path to a Bifrost config.json file. Can be combined with individual config variables (variables override matching keys)."
  type        = string
  default     = null
}

variable "schema_url" {
  description = "Schema location written to config.json $schema. Override for isolated deployments that mirror the Bifrost schema internally. Accepts an HTTP(S) URL, file:// URL, or filesystem path. When null, an existing $schema in config_json/config_json_file is preserved, otherwise the public Bifrost schema URL is injected."
  type        = string
  default     = null
}

# --- Config: individual sections (each mirrors a top-level property from config.schema.json) ---
variable "encryption_key" {
  description = "Encryption key for sensitive data. Accepts any string; a secure 32-byte AES-256 key will be derived using Argon2id KDF."
  type        = string
  default     = null
  sensitive   = true
}

variable "auth_config" {
  description = "Authentication configuration (admin_username, admin_password, is_enabled, disable_auth_on_inference)."
  type        = any
  default     = null
  sensitive   = true
}

variable "client" {
  description = "Client configuration (initial_pool_size, allowed_origins, enable_logging, max_request_body_size_mb, etc.)."
  type        = any
  default     = null
}

variable "framework" {
  description = "Framework configuration (pricing)."
  type        = any
  default     = null
}

variable "providers_config" {
  description = "LLM provider configurations (openai, anthropic, bedrock, azure, vertex, mistral, ollama, groq, gemini, openrouter, sgl, parasail, perplexity, elevenlabs, cerebras, huggingface)."
  type        = any
  default     = null
  sensitive   = true
}

variable "governance" {
  description = "Governance configuration (budgets, rate_limits, customers, teams, virtual_keys). Model routers are the top-level model_routers section: pass them through config_json or config_json_file."
  type        = any
  default     = null
}

variable "mcp" {
  description = "MCP configuration (client_configs, tool_manager_config)."
  type        = any
  default     = null
}

variable "vector_store" {
  description = "Vector store configuration (enabled, type: weaviate/redis/qdrant/pinecone/chromem/pgvector, config)."
  type        = any
  default     = null
}

variable "config_store" {
  description = "Config store configuration (enabled, type: sqlite/postgres, config)."
  type        = any
  default     = null
}

variable "logs_store" {
  description = "Logs store configuration (enabled, type: sqlite/postgres, config)."
  type        = any
  default     = null
}

variable "cluster_config" {
  description = "Cluster mode configuration (enabled, peers, gossip, discovery)."
  type        = any
  default     = null
}

variable "scim_config" {
  description = "SCIM/SSO configuration (enabled, provider: okta/entra, config)."
  type        = any
  default     = null
  sensitive   = true
}

variable "load_balancer_config" {
  description = "Intelligent load balancer configuration (enabled, tracker_config, bootstrap)."
  type        = any
  default     = null
}

variable "guardrails_config" {
  description = "Guardrails configuration (guardrail_rules, guardrail_providers)."
  type        = any
  default     = null
}

variable "plugins" {
  description = "Plugins configuration. Array of plugin objects (telemetry, logging, governance, maxim, semantic_cache, otel, datadog)."
  type        = any
  default     = null
}

variable "audit_logs" {
  description = "Audit logs configuration (disabled, hmac_key)."
  type        = any
  default     = null
}

variable "websocket" {
  description = "WebSocket gateway configuration (max_connections_per_user, transcript_buffer_size, pool)."
  type        = any
  default     = null
}

variable "server" {
  description = "HTTP server configuration (read_buffer_size, base_path, body_buffer_pool_limit_bytes, ...). Set base_path (e.g. \"/bifrost\") together with ingress_path to serve Bifrost under a URL prefix."
  type        = any
  default     = null
}

variable "ingress_path" {
  description = "Path prefix the Kubernetes ingress routes to Bifrost (EKS, GKE, AKS, generic Kubernetes). Keep \"/\" to own the whole host; set it to the same value as server.base_path (e.g. \"/bifrost\") to serve under a prefix. Bifrost accepts requests with or without the prefix, so probes stay on /health."
  type        = string
  default     = "/"
}

# --- Image ---
variable "image_tag" {
  description = "Bifrost Docker image tag."
  type        = string
  default     = "latest"
}

variable "image_repository" {
  description = "Bifrost Docker image repository."
  type        = string
  default     = "maximhq/bifrost"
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

# --- Infrastructure ---
variable "region" {
  description = "Cloud provider region (e.g. us-east-1, us-central1, eastus)."
  type        = string
}

variable "name_prefix" {
  description = "Prefix for all resource names."
  type        = string
  default     = "bifrost"
}

variable "tags" {
  description = "Tags to apply to all resources."
  type        = map(string)
  default     = {}
}

# --- Compute ---

# -----------------------------------------------------------------------------------------
# NOTE: If you are using OSS version - running multiple nodes has an effect on functionality
# of the system. Please read https://docs.getbifrost.ai/deployment-guides/how-to/multinode
#-----------------------------------------------------------------------------------------

variable "desired_count" {
  description = "Number of replicas (ECS tasks / K8s pods). Capped at 1 for SQLite storage on K8s services."
  type        = number
  default     = 1
}

variable "cpu" {
  description = "CPU allocation. ECS: CPU units (256-4096). K8s: millicores (e.g. 500)."
  type        = number
  default     = 512
}

variable "memory" {
  description = "Memory allocation in MB."
  type        = number
  default     = 1024
}

# --- Networking (optional — creates new if not provided) ---
variable "existing_vpc_id" {
  description = "Existing VPC/VNet/Network ID. If not provided, a new one will be created."
  type        = string
  default     = null
}

variable "existing_subnet_ids" {
  description = "Existing subnet IDs. If not provided, new subnets will be created."
  type        = list(string)
  default     = null
}

variable "allowed_cidr" {
  description = "Source range allowed to reach the service; set your VPN or office range for production. What enforces it, and what it accepts, depends on the target: ECS, the ALB or task security group; EKS, those security groups, the LoadBalancer Service's loadBalancerSourceRanges and the ALB's inbound-cidrs (caller security groups need ingress_cidr_enforced_by_caller; an IPv6 range needs a dualstack ALB); GKE, the LoadBalancer Service's loadBalancerSourceRanges and the node firewall, while a GKE Ingress needs a Cloud Armor policy the caller attaches (see ingress_cidr_enforced_by_caller); AKS, the NSG of the subnet the module creates, the LoadBalancer Service's source ranges and the ingress-nginx allowlist on the AKS Ingress; Cloud Run, nothing (its URL is reached without a network rule; a narrow range fails the plan unless ingress_cidr_enforced_by_caller states that a load balancer of yours in front that enforces it (for example with a Cloud Armor policy), with the service's ingress limited to internal and Cloud Load Balancing, which blocks direct internet access to the run.app URL (internal sources that setting admits, such as VPC, Shared VPC, VPN or Interconnect networks, can still reach the URL directly and skip the load balancer's policy)); ACI, nothing (its container group is public; the plan warns); generic kubernetes, the ingress-nginx allowlist on an Ingress of class nginx, any other class needing ingress_cidr_enforced_by_caller. AWS and GCP take * or an IPv4 or IPv6 range or address; Azure also takes a service tag. * and 0.0.0.0/0 mean no restriction. ::/0 is the IPv6 range it names in firewalls, NSGs and Service source ranges, and no restriction for an Ingress. AWS refuses an IPv6 range on ECS and on the subnets the module creates, which carry IPv4 only. The ingress-nginx allowlist is only as strong as the controller's real-IP settings: forwarded headers from the internet must not be trusted."
  type        = string
  default     = "0.0.0.0/0"
  nullable    = false
  validation {
    condition     = var.allowed_cidr == "*" || can(cidrhost(var.allowed_cidr, 0)) || can(cidrhost("${var.allowed_cidr}/32", 0)) || can(cidrhost("${var.allowed_cidr}/128", 0)) || can(regex("^[A-Za-z][A-Za-z0-9]*([.-][A-Za-z0-9]+)*$", var.allowed_cidr))
    error_message = "allowed_cidr must be *, an IPv4 or IPv6 CIDR block or address, or (Azure only) a service tag such as Internet."
  }
}

variable "ingress_cidr_enforced_by_caller" {
  description = "Set to true when allowed_cidr is narrow and the module cannot narrow the Ingress or load balancer, to state that you enforce the range yourself: on generic kubernetes an Ingress class other than nginx (your ingress_annotations or controller enforce it), on GKE a Cloud Armor security policy you attach to the Ingress backend, on EKS your own ALB security groups, on AKS a service tag or your own NSG in a caller-managed network, on Cloud Run a load balancer of yours in front that enforces it (for example with a Cloud Armor policy), with the service's ingress limited to internal and Cloud Load Balancing, which blocks direct internet access to the run.app URL (internal sources that setting admits, such as VPC, Shared VPC, VPN or Interconnect networks, can still reach the URL directly and skip the load balancer's policy). It also stops the module writing the ingress-nginx allowlist (generic kubernetes and AKS), for a controller that sees node addresses. Without it such a plan fails."
  type        = bool
  default     = false
  nullable    = false
}

variable "gke_master_authorized_cidr" {
  description = "GKE only. CIDR block allowed to reach the cluster's control-plane endpoint. The default keeps it reachable from anywhere so the Cloud Shell one-click works; set your VPN or office range for production."
  type        = string
  default     = "0.0.0.0/0"
  nullable    = false
  validation {
    condition     = can(cidrnetmask(var.gke_master_authorized_cidr))
    error_message = "gke_master_authorized_cidr must be an IPv4 CIDR block such as 203.0.113.0/24."
  }
}

variable "existing_security_group_ids" {
  description = "Existing security group IDs. If not provided, a new one will be created."
  type        = list(string)
  default     = null
}

# --- Optional features ---
variable "create_load_balancer" {
  description = "Create a load balancer. ECS: creates an ALB. EKS: creates a Kubernetes Ingress with ALB annotations (requires AWS Load Balancer Controller). GKE: creates a GCE Ingress. AKS: creates a Kubernetes Ingress. Cloud Run: not read; the service serves its own HTTPS URL and cloud_run_allow_unauthenticated makes it public."
  type        = bool
  default     = false
}

variable "assign_public_ip" {
  description = "Assign a public IP to the container (ECS Fargate). Set to false for private subnet deployments."
  type        = bool
  default     = true
}

variable "enable_autoscaling" {
  description = "Enable autoscaling. Disabled automatically for SQLite storage on K8s services."
  type        = bool
  default     = false
}

variable "min_capacity" {
  description = "Minimum number of replicas when autoscaling is enabled."
  type        = number
  default     = 1
}

variable "max_capacity" {
  description = "Maximum number of replicas when autoscaling is enabled."
  type        = number
  default     = 10
}

variable "autoscaling_cpu_threshold" {
  description = "Target CPU utilization percentage for autoscaling."
  type        = number
  default     = 80
}

variable "autoscaling_memory_threshold" {
  description = "Target memory utilization percentage for autoscaling."
  type        = number
  default     = 80
}

variable "domain_name" {
  description = "Custom domain name for the service (optional)."
  type        = string
  default     = null
}

variable "certificate_arn" {
  description = "ACM/SSL certificate ARN for HTTPS. Used by EKS (ALB Ingress), and by ECS for the ALB's HTTPS listener when ecs_enable_https is true."
  type        = string
  default     = null
}

# --- K8s-specific (EKS, GKE, AKS) ---
variable "create_cluster" {
  description = "Create a new K8s cluster. Set to false to use an existing cluster."
  type        = bool
  default     = true
}

variable "kubernetes_namespace" {
  description = "Kubernetes namespace to deploy into."
  type        = string
  default     = "bifrost"
}

variable "node_count" {
  description = "Number of nodes in the K8s node pool (when creating a new cluster)."
  type        = number
  default     = 3
}

variable "node_machine_type" {
  description = "Machine type for K8s nodes (e.g. t3.medium, e2-standard-4, Standard_D2s_v3)."
  type        = string
  default     = null
}

variable "volume_size_gb" {
  description = "Persistent volume size in GB for SQLite storage."
  type        = number
  default     = 10
}

# --- GCP-specific ---
variable "gcp_project_id" {
  description = "GCP project ID (required when cloud_provider = gcp)."
  type        = string
  default     = null
}

# --- Azure-specific ---
variable "azure_resource_group_name" {
  description = "Azure resource group name. If not provided, a new one will be created."
  type        = string
  default     = null
}

# --- Generic Kubernetes ---
variable "storage_class_name" {
  description = "Kubernetes StorageClass name for dynamic PVC provisioning (e.g. standard, gp2, premium-rwo). Used when cloud_provider = kubernetes."
  type        = string
  default     = "standard"
}

variable "ingress_class_name" {
  description = "Ingress class name (e.g. nginx, traefik, haproxy). Used when cloud_provider = kubernetes."
  type        = string
  default     = "nginx"
}

variable "ingress_annotations" {
  description = "Annotations to add to the Kubernetes Ingress resource. Used when cloud_provider = kubernetes, and on EKS for the ALB Ingress (create_load_balancer), where the module's own ALB annotations win on a shared key. Other targets do not read it."
  type        = map(string)
  default     = {}
}

# --- Managed database and generated secrets (AWS ECS and GCP Cloud Run) ---
variable "create_database" {
  description = "Provision a managed PostgreSQL 16 database (RDS on AWS, Cloud SQL on GCP, Flexible Server on Azure) and point both Bifrost stores at it through PG_* environment variables. Supported on every aws, gcp and azure target; the generic kubernetes target cannot provision one. Explicit config_store or logs_store values, and stores already present in config_json or config_json_file, still win."
  type        = bool
  default     = false
}

variable "database_name" {
  description = "Database name created on the managed PostgreSQL instance."
  type        = string
  default     = "bifrost"
}

variable "database_user" {
  description = "Application user created on the managed PostgreSQL instance. Its password is generated and stored in the cloud secret manager."
  type        = string
  default     = "bifrost"
}

variable "database_instance_class" {
  description = "Managed database size. AWS: an RDS instance class (default db.t4g.small). GCP: a Cloud SQL tier (default db-custom-1-3840). Azure: a Flexible Server SKU (default B_Standard_B1ms)."
  type        = string
  default     = null
}

variable "database_storage_gb" {
  description = "Managed database disk size in GB. Azure raises values below its 32 GB minimum."
  type        = number
  default     = 20
}

variable "database_deletion_protection" {
  description = "Protect the managed database from terraform destroy. Leave false for evaluation stacks so cleanup works; set true for production."
  type        = bool
  default     = false
}

variable "database_skip_final_snapshot" {
  description = "AWS only. Skip the final RDS snapshot on destroy. Set false to keep one named <name_prefix>-db-final; independent of database_deletion_protection, which has to be switched off before a destroy can run at all."
  type        = bool
  default     = true
}

variable "generate_secrets" {
  description = "Generate BIFROST_ENCRYPTION_KEY and BIFROST_SETUP_TOKEN, store them in the cloud secret manager (secure environment variables on ACI, a Kubernetes Secret on EKS, GKE and AKS), inject them into the container, and reference them from config.json. Explicit encryption_key or setup_token values, and values already present in config_json or config_json_file, still win. Supported on every aws, gcp and azure target."
  type        = bool
  default     = false
}

variable "setup_token" {
  description = "Bootstrap token used once to create the first admin account. Written to config.json as setup_token; accepts a literal or an env.VARIABLE reference."
  type        = string
  default     = null
  sensitive   = true
}

variable "key_vault_network_default_action" {
  description = "Azure only. Key Vault network ACL default: Deny limits data-plane access to the service subnet and trusted Azure services; Allow lets the Terraform runner (for example Azure Cloud Shell) write the config secret from any network."
  type        = string
  default     = "Deny"
  validation {
    condition     = contains(["Allow", "Deny"], var.key_vault_network_default_action)
    error_message = "key_vault_network_default_action must be Allow or Deny"
  }
}

variable "image_registry_credentials" {
  description = "Azure Container Instances only. Registry credentials for a private image (Bifrost Enterprise); each entry becomes an image_registry_credential block on the container group."
  type = list(object({
    server   = string
    username = string
    password = string
  }))
  default   = []
  sensitive = true

  validation {
    condition     = alltrue([for c in var.image_registry_credentials : c.server != null && c.server != "" && c.username != null && c.username != "" && c.password != null && c.password != ""])
    error_message = "Each image_registry_credentials entry needs a non-empty server, username and password; a partial credential would only fail when the container group pulls the image."
  }
}

variable "service_type" {
  description = "Kubernetes Service type for EKS, GKE and AKS: ClusterIP (default), LoadBalancer (public cloud load balancer, URL in the external_url output) or NodePort."
  type        = string
  default     = "ClusterIP"
  validation {
    condition     = contains(["ClusterIP", "LoadBalancer", "NodePort"], var.service_type)
    error_message = "service_type must be ClusterIP, LoadBalancer or NodePort"
  }
}

variable "create_private_services_connection" {
  description = "GKE + managed database only. Create the private services connection (VPC peering range + servicenetworking connection) required for Cloud SQL. Set to false when the VPC already has a peering to servicenetworking.googleapis.com; GCP allows only one per VPC and returns an error if a second is created."
  type        = bool
  default     = true
}

variable "endpoint_public_access" {
  description = "Whether the managed EKS cluster's (AWS EKS only) API endpoint is reachable from the internet. Private endpoint access stays on either way; with false, Terraform and kubectl must run from inside the VPC (or a network peered or connected to it). Ignored when create_cluster is false."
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

variable "network_policy" {
  description = "AKS only. Kubernetes network policy engine for a cluster the module creates: azure or calico. null (the default) sends none. Turning it on for a cluster that has none updates the cluster in place; changing or removing a policy the cluster already has replaces the cluster, with its nodes and workloads, so check the plan before applying."
  type        = string
  default     = null
  validation {
    condition     = var.network_policy == null ? true : contains(["azure", "calico"], var.network_policy)
    error_message = "network_policy must be null, \"azure\" or \"calico\"."
  }
}

variable "cloud_run_allow_unauthenticated" {
  description = "gcp / cloud-run only. Grant allUsers roles/run.invoker so anyone can call the service URL without a Google identity. Off by default: only the members in cloud_run_invoker_members (and project principals that hold run.invoker) can call it. Bifrost authenticates these callers only while enforce_auth_on_inference is on, the default for a new deployment; an existing deployment keeps its stored value, so check it first."
  type        = bool
  default     = false
  nullable    = false
}

variable "cloud_run_ingress" {
  description = "gcp / cloud-run only. Which networks can reach the service: INGRESS_TRAFFIC_ALL, INGRESS_TRAFFIC_INTERNAL_ONLY or INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER."
  type        = string
  default     = "INGRESS_TRAFFIC_ALL"
  nullable    = false
  validation {
    condition     = contains(["INGRESS_TRAFFIC_ALL", "INGRESS_TRAFFIC_INTERNAL_ONLY", "INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER"], var.cloud_run_ingress)
    error_message = "cloud_run_ingress must be INGRESS_TRAFFIC_ALL, INGRESS_TRAFFIC_INTERNAL_ONLY or INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER."
  }
}

variable "cloud_run_invoker_members" {
  description = "gcp / cloud-run only. IAM members granted roles/run.invoker on the service, such as serviceAccount:caller@project.iam.gserviceaccount.com or group:team@example.com. allUsers and allAuthenticatedUsers are refused here: name the principals that need access. cloud_run_allow_unauthenticated grants allUsers, which admits callers without a Google identity, and is only for a deliberately public service. Each member gets one grant keyed by the member, so a duplicate is one grant and removing, adding or reordering entries changes no other member's grant. The members must be known at plan time: a principal created in the same configuration needs an apply of its own first (or -target)."
  type        = list(string)
  default     = []
  nullable    = false
  validation {
    condition     = alltrue([for m in var.cloud_run_invoker_members : !contains(["allUsers", "allAuthenticatedUsers"], m)])
    error_message = "cloud_run_invoker_members cannot hold allUsers or allAuthenticatedUsers: name the principals that need access. cloud_run_allow_unauthenticated = true grants allUsers, which admits callers without a Google identity."
  }
}

variable "database_allow_azure_services" {
  description = "Azure only. With create_database, keep the Flexible Server firewall rule 0.0.0.0-0.0.0.0, Azure's \"allow Azure services\" marker, which admits any Azure-hosted address (other subscriptions included). Set false and list the cluster's or container group's outbound addresses in database_allowed_ips for a narrower firewall; without either, nothing reaches the server."
  type        = bool
  default     = true
  nullable    = false
}

variable "database_allowed_ips" {
  description = "Azure only. With create_database, public IPv4 addresses admitted by the Flexible Server firewall, one rule each, for example the AKS cluster's outbound IPs. Use with database_allow_azure_services = false. Not 0.0.0.0, Azure's marker for every Azure address (that is database_allow_azure_services). Each address gets one rule keyed by the address and named after it (allow-ip-198-51-100-7), so a duplicate is one rule and removing, adding or reordering entries changes no other address's rule. The addresses must be known at plan time: one a resource of the same configuration creates, such as the cluster's outbound IP, needs an apply of its own first (or -target)."
  type        = list(string)
  default     = []
  nullable    = false
  validation {
    condition     = alltrue([for ip in var.database_allowed_ips : can(regex("^((25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])\\.){3}(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])$", ip))])
    error_message = "database_allowed_ips takes single IPv4 addresses such as 203.0.113.7, not CIDR ranges or host names."
  }
  validation {
    condition     = !contains(var.database_allowed_ips, "0.0.0.0")
    error_message = "database_allowed_ips cannot hold 0.0.0.0, Azure's marker for every Azure address; that rule is database_allow_azure_services."
  }
}
