# =============================================================================
# ACI Service Module - Azure Container Instances for Bifrost
# =============================================================================

# Versions come from the parent module; this block only names each provider's
# source, so it adds no constraint of its own.
terraform {
  required_providers {
    azurerm = {
      source = "hashicorp/azurerm"
    }
  }
}

locals {
  # Convert CPU millicores to ACI decimal cores (e.g. 500 -> 0.5, 1000 -> 1.0)
  cpu_cores = var.cpu >= 100 ? var.cpu / 1000 : var.cpu

  # Convert memory MB to GB for ACI (e.g. 1024 -> 1.0, 2048 -> 2.0)
  memory_gb = var.memory / 1024
}

# =============================================================================
# Container Group
# =============================================================================

resource "azurerm_container_group" "bifrost" {
  name                = "${var.name_prefix}-aci"
  location            = var.region
  resource_group_name = var.resource_group_name
  os_type             = "Linux"
  ip_address_type     = "Public"
  dns_name_label      = var.name_prefix
  tags                = var.tags

  identity {
    type         = "UserAssigned"
    identity_ids = [var.identity_id]
  }

  # Private registries (Bifrost Enterprise). The list is sensitive, so iterate
  # over its indexes rather than its values.
  dynamic "image_registry_credential" {
    for_each = range(nonsensitive(length(var.image_registry_credentials)))
    content {
      server   = var.image_registry_credentials[image_registry_credential.value].server
      username = var.image_registry_credentials[image_registry_credential.value].username
      password = var.image_registry_credentials[image_registry_credential.value].password
    }
  }

  container {
    name   = "bifrost"
    image  = var.image
    cpu    = local.cpu_cores
    memory = local.memory_gb

    ports {
      port     = var.container_port
      protocol = "TCP"
    }

    environment_variables = var.extra_environment

    # Config injected as secure env var, written to file via command override
    secure_environment_variables = merge(
      { BIFROST_CONFIG = var.config_json },
      var.extra_secure_environment,
    )

    # Write config from env var to file, then start Bifrost
    commands = [
      "/bin/sh",
      "-c",
      "if [ -n \"$BIFROST_CONFIG\" ]; then printf '%s' \"$BIFROST_CONFIG\" > /app/data/config.json; else echo 'ERROR: BIFROST_CONFIG not set' >&2 && exit 1; fi && exec /app/docker-entrypoint.sh /app/main",
    ]

    liveness_probe {
      http_get {
        path = var.health_check_path
        port = var.container_port
      }
      initial_delay_seconds = 30
      period_seconds        = 10
    }
  }
}
