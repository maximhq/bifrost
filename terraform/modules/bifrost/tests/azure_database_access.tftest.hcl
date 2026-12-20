# =============================================================================
# Who reaches the Azure PostgreSQL server. The rule that admits every Azure
# address stays on by default (the container group has no fixed egress
# address) and can be turned off; named addresses get one rule each.
#
# Interface:
#   ./azure: variables database_allow_azure_services (default true) and
#     database_allowed_ips (list of IPv4 addresses, default [], rejects a
#     value that is not an address); resource
#     azurerm_postgresql_flexible_server_firewall_rule.allowed_ip with
#     for_each over database_allowed_ips, start and end both the address.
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
mock_provider "kubernetes" {}
mock_provider "random" {}

variables {
  service                      = "aci"
  config_json                  = "{}"
  image                        = "maximhq/bifrost:latest"
  container_port               = 8080
  health_check_path            = "/health"
  region                       = "eastus"
  name_prefix                  = "test"
  tags                         = {}
  desired_count                = 1
  cpu                          = 1000
  memory                       = 2048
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
  create_database              = true
}

run "database_admits_azure_services_by_default" {
  command = plan
  module { source = "./azure" }

  assert {
    condition     = var.database_allow_azure_services == true && length(azurerm_postgresql_flexible_server_firewall_rule.azure_services) == 1
    error_message = "the Azure-wide rule stays on by default"
  }
  assert {
    condition     = length(azurerm_postgresql_flexible_server_firewall_rule.allowed_ip) == 0
    error_message = "no named-address rules by default"
  }
}

run "database_azure_services_rule_can_be_turned_off" {
  command = plan
  module { source = "./azure" }
  variables {
    database_allow_azure_services = false
    database_allowed_ips          = ["198.51.100.7", "198.51.100.8"]
  }

  assert {
    condition     = length(azurerm_postgresql_flexible_server_firewall_rule.azure_services) == 0
    error_message = "database_allow_azure_services = false must drop the 0.0.0.0 rule"
  }
  assert {
    condition     = length(azurerm_postgresql_flexible_server_firewall_rule.allowed_ip) == 2 && alltrue([for r in azurerm_postgresql_flexible_server_firewall_rule.allowed_ip : r.start_ip_address == r.end_ip_address])
    error_message = "each named address gets one single-address rule"
  }
  assert {
    condition     = toset([for r in azurerm_postgresql_flexible_server_firewall_rule.allowed_ip : r.start_ip_address]) == toset(["198.51.100.7", "198.51.100.8"])
    error_message = "the rules admit exactly the named addresses"
  }
}

run "database_allowed_ips_rejects_a_range" {
  command = plan
  module { source = "./azure" }
  variables {
    database_allowed_ips = ["198.51.100.0/24"]
  }
  expect_failures = [var.database_allowed_ips]
}

run "no_database_no_firewall_rules" {
  command = plan
  module { source = "./azure" }
  variables {
    create_database      = false
    database_allowed_ips = ["198.51.100.7"]
  }

  assert {
    condition     = length(azurerm_postgresql_flexible_server_firewall_rule.azure_services) == 0 && length(azurerm_postgresql_flexible_server_firewall_rule.allowed_ip) == 0
    error_message = "without a managed database there is no server to open"
  }
}

run "database_allowed_ips_rejects_the_azure_services_marker" {
  command = plan
  module { source = "./azure" }
  variables {
    database_allow_azure_services = false
    database_allowed_ips          = ["198.51.100.7", "0.0.0.0"]
  }
  expect_failures = [var.database_allowed_ips]
}

# Rules are keyed by the address and named after it: a duplicate is one
# rule, and an address keeps the same key and name whatever else the list
# holds, so removing or reordering entries leaves the others' rules alone.
run "database_allowed_ips_rules_are_named_after_the_address" {
  command = plan
  module { source = "./azure" }
  variables {
    database_allow_azure_services = false
    database_allowed_ips          = ["198.51.100.8", "198.51.100.7", "198.51.100.8"]
  }

  assert {
    condition     = toset(keys(azurerm_postgresql_flexible_server_firewall_rule.allowed_ip)) == toset(["198.51.100.7", "198.51.100.8"])
    error_message = "one rule per address, keyed by the address; a duplicate is one rule"
  }
  assert {
    condition     = azurerm_postgresql_flexible_server_firewall_rule.allowed_ip["198.51.100.7"].name == "allow-ip-198-51-100-7"
    error_message = "the rule name is derived from the address, not its position"
  }
}

run "database_removing_an_address_keeps_the_others" {
  command = plan
  module { source = "./azure" }
  variables {
    database_allow_azure_services = false
    database_allowed_ips          = ["198.51.100.8"]
  }

  assert {
    condition     = toset(keys(azurerm_postgresql_flexible_server_firewall_rule.allowed_ip)) == toset(["198.51.100.8"]) && azurerm_postgresql_flexible_server_firewall_rule.allowed_ip["198.51.100.8"].name == "allow-ip-198-51-100-8"
    error_message = "the remaining address keeps its rule, name and address unchanged"
  }
}

