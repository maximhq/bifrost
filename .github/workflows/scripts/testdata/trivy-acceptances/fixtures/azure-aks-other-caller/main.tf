# A cluster outside the Bifrost module with no network policy. Its finding
# must still be reported.
resource "azurerm_kubernetes_cluster" "other" {
  name                = "other"
  location            = "eastus"
  resource_group_name = "other-rg"
  dns_prefix          = "other"

  default_node_pool {
    name       = "default"
    node_count = 1
    vm_size    = "Standard_D2s_v3"
  }

  identity {
    type = "SystemAssigned"
  }
}
