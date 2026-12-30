# =============================================================================
# Plans of terraform/examples/azure-aks-postgres whose AKS cluster
# tests/nested_plan.test.sh checks. The script copies this file into a scratch
# copy of the example and compares the planned cluster with
# tests/nested_plan.expect: the example passes network_policy to the cluster
# and sends none when it is unset.
# =============================================================================

mock_provider "aws" {}
mock_provider "google" {}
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
mock_provider "tls" {}

run "example_aks_postgres_network_policy_omitted" {
  command = plan
}

run "example_aks_postgres_network_policy_set" {
  command = plan
  variables {
    network_policy = "calico"
  }
}
