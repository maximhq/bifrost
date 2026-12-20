# =============================================================================
# PostgreSQL on EKS admits the subnets the module creates, not the whole VPC,
# whether the module also creates the VPC or the caller supplies one. Subnets
# the caller supplies keep one rule per subnet CIDR, as today, and ECS keeps
# admitting only the task security group.
#
# Interface:
#   ./aws: aws_vpc_security_group_ingress_rule.database_from_module_subnet,
#     count = length(local.azs) when the module creates the subnets on EKS
#     with a managed database, cidr_ipv4 = the module subnet CIDR
#     (cidrsubnet("10.0.0.0/16", 8, count.index)); the VPC-wide rules
#     database_from_vpc and database_from_existing_vpc are gone.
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
  # Caller subnets are looked up for their CIDR; the mock answers a network.
  mock_data "aws_subnet" {
    defaults = { cidr_block = "10.20.0.0/24" }
  }
}
mock_provider "kubernetes" {}
mock_provider "random" {}

variables {
  service                      = "eks"
  config_json                  = "{}"
  image                        = "maximhq/bifrost:latest"
  container_port               = 8080
  health_check_path            = "/health"
  region                       = "us-east-1"
  name_prefix                  = "test"
  tags                         = {}
  desired_count                = 1
  cpu                          = 1024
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
  create_database              = true
}

run "eks_database_admits_module_subnets_with_module_vpc" {
  command = plan
  module { source = "./aws" }

  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.database_from_module_subnet) == 2
    error_message = "one PostgreSQL rule per module-created subnet"
  }
  assert {
    condition     = toset([for r in aws_vpc_security_group_ingress_rule.database_from_module_subnet : r.cidr_ipv4]) == toset(["10.0.0.0/24", "10.0.1.0/24"])
    error_message = "the rules must admit exactly the module subnet CIDRs, never the VPC CIDR"
  }
  assert {
    condition     = alltrue([for r in aws_vpc_security_group_ingress_rule.database_from_module_subnet : r.from_port == 5432 && r.to_port == 5432 && r.ip_protocol == "tcp"])
    error_message = "the rules open PostgreSQL only"
  }
}

run "eks_database_admits_module_subnets_in_caller_vpc" {
  command = plan
  module { source = "./aws" }
  variables {
    existing_vpc_id = "vpc-12345"
  }

  assert {
    condition     = toset([for r in aws_vpc_security_group_ingress_rule.database_from_module_subnet : r.cidr_ipv4]) == toset(["10.0.0.0/24", "10.0.1.0/24"])
    error_message = "with a caller VPC and module subnets the rules still admit only the module subnet CIDRs"
  }
}

run "eks_database_keeps_per_subnet_rules_for_caller_subnets" {
  command = plan
  module { source = "./aws" }
  variables {
    existing_vpc_id     = "vpc-12345"
    existing_subnet_ids = ["subnet-a", "subnet-b"]
  }

  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.database_from_module_subnet) == 0
    error_message = "caller subnets do not get the module-subnet rules"
  }
  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.database_from_subnet) == 2
    error_message = "caller subnets keep one rule per subnet, as today"
  }
}

run "ecs_database_has_no_subnet_rules" {
  command = plan
  module { source = "./aws" }
  variables {
    service = "ecs"
  }

  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.database_from_module_subnet) == 0 && length(aws_vpc_security_group_ingress_rule.database_from_subnet) == 0
    error_message = "ECS admits the task security group, not subnet ranges"
  }
}
