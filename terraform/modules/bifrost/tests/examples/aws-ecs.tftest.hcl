# =============================================================================
# Plans of terraform/examples/aws-ecs that tests/nested_plan.test.sh checks
# against tests/nested_plan.expect: with the defaults the task security group
# admits 0.0.0.0/0 as before, and allowed_cidr narrows it.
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
mock_provider "google" {}
mock_provider "azurerm" {}
mock_provider "kubernetes" {}
mock_provider "random" {}
mock_provider "tls" {}

run "example_ecs_defaults_keep_the_open_range" {
  command = plan
}

run "example_ecs_allowed_cidr_narrows_the_service" {
  command = plan
  variables {
    allowed_cidr = "198.51.100.0/24"
  }
}
