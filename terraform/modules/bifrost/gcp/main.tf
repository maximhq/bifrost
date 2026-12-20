# ──────────────────────────────────────────────────────────────────────────────
# GCP platform module – shared infrastructure for GKE and Cloud Run
# ──────────────────────────────────────────────────────────────────────────────

terraform {
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = ">= 5.0"
    }
    kubernetes = {
      source  = "hashicorp/kubernetes"
      version = ">= 2.0"
    }
  }
}

locals {
  service_name = "${var.name_prefix}-service"

  # allowed_cidr as a firewall takes it: * is written as 0.0.0.0/0, a bare
  # address becomes a /32 or /128, and ::/0 stays the IPv6 range it names.
  allowed_cidr_block = var.allowed_cidr == "*" ? "0.0.0.0/0" : try(cidrsubnet(var.allowed_cidr, 0, 0), can(cidrnetmask("${var.allowed_cidr}/32")) ? "${var.allowed_cidr}/32" : cidrsubnet("${var.allowed_cidr}/128", 0, 0), null)

  # Resolve networking: use existing or created
  vpc_id    = var.existing_vpc_id != null ? var.existing_vpc_id : try(google_compute_network.bifrost[0].self_link, null)
  subnet_id = var.existing_subnet_ids != null ? var.existing_subnet_ids[0] : try(google_compute_subnetwork.bifrost[0].self_link, null)

  create_network = var.existing_vpc_id == null
}

# existing_vpc_id and existing_subnet_ids must arrive together. A VPC without
# subnets would hand GKE a null subnetwork; subnets without a VPC would create
# a new network the subnets do not belong to.
resource "terraform_data" "validate_network_inputs" {
  lifecycle {
    precondition {
      condition     = (var.existing_vpc_id == null) == (var.existing_subnet_ids == null)
      error_message = "existing_vpc_id and existing_subnet_ids must be set together: pass both to reuse a network, or neither to create one."
    }
  }
}

# ──────────────────────────────────────────────────────────────────────────────
# VPC Network (optional – skip if existing_vpc_id is provided)
# ──────────────────────────────────────────────────────────────────────────────

resource "google_compute_network" "bifrost" {
  count = local.create_network ? 1 : 0

  name                    = "${var.name_prefix}-vpc"
  project                 = var.project_id
  auto_create_subnetworks = false
}

resource "google_compute_subnetwork" "bifrost" {
  count = local.create_network ? 1 : 0

  name          = "${var.name_prefix}-subnet"
  project       = var.project_id
  region        = var.region
  network       = google_compute_network.bifrost[0].self_link
  ip_cidr_range = "10.0.0.0/16"

  secondary_ip_range {
    range_name    = "${var.name_prefix}-pods"
    ip_cidr_range = "10.1.0.0/16"
  }

  secondary_ip_range {
    range_name    = "${var.name_prefix}-services"
    ip_cidr_range = "10.2.0.0/16"
  }
}

# ──────────────────────────────────────────────────────────────────────────────
# Firewall – allow ingress on the container port
# ──────────────────────────────────────────────────────────────────────────────

resource "google_compute_firewall" "bifrost_allow_ingress" {
  count = local.create_network ? 1 : 0

  name    = "${var.name_prefix}-allow-ingress"
  project = var.project_id
  network = local.vpc_id

  direction = "INGRESS"

  allow {
    protocol = "tcp"
    ports    = [tostring(var.container_port)]
  }

  source_ranges = [local.allowed_cidr_block]
  target_tags   = ["${var.name_prefix}-node"]
}

# ──────────────────────────────────────────────────────────────────────────────
# Secret Manager – store config.json
# ──────────────────────────────────────────────────────────────────────────────

resource "google_secret_manager_secret" "bifrost_config" {
  secret_id = "${var.name_prefix}-config"
  project   = var.project_id

  labels = var.tags

  replication {
    auto {}
  }
}

resource "google_secret_manager_secret_version" "bifrost_config" {
  secret      = google_secret_manager_secret.bifrost_config.id
  secret_data = var.config_json
}

# ──────────────────────────────────────────────────────────────────────────────
# Service Account + IAM bindings
# ──────────────────────────────────────────────────────────────────────────────

resource "google_service_account" "bifrost" {
  account_id   = "${var.name_prefix}-sa"
  display_name = "Bifrost Service Account"
  project      = var.project_id

  # allowed_cidr reaches no part of a Cloud Run service, so a narrow range
  # fails here unless the caller states that it enforces the range itself.
  lifecycle {
    precondition {
      condition     = var.service != "cloud-run" || contains(["*", "0.0.0.0/0", "::/0"], var.allowed_cidr) || var.ingress_cidr_enforced_by_caller
      error_message = "allowed_cidr is narrower than 0.0.0.0/0, but it does not restrict a Cloud Run service: its run.app URL is reached without any network rule the module can write, and neither the service's ingress setting (cloud_run_ingress) nor the IAM members allowed to invoke it (cloud_run_invoker_members) filter by source address. Only a load balancer of yours in front that enforces it (for example with a Cloud Armor policy), with the service's ingress limited to internal and Cloud Load Balancing (cloud_run_ingress = \"INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER\"), which blocks direct internet access to the run.app URL (internal sources that setting admits, such as VPC, Shared VPC, VPN or Interconnect networks, can still reach the URL directly and skip the load balancer's policy). Set that up and set ingress_cidr_enforced_by_caller = true, or leave allowed_cidr open."
    }
  }
}

resource "google_project_iam_member" "bifrost_log_writer" {
  project = var.project_id
  role    = "roles/logging.logWriter"
  member  = "serviceAccount:${google_service_account.bifrost.email}"
}

# ──────────────────────────────────────────────────────────────────────────────
# Route to GKE or Cloud Run
# ──────────────────────────────────────────────────────────────────────────────

module "gke" {
  source = "./services/gke"
  count  = var.service == "gke" ? 1 : 0

  # Narrows the LoadBalancer Service (loadBalancerSourceRanges) to allowed_cidr.
  allowed_cidr = var.allowed_cidr

  # Range allowed to reach the cluster's control-plane endpoint.
  master_authorized_cidr = var.gke_master_authorized_cidr

  # A narrow allowed_cidr on the GCE Ingress is enforced by the caller.
  ingress_cidr_enforced_by_caller = var.ingress_cidr_enforced_by_caller

  # Bifrost
  service_name      = local.service_name
  config_json       = var.config_json
  image             = var.image
  container_port    = var.container_port
  health_check_path = var.health_check_path
  ingress_path      = var.ingress_path

  # GCP
  project_id      = var.project_id
  region          = var.region
  name_prefix     = var.name_prefix
  tags            = var.tags
  service_account = google_service_account.bifrost.email

  # Networking
  vpc_id    = local.vpc_id
  subnet_id = local.subnet_id

  # Compute
  desired_count = var.desired_count
  cpu           = var.cpu
  memory        = var.memory

  # Cluster
  create_cluster       = var.create_cluster
  kubernetes_namespace = var.kubernetes_namespace
  node_count           = var.node_count
  node_machine_type    = var.node_machine_type
  volume_size_gb       = var.volume_size_gb

  # Optional features
  create_load_balancer         = var.create_load_balancer
  enable_autoscaling           = var.enable_autoscaling
  min_capacity                 = var.min_capacity
  max_capacity                 = var.max_capacity
  autoscaling_cpu_threshold    = var.autoscaling_cpu_threshold
  autoscaling_memory_threshold = var.autoscaling_memory_threshold
  domain_name                  = var.domain_name

  # Managed database, generated secrets and exposure
  extra_environment        = local.managed_environment_map
  extra_secret_environment = local.managed_secret_map
  service_type             = var.service_type

  depends_on = [
    google_sql_database.bifrost,
    google_sql_user.bifrost,
  ]
}

module "cloud_run" {
  source = "./services/cloud-run"
  count  = var.service == "cloud-run" ? 1 : 0

  # Bifrost
  service_name      = local.service_name
  config_json       = var.config_json
  image             = var.image
  container_port    = var.container_port
  health_check_path = var.health_check_path

  # GCP
  project_id      = var.project_id
  region          = var.region
  name_prefix     = var.name_prefix
  tags            = var.tags
  service_account = google_service_account.bifrost.email
  secret_id       = google_secret_manager_secret.bifrost_config.secret_id
  secret_version  = google_secret_manager_secret_version.bifrost_config.version

  # Networking
  vpc_id = local.vpc_id

  # Compute
  desired_count = var.desired_count
  cpu           = var.cpu
  memory        = var.memory

  # Scaling
  max_capacity = var.max_capacity

  # Managed database and generated secrets
  cloud_sql_connection_name = local.manage_database ? google_sql_database_instance.bifrost[0].connection_name : null
  extra_environment         = local.managed_environment
  extra_secret_environment  = local.managed_secret_environment

  # Optional features
  create_load_balancer = var.create_load_balancer
  domain_name          = var.domain_name

  # Who can invoke the service and from which networks
  allow_unauthenticated = var.cloud_run_allow_unauthenticated
  ingress               = var.cloud_run_ingress
  invoker_members       = var.cloud_run_invoker_members

  # The first revision reads its secrets and opens the instance as soon as it
  # starts, so the grants it needs exist before it.
  depends_on = [
    google_sql_database.bifrost,
    google_sql_user.bifrost,
    google_project_iam_member.bifrost_cloudsql_client,
    google_secret_manager_secret_iam_member.bifrost_config,
    google_secret_manager_secret_iam_member.database_password,
    google_secret_manager_secret_iam_member.encryption_key,
    google_secret_manager_secret_iam_member.setup_token,
    google_secret_manager_secret_version.database_password,
    google_secret_manager_secret_version.encryption_key,
    google_secret_manager_secret_version.setup_token,
  ]
}

# ──────────────────────────────────────────────────────────────────────────────
# Managed PostgreSQL (Cloud SQL) and generated runtime secrets (Cloud Run only)
#
# Cloud Run reaches the instance through its built-in Cloud SQL connection:
# the instance is mounted as a unix socket under /cloudsql, so no VPC
# connector, private IP or authorized network is needed. The socket path is
# the PG_HOST and TLS is handled by the connector, hence PG_SSL_MODE=disable.
# ──────────────────────────────────────────────────────────────────────────────

locals {
  is_cloud_run     = var.service == "cloud-run"
  is_gke           = var.service == "gke"
  manage_database  = (local.is_cloud_run || local.is_gke) && var.create_database
  generate_secrets = (local.is_cloud_run || local.is_gke) && var.generate_secrets
  # Only generate a setup token when none is supplied; an explicit var.setup_token
  # is already embedded in config_json, so generating a second one would write a
  # conflicting value to Secret Manager / the Kubernetes Secret as BIFROST_SETUP_TOKEN.
  # nonsensitive() strips the sensitive mark from the null-check boolean so it can
  # be used as a resource count; the bool itself reveals nothing about the token value.
  generate_setup_token = local.generate_secrets && nonsensitive(var.setup_token == null)

  # Cloud Run reads the runtime values from Secret Manager and reaches the
  # instance through the connector. GKE gets them through the <name_prefix>-runtime
  # Kubernetes Secret over private IP, so it needs neither the Secret Manager
  # copies nor the cloudsql.client binding.
  cloud_run_database           = local.is_cloud_run && local.manage_database
  cloud_run_secrets            = local.is_cloud_run && local.generate_secrets
  cloud_run_generate_setup_token = local.cloud_run_secrets && nonsensitive(var.setup_token == null)

  database_tier = coalesce(var.database_instance_class, "db-custom-1-3840")

  # Cloud Run reaches the instance over the connector socket; GKE over the
  # instance's private IP inside the VPC (TLS on).
  managed_environment = concat(
    local.manage_database ? [
      { name = "PG_HOST", value = local.is_gke ? google_sql_database_instance.bifrost[0].private_ip_address : "/cloudsql/${google_sql_database_instance.bifrost[0].connection_name}" },
      { name = "PG_PORT", value = "5432" },
      { name = "PG_USER", value = var.database_user },
      { name = "PG_DATABASE", value = var.database_name },
      { name = "PG_SSL_MODE", value = local.is_gke ? "require" : "disable" },
    ] : [],
    # Non-sensitive secret version names: Cloud Run only. They force a new revision
    # when the password or key is replaced so containers always read the current value.
    # GKE pods restart on a Kubernetes Secret update instead.
    local.cloud_run_database ? [
      { name = "BIFROST_RUNTIME_SECRET_VERSION", value = google_secret_manager_secret_version.database_password[0].name },
    ] : [],
    local.cloud_run_secrets ? [
      # Tracks the encryption key version; forces a new Cloud Run revision on key rotation
      # so two concurrent revisions never hold different key versions.
      { name = "BIFROST_ENCRYPTION_KEY_VERSION", value = google_secret_manager_secret_version.encryption_key[0].name },
    ] : [],
  )

  managed_environment_map = { for e in local.managed_environment : e.name => e.value }
  managed_secret_map = local.is_gke ? merge(
    local.manage_database ? { PG_PASSWORD = random_password.database[0].result } : {},
    local.generate_secrets ? {
      BIFROST_ENCRYPTION_KEY = random_password.encryption_key[0].result
    } : {},
    local.generate_setup_token ? {
      BIFROST_SETUP_TOKEN = random_password.setup_token[0].result
    } : {},
  ) : {}

  managed_secret_environment = concat(
    local.cloud_run_database ? [
      { name = "PG_PASSWORD", secret = google_secret_manager_secret.database_password[0].secret_id },
    ] : [],
    local.cloud_run_secrets ? [
      { name = "BIFROST_ENCRYPTION_KEY", secret = google_secret_manager_secret.encryption_key[0].secret_id },
    ] : [],
    local.cloud_run_generate_setup_token ? [
      { name = "BIFROST_SETUP_TOKEN", secret = google_secret_manager_secret.setup_token[0].secret_id },
    ] : [],
  )
}

resource "random_password" "database" {
  count = local.manage_database ? 1 : 0

  length  = 32
  special = false
}

resource "random_password" "encryption_key" {
  count = local.generate_secrets ? 1 : 0

  length  = 48
  special = false
}

resource "random_password" "setup_token" {
  count = local.generate_setup_token ? 1 : 0

  length  = 40
  special = false
}

# Cloud SQL instance names cannot be reused for about a week after deletion;
# the suffix lets a destroyed stack be recreated immediately.
resource "random_id" "database_suffix" {
  count = local.manage_database ? 1 : 0

  byte_length = 2
}

# Cloud Run mode only (an instance with a public address): it is reached
# through the Cloud SQL connector, which encrypts and authorizes with IAM, and
# has no authorized networks. GKE mode uses a private IP that refuses plaintext
# and stays checked.
#trivy:ignore:GCP-0015[settings.ip_configuration.ipv4_enabled=true]
#trivy:ignore:GCP-0017[settings.ip_configuration.ipv4_enabled=true]
resource "google_sql_database_instance" "bifrost" {
  count = local.manage_database ? 1 : 0

  name             = "${var.name_prefix}-db-${random_id.database_suffix[0].hex}"
  project          = var.project_id
  region           = var.region
  database_version = "POSTGRES_16"

  deletion_protection = var.database_deletion_protection

  depends_on = [google_service_networking_connection.private_services]

  settings {
    tier              = local.database_tier
    # db-custom-N-M is an ENTERPRISE-only machine type. ENTERPRISE_PLUS
    # requires db-perf-optimized-N-X shapes and would reject this tier.
    edition           = "ENTERPRISE"
    availability_type = "ZONAL"
    disk_type         = "PD_SSD"
    disk_size         = var.database_storage_gb
    disk_autoresize   = true

    # Cloud Run: public IP with no authorized networks, so only connector
    # traffic (the /cloudsql mount) and IAM-authorized tooling can reach it.
    # GKE: private IP on the cluster VPC through service networking peering.
    ip_configuration {
      ipv4_enabled    = !local.is_gke
      private_network = local.is_gke ? local.vpc_id : null
      # GKE connects over the private IP with PG_SSL_MODE=require; make the
      # server refuse plaintext too. Cloud Run's connector encrypts on its own.
      ssl_mode = local.is_gke ? "ENCRYPTED_ONLY" : null
    }

    backup_configuration {
      enabled                        = true
      point_in_time_recovery_enabled = true
    }

    user_labels = var.tags
  }
}

# Private services access for GKE: a reserved range on the VPC peered to the
# Cloud SQL producer network. The instance must wait for the connection.
# Set create_private_services_connection = false when the VPC already has a
# peering to servicenetworking.googleapis.com; GCP allows only one per VPC and
# returns an error if a second is created.
resource "google_compute_global_address" "private_services" {
  count = local.manage_database && local.is_gke && var.create_private_services_connection ? 1 : 0

  name          = "${var.name_prefix}-private-services"
  project       = var.project_id
  purpose       = "VPC_PEERING"
  address_type  = "INTERNAL"
  prefix_length = 16
  network       = local.vpc_id
}

resource "google_service_networking_connection" "private_services" {
  count = local.manage_database && local.is_gke && var.create_private_services_connection ? 1 : 0

  network                 = local.vpc_id
  service                 = "servicenetworking.googleapis.com"
  reserved_peering_ranges = [google_compute_global_address.private_services[0].name]
}

resource "google_sql_database" "bifrost" {
  count = local.manage_database ? 1 : 0

  name     = var.database_name
  project  = var.project_id
  instance = google_sql_database_instance.bifrost[0].name

  # Terraform reverses the dependency edge on destroy: the database is
  # destroyed before the user (correct order) because the user depends on
  # the database here.  Without this edge the user would be deleted first
  # and Cloud SQL would refuse to drop the database its owner left behind.
  depends_on = [google_sql_user.bifrost]
}

resource "google_sql_user" "bifrost" {
  count = local.manage_database ? 1 : 0

  name     = var.database_user
  project  = var.project_id
  instance = google_sql_database_instance.bifrost[0].name
  password = random_password.database[0].result
}

# The condition limits the binding to the instance this module creates, so the
# service account cannot open any other instance in the project.
resource "google_project_iam_member" "bifrost_cloudsql_client" {
  count = local.cloud_run_database ? 1 : 0

  project = var.project_id
  role    = "roles/cloudsql.client"
  member  = "serviceAccount:${google_service_account.bifrost.email}"

  condition {
    title       = "${var.name_prefix}-database-only"
    description = "Cloud SQL client access to the Bifrost instance only."
    expression  = "resource.name == \"projects/${var.project_id}/instances/${google_sql_database_instance.bifrost[0].name}\" && resource.service == \"sqladmin.googleapis.com\""
  }
}

resource "google_secret_manager_secret" "database_password" {
  count = local.cloud_run_database ? 1 : 0

  secret_id = "${var.name_prefix}-db-password"
  project   = var.project_id
  labels    = var.tags

  replication {
    auto {}
  }
}

resource "google_secret_manager_secret_version" "database_password" {
  count = local.cloud_run_database ? 1 : 0

  secret      = google_secret_manager_secret.database_password[0].id
  secret_data = random_password.database[0].result
}

resource "google_secret_manager_secret" "encryption_key" {
  count = local.cloud_run_secrets ? 1 : 0

  secret_id = "${var.name_prefix}-encryption-key"
  project   = var.project_id
  labels    = var.tags

  replication {
    auto {}
  }
}

resource "google_secret_manager_secret_version" "encryption_key" {
  count = local.cloud_run_secrets ? 1 : 0

  secret      = google_secret_manager_secret.encryption_key[0].id
  secret_data = random_password.encryption_key[0].result
}

resource "google_secret_manager_secret" "setup_token" {
  count = local.cloud_run_generate_setup_token ? 1 : 0

  secret_id = "${var.name_prefix}-setup-token"
  project   = var.project_id
  labels    = var.tags

  replication {
    auto {}
  }
}

resource "google_secret_manager_secret_version" "setup_token" {
  count = local.cloud_run_generate_setup_token ? 1 : 0

  secret      = google_secret_manager_secret.setup_token[0].id
  secret_data = random_password.setup_token[0].result
}

# ──────────────────────────────────────────────────────────────────────────────
# Secret Manager access (Cloud Run only)
#
# The service account can read each secret the Cloud Run service references
# and nothing else in the project. GKE gets these values through the
# <name_prefix>-runtime Kubernetes Secret and its config.json through the
# chart's own Secret, so it gets no Secret Manager grant. A secret the caller
# owns and references from Cloud Run needs its own grant, made by the caller.
# ──────────────────────────────────────────────────────────────────────────────

resource "google_secret_manager_secret_iam_member" "bifrost_config" {
  count = local.is_cloud_run ? 1 : 0

  project   = var.project_id
  secret_id = google_secret_manager_secret.bifrost_config.secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.bifrost.email}"
}

resource "google_secret_manager_secret_iam_member" "database_password" {
  count = local.cloud_run_database ? 1 : 0

  project   = var.project_id
  secret_id = google_secret_manager_secret.database_password[0].secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.bifrost.email}"
}

resource "google_secret_manager_secret_iam_member" "encryption_key" {
  count = local.cloud_run_secrets ? 1 : 0

  project   = var.project_id
  secret_id = google_secret_manager_secret.encryption_key[0].secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.bifrost.email}"
}

resource "google_secret_manager_secret_iam_member" "setup_token" {
  count = local.cloud_run_generate_setup_token ? 1 : 0

  project   = var.project_id
  secret_id = google_secret_manager_secret.setup_token[0].secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.bifrost.email}"
}
