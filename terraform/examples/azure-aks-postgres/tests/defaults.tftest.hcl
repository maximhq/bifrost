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
