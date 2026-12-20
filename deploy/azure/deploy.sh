#!/usr/bin/env bash
# =============================================================================
# Bifrost one-click Azure deployment: Container Instances + PostgreSQL Flexible Server.
#
# Runs from Azure Cloud Shell or any shell with an `az login`. Drives
# terraform/examples/azure-aci-postgres and keeps the Terraform state in that
# directory, so keep the clone (Cloud Shell's home directory persists) or move
# the state to an Azure Storage backend before relying on the deployment.
#
#   git clone --depth 1 https://github.com/maximhq/bifrost && bifrost/deploy/azure/deploy.sh
#
# Environment overrides (all optional):
#   AZURE_LOCATION             Region to deploy into          (default: eastus)
#   AZURE_SUBSCRIPTION_ID      Subscription (defaults to the az CLI's current one)
#   BIFROST_NAME_PREFIX        Resource name prefix and DNS label (default: bifrost-<4 random hex>)
#   BIFROST_IMAGE_REPOSITORY   Image repository               (default: maximhq/bifrost)
#   BIFROST_IMAGE_TAG          Image tag                      (default: deploy/image-tag for maximhq/bifrost, else latest)
#   BIFROST_IMAGE_DIGEST       Image digest (sha256:<64 hex>); pins the image and wins over the tag
#   BIFROST_AUTO_APPROVE=1     Skip the terraform apply confirmation
# =============================================================================
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
EXAMPLE_DIR="$SCRIPT_DIR/../../terraform/examples/azure-aci-postgres"

log() { printf '\n\033[1;34m==> %s\033[0m\n' "$*"; }
die() { printf '\033[1;31mError:\033[0m %s\n' "$*" >&2; exit 1; }

# tfvars_active <file>: the file as Terraform reads it, without its /* */
# block comments (a /* inside a quoted string or after # or // starts none).
# Line comments stay: every read below is anchored at the start of a line, so
# a commented line never matches.
tfvars_active() {
  awk '
    {
      out = ""; i = 1; n = length($0); instr = 0
      while (i <= n) {
        c = substr($0, i, 1); two = substr($0, i, 2)
        if (inblock) { if (two == "*/") { inblock = 0; i += 2 } else i++; continue }
        if (instr) {
          out = out c
          if (c == "\\") { out = out substr($0, i + 1, 1); i += 2; continue }
          if (c == "\"") instr = 0
          i++; continue
        }
        if (c == "\"") { instr = 1; out = out c; i++; continue }
        if (c == "#" || two == "//") { out = out substr($0, i); break }
        if (two == "/*") { inblock = 1; i += 2; continue }
        out = out c; i++
      }
      print out
    }' "$1"
}

command -v az >/dev/null || die "az CLI not found. Run this from Azure Cloud Shell or install the Azure CLI."
command -v terraform >/dev/null || die "Terraform not found. It is preinstalled in Cloud Shell; elsewhere install it from https://developer.hashicorp.com/terraform/install."

log "Checking Azure credentials"
SUBSCRIPTION_ID="${AZURE_SUBSCRIPTION_ID:-$(az account show --query id -o tsv 2>/dev/null || true)}"
[ -n "$SUBSCRIPTION_ID" ] || die "No Azure login. Run 'az login' and rerun."
az account set --subscription "$SUBSCRIPTION_ID"
echo "Subscription: $(az account show --query name -o tsv) ($SUBSCRIPTION_ID)"
# The azurerm provider reads the subscription from the CLI context or this variable.
export ARM_SUBSCRIPTION_ID="$SUBSCRIPTION_ID"

LOCATION="${AZURE_LOCATION:-eastus}"
# The prefix doubles as the public DNS label, which must be unique per region.
# An existing terraform.tfvars is kept as is below, so show the prefix it holds.
EXISTING_PREFIX=""
if [ -f "$EXAMPLE_DIR/terraform.tfvars" ]; then
  # The capture stops at the closing quote so a trailing comment does not leak into the value.
  EXISTING_PREFIX=$(sed -n 's/^[[:space:]]*name_prefix[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "$EXAMPLE_DIR/terraform.tfvars")
fi
# The kept file wins, so an explicit prefix that disagrees with it would be
# displayed but never applied; refuse that instead of misreporting.
if [ -n "${BIFROST_NAME_PREFIX:-}" ] && [ -n "$EXISTING_PREFIX" ] && [ "$BIFROST_NAME_PREFIX" != "$EXISTING_PREFIX" ]; then
  die "BIFROST_NAME_PREFIX=$BIFROST_NAME_PREFIX differs from name_prefix=\"$EXISTING_PREFIX\" in $EXAMPLE_DIR/terraform.tfvars, which this script keeps. Edit the file to change the prefix, or remove it to start a new stack."
fi
NAME_PREFIX="${BIFROST_NAME_PREFIX:-${EXISTING_PREFIX:-bifrost-$(od -An -N2 -tx1 /dev/urandom | tr -d ' \n')}}"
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
log "Registering resource providers (no-op when already registered)"
for ns in Microsoft.ContainerInstance Microsoft.DBforPostgreSQL Microsoft.KeyVault Microsoft.ManagedIdentity Microsoft.Network; do
  az provider register --namespace "$ns" --wait >/dev/null 2>&1 || echo "warning: could not register $ns; continuing"
done

cd "$EXAMPLE_DIR"
SHOW_UNREAD=""
SHOW_NULL=""
# The header invites edits, so a rerun must not throw them away; it also keeps
# the random prefix from the first run, so the same stack is updated.
if [ -f terraform.tfvars ]; then
  log "Keeping existing terraform.tfvars (edit it to change the stack)"
  # On a rerun, Terraform uses the saved values in terraform.tfvars, not the env
  # vars passed here, so the displayed image is what the file gives it, read
  # without its /* */ block comments as Terraform reads it.
  KEPT_TFVARS="$(tfvars_active terraform.tfvars)"
  # tfvar_show <name> <TF_VAR fallback> <default>: a quoted value is that value;
  # null or anything else gives the example's default (the loops below report
  # what is neither a string nor null, and a null Terraform cannot build the
  # image from); only a name the file does not assign at all falls back to
  # TF_VAR_<name>, then the default.
  tfvar_show() {
    local raw
    raw="$(sed -n "s/^[[:space:]]*$1[[:space:]]*=[[:space:]]*//p" <<<"$KEPT_TFVARS" | head -n1)"
    if ! grep -qE "^[[:space:]]*$1[[:space:]]*=" <<<"$KEPT_TFVARS"; then
      printf '%s' "${2:-$3}"
    elif [[ "$raw" =~ ^\"([^\"]*)\" ]]; then
      printf '%s' "${BASH_REMATCH[1]}"
    else
      printf '%s' "$3"
    fi
  }
  IMAGE_REPOSITORY="$(tfvar_show image_repository "${TF_VAR_image_repository:-}" maximhq/bifrost)"
  IMAGE_TAG="$(tfvar_show image_tag "${TF_VAR_image_tag:-}" latest)"
  DISPLAY_DIGEST="$(tfvar_show image_digest "${TF_VAR_image_digest:-}" "")"
  for name in image_repository image_tag image_digest; do
    if grep -qE "^[[:space:]]*$name[[:space:]]*=" <<<"$KEPT_TFVARS" \
      && ! sed -n "s/^[[:space:]]*$name[[:space:]]*=[[:space:]]*//p" <<<"$KEPT_TFVARS" | head -n1 | grep -qE '^("|null([[:space:]#/]|$))'; then
      SHOW_UNREAD="$SHOW_UNREAD $name"
    fi
  done
  # Terraform builds <repository>:<tag>, or <repository>@<digest> when a digest
  # is set, and a null in what it builds from fails the plan: an explicit null
  # replaces the example's default instead of selecting it.
  for name in image_repository image_tag; do
    if [ "$name" = image_tag ] && [ -n "$DISPLAY_DIGEST" ]; then continue; fi
    if sed -n "s/^[[:space:]]*$name[[:space:]]*=[[:space:]]*//p" <<<"$KEPT_TFVARS" | head -n1 | grep -qE '^null([[:space:]#/]|$)'; then
      SHOW_NULL="${SHOW_NULL:+$SHOW_NULL and }$name"
    fi
  done
  _saved_region=$(sed -n 's/^[[:space:]]*region[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' terraform.tfvars | head -n1)
  [ -n "$_saved_region" ]  && LOCATION="$_saved_region"
  # The file records the subscription the stack was created in: the local state
  # belongs to it, and applying with another subscription would recreate the
  # resource group there while the originals stay behind unmanaged.
  # Validate the subscription BEFORE modifying terraform.tfvars so a rejected
  # run does not leave the file in a mutated state.
  DEPLOYED_SUBSCRIPTION=$(sed -n 's/^#[[:space:]]*deployed_to_subscription[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' terraform.tfvars | head -n 1)
  # Without the marker (a file from before it existed, or edited away) the
  # state itself still names the subscription in every azurerm resource ID.
  if [ -z "$DEPLOYED_SUBSCRIPTION" ] && [ -f terraform.tfstate ]; then
    DEPLOYED_SUBSCRIPTION=$(grep -o '/subscriptions/[0-9a-fA-F-]\{36\}/' terraform.tfstate 2>/dev/null | head -n 1 | cut -d/ -f3 || true)
  fi
  if [ -n "$DEPLOYED_SUBSCRIPTION" ] && [ "$DEPLOYED_SUBSCRIPTION" != "$SUBSCRIPTION_ID" ]; then
    die "$EXAMPLE_DIR/terraform.tfvars and its Terraform state were created for subscription $DEPLOYED_SUBSCRIPTION, but the current subscription is $SUBSCRIPTION_ID. Switch back to it, or use a separate clone for a deployment in this one."
  fi
  if ! sed 's|/\*.*\*/||g; /\/\*/,/\*\//d; s|//.*||; s|#.*||' terraform.tfvars | grep > /dev/null '^[[:space:]]*region[[:space:]]*='; then
    # The existing stack has no explicit region: it deployed with the Terraform
    # variable default (eastus).  Write that same default so future applies are
    # explicit without changing the effective region.  TF_VAR_region takes
    # precedence when set (it was used at deploy time).  Sync LOCATION so the
    # displayed settings match what Terraform will actually use on this run.
    LOCATION="${TF_VAR_region:-eastus}"
    printf '\nregion           = "%s"\n' "$LOCATION" >> terraform.tfvars
    echo "Added region = \"$LOCATION\" to terraform.tfvars (preserving the existing stack's default region)."
  fi
else
  # An existing tfstate without a tfvars means the stack was already deployed by
  # another method.  Writing new settings with a fresh random name_prefix would
  # rename all name-prefixed resources on the next apply (ForceNew replacements).
  # Refuse and let the operator recreate terraform.tfvars from the deployed values.
  if [ -f terraform.tfstate ]; then
    command -v python3 >/dev/null 2>&1 || die "python3 is required to inspect terraform.tfstate. Install python3 and rerun, or manually remove terraform.tfstate if you are starting fresh."
    if python3 -c "
import json, sys
try:
    state = json.load(open(sys.argv[1]))
    sys.exit(0 if state.get('resources') else 1)
except Exception:
    sys.exit(1)
" terraform.tfstate 2>/dev/null; then
      die "$EXAMPLE_DIR/terraform.tfstate exists but terraform.tfvars is missing. The stack was likely deployed without this script. Recreate terraform.tfvars from the deployed values to avoid renaming name-prefixed resources."
    fi
  fi
  tfvar_value_ok name_prefix "$NAME_PREFIX" "$NAME_PREFIX_PATTERN"
  tfvar_value_ok region "$LOCATION" "$REGION_PATTERN"
  tfvar_value_ok image_repository "$IMAGE_REPOSITORY" "$REPOSITORY_PATTERN"
  tfvar_value_ok image_tag "$IMAGE_TAG" "$IMAGE_TAG_PATTERN"
  cat > terraform.tfvars <<TFVARS
# Written by deploy/azure/deploy.sh. Edit and rerun 'terraform apply' to change the stack.
# deployed_to_subscription = "$SUBSCRIPTION_ID"
region           = "$LOCATION"
name_prefix      = "$NAME_PREFIX"
image_repository = "$IMAGE_REPOSITORY"
image_tag        = "$IMAGE_TAG"
TFVARS
  [ -z "$IMAGE_DIGEST" ] || printf 'image_digest     = "%s"\n' "$IMAGE_DIGEST" >> terraform.tfvars
  # Terraform falls back to TF_VAR_image_digest when the new file sets no
  # digest, so the display does too; only BIFROST_IMAGE_DIGEST is ever written.
  DISPLAY_DIGEST="${IMAGE_DIGEST:-${TF_VAR_image_digest:-}}"
fi

IMAGE_REF="$IMAGE_REPOSITORY:$IMAGE_TAG"
[ -z "$DISPLAY_DIGEST" ] || IMAGE_REF="$IMAGE_REPOSITORY@$DISPLAY_DIGEST"
[ -z "$SHOW_NULL" ] || IMAGE_REF="none: terraform.tfvars sets $SHOW_NULL to null, which Terraform cannot build the image from, so the plan fails until the file sets a value"
[ -z "$SHOW_UNREAD" ] || IMAGE_REF="decided by terraform.tfvars (its${SHOW_UNREAD} value is not a plain string this script can read)"
# A terraform.tfvars.json or *.auto.tfvars file outranks terraform.tfvars, so
# with one of those present the settings name the file instead of guessing.
IMAGE_OUTRANKED=""
for f in terraform.tfvars.json ./*.auto.tfvars ./*.auto.tfvars.json; do
  if [ -f "$f" ]; then IMAGE_OUTRANKED="$IMAGE_OUTRANKED $(basename "$f")"; fi
done
[ -z "$IMAGE_OUTRANKED" ] || IMAGE_REF="set by${IMAGE_OUTRANKED} if it names one (it outranks terraform.tfvars, which says $IMAGE_REF)"
log "Deployment settings"
cat <<SETTINGS
Location:         $LOCATION
Name prefix:      $NAME_PREFIX
Image:            $IMAGE_REF
Terraform dir:    $EXAMPLE_DIR
SETTINGS

log "Initializing Terraform"
# No -upgrade: the lock file keeps provider versions stable across reruns.
terraform init -input=false >/dev/null

log "Creating the stack (the Flexible Server takes about 10 minutes)"
if [ "${BIFROST_AUTO_APPROVE:-0}" = "1" ]; then
  # Store the plan in a temp file outside the checkout to avoid committing sensitive
  # plan data (all resolved variable values, including secrets) with git add -A.
  TFPLAN=$(mktemp)
  trap 'rm -f "$TFPLAN"' EXIT
  terraform plan -input=false -out="$TFPLAN"
  # AzureRM 4.30+ can plan a replacement when the Flexible Server's storage grew
  # beyond the configured size. Auto-approving a replacement deletes the populated
  # server. Inspect the saved plan and abort if that happens; require the operator
  # to match the configured size to live capacity and re-plan.
  command -v python3 >/dev/null 2>&1 || die "python3 is required to inspect the Terraform plan. Install python3 and rerun, or run terraform apply manually."
  INSPECT_ERR=$(mktemp)
  if terraform show -json "$TFPLAN" | python3 -c "
import json, sys
try:
    plan = json.load(sys.stdin)
except json.JSONDecodeError as e:
    print('plan inspection error: failed to parse terraform show output: ' + str(e), file=sys.stderr)
    sys.exit(2)
replacements = [
    r['address'] for r in plan.get('resource_changes', [])
    if r.get('type') == 'azurerm_postgresql_flexible_server'
    and any(a in ('delete', 'replace') for a in r.get('change', {}).get('actions', []))
]
if replacements:
    print('\\n'.join(replacements), file=sys.stderr)
    sys.exit(1)
" 2>"$INSPECT_ERR"; then
    rm -f "$INSPECT_ERR"
    terraform apply -input=false -auto-approve "$TFPLAN"
  else
    EXIT_CODE=$?
    if [ "$EXIT_CODE" = "2" ]; then
      INSPECT_MSG=$(cat "$INSPECT_ERR")
      rm -f "$INSPECT_ERR"
      die "BIFROST_AUTO_APPROVE blocked: could not inspect the Terraform plan. $INSPECT_MSG"
    fi
    rm -f "$INSPECT_ERR"
    die "BIFROST_AUTO_APPROVE blocked: the plan would replace the Flexible Server (possibly because auto-growth increased its storage above the configured size).
Check the current storage in the Azure portal, update database_storage_gb in terraform/examples/azure-aci-postgres/terraform.tfvars to match, then rerun."
  fi
else
  terraform apply
fi

SERVICE_URL=$(terraform output -raw service_url)
SETUP_TOKEN=$(terraform output -raw setup_token)

log "Bifrost is deployed"
cat <<NEXT
Dashboard:    $SERVICE_URL
Health:       $SERVICE_URL/health
Setup token:  $SETUP_TOKEN

The container group answers once the database migrations finish
(usually one to two minutes after apply).

Next steps:
  1. Open the dashboard and create the first admin account with the setup token.
  2. Add a provider key, then create a virtual key for your clients.
  3. The endpoint is plain HTTP; put Front Door, Application Gateway or your own
     proxy with TLS in front before production traffic.

State lives in $EXAMPLE_DIR. Keep it, or move it to an Azure Storage backend.
Tear down with: cd $EXAMPLE_DIR && terraform destroy
NEXT
