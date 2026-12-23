# =============================================================================
# Who can reach the GCP deployment: the service account reads only the
# secrets Cloud Run references, anonymous Cloud Run access is its own opt-in,
# named invokers can be granted instead, the Cloud Run ingress setting is
# applied, and the GKE control-plane range can be set from the GCP module.
#
#   ./gcp: google_secret_manager_secret_iam_member.<secret> for each secret
#     Cloud Run references (bifrost_config, database_password, encryption_key,
#     setup_token), each with the count of its secret on Cloud Run and 0 on
#     GKE; variable gke_master_authorized_cidr (default "0.0.0.0/0", rejects a
#     value that is not a CIDR).
#   ./gcp/services/cloud-run: variables allow_unauthenticated (default false),
#     ingress (default "INGRESS_TRAFFIC_ALL", rejects other strings) and
#     invoker_members (default []); resource
#     google_cloud_run_v2_service_iam_member.invoker with for_each over
#     invoker_members.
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

# --- Cloud Run invoker and ingress ---

run "cloud_run_is_not_anonymous_by_default" {
  command = plan
  module { source = "./gcp/services/cloud-run" }

  assert {
    condition     = var.allow_unauthenticated == false && length(google_cloud_run_v2_service_iam_member.public_access) == 0
    error_message = "Cloud Run must not grant allUsers the invoker role by default"
  }
}

run "cloud_run_load_balancer_flag_does_not_grant_anonymous_access" {
  command = plan
  module { source = "./gcp/services/cloud-run" }
  variables {
    create_load_balancer = true
  }

  assert {
    condition     = length(google_cloud_run_v2_service_iam_member.public_access) == 0
    error_message = "create_load_balancer must not make the service anonymous; that is allow_unauthenticated"
  }
}

run "cloud_run_anonymous_access_is_an_explicit_opt_in" {
  command = plan
  module { source = "./gcp/services/cloud-run" }
  variables {
    allow_unauthenticated = true
  }

  assert {
    condition     = length(google_cloud_run_v2_service_iam_member.public_access) == 1 && google_cloud_run_v2_service_iam_member.public_access[0].member == "allUsers" && google_cloud_run_v2_service_iam_member.public_access[0].role == "roles/run.invoker"
    error_message = "allow_unauthenticated = true must grant allUsers roles/run.invoker"
  }
}

run "cloud_run_named_invokers_are_granted" {
  command = plan
  module { source = "./gcp/services/cloud-run" }
  variables {
    invoker_members = ["serviceAccount:caller@test-project.iam.gserviceaccount.com", "group:platform@example.com"]
  }

  assert {
    condition     = length(google_cloud_run_v2_service_iam_member.invoker) == 2 && alltrue([for m in google_cloud_run_v2_service_iam_member.invoker : m.role == "roles/run.invoker"])
    error_message = "each invoker member must get roles/run.invoker"
  }
  assert {
    condition     = length(google_cloud_run_v2_service_iam_member.public_access) == 0
    error_message = "named invokers must not open the service to allUsers"
  }
}

run "cloud_run_ingress_defaults_to_all_traffic" {
  command = plan
  module { source = "./gcp/services/cloud-run" }

  assert {
    condition     = google_cloud_run_v2_service.bifrost.ingress == "INGRESS_TRAFFIC_ALL"
    error_message = "the default ingress is INGRESS_TRAFFIC_ALL"
  }
}

run "cloud_run_ingress_is_applied" {
  command = plan
  module { source = "./gcp/services/cloud-run" }
  variables {
    ingress = "INGRESS_TRAFFIC_INTERNAL_ONLY"
  }

  assert {
    condition     = google_cloud_run_v2_service.bifrost.ingress == "INGRESS_TRAFFIC_INTERNAL_ONLY"
    error_message = "ingress must reach the Cloud Run service"
  }
}

run "cloud_run_ingress_rejects_an_unknown_value" {
  command = plan
  module { source = "./gcp/services/cloud-run" }
  variables {
    ingress = "public"
  }
  expect_failures = [var.ingress]
}

# Grants are keyed by the member itself: a duplicate is one grant, and after
# an apply, removing the first member leaves the second member's grant at the
# same address, so the plan neither replaces nor destroys it.
run "cloud_run_duplicate_invokers_are_one_grant" {
  command = plan
  module { source = "./gcp/services/cloud-run" }
  variables {
    invoker_members = ["group:platform@example.com", "group:platform@example.com", "serviceAccount:caller@test-project.iam.gserviceaccount.com"]
  }

  assert {
    condition     = length(google_cloud_run_v2_service_iam_member.invoker) == 2
    error_message = "a member listed twice gets one grant, so no two resources own the same binding member"
  }
}

run "cloud_run_invokers_applied" {
  command = apply
  module { source = "./gcp/services/cloud-run" }
  variables {
    invoker_members = ["group:platform@example.com", "serviceAccount:caller@test-project.iam.gserviceaccount.com"]
  }

  assert {
    condition     = toset(keys(google_cloud_run_v2_service_iam_member.invoker)) == toset(["group:platform@example.com", "serviceAccount:caller@test-project.iam.gserviceaccount.com"])
    error_message = "each grant is keyed by its member"
  }
}

run "cloud_run_removing_an_invoker_keeps_the_others" {
  command = plan
  module { source = "./gcp/services/cloud-run" }
  variables {
    invoker_members = ["serviceAccount:caller@test-project.iam.gserviceaccount.com"]
  }

  assert {
    condition     = toset(keys(google_cloud_run_v2_service_iam_member.invoker)) == toset(["serviceAccount:caller@test-project.iam.gserviceaccount.com"])
    error_message = "the remaining member keeps the address it had, so its grant is not moved or recreated"
  }
  assert {
    condition     = google_cloud_run_v2_service_iam_member.invoker["serviceAccount:caller@test-project.iam.gserviceaccount.com"].member == "serviceAccount:caller@test-project.iam.gserviceaccount.com"
    error_message = "the grant at that address is still the remaining member's"
  }
}

