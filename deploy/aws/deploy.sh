#!/usr/bin/env bash
# =============================================================================
# Bifrost one-click AWS deployment: ECS Fargate + RDS PostgreSQL 16 + ALB.
#
# Runs from AWS CloudShell or any shell with AWS credentials. Drives
# terraform/examples/aws-ecs-postgres and keeps the Terraform state in that
# directory, so keep the clone (CloudShell's home directory persists) or move
# the state to a remote backend before relying on the deployment.
#
#   git clone --depth 1 https://github.com/maximhq/bifrost && bifrost/deploy/aws/deploy.sh
#
# Environment overrides (all optional):
#   AWS_REGION                 Region to deploy into (prompted when unset)
#   BIFROST_NAME_PREFIX        Resource name prefix        (default: bifrost)
#   BIFROST_IMAGE_REPOSITORY   Image repository            (default: maximhq/bifrost)
#   BIFROST_IMAGE_TAG          Image tag                   (default: deploy/image-tag for maximhq/bifrost, else latest)
#   BIFROST_IMAGE_DIGEST       Image digest (sha256:<64 hex>); pins the image and wins over the tag
#   BIFROST_AUTO_APPROVE=1     Skip the terraform apply confirmation
# =============================================================================
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
EXAMPLE_DIR="$SCRIPT_DIR/../../terraform/examples/aws-ecs-postgres"

log() { printf '\n\033[1;34m==> %s\033[0m\n' "$*"; }
die() { printf '\033[1;31mError:\033[0m %s\n' "$*" >&2; exit 1; }

command -v aws >/dev/null || die "aws CLI not found. Run this from AWS CloudShell or install the AWS CLI."

log "Checking AWS credentials"
ACCOUNT_ID=$(aws sts get-caller-identity --query Account --output text 2>/dev/null) || die "No AWS credentials. Run 'aws configure' or open AWS CloudShell."
echo "Account: $ACCOUNT_ID"

install_terraform() {
  if command -v terraform >/dev/null; then
    return
  fi
  log "Installing Terraform"
  if command -v yum >/dev/null; then
    # Amazon Linux (CloudShell): HashiCorp's RPM repository.
    sudo yum install -y yum-utils >/dev/null
    sudo yum-config-manager --add-repo https://rpm.releases.hashicorp.com/AmazonLinux/hashicorp.repo >/dev/null
    sudo yum install -y terraform >/dev/null
  elif command -v brew >/dev/null; then
    brew tap hashicorp/tap && brew install hashicorp/tap/terraform
  else
    die "Terraform not found. Install it from https://developer.hashicorp.com/terraform/install and rerun."
  fi
}
install_terraform
echo "Terraform: $(terraform version -json | sed -n 's/.*"terraform_version": *"\([^"]*\)".*/\1/p')"

REGION="${AWS_REGION:-${AWS_DEFAULT_REGION:-$(aws configure get region 2>/dev/null || true)}}"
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
# BIFROST_IMAGE_DIGEST pins the image by digest; the modules then use
# <repository>@<digest> and ignore the tag. It is written to a new
# terraform.tfvars only, like the other overrides.
IMAGE_DIGEST="${BIFROST_IMAGE_DIGEST:-}"
# A rerun keeps terraform.tfvars, which decides the image, so the variable is
# not read there and only a new file needs a well-formed digest.
if [ ! -f "$EXAMPLE_DIR/terraform.tfvars" ] && [ -n "$IMAGE_DIGEST" ] && ! [[ "$IMAGE_DIGEST" =~ ^sha256:[0-9a-f]{64}$ ]]; then
  die "BIFROST_IMAGE_DIGEST must be sha256: followed by 64 lowercase hex characters."
fi

# tfvar_value_ok <name> <value> <pattern>: refuses a value that does not match
# <pattern> before it is written between quotes into terraform.tfvars, so a
# quote, backslash or newline cannot add or change another setting there.
NAME_PREFIX_PATTERN='^[A-Za-z0-9][A-Za-z0-9-]*$'
REGION_PATTERN='^[A-Za-z0-9][A-Za-z0-9 _-]*$'
REPOSITORY_PATTERN='^([A-Za-z0-9.-]+(:[0-9]+)?/)?[a-z0-9]+([._-]+[a-z0-9]+)*(/[a-z0-9]+([._-]+[a-z0-9]+)*)*$'
PROJECT_ID_PATTERN='^([a-z0-9.-]+:)?[a-z][a-z0-9-]{4,28}[a-z0-9]$'
IMAGE_TAG_PATTERN='^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$'
tfvar_value_ok() {
  [[ "$2" =~ $3 ]] || die "$1 must match $3, got $(printf %q "$2")."
}
IMAGE_REF="$IMAGE_REPOSITORY:$IMAGE_TAG"
# Terraform falls back to TF_VAR_image_digest when terraform.tfvars sets no
# digest, so the display does too; only BIFROST_IMAGE_DIGEST is ever written.
DISPLAY_DIGEST="${IMAGE_DIGEST:-${TF_VAR_image_digest:-}}"
[ -z "$DISPLAY_DIGEST" ] || IMAGE_REF="$IMAGE_REPOSITORY@$DISPLAY_DIGEST"

cd "$EXAMPLE_DIR"
# The header invites edits, so a rerun must not throw them away. It also records
# the account the stack was created in: the local state belongs to that account,
# and applying it with other credentials would recreate every resource there
# while the originals stay behind unmanaged.
if [ -f terraform.tfvars ]; then
  log "Keeping existing terraform.tfvars (edit it to change the stack)"
  echo "Note: environment overrides above are ignored on a rerun; the values in terraform.tfvars apply."
  DEPLOYED_ACCOUNT=$(sed -n 's/^#[[:space:]]*deployed_to_account[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' terraform.tfvars | head -n 1)
  # Without the marker (a file from before it existed, or edited away) the
  # state itself still names the account: every AWS ARN in it carries one.
  if [ -z "$DEPLOYED_ACCOUNT" ] && [ -f terraform.tfstate ]; then
    DEPLOYED_ACCOUNT=$(grep -o 'arn:aws[a-z-]*:[a-z0-9-]*:[a-z0-9-]*:[0-9]\{12\}:' terraform.tfstate | head -n 1 | cut -d: -f5 || true)
  fi
  if [ -n "$DEPLOYED_ACCOUNT" ] && [ "$DEPLOYED_ACCOUNT" != "$ACCOUNT_ID" ]; then
    die "$EXAMPLE_DIR/terraform.tfvars and its Terraform state were created for AWS account $DEPLOYED_ACCOUNT, but the current credentials belong to account $ACCOUNT_ID. Switch back to that account, or use a separate clone for a deployment in this one."
  fi
else
  # tfvars is missing, but a leftover state file still binds this directory to
  # the account that created it; refuse a cross-account apply before writing
  # new tfvars that would mask the mismatch.
  if [ -f terraform.tfstate ]; then
    DEPLOYED_ACCOUNT=$(grep -o 'arn:aws[a-z-]*:[a-z0-9-]*:[a-z0-9-]*:[0-9]\{12\}:' terraform.tfstate | head -n 1 | cut -d: -f5 || true)
    if [ -n "$DEPLOYED_ACCOUNT" ] && [ "$DEPLOYED_ACCOUNT" != "$ACCOUNT_ID" ]; then
      die "$EXAMPLE_DIR/terraform.tfstate was created for AWS account $DEPLOYED_ACCOUNT, but the current credentials belong to account $ACCOUNT_ID. Switch back to that account, or use a separate clone for a deployment in this one."
    fi
  fi
  if [ -z "$REGION" ]; then
    read -r -p "AWS region [us-east-1]: " REGION
    REGION="${REGION:-us-east-1}"
  fi
  log "Deployment settings"
  cat <<SETTINGS
Region:           $REGION
Name prefix:      $NAME_PREFIX
Image:            $IMAGE_REF
Terraform dir:    $EXAMPLE_DIR
SETTINGS
  tfvar_value_ok name_prefix "$NAME_PREFIX" "$NAME_PREFIX_PATTERN"
  tfvar_value_ok region "$REGION" "$REGION_PATTERN"
  tfvar_value_ok image_repository "$IMAGE_REPOSITORY" "$REPOSITORY_PATTERN"
  tfvar_value_ok image_tag "$IMAGE_TAG" "$IMAGE_TAG_PATTERN"
  cat > terraform.tfvars <<TFVARS
# Written by deploy/aws/deploy.sh. Edit and rerun 'terraform apply' to change the stack.
# deployed_to_account = "$ACCOUNT_ID"
region           = "$REGION"
name_prefix      = "$NAME_PREFIX"
image_repository = "$IMAGE_REPOSITORY"
image_tag        = "$IMAGE_TAG"
TFVARS
  [ -z "$IMAGE_DIGEST" ] || printf 'image_digest     = "%s"\n' "$IMAGE_DIGEST" >> terraform.tfvars
fi

log "Initializing Terraform"
# No -upgrade: the lock file keeps provider versions stable across reruns.
terraform init -input=false >/dev/null

log "Creating the stack (ECS, RDS and the ALB take about 10 minutes)"
if [ "${BIFROST_AUTO_APPROVE:-0}" = "1" ]; then
  terraform apply -input=false -auto-approve
else
  terraform apply
fi

SERVICE_URL=$(terraform output -raw service_url)
SETUP_TOKEN=$(terraform output -raw setup_token)

log "Bifrost is deploying"
cat <<NEXT
Dashboard:    $SERVICE_URL
Health:       $SERVICE_URL/health
Setup token:  $SETUP_TOKEN

The ALB reports healthy once the task has run its database migrations
(usually one to two minutes after apply finishes).

Next steps:
  1. Open the dashboard and create the first admin account with the setup token.
  2. Add a provider key, then create a virtual key for your clients.
  3. Put TLS in front of the ALB before production traffic (ACM certificate + HTTPS listener).

State lives in $EXAMPLE_DIR. Keep it, or move it to an S3 backend.
Tear down with: cd $EXAMPLE_DIR && terraform destroy
NEXT
