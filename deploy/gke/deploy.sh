#!/usr/bin/env bash
# =============================================================================
# Bifrost one-click GKE deployment: GKE + Cloud SQL PostgreSQL 16 + public Service.
#
# Runs from Google Cloud Shell or any shell with gcloud credentials. Two phases:
#   1. create the GKE cluster and node pool (terraform -target)
#   2. fetch cluster credentials, then apply the database, secrets and workloads
# State stays in terraform/examples/gcp-gke-postgres; keep the clone or move
# the state to a GCS backend before relying on the deployment.
#
#   git clone --depth 1 https://github.com/maximhq/bifrost && bifrost/deploy/gke/deploy.sh
#
# Environment overrides (all optional):
#   GOOGLE_CLOUD_PROJECT       Project (defaults to gcloud's project, prompted when unset)
#   GCP_REGION                 Region                         (default: us-central1)
#   BIFROST_NAME_PREFIX        Resource name prefix           (default: bifrost)
#   BIFROST_IMAGE_REPOSITORY   Image repository               (default: maximhq/bifrost)
#   BIFROST_IMAGE_TAG          Image tag                      (default: deploy/image-tag for maximhq/bifrost, else latest)
#   BIFROST_IMAGE_DIGEST       Image digest (sha256:<64 hex>); pins the image and wins over the tag
#   BIFROST_AUTO_APPROVE=1     Skip the terraform apply confirmations
# =============================================================================
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
EXAMPLE_DIR="$SCRIPT_DIR/../../terraform/examples/gcp-gke-postgres"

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
command -v kubectl >/dev/null || die "kubectl not found. It is preinstalled in Cloud Shell."

# Cloud Shell stopped bundling Terraform in 2026 and leaves a placeholder on
# PATH that only prints install instructions, so test that the binary works
# rather than that it exists. The release is pinned with its published
# checksums and lands in ~/.local/bin, which Cloud Shell keeps across sessions.
TERRAFORM_VERSION="1.17.1"
TERRAFORM_SHA256_AMD64="4638628058e71a55212b1c563712eac03b902128f40740f3dc8174df12135061"
TERRAFORM_SHA256_ARM64="988e950a1c23058093b0e66ab2d5fb53fc18345ecfbd5871acf51dbac9325edd"
install_terraform() {
  if terraform version >/dev/null 2>&1; then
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
# The image shown is read from terraform.tfvars: the saved one on a rerun,
# or the one this run writes. Terraform fills a value that file omits from
# TF_VAR_<name>, and a terraform.tfvars.json or *.auto.tfvars file outranks
# it, so with one of those present the settings name the file instead of
# guessing the image.
# The values written to a new terraform.tfvars (IMAGE_*) stay as chosen
# above; the display (SHOW_*) adds what Terraform fills in from TF_VAR_*.
SHOW_REPOSITORY="$IMAGE_REPOSITORY"
SHOW_TAG="$IMAGE_TAG"
SHOW_DIGEST="$IMAGE_DIGEST"
SHOW_UNREAD=""
SHOW_NULL=""
if [ -f "$EXAMPLE_DIR/terraform.tfvars" ]; then
  KEPT_TFVARS="$(tfvars_active "$EXAMPLE_DIR/terraform.tfvars")"
  [ -z "$IMAGE_DIGEST" ] || echo "Note: BIFROST_IMAGE_DIGEST applies to a new terraform.tfvars only; the kept file decides the image." >&2
  # tfvar_show <name> <TF_VAR fallback> <default>: the value the kept file
  # gives <name>. A quoted string is that value; null or anything else gives
  # the default (the loops below report what is neither a string nor null, and
  # a null Terraform cannot build the image from); only a name the file does
  # not assign at all falls back to TF_VAR_<name>, then the default.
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
  SHOW_REPOSITORY="$(tfvar_show image_repository "${TF_VAR_image_repository:-}" maximhq/bifrost)"
  SHOW_TAG="$(tfvar_show image_tag "${TF_VAR_image_tag:-}" latest)"
  SHOW_DIGEST="$(tfvar_show image_digest "${TF_VAR_image_digest:-}" "")"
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
    if [ "$name" = image_tag ] && [ -n "$SHOW_DIGEST" ]; then continue; fi
    if sed -n "s/^[[:space:]]*$name[[:space:]]*=[[:space:]]*//p" <<<"$KEPT_TFVARS" | head -n1 | grep -qE '^null([[:space:]#/]|$)'; then
      SHOW_NULL="${SHOW_NULL:+$SHOW_NULL and }$name"
    fi
  done
  IMAGE_SOURCE="the saved terraform.tfvars"
else
  # The new file names a digest only when BIFROST_IMAGE_DIGEST set one;
  # otherwise Terraform takes TF_VAR_image_digest, which is never written.
  SHOW_DIGEST="${IMAGE_DIGEST:-${TF_VAR_image_digest:-}}"
  IMAGE_SOURCE="the terraform.tfvars this run writes"
fi
IMAGE_REF="$SHOW_REPOSITORY:$SHOW_TAG"
[ -z "$SHOW_DIGEST" ] || IMAGE_REF="$SHOW_REPOSITORY@$SHOW_DIGEST"
[ -z "$SHOW_NULL" ] || IMAGE_REF="none: terraform.tfvars sets $SHOW_NULL to null, which Terraform cannot build the image from, so the plan fails until the file sets a value"
[ -z "$SHOW_UNREAD" ] || IMAGE_REF="decided by terraform.tfvars (its${SHOW_UNREAD} value is not a plain string this script can read)"
IMAGE_OUTRANKED=""
for f in "$EXAMPLE_DIR"/terraform.tfvars.json "$EXAMPLE_DIR"/*.auto.tfvars "$EXAMPLE_DIR"/*.auto.tfvars.json; do
  if [ -f "$f" ]; then IMAGE_OUTRANKED="$IMAGE_OUTRANKED $(basename "$f")"; fi
done
if [ -n "$IMAGE_OUTRANKED" ]; then
  IMAGE_LINE="set by${IMAGE_OUTRANKED} if it names one (it outranks terraform.tfvars, which says $IMAGE_REF)"
else
  IMAGE_LINE="$IMAGE_REF (from $IMAGE_SOURCE; TF_VAR_image_* fills a value it omits)"
fi

log "Deployment settings"
cat <<SETTINGS
Project:          $PROJECT_ID
Region:           $REGION
Name prefix:      $NAME_PREFIX
Image:            $IMAGE_LINE
Terraform dir:    $EXAMPLE_DIR
SETTINGS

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
[ ! -f "$EXAMPLE_DIR/terraform.tfvars.json" ] || die "$EXAMPLE_DIR/terraform.tfvars.json would override terraform.tfvars, which this script reads to pick the project. Move its values into $EXAMPLE_DIR/terraform.tfvars and remove it."
TF_PROJECT_ID=""
if [ -f "$EXAMPLE_DIR/terraform.tfvars" ]; then
  TF_PROJECT_ID=$(sed -n 's/^[[:space:]]*project_id[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "$EXAMPLE_DIR/terraform.tfvars" | head -n 1)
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
  container.googleapis.com \
  sqladmin.googleapis.com \
  servicenetworking.googleapis.com \
  secretmanager.googleapis.com \
  compute.googleapis.com \
  iam.googleapis.com \
  --project "$PROJECT_ID"

if ! gcloud auth application-default print-access-token >/dev/null 2>&1; then
  log "Setting up Application Default Credentials"
  gcloud auth application-default login
fi

# KUBECONFIG can be a colon-separated list; take the first entry (or the
# default) so the cloud CLI, kubectl and Terraform read and write one file. A
# relative entry names a file in the directory the script was started from, so
# it is made absolute here, before the script changes to the example directory:
# the credentials, the apply, the printed port-forward and the teardown line
# then all name the file the operator meant.
KUBE_CONFIG_LIST="${KUBECONFIG:-}"
KUBE_CONFIG_FILE="${KUBE_CONFIG_LIST%%:*}"
KUBE_CONFIG_FILE="${KUBE_CONFIG_FILE:-$HOME/.kube/config}"
case "$KUBE_CONFIG_FILE" in
  /*) ;;
  *) KUBE_CONFIG_FILE="$PWD/${KUBE_CONFIG_FILE#./}" ;;
esac

cd "$EXAMPLE_DIR"
# The header invites edits, so a rerun must not throw them away.
if [ -f terraform.tfvars ]; then
  log "Keeping existing terraform.tfvars (edit it to change the stack)"
else
  tfvar_value_ok name_prefix "$NAME_PREFIX" "$NAME_PREFIX_PATTERN"
  tfvar_value_ok region "$REGION" "$REGION_PATTERN"
  tfvar_value_ok image_repository "$IMAGE_REPOSITORY" "$REPOSITORY_PATTERN"
  tfvar_value_ok image_tag "$IMAGE_TAG" "$IMAGE_TAG_PATTERN"
  tfvar_value_ok project_id "$PROJECT_ID" "$PROJECT_ID_PATTERN"
  cat > terraform.tfvars <<TFVARS
# Written by deploy/gke/deploy.sh. Edit and rerun 'terraform apply' to change the stack.
project_id       = "$PROJECT_ID"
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

log "Phase 1: creating the GKE cluster and node pool (about 10 minutes)"
if [ "${BIFROST_AUTO_APPROVE:-0}" = "1" ]; then
  terraform apply -input=false -auto-approve \
    -target='module.bifrost.module.gke[0].google_container_cluster.bifrost' \
    -target='module.bifrost.module.gke[0].google_container_node_pool.bifrost'
else
  terraform apply \
    -target='module.bifrost.module.gke[0].google_container_cluster.bifrost' \
    -target='module.bifrost.module.gke[0].google_container_node_pool.bifrost'
fi

log "Fetching cluster credentials"
# Taken from what Terraform created, since a kept terraform.tfvars may differ
# from this shell's settings.
CLUSTER_NAME=$(terraform output -raw cluster_name)
CLUSTER_REGION=$(terraform output -raw cluster_region)
CLUSTER_PROJECT=$(terraform output -raw cluster_project)
# One kubeconfig file serves gcloud, kubectl and the Terraform provider.
export KUBECONFIG="$KUBE_CONFIG_FILE"
gcloud container clusters get-credentials "$CLUSTER_NAME" --region "$CLUSTER_REGION" --project "$CLUSTER_PROJECT"
# Pin the kubernetes provider to the context and file we just wrote so a stale
# kubeconfig_context or kubeconfig_path in a kept terraform.tfvars does not
# point phase 2 at the wrong cluster.
export TF_VAR_kubeconfig_context
TF_VAR_kubeconfig_context=$(kubectl config current-context)
kubectl get nodes

log "Phase 2: database, secrets and Bifrost (Cloud SQL takes about 10 minutes)"
# Pass kubeconfig_path and kubeconfig_context as command-line -var flags so
# they take precedence over stale values in a kept terraform.tfvars (Terraform
# gives -var highest priority, above .tfvars files and TF_VAR_* env variables).
# Use an array so paths that contain spaces remain a single argument.
KUBECONFIG_ARGS=(-var "kubeconfig_path=$KUBE_CONFIG_FILE" -var "kubeconfig_context=$TF_VAR_kubeconfig_context")
# Teardown uses the same kubeconfig file and context as the apply, which
# outrank stale values in a kept terraform.tfvars.
DESTROY_CMD="cd $(printf %q "$EXAMPLE_DIR") && terraform destroy -var $(printf %q "kubeconfig_path=$KUBE_CONFIG_FILE") -var $(printf %q "kubeconfig_context=$TF_VAR_kubeconfig_context")"
if [ "${BIFROST_AUTO_APPROVE:-0}" = "1" ]; then
  terraform apply -input=false -auto-approve "${KUBECONFIG_ARGS[@]}"
else
  terraform apply "${KUBECONFIG_ARGS[@]}"
fi

SETUP_TOKEN=$(terraform output -raw setup_token)
# The example's Service type decides how the dashboard is reached: only a
# LoadBalancer has a public address to wait for; a ClusterIP (the default) or
# NodePort has none, so the script prints a loopback port-forward instead.
# An unreadable or unexpected value stops the script.
SERVICE_TYPE=$(terraform output -raw service_type) || die "Could not read the service_type output; run 'terraform output service_type' in $EXAMPLE_DIR to see why."
case "$SERVICE_TYPE" in
  ClusterIP | NodePort | LoadBalancer) ;;
  *) die "Unexpected service_type output '$SERVICE_TYPE'; expected ClusterIP, NodePort or LoadBalancer." ;;
esac

if [ "$SERVICE_TYPE" = "ClusterIP" ] || [ "$SERVICE_TYPE" = "NodePort" ]; then
  KUBE_CONTEXT="$TF_VAR_kubeconfig_context"
  KUBE_NAMESPACE=$(terraform output -raw kubernetes_namespace)
  KUBE_SERVICE=$(terraform output -raw service_name)
  PORT_FORWARD="kubectl --context $(printf %q "$KUBE_CONTEXT") --kubeconfig $(printf %q "$KUBE_CONFIG_FILE") --namespace $(printf %q "$KUBE_NAMESPACE") port-forward --address 127.0.0.1 svc/$(printf %q "$KUBE_SERVICE") 8080:80"

  log "Bifrost is deploying"
  cat <<NEXT
The $SERVICE_TYPE Service has no public address. Reach the dashboard from this
machine through a port-forward bound to loopback:

Kube context: $KUBE_CONTEXT
Namespace:    $KUBE_NAMESPACE
Service:      $KUBE_SERVICE

  $PORT_FORWARD

Dashboard:    http://127.0.0.1:8080 (while the port-forward runs)
In Google Cloud Shell, 127.0.0.1 is the Cloud Shell machine: open the
dashboard with Web Preview on port 8080. To run the port-forward on your own
computer instead:
  gcloud container clusters get-credentials $(printf %q "$CLUSTER_NAME") --region $(printf %q "$CLUSTER_REGION") --project $(printf %q "$CLUSTER_PROJECT")
  kubectl --namespace $(printf %q "$KUBE_NAMESPACE") port-forward --address 127.0.0.1 svc/$(printf %q "$KUBE_SERVICE") 8080:80
Setup token:  $SETUP_TOKEN

Next steps:
  1. Start the port-forward, open the dashboard and create the first admin account
     with the setup token.
  2. Add a provider key, then create a virtual key for your clients.
  3. To expose Bifrost, put a TLS ingress or load balancer in front, or set
     service_type = "LoadBalancer" in terraform.tfvars with a narrow allowed_cidr.

State lives in $EXAMPLE_DIR. Keep it, or move it to a GCS backend.
Tear down with: $DESTROY_CMD
NEXT
else
  log "Waiting for the public load balancer address"
  for _ in $(seq 1 30); do
    SERVICE_URL=$(terraform output -raw service_url 2>/dev/null || true)
    if [ -n "$SERVICE_URL" ] && [ "$SERVICE_URL" != "null" ]; then break; fi
    terraform refresh -input=false "${KUBECONFIG_ARGS[@]}" >/dev/null 2>&1 || true
    sleep 10
  done
  log "Bifrost is deploying"
  cat <<NEXT
Dashboard:    ${SERVICE_URL:-<pending: terraform output service_url>}
Health:       ${SERVICE_URL:-<pending>}/health
Setup token:  $SETUP_TOKEN

Next steps:
  1. Open the dashboard and create the first admin account with the setup token.
  2. Add a provider key, then create a virtual key for your clients.
  3. The Service is plain HTTP; add TLS (GKE Ingress with a managed certificate,
     or an ingress controller) before production traffic.

State lives in $EXAMPLE_DIR. Keep it, or move it to a GCS backend.
Tear down with: $DESTROY_CMD
NEXT
fi
