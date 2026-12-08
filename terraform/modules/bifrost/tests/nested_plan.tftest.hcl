# =============================================================================
# Plans whose nested resources tests/nested_plan.test.sh checks. A run block
# cannot read a resource inside a nested module, so that script runs this file
# with `terraform test -json -verbose` and compares the planned resources of
# each run with tests/nested_plan.expect. Run it through the script: the runs
# that target the root module need the provider requirements the script adds
# to its scratch copy. Every provider the root module loads has a mock here;
# the script refuses to plan otherwise.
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
}
mock_provider "google" {}
mock_provider "kubernetes" {}
mock_provider "random" {}
mock_provider "tls" {}

# --- AKS: Network Contributor on the subnet, for every network input shape ---

run "aks_subnet_role_with_module_network" {
  command = plan
  module { source = "./azure" }
  variables {
    service                      = "aks"
    region                       = "eastus"
    name_prefix                  = "test"
    tags                         = {}
    config_json                  = "{}"
    image                        = "maximhq/bifrost:latest"
    container_port               = 8080
    health_check_path            = "/health"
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
  }
}

run "aks_subnet_role_with_existing_network" {
  command = plan
  module { source = "./azure" }
  variables {
    service                      = "aks"
    region                       = "eastus"
    name_prefix                  = "test"
    tags                         = {}
    config_json                  = "{}"
    image                        = "maximhq/bifrost:latest"
    container_port               = 8080
    health_check_path            = "/health"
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
    existing_vpc_id              = "/subscriptions/0/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/shared"
    existing_subnet_ids          = ["/subscriptions/0/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/shared/subnets/one"]
  }
}

# The subnet list comes from another resource, so it is unknown while planning.
run "aks_subnet_role_with_computed_subnet_list" {
  command = plan
  module { source = "./tests/computed_subnets" }
}

# --- EKS API endpoint inputs through the root module ---

run "root_eks_endpoint_inputs_omitted" {
  command = plan
  variables {
    cloud_provider = "aws"
    service        = "eks"
    region         = "us-east-1"
    config_json    = jsonencode({})
  }
}

run "root_eks_endpoint_public_off" {
  command = plan
  variables {
    cloud_provider         = "aws"
    service                = "eks"
    region                 = "us-east-1"
    config_json            = jsonencode({})
    endpoint_public_access = false
  }
}

run "root_eks_endpoint_public_cidrs" {
  command = plan
  variables {
    cloud_provider         = "aws"
    service                = "eks"
    region                 = "us-east-1"
    config_json            = jsonencode({})
    endpoint_public_access = true
    public_access_cidrs    = ["203.0.113.0/24", "198.51.100.7/32"]
  }
}

run "root_eks_endpoint_rejects_host_bits" {
  command = plan
  variables {
    cloud_provider      = "aws"
    service             = "eks"
    region              = "us-east-1"
    config_json         = jsonencode({})
    public_access_cidrs = ["203.0.113.7/24"]
  }
  expect_failures = [var.public_access_cidrs]
}

# --- ECS HTTPS and load balancer egress inputs through the root module ---

run "root_ecs_inputs_omitted" {
  command = plan
  variables {
    cloud_provider       = "aws"
    service              = "ecs"
    region               = "us-east-1"
    config_json          = jsonencode({})
    create_load_balancer = true
    certificate_arn      = "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
  }
}

run "root_ecs_https_and_restricted_egress" {
  command = plan
  variables {
    cloud_provider                = "aws"
    service                       = "ecs"
    region                        = "us-east-1"
    config_json                   = jsonencode({})
    create_load_balancer          = true
    certificate_arn               = "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
    ecs_enable_https              = true
    ecs_https_hostname            = "bifrost.example.com"
    restrict_load_balancer_egress = true
  }
}

run "root_ecs_https_rejects_hostname_with_scheme" {
  command = plan
  variables {
    cloud_provider       = "aws"
    service              = "ecs"
    region               = "us-east-1"
    config_json          = jsonencode({})
    create_load_balancer = true
    certificate_arn      = "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
    ecs_enable_https     = true
    ecs_https_hostname   = "https://bifrost.example.com"
  }
  expect_failures = [var.ecs_https_hostname]
}

run "root_ecs_https_rejects_blank_certificate" {
  command = plan
  variables {
    cloud_provider       = "aws"
    service              = "ecs"
    region               = "us-east-1"
    config_json          = jsonencode({})
    create_load_balancer = true
    certificate_arn      = ""
    ecs_enable_https     = true
    ecs_https_hostname   = "bifrost.example.com"
  }
  expect_failures = [terraform_data.validate_service_combination]
}

run "root_ecs_https_rejects_missing_certificate" {
  command = plan
  variables {
    cloud_provider       = "aws"
    service              = "ecs"
    region               = "us-east-1"
    config_json          = jsonencode({})
    create_load_balancer = true
    ecs_enable_https     = true
    ecs_https_hostname   = "bifrost.example.com"
  }
  expect_failures = [terraform_data.validate_service_combination]
}

# The certificate ARN comes from another resource, so it is unknown while
# planning; the listeners are planned all the same.
run "ecs_https_with_computed_certificate" {
  command = plan
  module { source = "./tests/computed_certificate" }
}

# --- AKS network policy through the root module ---

run "root_aks_network_policy_omitted" {
  command = plan
  variables {
    cloud_provider = "azure"
    service        = "aks"
    region         = "eastus"
    config_json    = jsonencode({})
  }
}

run "root_aks_network_policy_set" {
  command = plan
  variables {
    cloud_provider = "azure"
    service        = "aks"
    region         = "eastus"
    config_json    = jsonencode({})
    network_policy = "calico"
  }
}
