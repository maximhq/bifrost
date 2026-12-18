# =============================================================================
# Test fixture: calls ./azure with an existing VNet whose subnet list is
# computed by another resource, so the list is unknown while planning. Used by
# tests/nested_plan.tftest.hcl.
# =============================================================================

terraform {
  required_providers {
    azurerm = {
      source  = "hashicorp/azurerm"
      version = ">= 3.116.0, < 5.0"
    }
    kubernetes = {
      source = "hashicorp/kubernetes"
    }
    random = {
      source = "hashicorp/random"
    }
  }
}

variable "service" {
  type    = string
  default = "aks"
}

resource "terraform_data" "network" {
  input = ["/subscriptions/0/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/shared/subnets/one"]
}

module "bifrost" {
  source = "../../azure"

  service                      = var.service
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

  existing_vpc_id     = "/subscriptions/0/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/shared"
  existing_subnet_ids = terraform_data.network.output
}
