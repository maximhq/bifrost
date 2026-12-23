# =============================================================================
# Plans of terraform/examples/azure-aks whose AKS cluster
# tests/nested_plan.test.sh checks. The script copies this file into a scratch
# copy of the example and compares the planned cluster with
# tests/nested_plan.expect: the example passes network_policy to the cluster
# and sends none when it is unset, and it plans an Ingress only when
# create_load_balancer is on with a domain_name.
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

run "example_aks_network_policy_omitted" {
  command = plan
}

run "example_aks_network_policy_set" {
  command = plan
  variables {
    network_policy = "calico"
  }
}

run "example_aks_ingress_opt_in" {
  command = plan
  variables {
    create_load_balancer = true
    domain_name          = "bifrost.example.com"
  }
}

# A service tag cannot be written as the ingress-nginx allowlist, so the
# caller states that it enforces the range itself.
run "example_aks_ingress_caller_enforced" {
  command = plan
  variables {
    create_load_balancer            = true
    domain_name                     = "bifrost.example.com"
    allowed_cidr                    = "AzureFrontDoor.Backend"
    ingress_cidr_enforced_by_caller = true
  }
}
