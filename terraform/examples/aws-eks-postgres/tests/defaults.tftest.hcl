# =============================================================================
# The EKS Postgres example plans offline against mocked providers. Its
# Service defaults to ClusterIP, so a deployment with the defaults has no
# public address; an operator who wants a public LoadBalancer sets
# service_type and, ideally, allowed_cidr.
# =============================================================================

mock_provider "aws" {
  mock_data "aws_availability_zones" {
    defaults = { names = ["us-east-1a", "us-east-1b", "us-east-1c"] }
  }
  mock_data "aws_caller_identity" {
    defaults = { account_id = "123456789012" }
  }
  mock_data "aws_region" {
    defaults = { name = "us-east-1" }
  }
  mock_data "aws_iam_policy_document" {
    defaults = { json = "{\"Version\":\"2012-10-17\",\"Statement\":[]}" }
  }
}
mock_provider "kubernetes" {}
mock_provider "random" {}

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
