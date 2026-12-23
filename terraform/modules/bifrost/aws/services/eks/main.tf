# =============================================================================
# AWS EKS Service Module
# =============================================================================
#
# Deploys Bifrost on Amazon EKS with:
#   - IAM roles for EKS cluster and node group
#   - EKS cluster + managed node group (optional)
#   - Kubernetes namespace, secret, deployment, service
#   - EBS-backed persistent volume for SQLite data
#   - Horizontal Pod Autoscaler (optional)
#   - Ingress (optional, when domain_name is set)
# =============================================================================

terraform {
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
    kubernetes = {
      source  = "hashicorp/kubernetes"
      version = ">= 2.20"
    }
    tls = {
      source  = "hashicorp/tls"
      version = ">= 4.0"
    }
  }
}

# --- Locals ---

locals {
  service_name = "${var.name_prefix}-service"

  # allowed_cidr as a CIDR field takes it: * is 0.0.0.0/0, a bare address
  # becomes a /32 or /128 and host bits are cleared; ::/0 stays IPv6. A
  # Service source range is left off only for * and 0.0.0.0/0; the Ingress
  # also treats ::/0 as open.
  allowed_cidr_open    = contains(["*", "0.0.0.0/0"], var.allowed_cidr)
  ingress_cidr_open    = contains(["*", "0.0.0.0/0", "::/0"], var.allowed_cidr)
  allowed_cidr_block   = var.allowed_cidr == "*" ? "0.0.0.0/0" : try(cidrsubnet(var.allowed_cidr, 0, 0), can(cidrnetmask("${var.allowed_cidr}/32")) ? "${var.allowed_cidr}/32" : cidrsubnet("${var.allowed_cidr}/128", 0, 0), null)
  allowed_cidr_is_ipv6 = local.allowed_cidr_block != null && !can(cidrnetmask(local.allowed_cidr_block))
  # The module writes inbound-cidrs unless the caller enforces the range.
  alb_inbound_cidrs = !local.ingress_cidr_open && !var.ingress_cidr_enforced_by_caller
  instance_type     = coalesce(var.node_machine_type, "t3.medium")
  availability_zone = "${var.region}a"

  common_labels = merge(var.tags, {
    app                          = local.service_name
    "app.kubernetes.io/name"     = local.service_name
    "app.kubernetes.io/instance" = var.name_prefix
  })
}

# =============================================================================
# IAM — EKS Cluster Role
# =============================================================================

data "aws_iam_policy_document" "eks_cluster_assume_role" {
  statement {
    actions = ["sts:AssumeRole"]

    principals {
      type        = "Service"
      identifiers = ["eks.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "eks_cluster" {
  count = var.create_cluster ? 1 : 0

  name               = "${var.name_prefix}-eks-cluster-role"
  assume_role_policy = data.aws_iam_policy_document.eks_cluster_assume_role.json

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-eks-cluster-role"
  })
}

resource "aws_iam_role_policy_attachment" "eks_cluster_policy" {
  count = var.create_cluster ? 1 : 0

  role       = aws_iam_role.eks_cluster[0].name
  policy_arn = "arn:aws:iam::aws:policy/AmazonEKSClusterPolicy"
}

# =============================================================================
# IAM — EKS Node Group Role
# =============================================================================

data "aws_iam_policy_document" "eks_node_assume_role" {
  statement {
    actions = ["sts:AssumeRole"]

    principals {
      type        = "Service"
      identifiers = ["ec2.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "eks_node" {
  count = var.create_cluster ? 1 : 0

  name               = "${var.name_prefix}-eks-node-role"
  assume_role_policy = data.aws_iam_policy_document.eks_node_assume_role.json

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-eks-node-role"
  })
}

resource "aws_iam_role_policy_attachment" "eks_worker_node_policy" {
  count = var.create_cluster ? 1 : 0

  role       = aws_iam_role.eks_node[0].name
  policy_arn = "arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy"
}

resource "aws_iam_role_policy_attachment" "eks_cni_policy" {
  count = var.create_cluster ? 1 : 0

  role       = aws_iam_role.eks_node[0].name
  policy_arn = "arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy"
}

resource "aws_iam_role_policy_attachment" "eks_ecr_read_only" {
  count = var.create_cluster ? 1 : 0

  role       = aws_iam_role.eks_node[0].name
  policy_arn = "arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryReadOnly"
}

# =============================================================================
# EKS Cluster (optional — created only when create_cluster = true)
# =============================================================================

locals {
  # CIDRs sent to EKS: none when the public endpoint is off, and null when the
  # caller did not restrict them, so EKS applies its own default.
  public_access_cidrs = var.endpoint_public_access ? var.public_access_cidrs : null
}

# The API endpoint is public by default, with private access always on;
# endpoint_public_access and public_access_cidrs narrow it. EKS
# encrypts Kubernetes secrets with an AWS owned key from Kubernetes 1.28 on.
#trivy:ignore:AWS-0039
#trivy:ignore:AWS-0040
#trivy:ignore:AWS-0041
resource "aws_eks_cluster" "this" {
  count = var.create_cluster ? 1 : 0

  name     = "${var.name_prefix}-cluster"
  role_arn = aws_iam_role.eks_cluster[0].arn

  vpc_config {
    subnet_ids              = var.subnet_ids
    security_group_ids      = var.security_group_ids
    endpoint_public_access  = var.endpoint_public_access
    endpoint_private_access = true
    public_access_cidrs     = local.public_access_cidrs
  }

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-cluster"
  })

  depends_on = [
    aws_iam_role_policy_attachment.eks_cluster_policy,
  ]
}

# =============================================================================
# EKS Managed Node Group
# =============================================================================

resource "aws_eks_node_group" "this" {
  count = var.create_cluster ? 1 : 0

  cluster_name    = aws_eks_cluster.this[0].name
  node_group_name = "${var.name_prefix}-node-group"
  node_role_arn   = aws_iam_role.eks_node[0].arn
  subnet_ids      = var.subnet_ids

  instance_types = [local.instance_type]
  disk_size      = 50

  scaling_config {
    desired_size = var.node_count
    min_size     = var.node_count
    max_size     = var.node_count
  }

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-node-group"
  })

  depends_on = [
    aws_iam_role_policy_attachment.eks_worker_node_policy,
    aws_iam_role_policy_attachment.eks_cni_policy,
    aws_iam_role_policy_attachment.eks_ecr_read_only,
  ]
}

# =============================================================================
# EBS CSI Driver — required for gp3 PersistentVolumes
#
# EKS does not install the EBS CSI driver by default. Without it gp3-class
# PVCs never bind and the Bifrost pod stays Pending indefinitely.
#
# AL2023 managed nodes set IMDSv2 hop limit = 1, which prevents pods from
# reaching the node instance metadata endpoint.  IRSA (IAM Roles for Service
# Accounts) is therefore required: the EBS CSI controller service account
# assumes a dedicated IAM role via OIDC federation instead of relying on the
# node instance profile.
# =============================================================================

# Fetch the OIDC TLS thumbprint so AWS can validate tokens issued by this cluster.
data "tls_certificate" "eks_oidc" {
  count = var.create_cluster ? 1 : 0
  url   = aws_eks_cluster.this[0].identity[0].oidc[0].issuer
}

resource "aws_iam_openid_connect_provider" "eks" {
  count = var.create_cluster ? 1 : 0

  client_id_list  = ["sts.amazonaws.com"]
  thumbprint_list = [data.tls_certificate.eks_oidc[0].certificates[0].sha1_fingerprint]
  url             = aws_eks_cluster.this[0].identity[0].oidc[0].issuer

  tags = var.tags
}

data "aws_iam_policy_document" "ebs_csi_assume_role" {
  count = var.create_cluster ? 1 : 0

  statement {
    actions = ["sts:AssumeRoleWithWebIdentity"]
    effect  = "Allow"

    principals {
      type        = "Federated"
      identifiers = [aws_iam_openid_connect_provider.eks[0].arn]
    }

    condition {
      test     = "StringEquals"
      variable = "${replace(aws_iam_openid_connect_provider.eks[0].url, "https://", "")}:sub"
      values   = ["system:serviceaccount:kube-system:ebs-csi-controller-sa"]
    }

    condition {
      test     = "StringEquals"
      variable = "${replace(aws_iam_openid_connect_provider.eks[0].url, "https://", "")}:aud"
      values   = ["sts.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "ebs_csi_driver" {
  count = var.create_cluster ? 1 : 0

  name               = "${var.name_prefix}-ebs-csi-driver-role"
  assume_role_policy = data.aws_iam_policy_document.ebs_csi_assume_role[0].json

  tags = var.tags
}

resource "aws_iam_role_policy_attachment" "eks_ebs_csi_policy" {
  count = var.create_cluster ? 1 : 0

  role       = aws_iam_role.ebs_csi_driver[0].name
  policy_arn = "arn:aws:iam::aws:policy/service-role/AmazonEBSCSIDriverPolicy"
}

resource "aws_eks_addon" "ebs_csi_driver" {
  count = var.create_cluster ? 1 : 0

  cluster_name             = aws_eks_cluster.this[0].name
  addon_name               = "aws-ebs-csi-driver"
  service_account_role_arn = aws_iam_role.ebs_csi_driver[0].arn

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-ebs-csi-driver"
  })

  depends_on = [
    aws_iam_role_policy_attachment.eks_ebs_csi_policy,
    aws_eks_node_group.this,
  ]
}

# =============================================================================
# Kubernetes Namespace
# =============================================================================

resource "kubernetes_namespace" "bifrost" {
  metadata {
    name   = var.kubernetes_namespace
    labels = local.common_labels
  }

  depends_on = [
    aws_eks_cluster.this,
    aws_eks_node_group.this,
  ]
}

# =============================================================================
# Kubernetes Secret — config.json
# =============================================================================

resource "kubernetes_secret" "bifrost_config" {
  metadata {
    name      = "${var.name_prefix}-config"
    namespace = kubernetes_namespace.bifrost.metadata[0].name
  }

  data = {
    "config.json" = var.config_json
  }

  type = "Opaque"

  depends_on = [kubernetes_namespace.bifrost]
}

# Runtime secrets injected as environment variables (database password,
# encryption key, setup token) when the platform module manages them.
resource "kubernetes_secret" "bifrost_runtime" {
  count = length(var.extra_secret_environment) > 0 ? 1 : 0

  metadata {
    name      = "${var.name_prefix}-runtime"
    namespace = kubernetes_namespace.bifrost.metadata[0].name
    labels    = local.common_labels
  }

  data = var.extra_secret_environment
  type = "Opaque"
}

# =============================================================================
# EBS Volume + Persistent Volume + PVC — SQLite persistence
# =============================================================================

resource "aws_ebs_volume" "bifrost_data" {
  availability_zone = local.availability_zone
  size              = var.volume_size_gb
  type              = "gp3"
  encrypted         = true

  tags = merge(var.tags, {
    Name = "${var.name_prefix}-data"
  })

  lifecycle {
    ignore_changes = [tags]
  }
}

resource "kubernetes_persistent_volume" "bifrost_data" {
  metadata {
    name = "${var.name_prefix}-data-pv"
  }

  spec {
    capacity = {
      storage = "${var.volume_size_gb}Gi"
    }

    access_modes                     = ["ReadWriteOnce"]
    persistent_volume_reclaim_policy = "Retain"
    storage_class_name               = "gp3"

    persistent_volume_source {
      aws_elastic_block_store {
        volume_id = aws_ebs_volume.bifrost_data.id
        fs_type   = "ext4"
      }
    }

    node_affinity {
      required {
        node_selector_term {
          match_expressions {
            key      = "topology.kubernetes.io/zone"
            operator = "In"
            values   = [local.availability_zone]
          }
        }
      }
    }
  }

  depends_on = [aws_ebs_volume.bifrost_data]

  lifecycle {
    prevent_destroy = false
  }
}

resource "kubernetes_persistent_volume_claim" "bifrost_data" {
  metadata {
    name      = "${var.name_prefix}-data-pvc"
    namespace = kubernetes_namespace.bifrost.metadata[0].name
  }

  spec {
    access_modes = ["ReadWriteOnce"]

    resources {
      requests = {
        storage = "${var.volume_size_gb}Gi"
      }
    }

    storage_class_name = "gp3"
    volume_name        = kubernetes_persistent_volume.bifrost_data.metadata[0].name
  }

  depends_on = [kubernetes_persistent_volume.bifrost_data]
}

# =============================================================================
# Kubernetes Deployment
# =============================================================================

resource "kubernetes_deployment" "bifrost" {
  metadata {
    name      = local.service_name
    namespace = kubernetes_namespace.bifrost.metadata[0].name

    labels = local.common_labels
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
        labels = merge(local.common_labels, {
          app = local.service_name
        })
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
        # --- Pod-level security context ---
        security_context {
          fs_group               = 1000
          fs_group_change_policy = "OnRootMismatch"
        }

        # --- Init container: fix volume permissions ---
        init_container {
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

        # --- Main container ---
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
              cpu    = "${var.cpu}m"
              memory = "${var.memory}Mi"
            }
            limits = {
              cpu    = "${var.cpu * 2}m"
              memory = "${var.memory * 2}Mi"
            }
          }

          # Data volume
          volume_mount {
            name       = "bifrost-volume"
            mount_path = "/app/data"
          }

          # Config secret (mounted as a single file via sub_path)
          volume_mount {
            name       = "config-volume"
            mount_path = "/app/data/config.json"
            sub_path   = "config.json"
          }

          # Liveness probe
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

          # Readiness probe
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

        # --- Volumes ---
        volume {
          name = "bifrost-volume"
          persistent_volume_claim {
            claim_name = kubernetes_persistent_volume_claim.bifrost_data.metadata[0].name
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
    kubernetes_persistent_volume_claim.bifrost_data,
  ]
}

# =============================================================================
# Kubernetes Service (ClusterIP)
# =============================================================================

resource "kubernetes_service" "bifrost" {
  metadata {
    name      = local.service_name
    namespace = kubernetes_namespace.bifrost.metadata[0].name

    labels = local.common_labels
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
    load_balancer_source_ranges = var.service_type == "LoadBalancer" && !local.allowed_cidr_open ? [local.allowed_cidr_block] : null
  }

  depends_on = [kubernetes_deployment.bifrost]
}

# =============================================================================
# Horizontal Pod Autoscaler (optional)
# =============================================================================

resource "kubernetes_horizontal_pod_autoscaler_v2" "bifrost" {
  count = var.enable_autoscaling ? 1 : 0

  metadata {
    name      = "${local.service_name}-hpa"
    namespace = kubernetes_namespace.bifrost.metadata[0].name
  }

  spec {
    scale_target_ref {
      api_version = "apps/v1"
      kind        = "Deployment"
      name        = kubernetes_deployment.bifrost.metadata[0].name
    }

    min_replicas = var.min_capacity
    max_replicas = var.max_capacity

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
# Kubernetes Ingress (optional — created when create_load_balancer is true)
#
# PREREQUISITE: AWS Load Balancer Controller must be installed in the EKS
# cluster for the ALB Ingress annotations to work. See:
# https://docs.aws.amazon.com/eks/latest/userguide/aws-load-balancer-controller.html
# =============================================================================

resource "kubernetes_ingress_v1" "bifrost" {
  count = var.create_load_balancer ? 1 : 0

  metadata {
    name      = "${local.service_name}-ingress"
    namespace = kubernetes_namespace.bifrost.metadata[0].name

    labels = local.common_labels

    # Caller annotations first, so the module's ALB settings win; the
    # inbound-cidrs key is refused below when the module writes it.
    annotations = merge(var.ingress_annotations, {
      "kubernetes.io/ingress.class"                = "alb"
      "alb.ingress.kubernetes.io/scheme"           = "internet-facing"
      "alb.ingress.kubernetes.io/target-type"      = "ip"
      "alb.ingress.kubernetes.io/listen-ports"     = var.certificate_arn != null ? "[{\"HTTPS\":443}]" : "[{\"HTTP\":80}]"
      "alb.ingress.kubernetes.io/healthcheck-path" = var.health_check_path
      }, var.certificate_arn != null ? {
      "alb.ingress.kubernetes.io/certificate-arn" = var.certificate_arn
      } : {}, local.alb_inbound_cidrs ? {
      # The ALB's security group admits allowed_cidr only.
      "alb.ingress.kubernetes.io/inbound-cidrs" = local.allowed_cidr_block
    } : {})
  }


  lifecycle {
    precondition {
      condition     = !local.alb_inbound_cidrs || !contains(keys(var.ingress_annotations), "alb.ingress.kubernetes.io/inbound-cidrs")
      error_message = "ingress_annotations sets alb.ingress.kubernetes.io/inbound-cidrs while allowed_cidr is narrower than 0.0.0.0/0, which writes that annotation itself. Set the range in allowed_cidr only, or set ingress_cidr_enforced_by_caller = true to enforce it yourself."
    }
    # With explicit frontend security groups the controller ignores
    # inbound-cidrs, so the range would not be applied.
    precondition {
      condition     = !local.alb_inbound_cidrs || !contains(keys(var.ingress_annotations), "alb.ingress.kubernetes.io/security-groups")
      error_message = "ingress_annotations sets alb.ingress.kubernetes.io/security-groups while allowed_cidr is narrower than 0.0.0.0/0; with explicit security groups the AWS Load Balancer Controller ignores inbound-cidrs. Admit only that range in your security groups and set ingress_cidr_enforced_by_caller = true, or drop the annotation."
    }
    precondition {
      condition     = !local.alb_inbound_cidrs || !local.allowed_cidr_is_ipv6 || contains(["dualstack", "dualstack-without-public-ipv4"], lookup(var.ingress_annotations, "alb.ingress.kubernetes.io/ip-address-type", "ipv4"))
      error_message = "allowed_cidr is an IPv6 range, which an IPv4 ALB refuses in inbound-cidrs. Set alb.ingress.kubernetes.io/ip-address-type = dualstack in ingress_annotations, or use an IPv4 range."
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

  depends_on = [kubernetes_service.bifrost]
}
