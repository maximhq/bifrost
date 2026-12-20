#!/usr/bin/env bash
# =============================================================================
# Bifrost one-click GCP deployment: Cloud Run + Cloud SQL PostgreSQL 16.
# The Cloud Run URL is public (cloud_run_allow_unauthenticated in the
# example): Cloud Run serves HTTPS. Bifrost authenticates callers only while
# enforce_auth_on_inference is on (the default for a new deployment).
#
# Runs from Google Cloud Shell or any shell with gcloud credentials. Drives
# terraform/examples/gcp-cloud-run-postgres and keeps the Terraform state in
# that directory, so keep the clone (Cloud Shell's home directory persists) or
# move the state to a GCS backend before relying on the deployment.
#
#   git clone --depth 1 https://github.com/maximhq/bifrost && bifrost/deploy/gcp/deploy.sh
#
# Environment overrides (all optional):
#   GOOGLE_CLOUD_PROJECT       Project to deploy into (defaults to gcloud's project, prompted when unset)
#   GCP_REGION                 Region to deploy into          (default: us-central1)
#   BIFROST_NAME_PREFIX        Resource name prefix           (default: bifrost)
#   BIFROST_IMAGE_REPOSITORY   Image repository               (default: maximhq/bifrost)
#   BIFROST_IMAGE_TAG          Image tag                      (default: deploy/image-tag for maximhq/bifrost, else latest)
#   BIFROST_IMAGE_DIGEST       Image digest (sha256:<64 hex>); pins the image and wins over the tag
#   BIFROST_AUTO_APPROVE=1     Skip the terraform apply confirmation
# =============================================================================
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
EXAMPLE_DIR="$SCRIPT_DIR/../../terraform/examples/gcp-cloud-run-postgres"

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

command -v gcloud >/dev/null || die "gcloud not found. Run this from Google Cloud Shell or install the Google Cloud CLI."

# Cloud Shell stopped bundling Terraform in 2026 and leaves a placeholder on
# PATH that only prints install instructions, so test that the binary works
# rather than that it exists. The release is pinned with its published
# checksums and lands in ~/.local/bin, which Cloud Shell keeps across sessions.
TERRAFORM_VERSION="1.17.1"
TERRAFORM_SHA256_AMD64="4638628058e71a55212b1c563712eac03b902128f40740f3dc8174df12135061"
TERRAFORM_SHA256_ARM64="988e950a1c23058093b0e66ab2d5fb53fc18345ecfbd5871acf51dbac9325edd"
install_terraform() {
  if terraform version 2>/dev/null | head -n 1 | grep -q '^Terraform v'; then
    return
  fi
  [ "$(uname -s)" = "Linux" ] || die "Terraform not found. Install it from https://developer.hashicorp.com/terraform/install and rerun."
  case "$(uname -m)" in
    x86_64) ARCH=amd64; EXPECTED_SHA256="$TERRAFORM_SHA256_AMD64" ;;
    aarch64|arm64) ARCH=arm64; EXPECTED_SHA256="$TERRAFORM_SHA256_ARM64" ;;
    *) die "Unsupported architecture $(uname -m). Install Terraform from https://developer.hashicorp.com/terraform/install and rerun." ;;
  esac
  log "Installing Terraform $TERRAFORM_VERSION into $HOME/.local/bin (persists across Cloud Shell sessions)"
  TMP_DIR="$(mktemp -d)"
  ZIP="$TMP_DIR/terraform.zip"
  curl -fsSL -o "$ZIP" "https://releases.hashicorp.com/terraform/${TERRAFORM_VERSION}/terraform_${TERRAFORM_VERSION}_linux_${ARCH}.zip"
  ACTUAL_SHA256="$(sha256sum "$ZIP" | awk '{print $1}')"
  [ "$ACTUAL_SHA256" = "$EXPECTED_SHA256" ] || die "Terraform download checksum mismatch (expected $EXPECTED_SHA256, got $ACTUAL_SHA256)."
  mkdir -p "$HOME/.local/bin"
  if command -v unzip >/dev/null; then
    unzip -o -q "$ZIP" terraform -d "$HOME/.local/bin"
  else
    python3 -m zipfile -e "$ZIP" "$HOME/.local/bin"
  fi
  chmod +x "$HOME/.local/bin/terraform"
  rm -rf "$TMP_DIR"
  export PATH="$HOME/.local/bin:$PATH"
  terraform version >/dev/null 2>&1 || die "Terraform was installed to $HOME/.local/bin but does not run."
}
install_terraform

log "Checking gcloud credentials"
ACCOUNT=$(gcloud config get-value account 2>/dev/null || true)
[ -n "$ACCOUNT" ] || die "No gcloud account. Run 'gcloud auth login' and rerun."
echo "Account: $ACCOUNT"

PROJECT_ID="${GOOGLE_CLOUD_PROJECT:-$(gcloud config get-value project 2>/dev/null || true)}"
if [ -z "$PROJECT_ID" ] && [ -f "$EXAMPLE_DIR/terraform.tfvars" ]; then
  PROJECT_ID=$(sed -E 's|/\*[^*]*\*/||g' "$EXAMPLE_DIR/terraform.tfvars" \
    | sed '/^[[:space:]]*\/\*/,/^[[:space:]]*\*\//d' \
    | awk 'BEGIN{d=0}{d+=gsub(/\{/,"&")}d==0&&/^[[:space:]]*project_id[[:space:]]*=/{n=split($0,a,"\"");if(n>=2){print a[2];exit}}{d-=gsub(/\}/,"&")}' | head -n 1)
fi
if [ -z "$PROJECT_ID" ]; then
  read -r -p "GCP project ID: " PROJECT_ID
  [ -n "$PROJECT_ID" ] || die "A project ID is required."
fi
REGION="${GCP_REGION:-us-central1}"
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

# A kept terraform.tfvars decides the project Terraform deploys into, so the
# API preflight has to follow it when the shell's default project differs.
# An explicit GOOGLE_CLOUD_PROJECT that disagrees would be displayed but never
# applied; refuse that instead of misreporting. The capture stops at the
# closing quote so a trailing comment does not leak into the value.
# Terraform reads project_id from sources that outrank terraform.tfvars
# (TF_VAR_project_id, TF_CLI_ARGS*, *.auto.tfvars). This preflight cannot follow
# them, so it would enable the APIs in the wrong project; refuse them instead.
[ -z "${TF_VAR_project_id:-}" ] || die "TF_VAR_project_id is set. This script enables the APIs in the project from terraform.tfvars (or the gcloud project), so unset it and put project_id in $EXAMPLE_DIR/terraform.tfvars instead."
TF_CLI_ARGS_SET=$(env | sed -n 's/^\(TF_CLI_ARGS[A-Za-z_]*\)=.*/\1/p' | head -n 1)
[ -z "$TF_CLI_ARGS_SET" ] || die "$TF_CLI_ARGS_SET is set. This script cannot follow -var or -var-file overrides, so unset it and put the values in $EXAMPLE_DIR/terraform.tfvars instead."
AUTO_TFVARS=$(find "$EXAMPLE_DIR" -maxdepth 1 \( -name '*.auto.tfvars' -o -name '*.auto.tfvars.json' \) 2>/dev/null | head -n 1)
[ -z "$AUTO_TFVARS" ] || die "$AUTO_TFVARS would override terraform.tfvars, which this script reads to pick the project. Move its values into $EXAMPLE_DIR/terraform.tfvars and remove it."
[ ! -f "$EXAMPLE_DIR/terraform.tfvars.json" ] || die "$EXAMPLE_DIR/terraform.tfvars.json is auto-loaded by Terraform after terraform.tfvars, so its project_id would win. Move its values into $EXAMPLE_DIR/terraform.tfvars and remove it."
TF_PROJECT_ID=""
if [ -f "$EXAMPLE_DIR/terraform.tfvars" ]; then
  # Strip /* */ block comments before extracting project_id.  Single-line
  # /* ... */ is stripped first (inline sed) so the multi-line range deletion
  # that follows does not accidentally swallow the assignment that comes after.
  TF_PROJECT_ID=$(sed -E 's|/\*[^*]*\*/||g' "$EXAMPLE_DIR/terraform.tfvars" \
    | sed '/^[[:space:]]*\/\*/,/^[[:space:]]*\*\//d' \
    | awk 'BEGIN{d=0}{d+=gsub(/\{/,"&")}d==0&&/^[[:space:]]*project_id[[:space:]]*=/{n=split($0,a,"\"");if(n>=2){print a[2];exit}}{d-=gsub(/\}/,"&")}' | head -n 1)
fi
if [ -n "$TF_PROJECT_ID" ] && [ "$TF_PROJECT_ID" != "$PROJECT_ID" ]; then
  if [ -n "${GOOGLE_CLOUD_PROJECT:-}" ]; then
    die "GOOGLE_CLOUD_PROJECT=$GOOGLE_CLOUD_PROJECT differs from project_id=\"$TF_PROJECT_ID\" in $EXAMPLE_DIR/terraform.tfvars, which this script keeps. Edit the file to change the project, or use a separate clone for another project."
  fi
  echo "terraform.tfvars targets project $TF_PROJECT_ID (gcloud's current project is $PROJECT_ID); deploying there."
  PROJECT_ID="$TF_PROJECT_ID"
fi

log "Enabling required APIs"
gcloud services enable \
  run.googleapis.com \
  sqladmin.googleapis.com \
  secretmanager.googleapis.com \
  iam.googleapis.com \
  compute.googleapis.com \
  --project "$PROJECT_ID"

# Terraform's google provider uses Application Default Credentials. In Cloud
# Shell they are already set; elsewhere fall back to the user's login.
if ! gcloud auth application-default print-access-token >/dev/null 2>&1; then
  log "Setting up Application Default Credentials"
  gcloud auth application-default login
fi

cd "$EXAMPLE_DIR"
# The header invites edits, so a rerun must not throw them away.
if [ -f terraform.tfvars ]; then
  log "Keeping existing terraform.tfvars (edit it to change the stack)"
  echo "Note: environment overrides above are ignored on a rerun; the values in terraform.tfvars apply."
else
  log "Deployment settings"
  cat <<SETTINGS
Project:          $PROJECT_ID
Region:           $REGION
Name prefix:      $NAME_PREFIX
Image:            $IMAGE_REF
Terraform dir:    $EXAMPLE_DIR
SETTINGS
  tfvar_value_ok name_prefix "$NAME_PREFIX" "$NAME_PREFIX_PATTERN"
  tfvar_value_ok region "$REGION" "$REGION_PATTERN"
  tfvar_value_ok image_repository "$IMAGE_REPOSITORY" "$REPOSITORY_PATTERN"
  tfvar_value_ok image_tag "$IMAGE_TAG" "$IMAGE_TAG_PATTERN"
  tfvar_value_ok project_id "$PROJECT_ID" "$PROJECT_ID_PATTERN"
  cat > terraform.tfvars <<TFVARS
# Written by deploy/gcp/deploy.sh. Edit and rerun 'terraform apply' to change the stack.
project_id       = "$PROJECT_ID"
region           = "$REGION"
name_prefix      = "$NAME_PREFIX"
image_repository = "$IMAGE_REPOSITORY"
image_tag        = "$IMAGE_TAG"
# Public on purpose: Cloud Run serves HTTPS; Bifrost authenticates these callers while enforce_auth_on_inference is on.
cloud_run_allow_unauthenticated = true
TFVARS
  [ -z "$IMAGE_DIGEST" ] || printf 'image_digest     = "%s"\n' "$IMAGE_DIGEST" >> terraform.tfvars
fi

log "Initializing Terraform"
# No -upgrade: the lock file keeps provider versions stable across reruns.
terraform init -input=false >/dev/null

log "Creating the stack (Cloud SQL takes about 10 minutes)"
if [ "${BIFROST_AUTO_APPROVE:-0}" = "1" ]; then
  terraform apply -input=false -auto-approve
else
  terraform apply
fi

SERVICE_URL=$(terraform output -raw service_url)
SETUP_TOKEN=$(terraform output -raw setup_token)

# The closing text follows the anonymous-access setting terraform.tfvars holds.
if tfvars_active "$EXAMPLE_DIR/terraform.tfvars" 2>/dev/null | grep -Eq '^[[:space:]]*cloud_run_allow_unauthenticated[[:space:]]*=[[:space:]]*false'; then
  ACCESS_NOTE="terraform.tfvars sets cloud_run_allow_unauthenticated = false, so only the
Google identities that hold roles/run.invoker (cloud_run_invoker_members) can
call the URL."
else
  ACCESS_NOTE="The URL is public: terraform.tfvars sets cloud_run_allow_unauthenticated = true,
since Cloud Run serves it over HTTPS with a Google-managed certificate.
Bifrost authenticates these callers while enforce_auth_on_inference is on
(the default for a new deployment; an existing one keeps its stored value). Set
cloud_run_allow_unauthenticated = false in $EXAMPLE_DIR/terraform.tfvars (and list callers in
cloud_run_invoker_members) to admit only Google identities that hold
roles/run.invoker."
fi
log "Bifrost is deployed"
cat <<NEXT
Dashboard:    $SERVICE_URL
Health:       $SERVICE_URL/health
Setup token:  $SETUP_TOKEN

$ACCESS_NOTE

Next steps:
  1. Open the dashboard and create the first admin account with the setup token.
  2. Add a provider key, then create a virtual key for your clients.

State lives in $EXAMPLE_DIR. Keep it, or move it to a GCS backend.
Tear down with: cd "$EXAMPLE_DIR" && terraform destroy
NEXT
