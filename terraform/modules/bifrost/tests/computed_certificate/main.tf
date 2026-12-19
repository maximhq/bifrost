# =============================================================================
# Test fixture: turns on ECS HTTPS with a certificate ARN that another resource
# computes, so the ARN is unknown while planning, once through ./aws and once
# through the root module. Used by tests/nested_plan.tftest.hcl, which runs in
# a scratch copy where the root module configures no provider of its own.
# =============================================================================

terraform {
  required_providers {
    aws        = { source = "hashicorp/aws" }
    google     = { source = "hashicorp/google" }
    azurerm    = { source = "hashicorp/azurerm" }
    kubernetes = { source = "hashicorp/kubernetes" }
    random     = { source = "hashicorp/random" }
    tls        = { source = "hashicorp/tls" }
  }
}

resource "terraform_data" "certificate" {
  input = "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
}

module "platform" {
  source = "../../aws"

  service                      = "ecs"
  region                       = "us-east-1"
  name_prefix                  = "platform"
  tags                         = {}
  config_json                  = "{}"
  image                        = "maximhq/bifrost:latest"
  container_port               = 8080
  health_check_path            = "/health"
  desired_count                = 1
  cpu                          = 1024
  memory                       = 2048
  create_load_balancer         = true
  enable_autoscaling           = false
  min_capacity                 = 1
  max_capacity                 = 3
  autoscaling_cpu_threshold    = 70
  autoscaling_memory_threshold = 80
  create_cluster               = true
  kubernetes_namespace         = "bifrost"
  node_count                   = 1
  volume_size_gb               = 10

  ecs_enable_https   = true
  ecs_https_hostname = "bifrost.example.com"
  certificate_arn    = terraform_data.certificate.output
}

module "root" {
  source = "../../"

  cloud_provider       = "aws"
  service              = "ecs"
  region               = "us-east-1"
  name_prefix          = "root"
  config_json          = jsonencode({})
  create_load_balancer = true

  ecs_enable_https   = true
  ecs_https_hostname = "bifrost.example.com"
  certificate_arn    = terraform_data.certificate.output
}
