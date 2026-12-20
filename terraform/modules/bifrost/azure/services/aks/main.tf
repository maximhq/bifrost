# =============================================================================
# AKS Service Module - Azure Kubernetes Service for Bifrost
# =============================================================================

# Versions come from the parent module; this block only names each provider's
# source, so it adds no constraint of its own.
terraform {
  required_providers {
    azurerm = {
      source = "hashicorp/azurerm"
    }
    kubernetes = {
      source = "hashicorp/kubernetes"
    }
  }
}

locals {
  service_name    = "${var.name_prefix}-service"
  vm_size         = var.node_machine_type != null ? var.node_machine_type : "Standard_D2s_v3"
  cpu_request     = "${var.cpu}m"
  cpu_limit       = "${var.cpu * 2}m"
  memory_request  = "${var.memory}Mi"
  memory_limit    = "${var.memory * 2}Mi"
  cluster_name    = "${var.name_prefix}-aks"
  ingress_enabled = var.create_load_balancer && var.domain_name != null

  # allowed_cidr as a CIDR field takes it: a bare address becomes a /32 or
  # /128, host bits are cleared, and ::/0 stays IPv6. A Service source range
  # is left off for * and 0.0.0.0/0; the Ingress also treats ::/0 as open.
  # A service tag has no CIDR form (null): only the subnet NSG applies it.
  allowed_cidr_open  = contains(["*", "0.0.0.0/0"], var.allowed_cidr)
  ingress_cidr_open  = contains(["*", "0.0.0.0/0", "::/0"], var.allowed_cidr)
  allowed_cidr_block = var.allowed_cidr == "*" ? "0.0.0.0/0" : try(cidrsubnet(var.allowed_cidr, 0, 0), can(cidrnetmask("${var.allowed_cidr}/32")) ? "${var.allowed_cidr}/32" : cidrsubnet("${var.allowed_cidr}/128", 0, 0), null)
  # The module writes the ingress-nginx allowlist unless the caller enforces the range.
  ingress_allowlist = !local.ingress_cidr_open && !var.ingress_cidr_enforced_by_caller
}

# =============================================================================
# AKS Cluster (optional)
# =============================================================================

# No network policy unless network_policy is set. Turning one on for a cluster
# that has none is an in-place update; changing or removing a policy the
# cluster already has replaces the cluster, so it stays an opt-in input.
#trivy:ignore:AZU-0043
resource "azurerm_kubernetes_cluster" "this" {
  count               = var.create_cluster ? 1 : 0
  name                = local.cluster_name
  location            = var.region
  resource_group_name = var.resource_group_name
  dns_prefix          = var.name_prefix
  tags                = var.tags

  role_based_access_control_enabled = true

  api_server_access_profile {
    authorized_ip_ranges = var.api_server_authorized_ip_ranges
  }

  default_node_pool {
    name           = "default"
    node_count     = var.node_count
    vm_size        = local.vm_size
    vnet_subnet_id = try(var.subnet_ids[0], null)
  }

  identity {
    type         = "UserAssigned"
    identity_ids = [var.identity_id]
  }

  network_profile {
    network_plugin = "azure"
    network_policy = var.network_policy
    service_cidr   = "10.1.0.0/16"
    dns_service_ip = "10.1.0.10"
  }

  # The cluster identity needs Network Contributor on the subnet before the
  # cluster can program load-balancer rules and node NICs.  Without this edge,
  # Terraform may try to create the cluster before the role assignment exists.
  depends_on = [azurerm_role_assignment.aks_subnet_network_contributor]
}

# AKS needs Network Contributor on the subnet to program load-balancer rules
# and node network interfaces. Without it, Service creation fails because the
# cluster identity cannot modify subnet route tables.
resource "azurerm_role_assignment" "aks_subnet_network_contributor" {
  # Use a plan-time-known bool rather than try(var.subnet_ids[0], null) != null:
  # when subnets are created by the module their IDs are computed (unknown until
  # apply) and an unknown count causes Terraform to refuse the plan.
  count = var.create_cluster && var.create_subnet_role ? 1 : 0

  scope                = var.subnet_ids[0]
  role_definition_name = "Network Contributor"
  # principal_id must be the Object ID (UUID), not the ARM resource path.
  # var.identity_id is the ARM resource path (/subscriptions/…); the UUID is
  # exposed as principal_id on azurerm_user_assigned_identity and must be
  # passed separately via var.identity_principal_id.
  principal_id = var.identity_principal_id
}

# =============================================================================
# Kubernetes Namespace
# =============================================================================

resource "kubernetes_namespace" "this" {
  metadata {
    name = var.kubernetes_namespace
    labels = {
      app = var.name_prefix
    }
  }

  depends_on = [azurerm_kubernetes_cluster.this]
}

# =============================================================================
# Configuration Secret
# =============================================================================

resource "kubernetes_secret" "bifrost_config" {
  metadata {
    name      = "${var.name_prefix}-config"
    namespace = kubernetes_namespace.this.metadata[0].name
  }

  data = {
    "config.json" = var.config_json
  }

  type = "Opaque"
}

# Runtime secrets injected as environment variables (database password,
# encryption key, setup token) when the platform module manages them.
resource "kubernetes_secret" "bifrost_runtime" {
  count = length(var.extra_secret_environment) > 0 ? 1 : 0

  metadata {
    name      = "${var.name_prefix}-runtime"
    namespace = kubernetes_namespace.this.metadata[0].name
    labels    = { app = local.service_name }
  }

  data = var.extra_secret_environment
  type = "Opaque"
}

# =============================================================================
# Managed Disk + Persistent Volume + PVC for SQLite storage
# =============================================================================

resource "azurerm_managed_disk" "bifrost_disk" {
  # Only when SQLite persistence is needed.  When PostgreSQL is configured,
  # the caller passes volume_size_gb = 0 and this resource is skipped.
  # (An always-created disk in the deployment resource group cannot be
  # attached by the AKS kubelet identity, which only has access to the
  # auto-generated MC_* node resource group by default.)
  count = var.volume_size_gb > 0 ? 1 : 0

  name                 = "${var.name_prefix}-disk"
  location             = var.region
  resource_group_name  = var.resource_group_name
  storage_account_type = "Premium_LRS"
  create_option        = "Empty"
  disk_size_gb         = var.volume_size_gb
  tags                 = var.tags

  lifecycle {
    ignore_changes = [tags]
  }
}

resource "kubernetes_persistent_volume" "bifrost_volume" {
  count = var.volume_size_gb > 0 ? 1 : 0

  metadata {
    name = "${var.name_prefix}-volume"
  }

  spec {
    capacity = {
      storage = "${var.volume_size_gb}Gi"
    }
    access_modes                     = ["ReadWriteOnce"]
    persistent_volume_reclaim_policy = "Retain"
    storage_class_name               = "managed-premium"

    persistent_volume_source {
      azure_disk {
        disk_name     = azurerm_managed_disk.bifrost_disk[0].name
        data_disk_uri = azurerm_managed_disk.bifrost_disk[0].id
        kind          = "Managed"
        caching_mode  = "None"
      }
    }
  }

  depends_on = [azurerm_managed_disk.bifrost_disk]

  lifecycle {
    prevent_destroy = false
  }
}

resource "kubernetes_persistent_volume_claim" "bifrost_volume_claim" {
  count = var.volume_size_gb > 0 ? 1 : 0

  metadata {
    name      = "${var.name_prefix}-volume-claim"
    namespace = kubernetes_namespace.this.metadata[0].name
  }

  spec {
    access_modes = ["ReadWriteOnce"]
    resources {
      requests = {
        storage = "${var.volume_size_gb}Gi"
      }
    }
    storage_class_name = "managed-premium"
    volume_name        = kubernetes_persistent_volume.bifrost_volume[0].metadata[0].name
  }
}

# =============================================================================
# Deployment
# =============================================================================

resource "kubernetes_deployment" "bifrost" {
  metadata {
    name      = local.service_name
    namespace = kubernetes_namespace.this.metadata[0].name
    labels = {
      app = local.service_name
    }
  }

  spec {
    replicas = var.desired_count

    selector {
      match_labels = {
        app = local.service_name
      }
    }

    template {
      metadata {
        labels = {
          app = local.service_name
        }
        annotations = merge(
          {
            # A hash (not the content) of config.json. The file is a subPath
            # mount, which Kubernetes never refreshes in a running pod, so a
            # configuration change has to roll the pods through the template.
            "bifrost.getbifrost.ai/config-hash" = sha256(var.config_json)
          },
          length(var.extra_secret_environment) > 0 ? {
            # A hash (not the values) of the runtime Secret: when the database
            # password or a generated secret rotates, the template changes and
            # the pods restart with the new environment. Running containers do
            # not see Secret updates otherwise.
            "bifrost.getbifrost.ai/runtime-secret-hash" = nonsensitive(sha256(jsonencode(var.extra_secret_environment)))
          } : {}
        )
      }

      spec {
        security_context {
          fs_group               = 1000
          fs_group_change_policy = "OnRootMismatch"
        }

        # Init container to fix volume permissions (SQLite only; skipped when PostgreSQL is used)
        dynamic "init_container" {
          for_each = var.volume_size_gb > 0 ? [1] : []
          content {
            # The image is pinned to the digest of the busybox 1.36.1 multi-arch index.
            # The volume goes to uid 1000 with directories 0770 and files 0660, so the
            # pod's fs_group keeps access and nothing is world-readable or executable;
            # -xdev keeps find on the data volume.
            name    = "fix-permissions"
            image   = "busybox:1.36.1@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662"
            command = ["sh", "-c", "chown -R 1000:1000 /app/data && find /app/data -xdev -type d -exec chmod 0770 {} + && find /app/data -xdev -type f -exec chmod 0660 {} +"]

            # chown needs CHOWN, chmod on files uid 1000 now owns needs FOWNER, and
            # reading the 0770 directories needs DAC_OVERRIDE; nothing else is kept.
            security_context {
              run_as_user                = 0
              allow_privilege_escalation = false
              read_only_root_filesystem  = true
              capabilities {
                drop = ["ALL"]
                add  = ["CHOWN", "DAC_OVERRIDE", "FOWNER"]
              }
            }

            volume_mount {
              name       = "bifrost-volume"
              mount_path = "/app/data"
            }
          }
        }

        # Main Bifrost container
        container {
          name  = "bifrost"
          image = var.image

          # Managed database and generated secrets (plain values and
          # Secret-backed values), see the platform module.
          dynamic "env" {
            for_each = var.extra_environment
            content {
              name  = env.key
              value = env.value
            }
          }

          # The map is sensitive, so iterate over its key names only.
          dynamic "env" {
            for_each = toset(nonsensitive(keys(var.extra_secret_environment)))
            content {
              name = env.value
              value_from {
                secret_key_ref {
                  name = kubernetes_secret.bifrost_runtime[0].metadata[0].name
                  key  = env.value
                }
              }
            }
          }

          port {
            container_port = var.container_port
            name           = "http"
          }

          security_context {
            run_as_user                = 1000
            run_as_group               = 1000
            run_as_non_root            = true
            allow_privilege_escalation = false
          }

          resources {
            requests = {
              cpu    = local.cpu_request
              memory = local.memory_request
            }
            limits = {
              cpu    = local.cpu_limit
              memory = local.memory_limit
            }
          }

          # Data volume (SQLite only; skipped when PostgreSQL is used)
          dynamic "volume_mount" {
            for_each = var.volume_size_gb > 0 ? [1] : []
            content {
              name       = "bifrost-volume"
              mount_path = "/app/data"
            }
          }

          # Config file mounted via subPath
          volume_mount {
            name       = "config-volume"
            mount_path = "/app/data/config.json"
            sub_path   = "config.json"
          }

          liveness_probe {
            http_get {
              path = var.health_check_path
              port = var.container_port
            }
            initial_delay_seconds = 30
            period_seconds        = 10
            timeout_seconds       = 5
            failure_threshold     = 3
          }

          readiness_probe {
            http_get {
              path = var.health_check_path
              port = var.container_port
            }
            initial_delay_seconds = 10
            period_seconds        = 5
            timeout_seconds       = 3
            failure_threshold     = 3
          }
        }

        dynamic "volume" {
          for_each = var.volume_size_gb > 0 ? [1] : []
          content {
            name = "bifrost-volume"
            persistent_volume_claim {
              claim_name = kubernetes_persistent_volume_claim.bifrost_volume_claim[0].metadata[0].name
            }
          }
        }

        volume {
          name = "config-volume"
          secret {
            secret_name = kubernetes_secret.bifrost_config.metadata[0].name
          }
        }
      }
    }
  }

  depends_on = [
    kubernetes_secret.bifrost_config,
    kubernetes_persistent_volume_claim.bifrost_volume_claim, # count=0 when PostgreSQL; Terraform still tracks the dependency
  ]
}

# =============================================================================
# Service (ClusterIP)
# =============================================================================

resource "kubernetes_service" "bifrost" {
  metadata {
    name      = local.service_name
    namespace = kubernetes_namespace.this.metadata[0].name
    labels = {
      app = local.service_name
    }
  }

  spec {
    selector = {
      app = local.service_name
    }

    port {
      name        = "http"
      port        = 80
      target_port = var.container_port
      protocol    = "TCP"
    }

    type = var.service_type

    # Narrow the cloud load balancer itself, not only the node security rules.
    # A service tag is no source range; the subnet NSG applies it.
    load_balancer_source_ranges = var.service_type == "LoadBalancer" && !local.allowed_cidr_open && local.allowed_cidr_block != null ? [local.allowed_cidr_block] : null
  }
}

# =============================================================================
# Horizontal Pod Autoscaler (optional)
# =============================================================================

resource "kubernetes_horizontal_pod_autoscaler_v2" "bifrost" {
  count = var.enable_autoscaling ? 1 : 0

  metadata {
    name      = "${local.service_name}-hpa"
    namespace = kubernetes_namespace.this.metadata[0].name
  }

  spec {
    min_replicas = var.min_capacity
    max_replicas = var.max_capacity

    scale_target_ref {
      api_version = "apps/v1"
      kind        = "Deployment"
      name        = kubernetes_deployment.bifrost.metadata[0].name
    }

    metric {
      type = "Resource"
      resource {
        name = "cpu"
        target {
          type                = "Utilization"
          average_utilization = var.autoscaling_cpu_threshold
        }
      }
    }

    metric {
      type = "Resource"
      resource {
        name = "memory"
        target {
          type                = "Utilization"
          average_utilization = var.autoscaling_memory_threshold
        }
      }
    }
  }
}

# =============================================================================
# Ingress (optional - when create_load_balancer = true)
# =============================================================================

resource "kubernetes_ingress_v1" "bifrost" {
  count = local.ingress_enabled ? 1 : 0

  metadata {
    name      = "${local.service_name}-ingress"
    namespace = kubernetes_namespace.this.metadata[0].name
    # The Ingress uses the ingress-nginx class, so a narrow allowed_cidr is
    # written as its allowlist annotation unless the caller enforces it.
    # ingress-nginx compares the address it sees: its Service needs
    # externalTrafficPolicy: Local (or proxy protocol) for that to be the
    # client's.
    annotations = merge({
      "kubernetes.io/ingress.class" = "nginx"
      }, local.ingress_allowlist && local.allowed_cidr_block != null ? {
      "nginx.ingress.kubernetes.io/whitelist-source-range" = local.allowed_cidr_block
    } : {})
  }

  lifecycle {
    precondition {
      condition     = !local.ingress_allowlist || local.allowed_cidr_block != null
      error_message = "allowed_cidr is a service tag, which the ingress-nginx allowlist cannot carry, so the Ingress would not be narrowed. Use an IP range or address, or enforce the tag with your own controls and set ingress_cidr_enforced_by_caller = true."
    }
  }

  spec {
    rule {
      host = var.domain_name

      http {
        path {
          path      = var.ingress_path
          path_type = "Prefix"

          backend {
            service {
              name = kubernetes_service.bifrost.metadata[0].name
              port {
                number = 80
              }
            }
          }
        }
      }
    }
  }
}
