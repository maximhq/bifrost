# =============================================================================
# The GKE Postgres example plans offline against mocked providers. Its
# Service defaults to ClusterIP, so a deployment with the defaults has no
# public address; an operator who wants a public LoadBalancer sets
# service_type and, ideally, allowed_cidr.
# =============================================================================

mock_provider "google" {}
mock_provider "kubernetes" {}
mock_provider "random" {}

variables {
  project_id = "test-project"
}

run "example_defaults_to_cluster_ip" {
  command = plan

  assert {
    condition     = var.service_type == "ClusterIP"
    error_message = "the example Service must default to ClusterIP, got ${var.service_type}"
  }
}

# Unchanged: an explicit LoadBalancer with a narrow range still plans.
run "example_public_load_balancer_is_an_opt_in" {
  command = plan
  variables {
    service_type = "LoadBalancer"
    allowed_cidr = "203.0.113.0/24"
  }
}
