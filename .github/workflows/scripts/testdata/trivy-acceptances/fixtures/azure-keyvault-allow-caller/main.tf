# A third caller of the Azure module that opens the Key Vault network ACL and
# the subnet rule without a written acceptance of its own. The acceptances sit
# at the two example callers, so this caller's findings must still be
# reported. The case copies this file next to a copy of terraform/modules.
module "bifrost" {
  source  = "../terraform/modules/bifrost/azure"
  service = "aci"

  config_json       = "{}"
  image             = "maximhq/bifrost:v1.0.0"
  container_port    = 8080
  health_check_path = "/health"

  region              = "eastus"
  name_prefix         = "other"
  tags                = {}
  resource_group_name = "other-rg"

  key_vault_network_default_action = "Allow"

  desired_count = 1
  cpu           = 1
  memory        = 2048
  allowed_cidr  = "*"

  create_load_balancer         = false
  enable_autoscaling           = false
  min_capacity                 = 1
  max_capacity                 = 1
  autoscaling_cpu_threshold    = 80
  autoscaling_memory_threshold = 80
  create_cluster               = false
  kubernetes_namespace         = "bifrost"
  node_count                   = 0
  volume_size_gb               = 10
}
