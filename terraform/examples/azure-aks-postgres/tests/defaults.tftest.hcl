# =============================================================================
# The AKS Postgres example with its defaults plans. Runs offline against mocked
# providers. What the example sends to the cluster for network_policy is
# checked on the planned cluster by
# terraform/modules/bifrost/tests/nested_plan.test.sh
# (tests/examples/azure-aks-postgres.tftest.hcl there).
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

run "example_default_plan" {
  command = plan
}

# The Service defaults to ClusterIP, so a deployment with the defaults has no
# public address.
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
