# =============================================================================
# Azure Platform Module - Shared Infrastructure
# =============================================================================

terraform {
  required_providers {
    azurerm = {
      source = "hashicorp/azurerm"
      # 3.116.0 is the first release that exposes public_network_access_enabled
      # as a settable attribute on azurerm_postgresql_flexible_server; earlier
      # versions declare it computed-only, so the assignment below is invalid.
      # 5.0 removed skip_provider_registration (used by the root module's
      # default provider block, deprecated but accepted through 4.x) and
      # azurerm_subnet.service_endpoints. A fresh init without this cap
      # resolves 5.x and fails validation.
      version = ">= 3.116.0, < 5.0"
    }
  }
}

data "azurerm_client_config" "current" {}

locals {
  # Sanitize name_prefix for resources that require alphanumeric-only names
  name_prefix_clean = replace(var.name_prefix, "-", "")

  # Resolve resource group: use existing or create new
  resource_group_name = var.resource_group_name != null ? var.resource_group_name : azurerm_resource_group.this[0].name
  resource_group_id   = var.resource_group_name != null ? data.azurerm_resource_group.existing[0].id : azurerm_resource_group.this[0].id

  # Resolve networking: use existing or create new
  vnet_id = var.existing_vpc_id != null ? var.existing_vpc_id : azurerm_virtual_network.this[0].id
  # Splat rather than [0]: with a mismatched pair the created subnet has count 0,
  # and the precondition below must be the error the plan reports.
  subnet_ids = var.existing_subnet_ids != null ? var.existing_subnet_ids : azurerm_subnet.this[*].id
}

# existing_vpc_id and existing_subnet_ids must arrive together; otherwise the
# plan either indexes a subnet that is never created or builds a VNet the given
# subnets do not belong to.
resource "terraform_data" "validate_network_inputs" {
  lifecycle {
    precondition {
      condition     = (var.existing_vpc_id == null) == (var.existing_subnet_ids == null)
      error_message = "existing_vpc_id and existing_subnet_ids must be set together: pass both to reuse a network, or neither to create one."
    }
  }
}

# =============================================================================
# Resource Group
# =============================================================================

data "azurerm_resource_group" "existing" {
  count = var.resource_group_name != null ? 1 : 0
  name  = var.resource_group_name
}

resource "azurerm_resource_group" "this" {
  count    = var.resource_group_name == null ? 1 : 0
  name     = "${var.name_prefix}-rg"
  location = var.region
  tags     = var.tags
}

# =============================================================================
# Virtual Network (optional - skip if existing_vpc_id provided)
# =============================================================================

resource "azurerm_virtual_network" "this" {
  count               = var.existing_vpc_id == null ? 1 : 0
  name                = "${var.name_prefix}-vnet"
  location            = var.region
  resource_group_name = local.resource_group_name
  address_space       = ["10.0.0.0/16"]
  tags                = var.tags
}

resource "azurerm_subnet" "this" {
  count                = var.existing_vpc_id == null ? 1 : 0
  name                 = "${var.name_prefix}-subnet"
  resource_group_name  = local.resource_group_name
  virtual_network_name = azurerm_virtual_network.this[0].name
  address_prefixes     = ["10.0.1.0/24"]
  service_endpoints    = ["Microsoft.KeyVault"]
}

# =============================================================================
# Network Security Group
# =============================================================================

resource "azurerm_network_security_group" "this" {
  name                = "${var.name_prefix}-nsg"
  location            = var.region
  resource_group_name = local.resource_group_name
  tags                = var.tags

  security_rule {
    name                       = "allow-bifrost-inbound"
    priority                   = 100
    direction                  = "Inbound"
    access                     = "Allow"
    protocol                   = "Tcp"
    source_port_range          = "*"
    destination_port_range     = tostring(var.container_port)
    source_address_prefix      = local.nsg_source_prefix
    destination_address_prefix = "*"
  }

  # AKS does not add Service rules to a custom subnet NSG, so a LoadBalancer
  # Service on port 80 needs its own inbound rule here.
  dynamic "security_rule" {
    for_each = var.service == "aks" && var.service_type == "LoadBalancer" ? [1] : []
    content {
      name                       = "allow-bifrost-service-inbound"
      priority                   = 110
      direction                  = "Inbound"
      access                     = "Allow"
      protocol                   = "Tcp"
      source_port_range          = "*"
      destination_port_range     = "80"
      source_address_prefix      = local.nsg_source_prefix
      destination_address_prefix = "*"
    }
  }

  # In a caller-managed network this NSG is attached to nothing, and a
  # service tag has no other place to apply on a LoadBalancer Service.
  lifecycle {
    precondition {
      condition     = !local.allowed_cidr_tag_unapplied
      error_message = "allowed_cidr is a service tag and existing_vpc_id is set, so the module's NSG is not associated with your subnet and the LoadBalancer Service cannot carry a tag: nothing would apply it. Associate an NSG that admits only that tag with your subnet and set ingress_cidr_enforced_by_caller = true, or use an IP range."
    }
  }
}

locals {
  allowed_cidr_open = contains(["*", "0.0.0.0/0"], var.allowed_cidr)
  # The NSG takes the value as given (::/0 stays the IPv6 range it names).
  nsg_source_prefix   = var.allowed_cidr
  allowed_cidr_is_tag = !local.allowed_cidr_open && !can(cidrhost(var.allowed_cidr, 0)) && !can(cidrnetmask("${var.allowed_cidr}/32")) && !can(cidrhost("${var.allowed_cidr}/128", 0))
  allowed_cidr_tag_unapplied = (
    var.service == "aks" && var.service_type == "LoadBalancer" && var.existing_vpc_id != null &&
    local.allowed_cidr_is_tag && !var.ingress_cidr_enforced_by_caller
  )
}

# allowed_cidr reaches AKS through this NSG only when the module creates the
# subnet; in a caller-managed network it applies only through the
# LoadBalancer Service's source ranges and the Ingress allowlist, unless the
# caller states that its own NSG enforces the range.
check "allowed_cidr_on_caller_network" {
  assert {
    condition     = local.allowed_cidr_open || var.service != "aks" || var.existing_vpc_id == null || var.ingress_cidr_enforced_by_caller
    error_message = "allowed_cidr is narrow, but existing_vpc_id is set, so the module's network security group is not associated with your subnet. On AKS the range applies only through the LoadBalancer Service's source ranges and the Ingress allowlist; nodes and any other path into the subnet follow your own NSG."
  }
}

# The ACI container group has a public IP outside the subnet, so nothing the
# module writes narrows who reaches it.
check "allowed_cidr_on_aci" {
  assert {
    condition     = local.allowed_cidr_open || var.service != "aci"
    error_message = "allowed_cidr does not restrict Azure Container Instances: the container group has its own public address and the module's NSG covers only the subnet. A gateway or firewall placed in front does not change that: the public address stays reachable directly. To enforce who reaches Bifrost, deploy on AKS (service = \"aks\"), where allowed_cidr is applied."
  }
}

resource "azurerm_subnet_network_security_group_association" "this" {
  count                     = var.existing_vpc_id == null ? 1 : 0
  subnet_id                 = azurerm_subnet.this[0].id
  network_security_group_id = azurerm_network_security_group.this.id
}

# =============================================================================
# Key Vault for config storage
# =============================================================================

resource "azurerm_key_vault" "this" {
  name                       = "${local.name_prefix_clean}kv"
  location                   = var.region
  resource_group_name        = local.resource_group_name
  tenant_id                  = data.azurerm_client_config.current.tenant_id
  sku_name                   = "standard"
  soft_delete_retention_days = 7
  purge_protection_enabled   = false
  tags                       = var.tags

  network_acls {
    default_action             = var.key_vault_network_default_action
    bypass                     = "AzureServices"
    virtual_network_subnet_ids = local.subnet_ids
  }

  # Access policy for the current Terraform principal
  access_policy {
    tenant_id = data.azurerm_client_config.current.tenant_id
    object_id = data.azurerm_client_config.current.object_id

    secret_permissions = [
      "Get",
      "List",
      "Set",
      "Delete",
      "Purge",
    ]
  }

  # Access policy for the managed identity
  access_policy {
    tenant_id = data.azurerm_client_config.current.tenant_id
    object_id = azurerm_user_assigned_identity.this.principal_id

    secret_permissions = [
      "Get",
      "List",
    ]
  }
}

resource "azurerm_key_vault_secret" "config" {
  name         = "${var.name_prefix}-config"
  value        = var.config_json
  key_vault_id = azurerm_key_vault.this.id
}

# =============================================================================
# User Assigned Identity
# =============================================================================

resource "azurerm_user_assigned_identity" "this" {
  name                = "${var.name_prefix}-identity"
  location            = var.region
  resource_group_name = local.resource_group_name
  tags                = var.tags
}

# =============================================================================
# Service Modules
# =============================================================================

# --- AKS (Azure Kubernetes Service) ---
module "aks" {
  source = "./services/aks"
  count  = var.service == "aks" ? 1 : 0

  # Narrows the LoadBalancer Service (loadBalancerSourceRanges) and the
  # Ingress allowlist to allowed_cidr, unless the caller enforces it.
  allowed_cidr                    = var.allowed_cidr
  ingress_cidr_enforced_by_caller = var.ingress_cidr_enforced_by_caller

  name_prefix                  = var.name_prefix
  region                       = var.region
  resource_group_name          = local.resource_group_name
  tags                         = var.tags
  config_json                  = var.config_json
  image                        = var.image
  container_port               = var.container_port
  health_check_path            = var.health_check_path
  ingress_path                 = var.ingress_path
  desired_count                = var.desired_count
  cpu                          = var.cpu
  memory                       = var.memory
  subnet_ids                   = local.subnet_ids
  create_load_balancer         = var.create_load_balancer
  enable_autoscaling           = var.enable_autoscaling
  min_capacity                 = var.min_capacity
  max_capacity                 = var.max_capacity
  autoscaling_cpu_threshold    = var.autoscaling_cpu_threshold
  autoscaling_memory_threshold = var.autoscaling_memory_threshold
  domain_name                  = var.domain_name
  create_cluster               = var.create_cluster
  kubernetes_namespace         = var.kubernetes_namespace
  node_count                   = var.node_count
  node_machine_type            = var.node_machine_type
  volume_size_gb               = var.volume_size_gb
  # identity_id is the ARM resource path (/subscriptions/…) used in identity_ids.
  # identity_principal_id is the Object ID (UUID) used in RBAC role assignments.
  identity_id           = azurerm_user_assigned_identity.this.id
  identity_principal_id = azurerm_user_assigned_identity.this.principal_id
  # create_subnet_role is a constant, so the role assignment count never depends
  # on a subnet list another resource computes. AKS needs Network Contributor on
  # the subnet whether the network is passed in or created here.
  create_subnet_role = true

  # Opt-in: changing or removing a policy an existing cluster has replaces it.
  network_policy = var.network_policy

  # Managed database, generated secrets and exposure
  extra_environment        = local.managed_environment
  extra_secret_environment = local.managed_secure_environment
  service_type             = var.service_type

  # validate_network_inputs comes first so a VNet passed without subnets is
  # reported by its precondition and the subnet lookups inside never run.
  depends_on = [
    terraform_data.validate_network_inputs,
    azurerm_postgresql_flexible_server_database.bifrost,
    azurerm_postgresql_flexible_server_firewall_rule.azure_services,
    azurerm_postgresql_flexible_server_firewall_rule.allowed_ip,
  ]
}

# --- ACI (Azure Container Instances) ---
module "aci" {
  source = "./services/aci"
  count  = var.service == "aci" ? 1 : 0

  name_prefix         = var.name_prefix
  region              = var.region
  resource_group_name = local.resource_group_name
  tags                = var.tags
  config_json         = var.config_json
  image               = var.image
  container_port      = var.container_port
  health_check_path   = var.health_check_path
  desired_count       = var.desired_count
  cpu                 = var.cpu
  memory              = var.memory
  identity_id         = azurerm_user_assigned_identity.this.id

  # Managed database and generated secrets
  extra_environment        = local.managed_environment
  extra_secure_environment = local.managed_secure_environment

  # Private registry (Bifrost Enterprise)
  image_registry_credentials = var.image_registry_credentials

  depends_on = [
    azurerm_postgresql_flexible_server_database.bifrost,
    azurerm_postgresql_flexible_server_firewall_rule.azure_services,
    azurerm_postgresql_flexible_server_firewall_rule.allowed_ip,
  ]
}

# =============================================================================
# Managed PostgreSQL (Flexible Server) and generated runtime secrets (ACI only)
#
# The one-click Azure path provisions these so a fresh subscription gets a
# durable config store, a durable log store, a stable encryption key and a
# setup token. ACI has no secret-store reference mechanism, so the values are
# passed as secure environment variables (encrypted at rest, hidden from the
# portal and the API) and the setup token is also exposed as a sensitive
# output.
# =============================================================================

locals {
  is_aci           = var.service == "aci"
  is_aks           = var.service == "aks"
  manage_database  = (local.is_aci || local.is_aks) && var.create_database
  generate_secrets = (local.is_aci || local.is_aks) && var.generate_secrets

  database_sku = coalesce(var.database_instance_class, "B_Standard_B1ms")
  # Flexible Server accepts only these storage sizes (MB); round the request up
  # to the next tier. The variable validation caps the input at the last tier.
  database_storage_tiers_mb = [32768, 65536, 131072, 262144, 524288, 1048576, 2097152, 4193280, 4194304, 8388608, 16777216, 33553408]
  database_storage_mb       = [for tier in local.database_storage_tiers_mb : tier if tier >= var.database_storage_gb * 1024][0]

  managed_environment = local.manage_database ? {
    PG_HOST     = azurerm_postgresql_flexible_server.bifrost[0].fqdn
    PG_PORT     = "5432"
    PG_USER     = var.database_user
    PG_DATABASE = var.database_name
    PG_SSL_MODE = "verify-full"
  } : {}

  managed_secure_environment = merge(
    local.manage_database ? { PG_PASSWORD = random_password.database[0].result } : {},
    local.generate_secrets ? {
      BIFROST_ENCRYPTION_KEY = random_password.encryption_key[0].result
      BIFROST_SETUP_TOKEN    = random_password.setup_token[0].result
    } : {},
  )
}

resource "random_password" "database" {
  count = local.manage_database ? 1 : 0

  length      = 32
  special     = false
  # Azure Flexible Server requires characters from at least 3 of 4 classes
  # (uppercase, lowercase, digit, special). With special = false the pool has
  # exactly 3 classes; pin one character from each so the constraint is met
  # on every generation, not just with high probability.
  min_upper   = 1
  min_lower   = 1
  min_numeric = 1
}

resource "random_password" "encryption_key" {
  count = local.generate_secrets ? 1 : 0

  length  = 48
  special = false
}

resource "random_password" "setup_token" {
  count = local.generate_secrets ? 1 : 0

  length  = 40
  special = false
}

# Flexible Server names are global and lowercase; the suffix keeps a destroyed
# stack recreatable without a name clash.
resource "random_id" "database_suffix" {
  count = local.manage_database ? 1 : 0

  byte_length = 2
}

resource "azurerm_postgresql_flexible_server" "bifrost" {
  count = local.manage_database ? 1 : 0

  name                = lower("${var.name_prefix}-db-${random_id.database_suffix[0].hex}")
  location            = var.region
  resource_group_name = local.resource_group_name
  version             = "16"

  sku_name   = local.database_sku
  storage_mb = local.database_storage_mb

  administrator_login    = var.database_user
  administrator_password = random_password.database[0].result

  # Public endpoint with TLS enforced by the server. The firewall rule below is
  # Azure's "allow Azure services" marker: it admits traffic from any
  # Azure-hosted source, not only this deployment, which is what lets the
  # container group (no static egress address) reach the server. Credentials
  # and TLS are the access control here; see the deployment guide.
  public_network_access_enabled = true
  backup_retention_days         = 7
  auto_grow_enabled             = true

  tags = var.tags

  lifecycle {
    # Azure may pin a zone after creation; do not fight it on later applies.
    # Azure auto-growth (auto_grow_enabled = true) may increase storage_mb
    # beyond the configured value. AzureRM 4.30+ treats a configured decrease
    # as ForceNew. If 'terraform plan' shows a replacement due to storage_mb
    # decreasing, increase database_storage_gb in terraform.tfvars to match
    # the live value and re-plan. storage_mb is intentionally NOT in
    # ignore_changes so that deliberate increases via database_storage_gb
    # reach the server on the next apply.
    ignore_changes = [zone]
    precondition {
      # Azure Flexible Server storage cannot be reduced once provisioned.
      # AzureRM 4.30+ treats a decrease as ForceNew and replaces the server.
      # Reject any config that would request storage below the minimum tier so
      # the error appears at plan time, not silently during apply.
      condition     = local.database_storage_mb >= 32768
      error_message = "database_storage_gb (${var.database_storage_gb}) is below the Azure Flexible Server minimum of 32 GiB; set database_storage_gb to 32 or higher."
    }
  }
}

resource "azurerm_postgresql_flexible_server_database" "bifrost" {
  count = local.manage_database ? 1 : 0

  name      = var.database_name
  server_id = azurerm_postgresql_flexible_server.bifrost[0].id
  charset   = "UTF8"
  collation = "en_US.utf8"
}

# 0.0.0.0 to 0.0.0.0 is Azure's convention for "allow public access from any
# Azure service within Azure to this server". It is broader than this
# deployment's network (other subscriptions' Azure resources match too) and is
# what lets the container group, which has no fixed egress address, connect.
# database_allow_azure_services = false drops it; database_allowed_ips then
# admits named outbound addresses instead.
resource "azurerm_postgresql_flexible_server_firewall_rule" "azure_services" {
  count = local.manage_database && var.database_allow_azure_services ? 1 : 0

  name             = "allow-azure-services"
  server_id        = azurerm_postgresql_flexible_server.bifrost[0].id
  start_ip_address = "0.0.0.0"
  end_ip_address   = "0.0.0.0"
}

resource "azurerm_postgresql_flexible_server_firewall_rule" "allowed_ip" {
  # Keyed by the address and named after it, so an edit elsewhere in the
  # list never moves a remaining address's rule and a duplicate is one rule.
  # Addresses must be known at plan time.
  for_each = local.manage_database ? toset(var.database_allowed_ips) : toset([])

  name             = "allow-ip-${replace(each.value, ".", "-")}"
  server_id        = azurerm_postgresql_flexible_server.bifrost[0].id
  start_ip_address = each.value
  end_ip_address   = each.value
}

# This lock prevents deletion through the Azure portal or the Azure CLI/API.
# terraform destroy removes this Terraform-managed lock before deleting the
# server, so it does not prevent stack teardown. To block Terraform itself,
# add lifecycle { prevent_destroy = true } to the server resource.
resource "azurerm_management_lock" "database" {
  count = local.manage_database && var.database_deletion_protection ? 1 : 0

  name       = "${var.name_prefix}-db-delete-lock"
  scope      = azurerm_postgresql_flexible_server.bifrost[0].id
  lock_level = "CanNotDelete"
  notes      = "Bifrost database_deletion_protection"
}
