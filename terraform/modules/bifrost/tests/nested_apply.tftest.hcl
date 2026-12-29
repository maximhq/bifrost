# =============================================================================
# Consecutive applies on shared mocked state, for tests/nested_plan.test.sh: an
# ECS deployment behind the ALB is created over plain HTTP, then HTTPS is
# turned on, then off again, then its load balancer egress is restricted. The
# script reads the order Terraform started the resource actions of each apply
# in from its debug log and compares it with the apply: lines of
# tests/nested_plan.expect. Mocked providers accept every
# action, so this shows the order, not what ELB answers.
# =============================================================================

mock_provider "azurerm" {
  mock_data "azurerm_client_config" {
    defaults = {
      tenant_id       = "00000000-0000-0000-0000-000000000000"
      subscription_id = "00000000-0000-0000-0000-000000000000"
      object_id       = "00000000-0000-0000-0000-000000000000"
    }
  }
}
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
  # An apply hands generated values to arguments the provider validates, so the
  # ARNs the resources read from each other are well formed.
  mock_resource "aws_iam_role" {
    defaults = { arn = "arn:aws:iam::123456789012:role/test" }
  }
  mock_resource "aws_secretsmanager_secret" {
    defaults = { arn = "arn:aws:secretsmanager:us-east-1:123456789012:secret:test" }
  }
  mock_resource "aws_ecs_task_definition" {
    defaults = { arn = "arn:aws:ecs:us-east-1:123456789012:task-definition/test:1" }
  }
  mock_resource "aws_ecs_cluster" {
    defaults = { arn = "arn:aws:ecs:us-east-1:123456789012:cluster/test" }
  }
  mock_resource "aws_lb" {
    defaults = { arn = "arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/test/0123456789abcdef" }
  }
  mock_resource "aws_lb_target_group" {
    defaults = { arn = "arn:aws:elasticloadbalancing:us-east-1:123456789012:targetgroup/test/0123456789abcdef" }
  }
  mock_resource "aws_lb_listener" {
    defaults = { arn = "arn:aws:elasticloadbalancing:us-east-1:123456789012:listener/app/test/0123456789abcdef/0123456789abcdef" }
  }
}
mock_provider "google" {}
mock_provider "kubernetes" {}
mock_provider "random" {}
mock_provider "tls" {}

run "ecs_apply_http_only" {
  command = apply
  module { source = "./aws" }
  variables {
    service                      = "ecs"
    region                       = "us-east-1"
    name_prefix                  = "test"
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
  }
}

run "ecs_apply_https_on" {
  command = apply
  module { source = "./aws" }
  variables {
    service                      = "ecs"
    region                       = "us-east-1"
    name_prefix                  = "test"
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
    ecs_enable_https             = true
    ecs_https_hostname           = "bifrost.example.com"
    certificate_arn              = "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
  }
}

run "ecs_apply_https_off" {
  command = apply
  module { source = "./aws" }
  variables {
    service                      = "ecs"
    region                       = "us-east-1"
    name_prefix                  = "test"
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
  }
}

run "ecs_apply_restrict_egress" {
  command = apply
  module { source = "./aws" }
  variables {
    service                       = "ecs"
    region                        = "us-east-1"
    name_prefix                   = "test"
    tags                          = {}
    config_json                   = "{}"
    image                         = "maximhq/bifrost:latest"
    container_port                = 8080
    health_check_path             = "/health"
    desired_count                 = 1
    cpu                           = 1024
    memory                        = 2048
    create_load_balancer          = true
    enable_autoscaling            = false
    min_capacity                  = 1
    max_capacity                  = 3
    autoscaling_cpu_threshold     = 70
    autoscaling_memory_threshold  = 80
    create_cluster                = true
    kubernetes_namespace          = "bifrost"
    node_count                    = 1
    volume_size_gb                = 10
    restrict_load_balancer_egress = true
  }
  # AWS replaces the rule when its destination switches between a CIDR and a
  # security group; a mocked provider plans an update, so replace stands in for
  # that and the log shows the order a real replacement takes.
  plan_options {
    replace = [aws_vpc_security_group_egress_rule.load_balancer_all_outbound[0]]
  }
}
