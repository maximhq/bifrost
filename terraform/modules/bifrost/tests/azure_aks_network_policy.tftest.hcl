# =============================================================================
# AKS network policy is opt-in. With the default (network_policy = null) the
# cluster's network_profile is azure CNI, the fixed service
# CIDR and DNS IP, and no network policy. Setting network_policy passes it to
# the cluster; changing or removing a policy an existing cluster has replaces
# the cluster, which is why it is not on by default. Runs that assert the cluster target
# ./azure/services/aks directly, since a run cannot read a resource inside a
# nested module; runs through ./azure check the input reaches the service
# module (its cluster_network_policy output) and is validated there.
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
  # Shared by ./azure and ./azure/services/aks
  name_prefix                  = "test"
  region                       = "eastus"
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

  # ./azure only
  service = "aks"

  # ./azure/services/aks only
  resource_group_name   = "test-rg"
  subnet_ids            = ["/subscriptions/0/resourceGroups/test-rg/providers/Microsoft.Network/virtualNetworks/test/subnets/test"]
  identity_id           = "/subscriptions/0/resourceGroups/test-rg/providers/Microsoft.ManagedIdentity/userAssignedIdentities/test"
  identity_principal_id = "00000000-0000-0000-0000-000000000001"
}

# --- Defaults: azure CNI, fixed service CIDR, no network policy sent ---

run "aks_network_profile_default_unchanged" {
  command = plan
  module { source = "./azure/services/aks" }

  assert {
    condition     = azurerm_kubernetes_cluster.this[0].network_profile[0].network_plugin == "azure"
    error_message = "the network plugin stays azure"
  }
  assert {
    condition     = azurerm_kubernetes_cluster.this[0].network_profile[0].service_cidr == "10.1.0.0/16" && azurerm_kubernetes_cluster.this[0].network_profile[0].dns_service_ip == "10.1.0.10"
    error_message = "the service CIDR and DNS IP do not change"
  }
  assert {
    condition     = azurerm_kubernetes_cluster.this[0].name == "test-aks"
    error_message = "the cluster name does not change"
  }
}

# --- New input: network_policy ---

run "aks_network_policy_default_is_null" {
  command = plan
  module { source = "./azure/services/aks" }

  assert {
    condition     = output.cluster_network_policy == null
    error_message = "by default no network policy is sent to AKS, so an existing cluster is not replaced"
  }
}

run "aks_network_policy_azure" {
  command = plan
  module { source = "./azure/services/aks" }
  variables {
    network_policy = "azure"
  }

  assert {
    condition     = azurerm_kubernetes_cluster.this[0].network_profile[0].network_policy == "azure"
    error_message = "network_policy must reach the cluster's network_profile"
  }
  assert {
    condition     = azurerm_kubernetes_cluster.this[0].network_profile[0].network_plugin == "azure"
    error_message = "setting a network policy keeps the azure CNI plugin"
  }
  assert {
    condition     = output.cluster_network_policy == "azure"
    error_message = "cluster_network_policy reports the policy sent to AKS"
  }
}

run "aks_network_policy_calico" {
  command = plan
  module { source = "./azure/services/aks" }
  variables {
    network_policy = "calico"
  }

  assert {
    condition     = azurerm_kubernetes_cluster.this[0].network_profile[0].network_policy == "calico"
    error_message = "network_policy = calico must reach the cluster's network_profile"
  }
}

run "aks_network_policy_external_cluster_untouched" {
  command = plan
  module { source = "./azure/services/aks" }
  variables {
    create_cluster = false
    network_policy = "azure"
  }

  assert {
    condition     = length(azurerm_kubernetes_cluster.this) == 0
    error_message = "with create_cluster = false no cluster is planned, whatever network_policy says"
  }
  assert {
    condition     = output.cluster_network_policy == null
    error_message = "cluster_network_policy is null when the cluster is not managed here"
  }
}

run "aks_network_policy_rejects_unknown_value" {
  command = plan
  module { source = "./azure/services/aks" }
  variables {
    network_policy = "weave"
  }
  expect_failures = [var.network_policy]
}

# --- Wiring through ./azure ---

run "aks_network_policy_default_through_azure_module" {
  command = plan
  module { source = "./azure" }

  assert {
    condition     = module.aks[0].cluster_network_policy == null
    error_message = "./azure sends no network policy by default"
  }
}

run "aks_network_policy_through_azure_module" {
  command = plan
  module { source = "./azure" }
  variables {
    network_policy = "azure"
  }

  assert {
    condition     = module.aks[0].cluster_network_policy == "azure"
    error_message = "./azure must pass network_policy to the AKS service"
  }
}

run "aks_network_policy_rejects_unknown_value_in_azure_module" {
  command = plan
  module { source = "./azure" }
  variables {
    network_policy = "weave"
  }
  expect_failures = [var.network_policy]
}
