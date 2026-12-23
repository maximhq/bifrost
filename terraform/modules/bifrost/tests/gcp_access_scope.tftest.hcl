# =============================================================================
# Who can reach the GCP deployment: the service account reads only the
# secrets Cloud Run references, and the GKE control-plane range can be set
# from the GCP module.
#
#   ./gcp: google_secret_manager_secret_iam_member.<secret> for each secret
#     Cloud Run references (bifrost_config, database_password, encryption_key,
#     setup_token), each with the count of its secret on Cloud Run and 0 on
#     GKE; variable gke_master_authorized_cidr (default "0.0.0.0/0", rejects a
#     value that is not a CIDR).
# =============================================================================

mock_provider "google" {}
mock_provider "kubernetes" {}
mock_provider "random" {}

variables {
  config_json                  = "{}"
  image                        = "maximhq/bifrost:latest"
  container_port               = 8080
  health_check_path            = "/health"
  region                       = "us-central1"
  name_prefix                  = "test"
  tags                         = {}
  desired_count                = 1
  cpu                          = 1000
  memory                       = 2048
  create_load_balancer         = false
  enable_autoscaling           = false
  min_capacity                 = 1
  max_capacity                 = 3
  autoscaling_cpu_threshold    = 70
  autoscaling_memory_threshold = 80
  create_cluster               = true
  kubernetes_namespace         = "bifrost"
  node_count                   = 1
  volume_size_gb               = 10
  project_id                   = "test-project"
  create_database              = true
  generate_secrets             = true
  # Cloud Run service module
  service_name    = "test-service"
  service_account = "bifrost@test-project.iam.gserviceaccount.com"
  secret_id       = "projects/test-project/secrets/test-config"
  secret_version  = "latest"
  vpc_id          = "projects/test-project/global/networks/test"
}

# --- Secret Manager access is per secret, and only for Cloud Run ---

run "cloud_run_reads_each_referenced_secret" {
  command = plan
  module { source = "./gcp" }
  variables {
    service = "cloud-run"
  }
  override_resource {
    target          = google_service_account.bifrost
    values          = { email = "bifrost-sa@test-project.iam.gserviceaccount.com" }
    override_during = plan
  }

  assert {
    condition     = length(google_secret_manager_secret_iam_member.bifrost_config) == 1 && length(google_secret_manager_secret_iam_member.database_password) == 1 && length(google_secret_manager_secret_iam_member.encryption_key) == 1 && length(google_secret_manager_secret_iam_member.setup_token) == 1
    error_message = "Cloud Run needs secretAccessor on the config secret and on each generated runtime secret"
  }
  assert {
    condition     = alltrue([for g in concat(google_secret_manager_secret_iam_member.bifrost_config, google_secret_manager_secret_iam_member.database_password, google_secret_manager_secret_iam_member.encryption_key, google_secret_manager_secret_iam_member.setup_token) : g.role == "roles/secretmanager.secretAccessor"])
    error_message = "each secret-level grant must be roles/secretmanager.secretAccessor"
  }
  assert {
    condition     = google_secret_manager_secret_iam_member.bifrost_config[0].secret_id == google_secret_manager_secret.bifrost_config.secret_id && google_secret_manager_secret_iam_member.database_password[0].secret_id == google_secret_manager_secret.database_password[0].secret_id && google_secret_manager_secret_iam_member.encryption_key[0].secret_id == google_secret_manager_secret.encryption_key[0].secret_id && google_secret_manager_secret_iam_member.setup_token[0].secret_id == google_secret_manager_secret.setup_token[0].secret_id
    error_message = "each grant must target its own secret"
  }
  assert {
    condition     = google_secret_manager_secret_iam_member.bifrost_config[0].secret_id == "test-config" && google_secret_manager_secret_iam_member.database_password[0].secret_id == "test-db-password" && google_secret_manager_secret_iam_member.encryption_key[0].secret_id == "test-encryption-key" && google_secret_manager_secret_iam_member.setup_token[0].secret_id == "test-setup-token"
    error_message = "the grants must name the config, database password, encryption key and setup token secrets"
  }
  assert {
    condition     = alltrue([for g in concat(google_secret_manager_secret_iam_member.bifrost_config, google_secret_manager_secret_iam_member.database_password, google_secret_manager_secret_iam_member.encryption_key, google_secret_manager_secret_iam_member.setup_token) : g.member == "serviceAccount:bifrost-sa@test-project.iam.gserviceaccount.com" && g.project == "test-project"])
    error_message = "each grant must go to the Bifrost service account in the deployment project"
  }
}

run "cloud_run_without_generated_secrets_reads_only_the_config_secret" {
  command = plan
  module { source = "./gcp" }
  variables {
    service          = "cloud-run"
    create_database  = false
    generate_secrets = false
  }

  assert {
    condition     = length(google_secret_manager_secret_iam_member.bifrost_config) == 1
    error_message = "Cloud Run always reads config.json from its secret"
  }
  assert {
    condition     = length(google_secret_manager_secret_iam_member.database_password) == 0 && length(google_secret_manager_secret_iam_member.encryption_key) == 0 && length(google_secret_manager_secret_iam_member.setup_token) == 0
    error_message = "no grant on a secret the module does not create"
  }
}

run "gke_gets_no_secret_manager_access" {
  command = plan
  module { source = "./gcp" }
  variables {
    service = "gke"
  }

  assert {
    condition     = length(google_secret_manager_secret_iam_member.bifrost_config) == 0 && length(google_secret_manager_secret_iam_member.database_password) == 0 && length(google_secret_manager_secret_iam_member.encryption_key) == 0 && length(google_secret_manager_secret_iam_member.setup_token) == 0
    error_message = "GKE reads its values from the Kubernetes Secret; its nodes get no Secret Manager access"
  }
}

# --- GKE control-plane range ---

run "gke_master_authorized_cidr_defaults_to_any" {
  command = plan
  module { source = "./gcp" }
  variables {
    service = "gke"
  }

  assert {
    condition     = var.gke_master_authorized_cidr == "0.0.0.0/0"
    error_message = "the default control-plane range stays 0.0.0.0/0 so the Cloud Shell one-click keeps working"
  }
}

run "gke_master_authorized_cidr_accepts_a_narrow_range" {
  command = plan
  module { source = "./gcp" }
  variables {
    service                    = "gke"
    gke_master_authorized_cidr = "198.51.100.0/24"
  }
}

run "gke_master_authorized_cidr_rejects_a_non_cidr" {
  command = plan
  module { source = "./gcp" }
  variables {
    service                    = "gke"
    gke_master_authorized_cidr = "198.51.100.7"
  }
  expect_failures = [var.gke_master_authorized_cidr]
}

run "gke_service_receives_the_master_authorized_cidr" {
  command = plan
  module { source = "./gcp/services/gke" }
  variables {
    subnet_id              = "projects/test-project/regions/us-central1/subnetworks/test"
    master_authorized_cidr = "198.51.100.0/24"
  }

  assert {
    condition     = [for b in google_container_cluster.bifrost[0].master_authorized_networks_config[0].cidr_blocks : b.cidr_block] == ["198.51.100.0/24"]
    error_message = "the control-plane range must reach the cluster"
  }
}
