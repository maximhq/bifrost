# =============================================================================
# allowed_cidr on the Ingress of the generic Kubernetes module, EKS, GKE and
# AKS. Generic: a narrow range sets the ingress-nginx allowlist annotation on
# the class nginx (exact name); on any other class the plan fails with a
# message naming ingress_annotations and ingress_cidr_enforced_by_caller,
# unless the caller sets ingress_cidr_enforced_by_caller = true. A caller
# annotation with the allowlist key is refused while the module writes it.
# 0.0.0.0/0 and * change nothing; an IPv6 range is accepted. EKS refuses a
# caller inbound-cidrs annotation next to a narrow range and passes other
# annotations through. GKE fails a narrow range on its Ingress unless the
# caller enforces it. AKS writes the allowlist on its nginx Ingress.
#
# Interface:
#   ./kubernetes: variables allowed_cidr (default "0.0.0.0/0") and
#     ingress_cidr_enforced_by_caller (default false); a precondition on
#     kubernetes_ingress_v1.bifrost that fails the non-nginx case.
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

run "generic_defaults_keep_the_ingress_open" {
  command = plan
  module { source = "./kubernetes" }
  variables {
    create_load_balancer = true
    domain_name          = "bifrost.example.com"
  }

  assert {
    condition     = var.allowed_cidr == "0.0.0.0/0" && var.ingress_cidr_enforced_by_caller == false
    error_message = "allowed_cidr defaults to 0.0.0.0/0 and ingress_cidr_enforced_by_caller to false"
  }
  assert {
    condition     = !contains(keys(coalesce(kubernetes_ingress_v1.bifrost[0].metadata[0].annotations, {})), "nginx.ingress.kubernetes.io/whitelist-source-range")
    error_message = "the open default range adds no allowlist annotation"
  }
}

run "generic_nginx_ingress_gets_the_allowlist" {
  command = plan
  module { source = "./kubernetes" }
  variables {
    create_load_balancer = true
    domain_name          = "bifrost.example.com"
    ingress_class_name   = "nginx"
    allowed_cidr         = "203.0.113.0/24"
  }

  assert {
    condition     = kubernetes_ingress_v1.bifrost[0].metadata[0].annotations["nginx.ingress.kubernetes.io/whitelist-source-range"] == "203.0.113.0/24"
    error_message = "a narrow allowed_cidr on an nginx class must set nginx.ingress.kubernetes.io/whitelist-source-range"
  }
}

run "generic_nginx_ingress_keeps_caller_annotations" {
  command = plan
  module { source = "./kubernetes" }
  variables {
    create_load_balancer = true
    domain_name          = "bifrost.example.com"
    ingress_class_name   = "nginx"
    allowed_cidr         = "203.0.113.0/24"
    ingress_annotations  = { "nginx.ingress.kubernetes.io/proxy-body-size" = "50m" }
  }

  assert {
    condition     = kubernetes_ingress_v1.bifrost[0].metadata[0].annotations["nginx.ingress.kubernetes.io/proxy-body-size"] == "50m"
    error_message = "caller annotations stay on the ingress next to the allowlist"
  }
}

run "generic_other_class_with_narrow_cidr_fails_at_plan" {
  command = plan
  module { source = "./kubernetes" }
  variables {
    create_load_balancer = true
    domain_name          = "bifrost.example.com"
    ingress_class_name   = "traefik"
    allowed_cidr         = "203.0.113.0/24"
  }
  expect_failures = [kubernetes_ingress_v1.bifrost]
}

run "generic_other_class_with_caller_enforcement_plans" {
  command = plan
  module { source = "./kubernetes" }
  variables {
    create_load_balancer            = true
    domain_name                     = "bifrost.example.com"
    ingress_class_name              = "traefik"
    allowed_cidr                    = "203.0.113.0/24"
    ingress_cidr_enforced_by_caller = true
    ingress_annotations             = { "traefik.ingress.kubernetes.io/router.middlewares" = "bifrost-allowlist@kubernetescrd" }
  }

  assert {
    condition     = !contains(keys(kubernetes_ingress_v1.bifrost[0].metadata[0].annotations), "nginx.ingress.kubernetes.io/whitelist-source-range")
    error_message = "a caller-enforced range adds no nginx annotation on another class"
  }
}

run "generic_without_ingress_ignores_the_class" {
  command = plan
  module { source = "./kubernetes" }
  variables {
    create_load_balancer = false
    ingress_class_name   = "traefik"
    allowed_cidr         = "203.0.113.0/24"
  }

  assert {
    condition     = length(kubernetes_ingress_v1.bifrost) == 0
    error_message = "no ingress, nothing to fail: a narrow range without an ingress plans"
  }
}

run "generic_caller_allowlist_annotation_is_refused_with_a_narrow_range" {
  command = plan
  module { source = "./kubernetes" }
  variables {
    create_load_balancer = true
    domain_name          = "bifrost.example.com"
    ingress_class_name   = "nginx"
    allowed_cidr         = "203.0.113.0/24"
    ingress_annotations  = { "nginx.ingress.kubernetes.io/whitelist-source-range" = "0.0.0.0/0" }
  }
  expect_failures = [kubernetes_ingress_v1.bifrost]
}

run "generic_class_named_like_nginx_needs_caller_enforcement" {
  command = plan
  module { source = "./kubernetes" }
  variables {
    create_load_balancer = true
    domain_name          = "bifrost.example.com"
    ingress_class_name   = "nginx-internal"
    allowed_cidr         = "203.0.113.0/24"
  }
  expect_failures = [kubernetes_ingress_v1.bifrost]
}

run "generic_caller_enforcement_on_nginx_writes_no_allowlist" {
  command = plan
  module { source = "./kubernetes" }
  variables {
    create_load_balancer            = true
    domain_name                     = "bifrost.example.com"
    ingress_class_name              = "nginx"
    allowed_cidr                    = "203.0.113.0/24"
    ingress_cidr_enforced_by_caller = true
  }

  assert {
    condition     = !contains(keys(coalesce(kubernetes_ingress_v1.bifrost[0].metadata[0].annotations, {})), "nginx.ingress.kubernetes.io/whitelist-source-range")
    error_message = "with ingress_cidr_enforced_by_caller the module writes no allowlist, so another nginx-named controller is left to the caller"
  }
}

run "generic_star_is_open_on_any_class" {
  command = plan
  module { source = "./kubernetes" }
  variables {
    create_load_balancer = true
    domain_name          = "bifrost.example.com"
    ingress_class_name   = "traefik"
    allowed_cidr         = "*"
  }

  assert {
    condition     = !contains(keys(coalesce(kubernetes_ingress_v1.bifrost[0].metadata[0].annotations, {})), "nginx.ingress.kubernetes.io/whitelist-source-range")
    error_message = "* means no restriction: no allowlist and no plan failure"
  }
}

run "generic_ipv6_range_reaches_the_allowlist" {
  command = plan
  module { source = "./kubernetes" }
  variables {
    create_load_balancer = true
    domain_name          = "bifrost.example.com"
    ingress_class_name   = "nginx"
    allowed_cidr         = "2001:db8::/32"
  }

  assert {
    condition     = kubernetes_ingress_v1.bifrost[0].metadata[0].annotations["nginx.ingress.kubernetes.io/whitelist-source-range"] == "2001:db8::/32"
    error_message = "an IPv6 range is accepted and written to the allowlist"
  }
}

run "generic_allowed_cidr_rejects_a_value_that_is_no_range" {
  command = plan
  module { source = "./kubernetes" }
  variables {
    allowed_cidr = "203.0.113.0/24, 198.51.100.0/24"
  }
  expect_failures = [var.allowed_cidr]
}

run "eks_caller_inbound_cidrs_is_refused_with_a_narrow_range" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    create_load_balancer = true
    service_type         = "ClusterIP"
    allowed_cidr         = "203.0.113.0/24"
    ingress_annotations  = { "alb.ingress.kubernetes.io/inbound-cidrs" = "0.0.0.0/0" }
  }
  expect_failures = [kubernetes_ingress_v1.bifrost]
}

run "eks_caller_annotations_reach_the_alb_ingress" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    create_load_balancer = true
    service_type         = "ClusterIP"
    ingress_annotations  = { "alb.ingress.kubernetes.io/group.name" = "shared", "alb.ingress.kubernetes.io/scheme" = "internal" }
  }

  assert {
    condition     = kubernetes_ingress_v1.bifrost[0].metadata[0].annotations["alb.ingress.kubernetes.io/group.name"] == "shared"
    error_message = "caller annotations reach the ALB Ingress"
  }
  assert {
    condition     = kubernetes_ingress_v1.bifrost[0].metadata[0].annotations["alb.ingress.kubernetes.io/scheme"] == "internet-facing"
    error_message = "the module's own ALB annotations win on a shared key"
  }
}

run "gke_ingress_with_narrow_range_fails_at_plan" {
  command = plan
  module { source = "./gcp/services/gke" }
  variables {
    region               = "us-central1"
    create_load_balancer = true
    allowed_cidr         = "203.0.113.0/24"
  }
  expect_failures = [kubernetes_ingress_v1.bifrost]
}

run "gke_ingress_with_caller_enforcement_plans" {
  command = plan
  module { source = "./gcp/services/gke" }
  variables {
    region                          = "us-central1"
    create_load_balancer            = true
    allowed_cidr                    = "203.0.113.0/24"
    ingress_cidr_enforced_by_caller = true
  }

  assert {
    condition     = length(kubernetes_ingress_v1.bifrost) == 1
    error_message = "a caller-enforced range keeps the GKE Ingress"
  }
}

run "gke_ingress_with_open_range_plans" {
  command = plan
  module { source = "./gcp/services/gke" }
  variables {
    region               = "us-central1"
    create_load_balancer = true
  }

  assert {
    condition     = length(kubernetes_ingress_v1.bifrost) == 1
    error_message = "the open default range keeps the GKE Ingress"
  }
}

run "aks_ingress_gets_the_allowlist_for_a_narrow_range" {
  command = plan
  module { source = "./azure/services/aks" }
  variables {
    region               = "eastus"
    subnet_ids           = ["/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.Network/virtualNetworks/test-vnet/subnets/test-subnet"]
    create_load_balancer = true
    domain_name          = "bifrost.example.com"
    allowed_cidr         = "203.0.113.0/24"
  }

  assert {
    condition     = kubernetes_ingress_v1.bifrost[0].metadata[0].annotations["nginx.ingress.kubernetes.io/whitelist-source-range"] == "203.0.113.0/24"
    error_message = "the AKS nginx Ingress must carry the allowlist for a narrow range"
  }
}

run "aks_ingress_with_open_range_has_no_allowlist" {
  command = plan
  module { source = "./azure/services/aks" }
  variables {
    region               = "eastus"
    subnet_ids           = ["/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.Network/virtualNetworks/test-vnet/subnets/test-subnet"]
    create_load_balancer = true
    domain_name          = "bifrost.example.com"
  }

  assert {
    condition     = !contains(keys(kubernetes_ingress_v1.bifrost[0].metadata[0].annotations), "nginx.ingress.kubernetes.io/whitelist-source-range")
    error_message = "the open default range adds no allowlist on AKS"
  }
}

# --- AKS follows the generic module's contract ---

run "aks_ingress_service_tag_fails_at_plan" {
  command = plan
  module { source = "./azure/services/aks" }
  variables {
    region               = "eastus"
    subnet_ids           = ["/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.Network/virtualNetworks/test-vnet/subnets/test-subnet"]
    create_load_balancer = true
    domain_name          = "bifrost.example.com"
    allowed_cidr         = "AzureFrontDoor.Backend"
  }
  expect_failures = [kubernetes_ingress_v1.bifrost]
}

run "aks_ingress_service_tag_with_caller_enforcement_plans" {
  command = plan
  module { source = "./azure/services/aks" }
  variables {
    region                          = "eastus"
    subnet_ids                      = ["/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.Network/virtualNetworks/test-vnet/subnets/test-subnet"]
    create_load_balancer            = true
    domain_name                     = "bifrost.example.com"
    allowed_cidr                    = "AzureFrontDoor.Backend"
    ingress_cidr_enforced_by_caller = true
  }

  assert {
    condition     = !contains(keys(kubernetes_ingress_v1.bifrost[0].metadata[0].annotations), "nginx.ingress.kubernetes.io/whitelist-source-range")
    error_message = "a caller-enforced range writes no allowlist on AKS"
  }
}

run "aks_caller_enforcement_on_a_range_writes_no_allowlist" {
  command = plan
  module { source = "./azure/services/aks" }
  variables {
    region                          = "eastus"
    subnet_ids                      = ["/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.Network/virtualNetworks/test-vnet/subnets/test-subnet"]
    create_load_balancer            = true
    domain_name                     = "bifrost.example.com"
    allowed_cidr                    = "203.0.113.0/24"
    ingress_cidr_enforced_by_caller = true
  }

  assert {
    condition     = !contains(keys(kubernetes_ingress_v1.bifrost[0].metadata[0].annotations), "nginx.ingress.kubernetes.io/whitelist-source-range")
    error_message = "ingress_cidr_enforced_by_caller is the AKS opt-out for a controller that sees node addresses"
  }
}

run "aks_load_balancer_service_tag_writes_no_source_range" {
  command = plan
  module { source = "./azure/services/aks" }
  variables {
    region       = "eastus"
    subnet_ids   = ["/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.Network/virtualNetworks/test-vnet/subnets/test-subnet"]
    service_type = "LoadBalancer"
    allowed_cidr = "AzureFrontDoor.Backend"
  }

  assert {
    condition     = kubernetes_service.bifrost.spec[0].load_balancer_source_ranges == null
    error_message = "a service tag is not a source range; the subnet NSG applies it"
  }
}

run "aks_load_balancer_bare_address_is_a_host_range" {
  command = plan
  module { source = "./azure/services/aks" }
  variables {
    region       = "eastus"
    subnet_ids   = ["/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.Network/virtualNetworks/test-vnet/subnets/test-subnet"]
    service_type = "LoadBalancer"
    allowed_cidr = "198.51.100.7"
  }

  assert {
    condition     = tolist(kubernetes_service.bifrost.spec[0].load_balancer_source_ranges) == tolist(["198.51.100.7/32"])
    error_message = "loadBalancerSourceRanges takes CIDRs: a bare address is written as /32"
  }
}

run "azure_caller_network_with_service_tag_on_load_balancer_fails" {
  command = plan
  module { source = "./azure" }
  variables {
    service             = "aks"
    region              = "eastus"
    service_type        = "LoadBalancer"
    allowed_cidr        = "AzureFrontDoor.Backend"
    existing_vpc_id     = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/net/providers/Microsoft.Network/virtualNetworks/caller"
    existing_subnet_ids = ["/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/net/providers/Microsoft.Network/virtualNetworks/caller/subnets/aks"]
  }
  # The plan also warns that the module's NSG is not associated.
  expect_failures = [azurerm_network_security_group.this, check.allowed_cidr_on_caller_network]
}

run "azure_caller_network_with_service_tag_and_caller_enforcement_plans" {
  command = plan
  module { source = "./azure" }
  variables {
    service                         = "aks"
    region                          = "eastus"
    service_type                    = "LoadBalancer"
    allowed_cidr                    = "AzureFrontDoor.Backend"
    ingress_cidr_enforced_by_caller = true
    existing_vpc_id                 = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/net/providers/Microsoft.Network/virtualNetworks/caller"
    existing_subnet_ids             = ["/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/net/providers/Microsoft.Network/virtualNetworks/caller/subnets/aks"]
  }
  # The caller states its own NSG applies the tag, so the plan neither fails
  # nor warns.
}

run "azure_caller_network_with_narrow_range_warns_in_the_plan" {
  command = plan
  module { source = "./azure" }
  variables {
    service             = "aks"
    region              = "eastus"
    service_type        = "LoadBalancer"
    allowed_cidr        = "203.0.113.0/24"
    existing_vpc_id     = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/net/providers/Microsoft.Network/virtualNetworks/caller"
    existing_subnet_ids = ["/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/net/providers/Microsoft.Network/virtualNetworks/caller/subnets/aks"]
  }
  expect_failures = [check.allowed_cidr_on_caller_network]
}

run "azure_module_network_with_narrow_range_has_no_warning" {
  command = plan
  module { source = "./azure" }
  variables {
    service      = "aks"
    region       = "eastus"
    service_type = "LoadBalancer"
    allowed_cidr = "203.0.113.0/24"
  }

  assert {
    condition     = azurerm_network_security_group.this.security_rule != null
    error_message = "the module's network plans without a warning"
  }
}

run "azure_aci_with_narrow_range_warns_in_the_plan" {
  command = plan
  module { source = "./azure" }
  variables {
    service      = "aci"
    region       = "eastus"
    allowed_cidr = "203.0.113.0/24"
  }
  expect_failures = [check.allowed_cidr_on_aci]
}

run "azure_nsg_keeps_the_value_as_given" {
  command = plan
  module { source = "./azure" }
  variables {
    service      = "aks"
    region       = "eastus"
    allowed_cidr = "Internet"
  }

  assert {
    condition     = one([for r in azurerm_network_security_group.this.security_rule : r.source_address_prefix if r.name == "allow-bifrost-inbound"]) == "Internet"
    error_message = "the NSG accepts a service tag as given"
  }
}

# --- EKS: what keeps the ALB from honouring inbound-cidrs ---

run "eks_caller_security_groups_are_refused_with_a_narrow_range" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    create_load_balancer = true
    service_type         = "ClusterIP"
    allowed_cidr         = "203.0.113.0/24"
    ingress_annotations  = { "alb.ingress.kubernetes.io/security-groups" = "sg-123" }
  }
  expect_failures = [kubernetes_ingress_v1.bifrost]
}

run "eks_caller_security_groups_with_caller_enforcement_plan" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    create_load_balancer            = true
    service_type                    = "ClusterIP"
    allowed_cidr                    = "203.0.113.0/24"
    ingress_cidr_enforced_by_caller = true
    ingress_annotations             = { "alb.ingress.kubernetes.io/security-groups" = "sg-123" }
  }

  assert {
    condition     = !contains(keys(kubernetes_ingress_v1.bifrost[0].metadata[0].annotations), "alb.ingress.kubernetes.io/inbound-cidrs")
    error_message = "a caller-enforced range writes no inbound-cidrs"
  }
}

run "eks_caller_security_groups_with_open_range_plan" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    create_load_balancer = true
    service_type         = "ClusterIP"
    ingress_annotations  = { "alb.ingress.kubernetes.io/security-groups" = "sg-123" }
  }

  assert {
    condition     = kubernetes_ingress_v1.bifrost[0].metadata[0].annotations["alb.ingress.kubernetes.io/security-groups"] == "sg-123"
    error_message = "with the open default a caller security group is kept"
  }
}

run "eks_ipv6_range_needs_a_dualstack_alb" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    create_load_balancer = true
    service_type         = "ClusterIP"
    allowed_cidr         = "2001:db8::/32"
  }
  expect_failures = [kubernetes_ingress_v1.bifrost]
}

run "eks_ipv6_range_on_a_dualstack_alb_is_written" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    create_load_balancer = true
    service_type         = "ClusterIP"
    allowed_cidr         = "2001:db8::/32"
    ingress_annotations  = { "alb.ingress.kubernetes.io/ip-address-type" = "dualstack" }
  }

  assert {
    condition     = kubernetes_ingress_v1.bifrost[0].metadata[0].annotations["alb.ingress.kubernetes.io/inbound-cidrs"] == "2001:db8::/32"
    error_message = "an IPv6 range reaches a dualstack ALB"
  }
}

run "eks_inbound_cidrs_is_a_network_address" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    create_load_balancer = true
    service_type         = "ClusterIP"
    allowed_cidr         = "198.51.100.7/24"
  }

  assert {
    condition     = kubernetes_ingress_v1.bifrost[0].metadata[0].annotations["alb.ingress.kubernetes.io/inbound-cidrs"] == "198.51.100.0/24"
    error_message = "host bits are cleared before the range reaches the ALB"
  }
}

run "eks_load_balancer_bare_address_is_a_host_range" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    service_type = "LoadBalancer"
    allowed_cidr = "198.51.100.7"
  }

  assert {
    condition     = tolist(kubernetes_service.bifrost.spec[0].load_balancer_source_ranges) == tolist(["198.51.100.7/32"])
    error_message = "loadBalancerSourceRanges takes CIDRs: a bare address is written as /32"
  }
}

run "eks_service_tag_is_refused" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    allowed_cidr = "Internet"
  }
  expect_failures = [var.allowed_cidr]
}

# --- each AWS and GCP firewall gets a value its API accepts ---

run "aws_star_is_written_as_the_ipv4_open_block" {
  command = plan
  module { source = "./aws" }
  variables {
    service      = "eks"
    allowed_cidr = "*"
  }

  assert {
    condition     = aws_vpc_security_group_ingress_rule.container_port[0].cidr_ipv4 == "0.0.0.0/0"
    error_message = "* is written as 0.0.0.0/0; cidr_ipv4 refuses *"
  }
}

run "aws_bare_address_is_a_host_block" {
  command = plan
  module { source = "./aws" }
  variables {
    service      = "eks"
    allowed_cidr = "198.51.100.7"
  }

  assert {
    condition     = aws_vpc_security_group_ingress_rule.container_port[0].cidr_ipv4 == "198.51.100.7/32"
    error_message = "a bare address is written as /32"
  }
}

# A caller-managed network may carry IPv6, so an IPv6 range is written there.
run "aws_ipv6_range_uses_cidr_ipv6" {
  command = plan
  module { source = "./aws" }
  variables {
    service             = "eks"
    allowed_cidr        = "2001:db8::/32"
    existing_vpc_id     = "vpc-12345"
    existing_subnet_ids = ["subnet-1", "subnet-2"]
  }

  assert {
    condition     = aws_vpc_security_group_ingress_rule.container_port[0].cidr_ipv6 == "2001:db8::/32" && aws_vpc_security_group_ingress_rule.container_port[0].cidr_ipv4 == null
    error_message = "an IPv6 range goes to cidr_ipv6, never cidr_ipv4"
  }
}

run "aws_ipv4_range_is_unchanged" {
  command = plan
  module { source = "./aws" }
  variables {
    service      = "eks"
    allowed_cidr = "10.0.0.0/16"
  }

  assert {
    condition     = aws_vpc_security_group_ingress_rule.container_port[0].cidr_ipv4 == "10.0.0.0/16"
    error_message = "an IPv4 network address is written as given"
  }
}

run "aws_load_balancer_listener_gets_the_canonical_block" {
  command = plan
  module { source = "./aws" }
  variables {
    service              = "ecs"
    cpu                  = 1024
    create_load_balancer = true
    allowed_cidr         = "*"
  }

  assert {
    condition     = aws_vpc_security_group_ingress_rule.load_balancer_http[0].cidr_ipv4 == "0.0.0.0/0"
    error_message = "the ALB listener rule gets 0.0.0.0/0 for *"
  }
}

run "aws_service_tag_is_refused" {
  command = plan
  module { source = "./aws" }
  variables {
    service      = "eks"
    allowed_cidr = "Internet"
  }
  expect_failures = [var.allowed_cidr]
}

run "gcp_firewall_star_is_the_ipv4_open_block" {
  command = plan
  module { source = "./gcp" }
  variables {
    service      = "gke"
    allowed_cidr = "*"
  }

  assert {
    condition     = tolist(google_compute_firewall.bifrost_allow_ingress[0].source_ranges) == tolist(["0.0.0.0/0"])
    error_message = "the GCP firewall refuses *: it gets 0.0.0.0/0"
  }
}

run "gcp_firewall_bare_address_is_a_host_block" {
  command = plan
  module { source = "./gcp" }
  variables {
    service      = "gke"
    allowed_cidr = "198.51.100.7"
  }

  assert {
    condition     = tolist(google_compute_firewall.bifrost_allow_ingress[0].source_ranges) == tolist(["198.51.100.7/32"])
    error_message = "a bare address is written as /32"
  }
}

run "gcp_service_tag_is_refused" {
  command = plan
  module { source = "./gcp" }
  variables {
    service      = "gke"
    allowed_cidr = "Internet"
  }
  expect_failures = [var.allowed_cidr]
}

run "gke_load_balancer_bare_address_is_a_host_range" {
  command = plan
  module { source = "./gcp/services/gke" }
  variables {
    region       = "us-central1"
    service_type = "LoadBalancer"
    allowed_cidr = "198.51.100.7"
  }

  assert {
    condition     = tolist(kubernetes_service.bifrost.spec[0].load_balancer_source_ranges) == tolist(["198.51.100.7/32"])
    error_message = "loadBalancerSourceRanges takes CIDRs: a bare address is written as /32"
  }
}

# --- ::/0 is open, like 0.0.0.0/0 and * ---

run "generic_ipv6_any_is_open" {
  command = plan
  module { source = "./kubernetes" }
  variables {
    create_load_balancer = true
    domain_name          = "bifrost.example.com"
    ingress_class_name   = "traefik"
    allowed_cidr         = "::/0"
  }

  assert {
    condition     = !contains(keys(coalesce(kubernetes_ingress_v1.bifrost[0].metadata[0].annotations, {})), "nginx.ingress.kubernetes.io/whitelist-source-range")
    error_message = "::/0 means no restriction"
  }
}

run "gke_ingress_with_ipv6_any_plans" {
  command = plan
  module { source = "./gcp/services/gke" }
  variables {
    region               = "us-central1"
    create_load_balancer = true
    allowed_cidr         = "::/0"
  }

  assert {
    condition     = length(kubernetes_ingress_v1.bifrost) == 1
    error_message = "::/0 keeps the GKE Ingress like 0.0.0.0/0"
  }
}

# --- an IPv6 range where AWS could not serve it is refused at plan ---

run "aws_ecs_ipv6_range_is_refused" {
  command = plan
  module { source = "./aws" }
  variables {
    service              = "ecs"
    cpu                  = 1024
    create_load_balancer = true
    allowed_cidr         = "2001:db8::/32"
  }
  expect_failures = [aws_security_group.this]
}

run "aws_ecs_ipv6_any_is_refused" {
  command = plan
  module { source = "./aws" }
  variables {
    service              = "ecs"
    cpu                  = 1024
    create_load_balancer = true
    allowed_cidr         = "::/0"
  }
  expect_failures = [aws_security_group.this]
}

run "aws_ecs_ipv6_range_in_a_caller_network_is_refused" {
  command = plan
  module { source = "./aws" }
  variables {
    service              = "ecs"
    cpu                  = 1024
    create_load_balancer = true
    allowed_cidr         = "2001:db8::/32"
    existing_vpc_id      = "vpc-12345"
    existing_subnet_ids  = ["subnet-1", "subnet-2"]
  }
  expect_failures = [aws_security_group.this]
}

run "aws_eks_ipv6_range_on_the_module_network_is_refused" {
  command = plan
  module { source = "./aws" }
  variables {
    service      = "eks"
    allowed_cidr = "2001:db8::/32"
  }
  expect_failures = [aws_subnet.public]
}

run "aws_ecs_ipv4_range_plans" {
  command = plan
  module { source = "./aws" }
  variables {
    service              = "ecs"
    cpu                  = 1024
    create_load_balancer = true
    allowed_cidr         = "198.51.100.0/24"
  }

  assert {
    condition     = aws_vpc_security_group_ingress_rule.load_balancer_http[0].cidr_ipv4 == "198.51.100.0/24"
    error_message = "an IPv4 range still reaches the ALB rule"
  }
}

# --- network rules and Services keep the caller's address family ---

run "gcp_firewall_ipv6_any_keeps_its_family" {
  command = plan
  module { source = "./gcp" }
  variables {
    service      = "gke"
    allowed_cidr = "::/0"
  }

  assert {
    condition     = tolist(google_compute_firewall.bifrost_allow_ingress[0].source_ranges) == tolist(["::/0"])
    error_message = "::/0 stays the IPv6 range it names in the firewall, as before"
  }
}

run "gcp_firewall_ipv4_range_is_unchanged" {
  command = plan
  module { source = "./gcp" }
  variables {
    service      = "gke"
    allowed_cidr = "198.51.100.0/24"
  }

  assert {
    condition     = tolist(google_compute_firewall.bifrost_allow_ingress[0].source_ranges) == tolist(["198.51.100.0/24"])
    error_message = "an IPv4 range reaches the firewall as given"
  }
}

run "azure_nsg_ipv6_any_keeps_its_family" {
  command = plan
  module { source = "./azure" }
  variables {
    service      = "aks"
    region       = "eastus"
    service_type = "LoadBalancer"
    allowed_cidr = "::/0"
  }

  assert {
    condition     = toset([for r in azurerm_network_security_group.this.security_rule : r.source_address_prefix]) == toset(["::/0"])
    error_message = "::/0 stays the IPv6 range it names in every NSG rule, as before"
  }
}

run "azure_nsg_star_is_unchanged" {
  command = plan
  module { source = "./azure" }
  variables {
    service      = "aks"
    region       = "eastus"
    service_type = "LoadBalancer"
    allowed_cidr = "*"
  }

  assert {
    condition     = toset([for r in azurerm_network_security_group.this.security_rule : r.source_address_prefix]) == toset(["*"])
    error_message = "* reaches every NSG rule as given"
  }
}

run "eks_load_balancer_ipv6_any_keeps_its_family" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    service_type = "LoadBalancer"
    allowed_cidr = "::/0"
  }

  assert {
    condition     = tolist(kubernetes_service.bifrost.spec[0].load_balancer_source_ranges) == tolist(["::/0"])
    error_message = "::/0 stays an IPv6-only source range on the Service, as before"
  }
}

run "eks_load_balancer_star_has_no_source_range" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    service_type = "LoadBalancer"
    allowed_cidr = "*"
  }

  assert {
    condition     = kubernetes_service.bifrost.spec[0].load_balancer_source_ranges == null
    error_message = "* sets no source range"
  }
}

run "eks_ingress_ipv6_any_writes_no_inbound_cidrs" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    create_load_balancer = true
    service_type         = "ClusterIP"
    allowed_cidr         = "::/0"
  }

  assert {
    condition     = !contains(keys(kubernetes_ingress_v1.bifrost[0].metadata[0].annotations), "alb.ingress.kubernetes.io/inbound-cidrs")
    error_message = "::/0 is open for the Ingress"
  }
}

run "gke_load_balancer_ipv6_any_keeps_its_family" {
  command = plan
  module { source = "./gcp/services/gke" }
  variables {
    region       = "us-central1"
    service_type = "LoadBalancer"
    allowed_cidr = "::/0"
  }

  assert {
    condition     = tolist(kubernetes_service.bifrost.spec[0].load_balancer_source_ranges) == tolist(["::/0"])
    error_message = "::/0 stays an IPv6-only source range on the Service, as before"
  }
}

run "gke_load_balancer_ipv4_range_is_unchanged" {
  command = plan
  module { source = "./gcp/services/gke" }
  variables {
    region       = "us-central1"
    service_type = "LoadBalancer"
    allowed_cidr = "198.51.100.0/24"
  }

  assert {
    condition     = tolist(kubernetes_service.bifrost.spec[0].load_balancer_source_ranges) == tolist(["198.51.100.0/24"])
    error_message = "an IPv4 range reaches the Service as given"
  }
}

run "aks_load_balancer_ipv6_any_keeps_its_family" {
  command = plan
  module { source = "./azure/services/aks" }
  variables {
    region       = "eastus"
    subnet_ids   = ["/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.Network/virtualNetworks/test-vnet/subnets/test-subnet"]
    service_type = "LoadBalancer"
    allowed_cidr = "::/0"
  }

  assert {
    condition     = tolist(kubernetes_service.bifrost.spec[0].load_balancer_source_ranges) == tolist(["::/0"])
    error_message = "::/0 stays an IPv6-only source range on the Service, as before"
  }
}

run "aks_ingress_ipv6_any_has_no_allowlist" {
  command = plan
  module { source = "./azure/services/aks" }
  variables {
    region               = "eastus"
    subnet_ids           = ["/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.Network/virtualNetworks/test-vnet/subnets/test-subnet"]
    create_load_balancer = true
    domain_name          = "bifrost.example.com"
    allowed_cidr         = "::/0"
  }

  assert {
    condition     = !contains(keys(kubernetes_ingress_v1.bifrost[0].metadata[0].annotations), "nginx.ingress.kubernetes.io/whitelist-source-range")
    error_message = "::/0 is open for the Ingress"
  }
}

run "eks_load_balancer_ipv4_range_is_unchanged" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    service_type = "LoadBalancer"
    allowed_cidr = "198.51.100.0/24"
  }

  assert {
    condition     = tolist(kubernetes_service.bifrost.spec[0].load_balancer_source_ranges) == tolist(["198.51.100.0/24"])
    error_message = "an IPv4 range reaches the EKS Service as given"
  }
}

run "aks_load_balancer_ipv4_range_is_unchanged" {
  command = plan
  module { source = "./azure/services/aks" }
  variables {
    region       = "eastus"
    subnet_ids   = ["/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.Network/virtualNetworks/test-vnet/subnets/test-subnet"]
    service_type = "LoadBalancer"
    allowed_cidr = "198.51.100.0/24"
  }

  assert {
    condition     = tolist(kubernetes_service.bifrost.spec[0].load_balancer_source_ranges) == tolist(["198.51.100.0/24"])
    error_message = "an IPv4 range reaches the AKS Service as given"
  }
}

# --- Cloud Run: allowed_cidr does not reach it, so a narrow range fails ---

run "gcp_cloud_run_narrow_range_fails_at_plan" {
  command = plan
  module { source = "./gcp" }
  variables {
    service      = "cloud-run"
    allowed_cidr = "203.0.113.0/24"
  }
  expect_failures = [google_service_account.bifrost]
}

run "gcp_cloud_run_narrow_range_with_caller_enforcement_plans" {
  command = plan
  module { source = "./gcp" }
  variables {
    service                         = "cloud-run"
    allowed_cidr                    = "203.0.113.0/24"
    ingress_cidr_enforced_by_caller = true
  }

  assert {
    condition     = length(module.cloud_run) == 1
    error_message = "a caller-enforced range keeps the Cloud Run service"
  }
}

run "gcp_cloud_run_open_range_plans" {
  command = plan
  module { source = "./gcp" }
  variables {
    service = "cloud-run"
  }

  assert {
    condition     = length(module.cloud_run) == 1
    error_message = "the open default range plans Cloud Run as before"
  }
}

run "gcp_gke_narrow_range_is_not_refused_by_the_cloud_run_rule" {
  command = plan
  module { source = "./gcp" }
  variables {
    service      = "gke"
    allowed_cidr = "203.0.113.0/24"
  }

  assert {
    condition     = tolist(google_compute_firewall.bifrost_allow_ingress[0].source_ranges) == tolist(["203.0.113.0/24"])
    error_message = "GKE applies a narrow range through its firewall"
  }
}
