# =============================================================================
# Root-module inputs that narrow who reaches a deployment, asserted on the
# root module itself: each input's default leaves the range open and grants
# nothing extra, an opt-in
# value is accepted, and a malformed value is rejected at its own variable.
# image_digest, when set, replaces the tag in the image reference.
#
#   variables gke_master_authorized_cidr (default "0.0.0.0/0", must be a
#   CIDR), ingress_cidr_enforced_by_caller (default false),
#   cloud_run_allow_unauthenticated (default false), cloud_run_ingress
#   (default "INGRESS_TRAFFIC_ALL", one of the three Cloud Run values),
#   cloud_run_invoker_members (default [], rejects allUsers and
#   allAuthenticatedUsers; cloud_run_allow_unauthenticated grants allUsers),
#   database_allow_azure_services (default true), database_allowed_ips
#   (default [], IPv4 addresses only), image_digest (default null, the form
#   sha256:<64 hex>); local.image = "<image_repository>@<image_digest>" when
#   image_digest is set, else "<image_repository>:<image_tag>".
# They run against the root module itself, through tests/root_inputs.test.sh,
# which declares the providers and removes the root provider block in a
# scratch copy so the mocks below replace every provider.
# =============================================================================

mock_provider "aws" {}
mock_provider "google" {}
mock_provider "azurerm" {}
mock_provider "kubernetes" {}
mock_provider "random" {}
mock_provider "tls" {}

variables {
  cloud_provider = "kubernetes"
  service        = "deployment"
  region         = "local"
  config_json    = "{}"
}

run "access_inputs_default_to_open_ranges" {
  command = plan

  assert {
    condition     = var.gke_master_authorized_cidr == "0.0.0.0/0"
    error_message = "gke_master_authorized_cidr defaults to 0.0.0.0/0"
  }
  assert {
    condition     = var.ingress_cidr_enforced_by_caller == false
    error_message = "ingress_cidr_enforced_by_caller defaults to false"
  }
  assert {
    condition     = var.cloud_run_allow_unauthenticated == false
    error_message = "cloud_run_allow_unauthenticated defaults to false"
  }
  assert {
    condition     = var.cloud_run_ingress == "INGRESS_TRAFFIC_ALL"
    error_message = "cloud_run_ingress defaults to INGRESS_TRAFFIC_ALL"
  }
  assert {
    condition     = length(var.cloud_run_invoker_members) == 0
    error_message = "cloud_run_invoker_members defaults to an empty list"
  }
  assert {
    condition     = var.database_allow_azure_services == true
    error_message = "database_allow_azure_services defaults to true"
  }
  assert {
    condition     = length(var.database_allowed_ips) == 0
    error_message = "database_allowed_ips defaults to an empty list"
  }
  assert {
    condition     = var.image_digest == null
    error_message = "image_digest defaults to null"
  }
}

# --- image reference ---

run "image_uses_the_tag_without_a_digest" {
  command = plan
  variables {
    image_tag = "v1.2.3"
  }

  assert {
    condition     = local.image == "maximhq/bifrost:v1.2.3"
    error_message = "without image_digest the image is <repository>:<tag>"
  }
}

run "image_digest_wins_over_the_tag" {
  command = plan
  variables {
    image_tag    = "v1.2.3"
    image_digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
  }

  assert {
    condition     = local.image == "maximhq/bifrost@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
    error_message = "image_digest must replace the tag: <repository>@sha256:<digest>"
  }
}

run "image_digest_rejects_a_tag" {
  command = plan
  variables {
    image_digest = "latest"
  }
  expect_failures = [var.image_digest]
}

# --- opt-in values are accepted ---

run "access_inputs_accept_opt_in_values" {
  command = plan
  variables {
    gke_master_authorized_cidr      = "198.51.100.0/24"
    ingress_cidr_enforced_by_caller = true
    cloud_run_allow_unauthenticated = true
    cloud_run_ingress               = "INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER"
    cloud_run_invoker_members       = ["serviceAccount:caller@test-project.iam.gserviceaccount.com"]
    database_allow_azure_services   = false
    database_allowed_ips            = ["198.51.100.7"]
  }
}

# --- malformed values are rejected ---

run "gke_master_authorized_cidr_rejects_a_non_cidr" {
  command = plan
  variables {
    gke_master_authorized_cidr = "anywhere"
  }
  expect_failures = [var.gke_master_authorized_cidr]
}

run "allowed_cidr_accepts_an_ipv6_range" {
  command = plan
  variables {
    allowed_cidr = "2001:db8::/32"
  }
}

run "allowed_cidr_accepts_star" {
  command = plan
  variables {
    allowed_cidr = "*"
  }
}

run "allowed_cidr_rejects_a_list" {
  command = plan
  variables {
    allowed_cidr = "203.0.113.0/24,198.51.100.0/24"
  }
  expect_failures = [var.allowed_cidr]
}

run "cloud_run_ingress_rejects_an_unknown_value" {
  command = plan
  variables {
    cloud_run_ingress = "all"
  }
  expect_failures = [var.cloud_run_ingress]
}

run "cloud_run_invoker_members_reject_all_users" {
  command = plan
  variables {
    cloud_run_invoker_members = ["allUsers"]
  }
  expect_failures = [var.cloud_run_invoker_members]
}

run "database_allowed_ips_rejects_a_non_address" {
  command = plan
  variables {
    database_allowed_ips = ["not-an-ip"]
  }
  expect_failures = [var.database_allowed_ips]
}

run "database_allowed_ips_rejects_the_azure_services_marker" {
  command = plan
  variables {
    database_allowed_ips = ["0.0.0.0"]
  }
  expect_failures = [var.database_allowed_ips]
}

