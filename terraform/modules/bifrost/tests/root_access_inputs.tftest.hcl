# =============================================================================
# Root-module inputs that narrow who reaches a deployment, asserted on the
# root module itself: each input's default keeps today's behaviour, an opt-in
# value is accepted, and a malformed value is rejected at its own variable.
#
#   variables gke_master_authorized_cidr (default "0.0.0.0/0", must be a
#   CIDR) and ingress_cidr_enforced_by_caller (default false).
# Like the invalid-input runs in root_validation.tftest.hcl these run against
# the root module without the wrapper, so they are a local `terraform test`.
# =============================================================================

mock_provider "kubernetes" {}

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
}

# --- opt-in values are accepted ---

run "access_inputs_accept_opt_in_values" {
  command = plan
  variables {
    gke_master_authorized_cidr      = "198.51.100.0/24"
    ingress_cidr_enforced_by_caller = true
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
