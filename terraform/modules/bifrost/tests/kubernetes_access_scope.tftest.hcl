# =============================================================================
# Data volume and ingress scope of the Kubernetes service modules (EKS, GKE,
# AKS and the generic module), asserted on each module directly.
#
# The init container that prepares the data volume runs an image pinned to a
# digest and gives the volume to uid 1000 and the pod's fs_group with no world
# access: directories 0770, files 0660, without crossing into another
# filesystem. The EKS ALB ingress applies allowed_cidr through inbound-cidrs.
# What stays as it is runs next to each case: the init container runs as
# root, the pods keep fs_group 1000, an open allowed_cidr adds no source
# restriction, and the generic module's default ingress needs no allowlist.
# =============================================================================

mock_provider "aws" {
  mock_data "aws_availability_zones" {
    defaults = { names = ["us-east-1a", "us-east-1b", "us-east-1c"] }
  }
  mock_data "aws_caller_identity" {
    defaults = { account_id = "123456789012" }
  }
  mock_data "aws_region" {
    defaults = { name = "us-east-1" }
  }
  mock_data "aws_iam_policy_document" {
    defaults = { json = "{\"Version\":\"2012-10-17\",\"Statement\":[]}" }
  }
}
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

variables {
  image                        = "maximhq/bifrost:latest"
  container_port               = 8080
  health_check_path            = "/health"
  config_json                  = "{}"
  name_prefix                  = "test"
  region                       = "us-east-1"
  tags                         = {}
  desired_count                = 1
  cpu                          = 1000
  memory                       = 2048
  create_cluster               = true
  kubernetes_namespace         = "bifrost"
  node_count                   = 1
  volume_size_gb               = 10
  create_load_balancer         = false
  enable_autoscaling           = false
  min_capacity                 = 1
  max_capacity                 = 1
  autoscaling_cpu_threshold    = 80
  autoscaling_memory_threshold = 80
  # EKS
  subnet_ids         = ["subnet-1", "subnet-2"]
  security_group_ids = ["sg-1"]
  # GKE and the generic module
  service_name    = "test-service"
  project_id      = "test-project"
  service_account = "bifrost@test-project.iam.gserviceaccount.com"
  vpc_id          = "projects/test-project/global/networks/test"
  subnet_id       = "projects/test-project/regions/us-east-1/subnetworks/test"
  # AKS
  resource_group_name   = "test-rg"
  identity_id           = "/subscriptions/0/resourceGroups/test-rg/providers/Microsoft.ManagedIdentity/userAssignedIdentities/test"
  identity_principal_id = "00000000-0000-0000-0000-000000000001"
}

# --- Init container on the data volume ---

run "eks_init_container_is_pinned_and_keeps_world_out" {
  command = plan
  module { source = "./aws/services/eks" }

  assert {
    condition     = can(regex("^busybox:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$", kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].image))
    error_message = "the init container image must be pinned to a sha256 digest, got ${kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].image}"
  }
  assert {
    condition     = kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].command == tolist(["sh", "-c", "chown -R 1000:1000 /app/data && find /app/data -xdev -type d -exec chmod 0770 {} + && find /app/data -xdev -type f -exec chmod 0660 {} +"])
    error_message = "the init container must set directories 0770 and files 0660 on /app/data without crossing filesystems"
  }
  # Unchanged: the init container runs as root to chown, the pod keeps fs_group 1000.
  assert {
    condition     = kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].run_as_user == "0"
    error_message = "the init container still runs as root so it can chown the volume"
  }
  assert {
    condition     = kubernetes_deployment.bifrost.spec[0].template[0].spec[0].security_context[0].fs_group == "1000"
    error_message = "the pod keeps fs_group 1000"
  }
  assert {
    condition     = kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].allow_privilege_escalation == false && kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].read_only_root_filesystem == true
    error_message = "the init container must not escalate privileges and must keep its root filesystem read-only"
  }
  assert {
    condition     = toset(kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].capabilities[0].drop) == toset(["ALL"]) && toset(kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].capabilities[0].add) == toset(["CHOWN", "DAC_OVERRIDE", "FOWNER"])
    error_message = "the init container drops every capability and adds back only CHOWN, DAC_OVERRIDE and FOWNER"
  }
}

run "gke_init_container_is_pinned_and_keeps_world_out" {
  command = plan
  module { source = "./gcp/services/gke" }
  variables {
    region = "us-central1"
  }

  assert {
    condition     = can(regex("^busybox:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$", kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].image))
    error_message = "the init container image must be pinned to a sha256 digest, got ${kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].image}"
  }
  assert {
    condition     = kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].command == tolist(["sh", "-c", "chown -R 1000:1000 /app/data && find /app/data -xdev -type d -exec chmod 0770 {} + && find /app/data -xdev -type f -exec chmod 0660 {} +"])
    error_message = "the init container must set directories 0770 and files 0660 on /app/data without crossing filesystems"
  }
  assert {
    condition     = kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].run_as_user == "0"
    error_message = "the init container still runs as root so it can chown the volume"
  }
  assert {
    condition     = kubernetes_deployment.bifrost.spec[0].template[0].spec[0].security_context[0].fs_group == "1000"
    error_message = "the pod keeps fs_group 1000"
  }
  assert {
    condition     = kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].allow_privilege_escalation == false && kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].read_only_root_filesystem == true
    error_message = "the init container must not escalate privileges and must keep its root filesystem read-only"
  }
  assert {
    condition     = toset(kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].capabilities[0].drop) == toset(["ALL"]) && toset(kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].capabilities[0].add) == toset(["CHOWN", "DAC_OVERRIDE", "FOWNER"])
    error_message = "the init container drops every capability and adds back only CHOWN, DAC_OVERRIDE and FOWNER"
  }
}

run "aks_init_container_is_pinned_and_keeps_world_out" {
  command = plan
  module { source = "./azure/services/aks" }
  variables {
    region     = "eastus"
    subnet_ids = ["/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.Network/virtualNetworks/test-vnet/subnets/test-subnet"]
  }

  assert {
    condition     = can(regex("^busybox:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$", kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].image))
    error_message = "the init container image must be pinned to a sha256 digest, got ${kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].image}"
  }
  assert {
    condition     = kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].command == tolist(["sh", "-c", "chown -R 1000:1000 /app/data && find /app/data -xdev -type d -exec chmod 0770 {} + && find /app/data -xdev -type f -exec chmod 0660 {} +"])
    error_message = "the init container must set directories 0770 and files 0660 on /app/data without crossing filesystems"
  }
  assert {
    condition     = kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].run_as_user == "0"
    error_message = "the init container still runs as root so it can chown the volume"
  }
  assert {
    condition     = kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].allow_privilege_escalation == false && kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].read_only_root_filesystem == true
    error_message = "the init container must not escalate privileges and must keep its root filesystem read-only"
  }
  assert {
    condition     = toset(kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].capabilities[0].drop) == toset(["ALL"]) && toset(kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].capabilities[0].add) == toset(["CHOWN", "DAC_OVERRIDE", "FOWNER"])
    error_message = "the init container drops every capability and adds back only CHOWN, DAC_OVERRIDE and FOWNER"
  }
}

# Unchanged: AKS without a data volume has no init container.
run "aks_without_volume_has_no_init_container" {
  command = plan
  module { source = "./azure/services/aks" }
  variables {
    region         = "eastus"
    volume_size_gb = 0
    subnet_ids     = ["/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.Network/virtualNetworks/test-vnet/subnets/test-subnet"]
  }

  assert {
    condition     = length(kubernetes_deployment.bifrost.spec[0].template[0].spec[0].init_container) == 0
    error_message = "no init container without a data volume"
  }
}

run "generic_init_container_is_pinned_and_keeps_world_out" {
  command = plan
  module { source = "./kubernetes" }

  assert {
    condition     = can(regex("^busybox:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$", kubernetes_deployment_v1.bifrost.spec[0].template[0].spec[0].init_container[0].image))
    error_message = "the init container image must be pinned to a sha256 digest, got ${kubernetes_deployment_v1.bifrost.spec[0].template[0].spec[0].init_container[0].image}"
  }
  assert {
    condition     = kubernetes_deployment_v1.bifrost.spec[0].template[0].spec[0].init_container[0].command == tolist(["sh", "-c", "chown -R 1000:1000 /app/data && find /app/data -xdev -type d -exec chmod 0770 {} + && find /app/data -xdev -type f -exec chmod 0660 {} +"])
    error_message = "the init container must set directories 0770 and files 0660 on /app/data without crossing filesystems"
  }
  assert {
    condition     = kubernetes_deployment_v1.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].run_as_user == "0"
    error_message = "the init container still runs as root so it can chown the volume"
  }
  assert {
    condition     = kubernetes_deployment_v1.bifrost.spec[0].template[0].spec[0].security_context[0].fs_group == "1000"
    error_message = "the pod keeps fs_group 1000"
  }
  assert {
    condition     = kubernetes_deployment_v1.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].allow_privilege_escalation == false && kubernetes_deployment_v1.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].read_only_root_filesystem == true
    error_message = "the init container must not escalate privileges and must keep its root filesystem read-only"
  }
  assert {
    condition     = toset(kubernetes_deployment_v1.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].capabilities[0].drop) == toset(["ALL"]) && toset(kubernetes_deployment_v1.bifrost.spec[0].template[0].spec[0].init_container[0].security_context[0].capabilities[0].add) == toset(["CHOWN", "DAC_OVERRIDE", "FOWNER"])
    error_message = "the init container drops every capability and adds back only CHOWN, DAC_OVERRIDE and FOWNER"
  }
}

# --- EKS ALB source range ---

run "eks_alb_applies_a_narrow_allowed_cidr" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    create_load_balancer = true
    service_type         = "ClusterIP"
    allowed_cidr         = "203.0.113.0/24"
  }

  assert {
    condition     = lookup(kubernetes_ingress_v1.bifrost[0].metadata[0].annotations, "alb.ingress.kubernetes.io/inbound-cidrs", "") == "203.0.113.0/24"
    error_message = "the ALB ingress must carry alb.ingress.kubernetes.io/inbound-cidrs = allowed_cidr"
  }
  # Unchanged: the scheme and listener annotations stay.
  assert {
    condition     = kubernetes_ingress_v1.bifrost[0].metadata[0].annotations["alb.ingress.kubernetes.io/scheme"] == "internet-facing"
    error_message = "the ALB stays internet-facing; the source range is what narrows it"
  }
}

run "eks_alb_with_open_allowed_cidr_adds_no_source_range" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    create_load_balancer = true
    service_type         = "ClusterIP"
    allowed_cidr         = "0.0.0.0/0"
  }

  assert {
    condition     = !contains(keys(kubernetes_ingress_v1.bifrost[0].metadata[0].annotations), "alb.ingress.kubernetes.io/inbound-cidrs")
    error_message = "an open allowed_cidr leaves the ALB without an inbound-cidrs annotation, as today"
  }
}

# --- Generic module ingress, default allowed_cidr ---

run "generic_ingress_default_needs_no_allowlist" {
  command = plan
  module { source = "./kubernetes" }
  variables {
    create_load_balancer = true
    domain_name          = "bifrost.example.com"
    ingress_class_name   = "traefik"
  }

  assert {
    condition     = length(kubernetes_ingress_v1.bifrost) == 1 && kubernetes_ingress_v1.bifrost[0].spec[0].ingress_class_name == "traefik"
    error_message = "a non-nginx class with the open default range still plans, as today"
  }
  assert {
    condition     = !contains(keys(coalesce(kubernetes_ingress_v1.bifrost[0].metadata[0].annotations, {})), "nginx.ingress.kubernetes.io/whitelist-source-range")
    error_message = "the open default range adds no allowlist annotation"
  }
}
