#!/usr/bin/env bash
# =============================================================================
# Bifrost one-click EKS deployment: EKS + RDS PostgreSQL 16 + public Service.
#
# Runs from AWS CloudShell or any shell with AWS credentials. Two phases:
#   1. create the EKS cluster and node group (terraform -target)
#   2. write the kubeconfig, then apply the database, secrets and workloads
# State stays in terraform/examples/aws-eks-postgres; keep the clone or move
# the state to an S3 backend before relying on the deployment.
#
#   git clone --depth 1 https://github.com/maximhq/bifrost && bifrost/deploy/eks/deploy.sh
#
# Environment overrides (all optional):
#   AWS_REGION                 Region (prompted when unset)
#   BIFROST_NAME_PREFIX        Resource name prefix        (default: bifrost)
#   BIFROST_IMAGE_REPOSITORY   Image repository            (default: maximhq/bifrost)
#   BIFROST_IMAGE_TAG          Image tag                   (default: deploy/image-tag for maximhq/bifrost, else latest)
#   BIFROST_AUTO_APPROVE=1     Skip the terraform apply confirmations
# =============================================================================
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
EXAMPLE_DIR="$SCRIPT_DIR/../../terraform/examples/aws-eks-postgres"

log() { printf '\n\033[1;34m==> %s\033[0m\n' "$*"; }
die() { printf '\033[1;31mError:\033[0m %s\n' "$*" >&2; exit 1; }

command -v aws >/dev/null || die "aws CLI not found. Run this from AWS CloudShell or install the AWS CLI."
command -v kubectl >/dev/null || die "kubectl not found. It is preinstalled in CloudShell."

log "Checking AWS credentials"
ACCOUNT_ID=$(aws sts get-caller-identity --query Account --output text 2>/dev/null) || die "No AWS credentials. Run 'aws configure' or open AWS CloudShell."
echo "Account: $ACCOUNT_ID"

if ! command -v terraform >/dev/null; then
  log "Installing Terraform"
  if command -v yum >/dev/null; then
    sudo yum install -y yum-utils >/dev/null
    sudo yum-config-manager --add-repo https://rpm.releases.hashicorp.com/AmazonLinux/hashicorp.repo >/dev/null
    sudo yum install -y terraform >/dev/null
  else
    die "Terraform not found. Install it from https://developer.hashicorp.com/terraform/install and rerun."
  fi
fi

REGION="${AWS_REGION:-${AWS_DEFAULT_REGION:-$(aws configure get region 2>/dev/null || true)}}"
if [ -z "$REGION" ]; then
  read -r -p "AWS region [us-east-1]: " REGION
  REGION="${REGION:-us-east-1}"
fi
NAME_PREFIX="${BIFROST_NAME_PREFIX:-bifrost}"
IMAGE_REPOSITORY="${BIFROST_IMAGE_REPOSITORY:-maximhq/bifrost}"
# The tag: an explicit BIFROST_IMAGE_TAG; for a first deploy of the default
# public image, the stable tag shipped in deploy/image-tag (moved by every
# release); otherwise latest. A rerun keeps the tag saved in terraform.tfvars.
# A state with resources (local or remote backend, read by terraform state
# pull; no snapshot is a fresh workspace) is a deployed stack even without
# terraform.tfvars; a state that cannot be read keeps latest, with a warning.
DEPLOYED_STATE=0
if [ -z "${BIFROST_IMAGE_TAG:-}" ] && [ "$IMAGE_REPOSITORY" = "maximhq/bifrost" ] && [ ! -f "$EXAMPLE_DIR/terraform.tfvars" ]; then
  (cd "$EXAMPLE_DIR" && terraform init -input=false >/dev/null) || die "terraform init failed in $EXAMPLE_DIR; nothing was written, so fix it and rerun."
  STATE=$(cd "$EXAMPLE_DIR" && terraform state pull 2>/dev/null) || DEPLOYED_STATE=unknown
  [[ "${STATE//[[:space:]]/}" != *'"resources":[{'* ]] || DEPLOYED_STATE=1
fi
if [ -n "${BIFROST_IMAGE_TAG:-}" ]; then
  IMAGE_TAG="$BIFROST_IMAGE_TAG"
elif [ "$IMAGE_REPOSITORY" = "maximhq/bifrost" ] && [ ! -f "$EXAMPLE_DIR/terraform.tfvars" ] && [ "$DEPLOYED_STATE" = 0 ]; then
  IMAGE_TAG="$(cat "$SCRIPT_DIR/../image-tag" 2>/dev/null || true)"
  if ! [[ "$IMAGE_TAG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    echo "Warning: deploy/image-tag is missing or does not hold one vX.Y.Z tag; using latest." >&2
    IMAGE_TAG="latest"
  fi
else
  IMAGE_TAG="latest"
  if [ "$DEPLOYED_STATE" = 1 ]; then
    echo "Warning: the Terraform state holds a deployed stack but terraform.tfvars is missing; the release tag in deploy/image-tag is not applied to it. Set BIFROST_IMAGE_TAG to choose the tag." >&2
  elif [ "$DEPLOYED_STATE" = unknown ]; then
    echo "Warning: could not read the Terraform state (terraform state pull failed), so this may be a deployed stack; using latest instead of the release tag in deploy/image-tag. Set BIFROST_IMAGE_TAG to choose the tag." >&2
  fi
fi

log "Deployment settings"
cat <<SETTINGS
Region:           $REGION
Name prefix:      $NAME_PREFIX
Image:            $IMAGE_REPOSITORY:$IMAGE_TAG
Terraform dir:    $EXAMPLE_DIR
SETTINGS

cd "$EXAMPLE_DIR"
# The header invites edits, so a rerun must not throw them away.
if [ -f terraform.tfvars ]; then
  log "Keeping existing terraform.tfvars (edit it to change the stack)"
else
  cat > terraform.tfvars <<TFVARS
# Written by deploy/eks/deploy.sh. Edit and rerun 'terraform apply' to change the stack.
region           = "$REGION"
name_prefix      = "$NAME_PREFIX"
image_repository = "$IMAGE_REPOSITORY"
image_tag        = "$IMAGE_TAG"
TFVARS
fi

log "Initializing Terraform"
# No -upgrade: the lock file keeps provider versions stable across reruns.
terraform init -input=false >/dev/null

log "Phase 1: creating the EKS cluster and node group (about 15 minutes)"
if [ "${BIFROST_AUTO_APPROVE:-0}" = "1" ]; then
  terraform apply -input=false -auto-approve \
    -target='module.bifrost.module.eks[0].aws_eks_cluster.this' \
    -target='module.bifrost.module.eks[0].aws_eks_node_group.this'
else
  terraform apply \
    -target='module.bifrost.module.eks[0].aws_eks_cluster.this' \
    -target='module.bifrost.module.eks[0].aws_eks_node_group.this'
fi

log "Writing kubeconfig"
# A kept terraform.tfvars may name a different prefix or region than this
# shell, so take both from what Terraform actually created.
CLUSTER_NAME=$(terraform output -raw cluster_name)
CLUSTER_REGION=$(terraform output -raw cluster_region)
aws eks update-kubeconfig --region "$CLUSTER_REGION" --name "$CLUSTER_NAME"
# Pin the kubernetes provider to the context we just wrote so a stale
# kubeconfig_context in a kept terraform.tfvars does not point phase 2 at
# the wrong cluster.
export TF_VAR_kubeconfig_context
TF_VAR_kubeconfig_context=$(kubectl config current-context)
kubectl get nodes

log "Phase 2: database, secrets and Bifrost (RDS takes about 10 minutes)"
if [ "${BIFROST_AUTO_APPROVE:-0}" = "1" ]; then
  terraform apply -input=false -auto-approve
else
  terraform apply
fi

log "Waiting for the public load balancer address"
for _ in $(seq 1 30); do
  SERVICE_URL=$(terraform output -raw service_url 2>/dev/null || true)
  if [ -n "$SERVICE_URL" ] && [ "$SERVICE_URL" != "null" ]; then break; fi
  terraform refresh -input=false >/dev/null 2>&1 || true
  sleep 10
done
SETUP_TOKEN=$(terraform output -raw setup_token)

log "Bifrost is deploying"
cat <<NEXT
Dashboard:    ${SERVICE_URL:-<pending: terraform output service_url>}
Health:       ${SERVICE_URL:-<pending>}/health
Setup token:  $SETUP_TOKEN

The address answers once the pod has run its database migrations and the
load balancer targets are healthy (a few minutes).

Next steps:
  1. Open the dashboard and create the first admin account with the setup token.
  2. Add a provider key, then create a virtual key for your clients.
  3. The Service is plain HTTP; add TLS (ACM on an NLB/ALB, or an ingress controller)
     before production traffic.

State lives in $EXAMPLE_DIR. Keep it, or move it to an S3 backend.
Tear down with: cd $EXAMPLE_DIR && terraform destroy
NEXT
