# =============================================================================
# AWS Platform Module — shared infrastructure for ECS and EKS
# =============================================================================

terraform {
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

# --- Data sources for existing resources ---

data "aws_availability_zones" "available" {
  state = "available"
}

data "aws_region" "current" {}

# --- Service validation (direct-module callers) ---
#
# The root bifrost module validates cloud_provider + service combinations, but
# callers of ./aws directly bypass that check. Reject unsupported combos here
# so a direct caller gets an error at plan time rather than a silent no-op.
resource "terraform_data" "validate_aws_service" {
  lifecycle {
    precondition {
      condition     = !var.create_database || contains(["ecs", "eks"], var.service)
      error_message = "create_database is supported for service = \"ecs\" and service = \"eks\" only."
    }
    precondition {
      condition     = !var.generate_secrets || contains(["ecs", "eks"], var.service)
      error_message = "generate_secrets is supported for service = \"ecs\" and service = \"eks\" only."
    }
    precondition {
      condition     = !var.ecs_enable_https || (var.service == "ecs" && var.create_load_balancer)
      error_message = "ecs_enable_https requires service = \"ecs\" and create_load_balancer = true."
    }
    precondition {
      condition     = !var.ecs_enable_https || trimspace(coalesce(var.certificate_arn, " ")) != ""
      error_message = "ecs_enable_https requires certificate_arn (an ACM certificate in the deployment region); it is missing or blank."
    }
    precondition {
      condition     = !var.ecs_enable_https || var.ecs_https_hostname != null
      error_message = "ecs_enable_https requires ecs_https_hostname, the name certificate_arn covers and that points at the ALB."
    }
  }
}

# --- Locals ---

locals {
  is_ecs                 = var.service == "ecs"
  create_vpc             = var.existing_vpc_id == null
  create_subnets         = var.existing_subnet_ids == null
  create_security_groups = var.existing_security_group_ids == null

  vpc_id             = local.create_vpc ? aws_vpc.this[0].id : var.existing_vpc_id
  subnet_ids         = local.create_subnets ? aws_subnet.public[*].id : var.existing_subnet_ids
  security_group_ids = local.create_security_groups ? [aws_security_group.this[0].id] : var.existing_security_group_ids

  # With an ALB in front of ECS the load balancer gets its own security group:
  # allowed_cidr reaches the listener, and the tasks accept the container port
  # only from that group. Without one, allowed_cidr reaches the tasks directly.
  create_load_balancer_sg          = local.create_security_groups && local.is_ecs && var.create_load_balancer
  load_balancer_security_group_ids = local.create_load_balancer_sg ? [aws_security_group.load_balancer[0].id] : local.security_group_ids

  azs = slice(data.aws_availability_zones.available.names, 0, 2)

  # allowed_cidr as a security group rule takes it: * is written as
  # 0.0.0.0/0, a bare address becomes a /32 or /128, host bits are cleared,
  # and the family picks cidr_ipv4 or cidr_ipv6 (::/0 stays IPv6).
  allowed_cidr_block   = var.allowed_cidr == "*" ? "0.0.0.0/0" : try(cidrsubnet(var.allowed_cidr, 0, 0), can(cidrnetmask("${var.allowed_cidr}/32")) ? "${var.allowed_cidr}/32" : cidrsubnet("${var.allowed_cidr}/128", 0, 0), null)
  allowed_cidr_is_ipv6 = local.allowed_cidr_block != null && !can(cidrnetmask(local.allowed_cidr_block))
  allowed_cidr_ipv4    = local.allowed_cidr_is_ipv6 ? null : local.allowed_cidr_block
  allowed_cidr_ipv6    = local.allowed_cidr_is_ipv6 ? local.allowed_cidr_block : null
}

# =============================================================================
# VPC (optional — created only when existing_vpc_id is not provided)
# =============================================================================

resource "aws_vpc" "this" {
  count = local.create_vpc ? 1 : 0

  cidr_block           = "10.0.0.0/16"
  enable_dns_support   = true
  enable_dns_hostnames = true

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-vpc"
  })
}

resource "aws_internet_gateway" "this" {
  count = local.create_vpc ? 1 : 0

  vpc_id = aws_vpc.this[0].id

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-igw"
  })
}

# The module's own subnets are public: the ALB and, with assign_public_ip, the
# ECS tasks or EKS nodes run there and reach provider APIs without a NAT
# gateway. Pass existing_subnet_ids for private subnets.
#trivy:ignore:AWS-0164
resource "aws_subnet" "public" {
  count = local.create_subnets ? length(local.azs) : 0

  vpc_id                  = local.vpc_id
  cidr_block              = cidrsubnet("10.0.0.0/16", 8, count.index)
  availability_zone       = local.azs[count.index]
  map_public_ip_on_launch = true

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-public-${local.azs[count.index]}"
  })

  # These subnets carry IPv4 only, so nothing in an IPv6 allowed_cidr could
  # reach a service on them. ECS is refused on its security group below.
  lifecycle {
    precondition {
      condition     = local.is_ecs || !local.allowed_cidr_is_ipv6
      error_message = "allowed_cidr is an IPv6 range, but the subnets this module creates carry IPv4 only, so no client in that range could reach the service. Use an IPv4 range, or pass a dual-stack network in existing_vpc_id and existing_subnet_ids."
    }
  }
}

resource "aws_route_table" "public" {
  count = local.create_vpc ? 1 : 0

  vpc_id = aws_vpc.this[0].id

  route {
    cidr_block = "0.0.0.0/0"
    gateway_id = aws_internet_gateway.this[0].id
  }

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-public-rt"
  })
}

resource "aws_route_table_association" "public" {
  count = local.create_subnets && local.create_vpc ? length(local.azs) : 0

  subnet_id      = aws_subnet.public[count.index].id
  route_table_id = aws_route_table.public[0].id
}

# =============================================================================
# Security Group (optional — created only when existing IDs not provided)
# =============================================================================

resource "aws_security_group" "this" {
  count = local.create_security_groups ? 1 : 0

  name        = "${var.name_prefix}-sg"
  description = "Security group for Bifrost ${var.service} service"
  vpc_id      = local.vpc_id

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-sg"
  })

  # The ECS load balancer and tasks the module creates are IPv4 only, so an
  # IPv6 rule in front of them would admit no client.
  lifecycle {
    precondition {
      condition     = !local.is_ecs || !local.allowed_cidr_is_ipv6
      error_message = "allowed_cidr is an IPv6 range, but ECS here runs behind an IPv4-only load balancer (or IPv4 task addresses), so no client in that range could reach it. Use an IPv4 range."
    }
  }
}

resource "aws_vpc_security_group_ingress_rule" "container_port" {
  count = local.create_security_groups ? 1 : 0

  security_group_id            = aws_security_group.this[0].id
  description                  = local.create_load_balancer_sg ? "Allow the load balancer to reach the container port" : "Allow inbound traffic on container port"
  cidr_ipv4                    = local.create_load_balancer_sg ? null : local.allowed_cidr_ipv4
  cidr_ipv6                    = local.create_load_balancer_sg ? null : local.allowed_cidr_ipv6
  referenced_security_group_id = local.create_load_balancer_sg ? aws_security_group.load_balancer[0].id : null
  from_port                    = var.container_port
  to_port                      = var.container_port
  ip_protocol                  = "tcp"

  tags = var.tags
}

resource "aws_security_group" "load_balancer" {
  count = local.create_load_balancer_sg ? 1 : 0

  name        = "${var.name_prefix}-alb-sg"
  description = "Security group for the Bifrost load balancer"
  vpc_id      = local.vpc_id

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-alb-sg"
  })
}

resource "aws_vpc_security_group_ingress_rule" "load_balancer_http" {
  count = local.create_load_balancer_sg ? 1 : 0

  security_group_id = aws_security_group.load_balancer[0].id
  description       = "Allow inbound HTTP to the load balancer listener"
  cidr_ipv4         = local.allowed_cidr_ipv4
  cidr_ipv6         = local.allowed_cidr_ipv6
  from_port         = 80
  to_port           = 80
  ip_protocol       = "tcp"

  tags = var.tags
}

resource "aws_vpc_security_group_ingress_rule" "load_balancer_https" {
  count = local.create_load_balancer_sg && var.ecs_enable_https ? 1 : 0

  security_group_id = aws_security_group.load_balancer[0].id
  description       = "Allow inbound HTTPS to the load balancer listener"
  cidr_ipv4         = local.allowed_cidr_ipv4
  cidr_ipv6         = local.allowed_cidr_ipv6
  from_port         = 443
  to_port           = 443
  ip_protocol       = "tcp"

  tags = var.tags
}

# Open unless restrict_load_balancer_egress is set, which scopes it to the task
# group on container_port. Switching between the two replaces the rule (a CIDR
# and a security group destination), so the new rule is created before the old
# one is deleted and the load balancer keeps an egress rule throughout.
#trivy:ignore:AWS-0104
resource "aws_vpc_security_group_egress_rule" "load_balancer_all_outbound" {
  count = local.create_load_balancer_sg ? 1 : 0

  security_group_id            = aws_security_group.load_balancer[0].id
  description                  = var.restrict_load_balancer_egress ? "Allow the load balancer to reach the container port" : "Allow all outbound traffic"
  cidr_ipv4                    = var.restrict_load_balancer_egress ? null : "0.0.0.0/0"
  referenced_security_group_id = var.restrict_load_balancer_egress ? aws_security_group.this[0].id : null
  ip_protocol                  = var.restrict_load_balancer_egress ? "tcp" : "-1"
  from_port                    = var.restrict_load_balancer_egress ? var.container_port : null
  to_port                      = var.restrict_load_balancer_egress ? var.container_port : null

  tags = var.tags

  lifecycle {
    create_before_destroy = true
  }
}

# The gateway calls provider APIs at addresses it cannot know in advance.
#trivy:ignore:AWS-0104
resource "aws_vpc_security_group_egress_rule" "all_outbound" {
  count = local.create_security_groups ? 1 : 0

  security_group_id = aws_security_group.this[0].id
  description       = "Allow all outbound traffic"
  cidr_ipv4         = "0.0.0.0/0"
  ip_protocol       = "-1"

  tags = var.tags
}

# =============================================================================
# Secrets Manager — stores Bifrost config.json (ECS only)
# EKS uses Kubernetes secrets directly and does not need Secrets Manager.
# =============================================================================

resource "aws_secretsmanager_secret" "bifrost_config" {
  count = local.is_ecs ? 1 : 0

  name                    = "${var.name_prefix}/config"
  description             = "Bifrost configuration (config.json)"
  recovery_window_in_days = var.secret_recovery_window_days

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-config"
  })
}

resource "aws_secretsmanager_secret_version" "bifrost_config" {
  count = local.is_ecs ? 1 : 0

  secret_id     = aws_secretsmanager_secret.bifrost_config[0].id
  secret_string = var.config_json
}

# =============================================================================
# IAM — ECS task execution role (ECS only)
# =============================================================================

resource "aws_iam_role" "ecs_execution" {
  count = local.is_ecs ? 1 : 0

  name = "${var.name_prefix}-ecs-execution"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Action = "sts:AssumeRole"
      Effect = "Allow"
      Principal = {
        Service = "ecs-tasks.amazonaws.com"
      }
    }]
  })

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-ecs-execution"
  })
}

resource "aws_iam_role_policy_attachment" "ecs_execution_policy" {
  count = local.is_ecs ? 1 : 0

  role       = aws_iam_role.ecs_execution[0].name
  policy_arn = "arn:aws:iam::aws:policy/service-role/AmazonECSTaskExecutionRolePolicy"
}

resource "aws_iam_role_policy" "bifrost_secrets" {
  count = local.is_ecs ? 1 : 0

  name = "${var.name_prefix}-secrets-access"
  role = aws_iam_role.ecs_execution[0].id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "AllowGetBifrostSecret"
        Effect   = "Allow"
        Action   = ["secretsmanager:GetSecretValue"]
        Resource = [aws_secretsmanager_secret.bifrost_config[0].arn]
      },
      {
        Sid      = "AllowCloudWatchLogs"
        Effect   = "Allow"
        Action   = ["logs:CreateLogStream", "logs:PutLogEvents"]
        Resource = ["${aws_cloudwatch_log_group.bifrost[0].arn}:*"]
      }
    ]
  })
}

# =============================================================================
# CloudWatch Log Group (ECS only)
# =============================================================================

resource "aws_cloudwatch_log_group" "bifrost" {
  count = local.is_ecs ? 1 : 0

  name              = "/ecs/${var.name_prefix}"
  retention_in_days = 30

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-logs"
  })
}

# =============================================================================
# Service Modules — route to ECS or EKS
# =============================================================================

module "ecs" {
  source = "./services/ecs"
  count  = var.service == "ecs" ? 1 : 0

  # Container
  image             = var.image
  container_port    = var.container_port
  health_check_path = var.health_check_path

  # Infrastructure
  name_prefix = var.name_prefix
  region      = var.region
  tags        = var.tags

  # Compute
  desired_count = var.desired_count
  cpu           = var.cpu
  memory        = var.memory

  # Networking
  vpc_id                           = local.vpc_id
  subnet_ids                       = local.subnet_ids
  security_group_ids               = local.security_group_ids
  load_balancer_security_group_ids = local.load_balancer_security_group_ids

  # IAM & secrets
  execution_role_arn = aws_iam_role.ecs_execution[0].arn
  secret_arn         = aws_secretsmanager_secret.bifrost_config[0].arn
  log_group_name     = aws_cloudwatch_log_group.bifrost[0].name

  # Managed database and generated secrets
  extra_environment = local.managed_environment
  extra_secrets     = local.managed_secrets

  # A changed config.json must roll the tasks; the secret ARN alone would not.
  config_hash = sha256(var.config_json)

  # Features
  create_cluster               = var.create_cluster
  create_load_balancer         = var.create_load_balancer
  assign_public_ip             = var.assign_public_ip
  enable_autoscaling           = var.enable_autoscaling
  min_capacity                 = var.min_capacity
  max_capacity                 = var.max_capacity
  autoscaling_cpu_threshold    = var.autoscaling_cpu_threshold
  autoscaling_memory_threshold = var.autoscaling_memory_threshold

  # HTTPS on the ALB (opt-in). Only the flag decides which resources exist, so
  # a certificate created in the same apply is fine. The certificate is read
  # only when HTTPS is on, and through validate_aws_service: everything that
  # uses it waits for that check, so a missing or blank certificate is reported
  # once, by its precondition (at apply for a value not known earlier).
  enable_https    = var.ecs_enable_https
  https_hostname  = var.ecs_https_hostname
  certificate_arn = var.ecs_enable_https && terraform_data.validate_aws_service.input == null ? var.certificate_arn : null

  # The HTTPS listener, and the port 80 redirect behind it, wait for these.
  https_ingress_rule_ids = aws_vpc_security_group_ingress_rule.load_balancer_https[*].id

  # The task reads the runtime secret through valueFrom at start. Only the
  # secret ARN flows in through local.managed_secrets, so wait explicitly for
  # the JSON version and the execution-role policy that reads it; otherwise the
  # first task can start before either exists and fail on secret resolution.
  depends_on = [
    aws_secretsmanager_secret_version.bifrost_config,
    aws_secretsmanager_secret_version.runtime,
    aws_iam_role_policy.bifrost_runtime_secret,
  ]
}

module "eks" {
  source = "./services/eks"
  count  = var.service == "eks" ? 1 : 0

  # Narrows the LoadBalancer Service (loadBalancerSourceRanges) to allowed_cidr.
  allowed_cidr        = var.allowed_cidr
  ingress_annotations = var.ingress_annotations
  # A narrow allowed_cidr on the ALB Ingress is enforced by the caller.
  ingress_cidr_enforced_by_caller = var.ingress_cidr_enforced_by_caller

  # Container
  image             = var.image
  container_port    = var.container_port
  health_check_path = var.health_check_path
  ingress_path      = var.ingress_path

  # Infrastructure
  name_prefix = var.name_prefix
  region      = var.region
  tags        = var.tags

  # Compute
  desired_count = var.desired_count
  cpu           = var.cpu
  memory        = var.memory

  # Networking
  subnet_ids         = local.subnet_ids
  security_group_ids = local.security_group_ids

  # Config
  config_json = var.config_json

  # Domain
  domain_name     = var.domain_name
  certificate_arn = var.certificate_arn

  # Managed database, generated secrets and exposure
  extra_environment        = local.managed_environment_map
  extra_secret_environment = local.managed_secret_map
  service_type             = var.service_type

  # K8s-specific
  create_cluster       = var.create_cluster
  kubernetes_namespace = var.kubernetes_namespace
  node_count           = var.node_count
  node_machine_type    = var.node_machine_type
  volume_size_gb       = var.volume_size_gb

  # API endpoint access of a managed cluster
  endpoint_public_access = var.endpoint_public_access
  public_access_cidrs    = var.public_access_cidrs

  # Features
  create_load_balancer         = var.create_load_balancer
  enable_autoscaling           = var.enable_autoscaling
  min_capacity                 = var.min_capacity
  max_capacity                 = var.max_capacity
  autoscaling_cpu_threshold    = var.autoscaling_cpu_threshold
  autoscaling_memory_threshold = var.autoscaling_memory_threshold
}

# =============================================================================
# Managed PostgreSQL (RDS) and generated runtime secrets (ECS only)
#
# The one-click AWS path provisions these so a fresh account gets a durable
# config store, a durable log store, a stable encryption key and a setup token
# without any manual secret handling. Everything sensitive lands in one
# Secrets Manager secret; the ECS task reads individual JSON keys from it.
# =============================================================================

locals {
  is_eks           = var.service == "eks"
  manage_database  = (local.is_ecs || local.is_eks) && var.create_database
  generate_secrets = (local.is_ecs || local.is_eks) && var.generate_secrets
  # Only generate a setup token when none is supplied; an explicit var.setup_token
  # is already embedded in config_json, so generating a second one would write a
  # conflicting value to Secrets Manager as BIFROST_SETUP_TOKEN.
  # nonsensitive() strips the sensitive mark from the null-check boolean so it can
  # be used as a resource count; the bool itself reveals nothing about the token value.
  generate_setup_token  = local.generate_secrets && nonsensitive(var.setup_token == null)
  # Secrets Manager is the ECS delivery path; EKS gets a Kubernetes Secret.
  create_runtime_secret = local.is_ecs && (local.manage_database || local.generate_secrets)

  database_instance_class = coalesce(var.database_instance_class, "db.t4g.small")

  runtime_secret_payload = merge(
    local.manage_database ? { PG_PASSWORD = random_password.database[0].result } : {},
    local.generate_secrets ? {
      BIFROST_ENCRYPTION_KEY = random_password.encryption_key[0].result
    } : {},
    local.generate_setup_token ? {
      BIFROST_SETUP_TOKEN = random_password.setup_token[0].result
    } : {},
  )

  # Plain environment for the task. Host and port are only known after apply.
  managed_environment = concat(
    local.manage_database ? [
      { name = "PG_HOST", value = aws_db_instance.bifrost[0].address },
      { name = "PG_PORT", value = tostring(aws_db_instance.bifrost[0].port) },
      { name = "PG_USER", value = var.database_user },
      { name = "PG_DATABASE", value = var.database_name },
      { name = "PG_SSL_MODE", value = "require" },
    ] : [],
    # When the runtime secret content changes (e.g. password rotation), this
    # hash changes with it, which forces a new ECS task definition revision and
    # a rolling replacement. Without it, running tasks would keep the old
    # credential until the next manual redeploy.
    local.create_runtime_secret ? [
      # try() guards the [0] index: Terraform can evaluate both branches of a
      # conditional for type inference even when the condition is statically false,
      # which triggers "Invalid index" when the resource count is 0 (e.g. EKS).
      { name = "BIFROST_RUNTIME_SECRET_HASH", value = sha256(try(aws_secretsmanager_secret_version.runtime[0].secret_string, "")) },
    ] : [],
  )

  # Secret environment for the task: "<secret arn>:<json key>::" selects one
  # key of the JSON secret.
  managed_secrets = concat(
    local.manage_database && local.is_ecs ? [
      { name = "PG_PASSWORD", valueFrom = "${aws_secretsmanager_secret.runtime[0].arn}:PG_PASSWORD::" },
    ] : [],
    local.generate_secrets && local.is_ecs ? [
      { name = "BIFROST_ENCRYPTION_KEY", valueFrom = "${aws_secretsmanager_secret.runtime[0].arn}:BIFROST_ENCRYPTION_KEY::" },
    ] : [],
    local.generate_setup_token && local.is_ecs ? [
      { name = "BIFROST_SETUP_TOKEN", valueFrom = "${aws_secretsmanager_secret.runtime[0].arn}:BIFROST_SETUP_TOKEN::" },
    ] : [],
  )

  # Map forms for the EKS Deployment (plain env and a Kubernetes Secret).
  managed_environment_map = { for e in local.managed_environment : e.name => e.value }
  managed_secret_map      = local.is_eks ? local.runtime_secret_payload : {}
}

# EKS nodes carry the cluster security group, not the service groups, so the
# database admits each subnet CIDR individually. Using the VPC cidr_block
# would only cover the primary IPv4 CIDR and miss nodes on secondary ranges.
data "aws_subnet" "selected" {
  # Only look up subnet CIDRs when subnets already exist (IDs are known at plan).
  # When this module creates the subnets their IDs are unknown until apply, and
  # Terraform rejects an unknown for_each key; database_from_module_subnet below
  # covers that case with the CIDRs the module assigns.
  for_each = local.manage_database && local.is_eks && !local.create_subnets ? toset(local.subnet_ids) : toset([])

  id = each.value
}

resource "aws_vpc_security_group_ingress_rule" "database_from_subnet" {
  for_each = data.aws_subnet.selected

  security_group_id = aws_security_group.database[0].id
  description       = "PostgreSQL from EKS subnet ${each.value.id}"
  cidr_ipv4         = each.value.cidr_block
  from_port         = 5432
  to_port           = 5432
  ip_protocol       = "tcp"

  tags = var.tags
}

# When this module creates the subnets (in its own VPC or in the caller's), the
# database admits each of their CIDR blocks, which are known at plan, and not
# the whole VPC.
resource "aws_vpc_security_group_ingress_rule" "database_from_module_subnet" {
  count = local.manage_database && local.is_eks && local.create_subnets ? length(local.azs) : 0

  security_group_id = aws_security_group.database[0].id
  description       = "PostgreSQL from EKS subnet ${aws_subnet.public[count.index].cidr_block}"
  cidr_ipv4         = aws_subnet.public[count.index].cidr_block
  from_port         = 5432
  to_port           = 5432
  ip_protocol       = "tcp"

  tags = var.tags
}

resource "random_password" "database" {
  count = local.manage_database ? 1 : 0

  length  = 32
  special = false
}

resource "random_password" "encryption_key" {
  count = local.generate_secrets ? 1 : 0

  length  = 48
  special = false
}

resource "random_password" "setup_token" {
  count = local.generate_setup_token ? 1 : 0

  length  = 40
  special = false
}

resource "aws_secretsmanager_secret" "runtime" {
  count = local.create_runtime_secret ? 1 : 0

  name                    = "${var.name_prefix}/runtime"
  description             = "Bifrost runtime secrets (database password, encryption key, setup token)"
  recovery_window_in_days = var.secret_recovery_window_days

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-runtime"
  })
}

resource "aws_secretsmanager_secret_version" "runtime" {
  count = local.create_runtime_secret ? 1 : 0

  secret_id     = aws_secretsmanager_secret.runtime[0].id
  secret_string = jsonencode(local.runtime_secret_payload)
}

resource "aws_iam_role_policy" "bifrost_runtime_secret" {
  count = local.create_runtime_secret ? 1 : 0

  name = "${var.name_prefix}-runtime-secret-access"
  role = aws_iam_role.ecs_execution[0].id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "AllowGetBifrostRuntimeSecret"
        Effect   = "Allow"
        Action   = ["secretsmanager:GetSecretValue"]
        Resource = [aws_secretsmanager_secret.runtime[0].arn]
      }
    ]
  })
}

resource "aws_db_subnet_group" "bifrost" {
  count = local.manage_database ? 1 : 0

  name       = "${var.name_prefix}-db"
  subnet_ids = local.subnet_ids

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-db"
  })
}

resource "aws_security_group" "database" {
  count = local.manage_database ? 1 : 0

  name        = "${var.name_prefix}-db-sg"
  description = "Allow PostgreSQL from the Bifrost ECS service"
  vpc_id      = local.vpc_id

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-db-sg"
  })
}

# One rule per service security group. count (not for_each) because the
# created group's id is unknown until apply, while the list length is known.
resource "aws_vpc_security_group_ingress_rule" "database_from_service" {
  count = local.manage_database && local.is_ecs ? length(local.security_group_ids) : 0

  security_group_id            = aws_security_group.database[0].id
  description                  = "PostgreSQL from Bifrost service"
  referenced_security_group_id = local.security_group_ids[count.index]
  from_port                    = 5432
  to_port                      = 5432
  ip_protocol                  = "tcp"

  tags = var.tags
}

resource "aws_db_instance" "bifrost" {
  count = local.manage_database ? 1 : 0

  identifier     = "${var.name_prefix}-db"
  engine         = "postgres"
  engine_version = "16"
  instance_class = local.database_instance_class

  allocated_storage = var.database_storage_gb
  storage_type      = "gp3"
  storage_encrypted = true

  db_name  = var.database_name
  username = var.database_user
  password = random_password.database[0].result

  db_subnet_group_name   = aws_db_subnet_group.bifrost[0].name
  vpc_security_group_ids = [aws_security_group.database[0].id]
  publicly_accessible    = false
  multi_az               = false

  backup_retention_period    = 7
  auto_minor_version_upgrade = true
  apply_immediately          = true

  # Independent of deletion_protection: Terraform only takes the snapshot in its
  # own delete call, and a protected database must have protection switched off
  # (and applied) before that call can happen.
  deletion_protection       = var.database_deletion_protection
  skip_final_snapshot       = var.database_skip_final_snapshot
  final_snapshot_identifier = var.database_skip_final_snapshot ? null : "${var.name_prefix}-db-final"

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-db"
  })
}
