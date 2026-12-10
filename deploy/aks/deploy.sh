#!/usr/bin/env bash
# =============================================================================
# Bifrost one-click AKS deployment: AKS + PostgreSQL Flexible Server 16 + public Service.
#
# Runs from Azure Cloud Shell or any shell with an `az login`. Two phases:
#   1. create the AKS cluster (terraform -target)
#   2. fetch cluster credentials, then apply the database, secrets and workloads
# State stays in terraform/examples/azure-aks-postgres; keep the clone or move
# the state to an Azure Storage backend before relying on the deployment.
#
#   git clone --depth 1 https://github.com/maximhq/bifrost && bifrost/deploy/aks/deploy.sh
#
# Environment overrides (all optional):
#   AZURE_LOCATION             Region                         (default: eastus)
#   AZURE_SUBSCRIPTION_ID      Subscription (defaults to the az CLI's current one)
#   BIFROST_NAME_PREFIX        Resource name prefix           (default: bifrost)
#   BIFROST_IMAGE_REPOSITORY   Image repository               (default: maximhq/bifrost)
#   BIFROST_IMAGE_TAG          Image tag                      (default: deploy/image-tag for maximhq/bifrost, else latest)
#   BIFROST_AUTO_APPROVE=1     Skip the terraform apply confirmations
# =============================================================================
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
EXAMPLE_DIR="$SCRIPT_DIR/../../terraform/examples/azure-aks-postgres"

log() { printf '\n\033[1;34m==> %s\033[0m\n' "$*"; }
die() { printf '\033[1;31mError:\033[0m %s\n' "$*" >&2; exit 1; }

command -v az >/dev/null || die "az CLI not found. Run this from Azure Cloud Shell or install the Azure CLI."
command -v terraform >/dev/null || die "Terraform not found. It is preinstalled in Cloud Shell."
command -v kubectl >/dev/null || die "kubectl not found. It is preinstalled in Cloud Shell."

log "Checking Azure credentials"
SUBSCRIPTION_ID="${AZURE_SUBSCRIPTION_ID:-$(az account show --query id -o tsv 2>/dev/null || true)}"
[ -n "$SUBSCRIPTION_ID" ] || die "No Azure login. Run 'az login' and rerun."
az account set --subscription "$SUBSCRIPTION_ID"
echo "Subscription: $(az account show --query name -o tsv) ($SUBSCRIPTION_ID)"
export ARM_SUBSCRIPTION_ID="$SUBSCRIPTION_ID"

LOCATION="${AZURE_LOCATION:-eastus}"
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
Location:         $LOCATION
Name prefix:      $NAME_PREFIX
Image:            $IMAGE_REPOSITORY:$IMAGE_TAG
Terraform dir:    $EXAMPLE_DIR
SETTINGS

log "Registering resource providers (no-op when already registered)"
for ns in Microsoft.ContainerService Microsoft.DBforPostgreSQL Microsoft.KeyVault Microsoft.ManagedIdentity Microsoft.Network Microsoft.Compute; do
  az provider register --namespace "$ns" --wait >/dev/null 2>&1 || echo "warning: could not register $ns; continuing"
done

cd "$EXAMPLE_DIR"
# The header invites edits, so a rerun must not throw them away.
if [ -f terraform.tfvars ]; then
  log "Keeping existing terraform.tfvars (edit it to change the stack)"
else
  cat > terraform.tfvars <<TFVARS
# Written by deploy/aks/deploy.sh. Edit and rerun 'terraform apply' to change the stack.
region           = "$LOCATION"
name_prefix      = "$NAME_PREFIX"
image_repository = "$IMAGE_REPOSITORY"
image_tag        = "$IMAGE_TAG"
TFVARS
fi

log "Initializing Terraform"
# No -upgrade: the lock file keeps provider versions stable across reruns.
terraform init -input=false >/dev/null

log "Phase 1: creating the AKS cluster (about 10 minutes)"
if [ "${BIFROST_AUTO_APPROVE:-0}" = "1" ]; then
  terraform apply -input=false -auto-approve \
    -target='module.bifrost.module.aks[0].azurerm_kubernetes_cluster.this'
else
  terraform apply \
    -target='module.bifrost.module.aks[0].azurerm_kubernetes_cluster.this'
fi

log "Fetching cluster credentials"
# Taken from what Terraform created, since a kept terraform.tfvars may name a
# different prefix or an existing resource group.
CLUSTER_NAME=$(terraform output -raw cluster_name)
CLUSTER_RG=$(terraform output -raw cluster_resource_group)
az aks get-credentials --resource-group "$CLUSTER_RG" --name "$CLUSTER_NAME" --overwrite-existing
# Pin the kubernetes provider to the context we just wrote so a stale
# kubeconfig_context in a kept terraform.tfvars does not point phase 2 at
# the wrong cluster.
export TF_VAR_kubeconfig_context
TF_VAR_kubeconfig_context=$(kubectl config current-context)
kubectl get nodes

log "Phase 2: database, secrets and Bifrost (the Flexible Server takes about 10 minutes)"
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

Next steps:
  1. Open the dashboard and create the first admin account with the setup token.
  2. Add a provider key, then create a virtual key for your clients.
  3. The Service is plain HTTP; add TLS (Application Gateway ingress or an ingress
     controller) before production traffic.

State lives in $EXAMPLE_DIR. Keep it, or move it to an Azure Storage backend.
Tear down with: cd $EXAMPLE_DIR && terraform destroy
NEXT
