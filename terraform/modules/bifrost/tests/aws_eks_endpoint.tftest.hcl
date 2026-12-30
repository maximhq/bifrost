# =============================================================================
# AWS EKS API endpoint access: a managed cluster has a public endpoint (public
# and private access on, provider default CIDRs) unless the caller sets
# endpoint_public_access or public_access_cidrs. Runs that assert the cluster
# resource target ./aws/services/eks directly, since a run cannot read a
# resource inside a nested module; runs through ./aws check the inputs reach
# the cluster through the service module's cluster_endpoint_access output and
# that ./aws rejects an invalid CIDR itself.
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
mock_provider "kubernetes" {}
mock_provider "random" {}
mock_provider "tls" {}

variables {
  service                      = "eks"
  config_json                  = "{}"
  image                        = "maximhq/bifrost:latest"
  container_port               = 8080
  health_check_path            = "/health"
  region                       = "us-east-1"
  name_prefix                  = "test"
  tags                         = {}
  desired_count                = 1
  cpu                          = 1000
  memory                       = 2048
  create_load_balancer         = false
  enable_autoscaling           = false
  min_capacity                 = 1
  max_capacity                 = 3
  autoscaling_cpu_threshold    = 70
  autoscaling_memory_threshold = 80
  create_cluster               = true
  kubernetes_namespace         = "bifrost"
  node_count                   = 1
  volume_size_gb               = 10
  subnet_ids                   = ["subnet-aaaa", "subnet-bbbb"]
  security_group_ids           = ["sg-aaaa"]
}

# --- Defaults: public and private access on ---

run "eks_endpoint_default_unchanged" {
  command = plan
  module { source = "./aws/services/eks" }

  assert {
    condition     = length(aws_eks_cluster.this) == 1
    error_message = "a managed cluster is still created by default"
  }
  assert {
    condition     = aws_eks_cluster.this[0].vpc_config[0].endpoint_public_access == true
    error_message = "by default the cluster API endpoint is public"
  }
  assert {
    condition     = aws_eks_cluster.this[0].vpc_config[0].endpoint_private_access == true
    error_message = "private endpoint access stays on"
  }
  assert {
    condition     = aws_eks_cluster.this[0].name == "test-cluster"
    error_message = "the cluster name does not change"
  }
}

run "eks_endpoint_default_unchanged_through_aws_module" {
  command = plan
  module { source = "./aws" }

  assert {
    condition     = module.eks[0].cluster_name != null
    error_message = "./aws still creates the managed cluster by default"
  }
  assert {
    condition     = module.eks[0].cluster_endpoint_access.public_access == true
    error_message = "./aws keeps the cluster API endpoint public by default"
  }
  assert {
    condition     = module.eks[0].cluster_endpoint_access.private_access == true
    error_message = "./aws keeps private endpoint access on by default"
  }
  assert {
    condition     = module.eks[0].cluster_endpoint_access.public_access_cidrs == null
    error_message = "./aws sends no public access CIDRs by default, so EKS keeps its own default"
  }
}

# --- New input: restrict the public endpoint to named CIDRs ---

run "eks_endpoint_restricted_public_cidrs" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    public_access_cidrs = ["203.0.113.0/24", "198.51.100.7/32"]
  }

  assert {
    condition     = aws_eks_cluster.this[0].vpc_config[0].endpoint_public_access == true
    error_message = "restricting the CIDRs keeps the public endpoint on"
  }
  assert {
    condition     = aws_eks_cluster.this[0].vpc_config[0].endpoint_private_access == true
    error_message = "private endpoint access stays on"
  }
  assert {
    condition     = toset(aws_eks_cluster.this[0].vpc_config[0].public_access_cidrs) == toset(["203.0.113.0/24", "198.51.100.7/32"])
    error_message = "public_access_cidrs must reach the cluster's vpc_config"
  }
}

# --- New input: public endpoint off ---

run "eks_endpoint_public_off" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    endpoint_public_access = false
  }

  assert {
    condition     = aws_eks_cluster.this[0].vpc_config[0].endpoint_public_access == false
    error_message = "endpoint_public_access = false must turn the public endpoint off"
  }
  assert {
    condition     = aws_eks_cluster.this[0].vpc_config[0].endpoint_private_access == true
    error_message = "private endpoint access must stay on when the public endpoint is off"
  }
}

run "eks_endpoint_public_off_ignores_cidrs" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    endpoint_public_access = false
    public_access_cidrs    = ["203.0.113.0/24"]
  }

  assert {
    condition     = aws_eks_cluster.this[0].vpc_config[0].endpoint_public_access == false
    error_message = "the public endpoint stays off"
  }
  assert {
    condition     = output.cluster_endpoint_access.public_access_cidrs == null
    error_message = "with the public endpoint off no public_access_cidrs are sent to EKS"
  }
}

# --- Wiring through ./aws ---

run "eks_endpoint_inputs_reach_cluster_through_aws_module" {
  command = plan
  module { source = "./aws" }
  variables {
    endpoint_public_access = true
    public_access_cidrs    = ["203.0.113.0/24"]
  }

  assert {
    condition     = module.eks[0].cluster_endpoint_access.public_access == true
    error_message = "./aws must pass endpoint_public_access to the EKS service"
  }
  assert {
    condition     = module.eks[0].cluster_endpoint_access.private_access == true
    error_message = "private endpoint access stays on"
  }
  assert {
    condition     = toset(module.eks[0].cluster_endpoint_access.public_access_cidrs) == toset(["203.0.113.0/24"])
    error_message = "./aws must pass public_access_cidrs to the EKS service"
  }
}

run "eks_endpoint_public_off_through_aws_module" {
  command = plan
  module { source = "./aws" }
  variables {
    endpoint_public_access = false
  }

  assert {
    condition     = module.eks[0].cluster_endpoint_access.public_access == false
    error_message = "./aws must pass endpoint_public_access = false to the EKS service"
  }
}

# --- Externally managed cluster: the inputs plan nothing ---

run "eks_endpoint_external_cluster_untouched" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    create_cluster         = false
    endpoint_public_access = false
    public_access_cidrs    = ["203.0.113.0/24"]
  }

  assert {
    condition     = length(aws_eks_cluster.this) == 0
    error_message = "with create_cluster = false no cluster is planned, whatever the endpoint inputs say"
  }
  assert {
    condition     = output.cluster_endpoint_access == null
    error_message = "cluster_endpoint_access is null when the cluster is not managed here"
  }
}

# --- Validation ---

run "eks_endpoint_rejects_invalid_cidr_in_service" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    public_access_cidrs = ["203.0.113.0/33"]
  }
  expect_failures = [var.public_access_cidrs]
}

run "eks_endpoint_rejects_non_cidr_in_service" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    public_access_cidrs = ["not-a-cidr"]
  }
  expect_failures = [var.public_access_cidrs]
}

run "eks_endpoint_rejects_bare_address_in_service" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    public_access_cidrs = ["203.0.113.7"]
  }
  expect_failures = [var.public_access_cidrs]
}

# A /32 names one address and is its own network address; an address with host
# bits set under a shorter prefix is not a network CIDR, and EKS refuses it.
run "eks_endpoint_accepts_single_address_cidr_in_service" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    public_access_cidrs = ["198.51.100.7/32"]
  }

  assert {
    condition     = toset(aws_eks_cluster.this[0].vpc_config[0].public_access_cidrs) == toset(["198.51.100.7/32"])
    error_message = "a /32 is a valid network CIDR and must reach the cluster"
  }
}

run "eks_endpoint_rejects_host_bits_in_service" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    public_access_cidrs = ["203.0.113.7/24"]
  }
  expect_failures = [var.public_access_cidrs]
}

run "eks_endpoint_rejects_host_bits_in_aws_module" {
  command = plan
  module { source = "./aws" }
  variables {
    public_access_cidrs = ["203.0.113.7/24"]
  }
  expect_failures = [var.public_access_cidrs]
}

run "eks_endpoint_rejects_empty_list_in_service" {
  command = plan
  module { source = "./aws/services/eks" }
  variables {
    public_access_cidrs = []
  }
  expect_failures = [var.public_access_cidrs]
}

run "eks_endpoint_rejects_invalid_cidr_in_aws_module" {
  command = plan
  module { source = "./aws" }
  variables {
    public_access_cidrs = ["300.0.0.0/8"]
  }
  expect_failures = [var.public_access_cidrs]
}
