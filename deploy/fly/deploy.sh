#!/usr/bin/env bash
# =============================================================================
# Bifrost one-click Fly.io deployment: one Machine + Fly Postgres.
#
# Fly.io has no hosted shell, so this runs on your machine with flyctl
# installed and logged in (https://fly.io/docs/flyctl/install/).
#
#   git clone --depth 1 https://github.com/maximhq/bifrost && bifrost/deploy/fly/deploy.sh
#
# Environment overrides (all optional):
#   FLY_APP_NAME               App name (prompted when unset; must be globally unique)
#   FLY_REGION                 Primary region                 (default: iad)
#   FLY_ORG                    Organization slug              (default: personal)
#   FLY_PG_VM_SIZE             Postgres VM size               (default: shared-cpu-1x)
#   FLY_PG_VOLUME_GB           Postgres volume size           (default: 10)
#   BIFROST_IMAGE              Image reference                (default: the image the app's machines
#                              run; for an app without machines, maximhq/bifrost at the tag in
#                              deploy/image-tag)
#                              Enterprise: Fly pulls private registries only through its own
#                              registry. Pull and retag the image, `fly auth docker`, push it to
#                              registry.fly.io/<app>:<tag>, and pass that reference here.
# =============================================================================
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CONFIG_FILE="$SCRIPT_DIR/fly.toml"
BIFROST_CONFIG_FILE="$SCRIPT_DIR/../config.postgres.json"

log() { printf '\n\033[1;34m==> %s\033[0m\n' "$*"; }
die() { printf '\033[1;31mError:\033[0m %s\n' "$*" >&2; exit 1; }

command -v fly >/dev/null || command -v flyctl >/dev/null || die "flyctl not found. Install it from https://fly.io/docs/flyctl/install/ and run 'fly auth login'."
FLY=$(command -v fly || command -v flyctl)

log "Checking Fly.io credentials"
$FLY auth whoami >/dev/null 2>&1 || die "Not logged in. Run 'fly auth login' and rerun."
echo "Account: $($FLY auth whoami)"

command -v python3 >/dev/null 2>&1 || die "python3 is required to detect existing apps and running machines. Install python3 (https://www.python.org/downloads/) and rerun."

APP_NAME="${FLY_APP_NAME:-}"
if [ -z "$APP_NAME" ]; then
  read -r -p "App name (globally unique, e.g. acme-bifrost): " APP_NAME
  [ -n "$APP_NAME" ] || die "An app name is required."
fi
REGION="${FLY_REGION:-iad}"
ORG="${FLY_ORG:-personal}"
PG_APP="${APP_NAME}-db"
PG_VM_SIZE="${FLY_PG_VM_SIZE:-shared-cpu-1x}"
PG_VOLUME_GB="${FLY_PG_VOLUME_GB:-10}"

random_secret() { od -An -N24 -tx1 /dev/urandom | tr -d ' \n'; }

# List once and match in the shell: a `fly ... | grep -q` pipeline can fail
# under pipefail when grep exits before fly finishes writing.
EXISTING_APPS="$($FLY apps list --org "$ORG" --json 2>/dev/null || true)"
app_exists() {
  printf '%s' "$EXISTING_APPS" | \
    python3 -c "
import json, sys
try:
    apps = json.load(sys.stdin)
    sys.exit(0 if any(a.get('Name') == sys.argv[1] for a in apps) else 1)
except Exception:
    sys.exit(1)
" "$1" 2>/dev/null
}
# The image: an explicit BIFROST_IMAGE, which skips everything below. Otherwise
# an existing app's machines decide, read from `fly machine list --json`:
#   - no machine ([] or null): the app has not run an image, so this is a first
#     deploy, like a new app: maximhq/bifrost at the stable tag shipped in
#     deploy/image-tag (moved by every release), or latest when that file is
#     missing or unreadable. An app whose machines were all destroyed reads the
#     same way and gets the shipped tag;
#   - machines that all name the same image (image_ref, else config.image):
#     that image, without its digest when it has a tag, so an app on a tag
#     keeps following it. The public image on Docker Hub is passed as
#     maximhq/bifrost:<tag>; any other image keeps its registry;
#   - anything else (the list fails, is not a JSON array of machines, a machine
#     names no image in a known key, or the machines differ in image or in the
#     digest they report): the run stops here, before
#     any secret, Postgres or deploy step, and names BIFROST_IMAGE as the way
#     to choose the image.
IMAGE="${BIFROST_IMAGE:-}"
if [ -z "$IMAGE" ] && app_exists "$APP_NAME"; then
  app_machines_rc=0
  app_machines="$($FLY machine list --app "$APP_NAME" --json 2>/dev/null)" || app_machines_rc=$?
  if [ "$app_machines_rc" -ne 0 ]; then
    die "Could not list machines for existing app $APP_NAME (flyctl exited $app_machines_rc), so the image it runs is unknown. Nothing was changed. Check your Fly.io credentials and rerun, or rerun with BIFROST_IMAGE=<image> to skip this lookup."
  fi
  # The parser prints the image (empty for no machine) and exits 0, or prints
  # why it cannot tell and exits non-zero.
  image_rc=0
  IMAGE="$(printf '%s' "$app_machines" | python3 -c "
import json, sys
def stop(reason):
    print(reason)
    sys.exit(3)
HUB = ('', 'registry-1.docker.io', 'docker.io', 'index.docker.io')
def reference(registry, repository, tag, digest):
    # The public image on Docker Hub keeps the short name; any other image
    # keeps its registry. A tag wins over the digest, so the app follows it.
    if tag and repository == 'maximhq/bifrost' and (registry or '') in HUB:
        return 'maximhq/bifrost:' + tag
    name = '/'.join(x for x in (registry, repository) if x)
    return name + ':' + tag if tag else name + '@' + digest
def image_of(m):
    # (reference to deploy, digest the machine reports or None), or None.
    ref = m.get('image_ref') or {}
    if isinstance(ref, dict) and ref.get('repository') and (ref.get('tag') or ref.get('digest')):
        return reference(ref.get('registry'), ref['repository'], ref.get('tag'), ref.get('digest')), ref.get('digest') or None
    cfg = m.get('config') or {}
    image = cfg.get('image') if isinstance(cfg, dict) else None
    if isinstance(image, str) and image:
        name, _, digest = image.partition('@')
        repository, colon, tag = name.rpartition(':')
        if not colon or '/' in tag:
            repository, tag = name, ''
        if not tag and not digest:
            return image, None
        registry, slash, rest = repository.partition('/')
        if not slash or not ('.' in registry or ':' in registry or registry == 'localhost'):
            registry, rest = '', repository
        return reference(registry, rest, tag, digest), digest or None
    return None
try:
    machines = json.load(sys.stdin)
    if machines is None:
        machines = []
    if not isinstance(machines, list) or not all(isinstance(m, dict) for m in machines):
        stop('the output is not a JSON array of machines')
    read = [image_of(m) for m in machines]
    if any(r is None for r in read):
        stop('%d of %d machines name no image in image_ref or config.image' % (sum(r is None for r in read), len(read)))
    images = sorted({r[0] for r in read})
    digests = sorted({r[1] for r in read if r[1]})
    if len(images) > 1:
        stop('the machines run different images: ' + ', '.join(images))
    if len(digests) > 1:
        stop('the machines run different builds of ' + images[0] + ': ' + ', '.join(digests))
    print(images[0] if images else '')
except SystemExit:
    raise
except Exception:
    stop('the output is not JSON')
" 2>/dev/null)" || image_rc=$?
  if [ "$image_rc" -ne 0 ]; then
    die "Could not tell which image existing app $APP_NAME runs from 'fly machine list --app $APP_NAME --json' (${IMAGE:-the output could not be read}). Nothing was changed. Rerun with BIFROST_IMAGE=<image> to skip this lookup."
  fi
fi
if [ -z "$IMAGE" ]; then
  PIN_TAG="$(cat "$SCRIPT_DIR/../image-tag" 2>/dev/null || true)"
  if ! [[ "$PIN_TAG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    echo "Warning: deploy/image-tag is missing or does not hold one vX.Y.Z tag; using latest." >&2
    PIN_TAG="latest"
  fi
  IMAGE="maximhq/bifrost:$PIN_TAG"
fi

log "Deployment settings"
cat <<SETTINGS
App:              $APP_NAME
Postgres app:     $PG_APP
Region:           $REGION
Organization:     $ORG
Image:            $IMAGE
SETTINGS

SECRETS_RC=0
EXISTING_SECRETS="$($FLY secrets list --app "$APP_NAME" 2>/dev/null)" || SECRETS_RC=$?

# Guard early: a secrets lookup failure on a known app means credentials are broken or the
# API is unreachable. If we proceed, a failing postgres attach can mask this root cause.
if app_exists "$APP_NAME" && [ "$SECRETS_RC" -ne 0 ]; then
  die "Could not list secrets for existing app $APP_NAME (fly secrets list exited $SECRETS_RC). Verify your Fly.io credentials and rerun."
fi

has_secret() {
  # Match NAME at start of line or after any whitespace/status prefix, followed
  # by a space, tab, or end-of-line. grep -E handles leading padding that newer
  # flyctl versions add to column values, as well as "* NAME ..." (staged) and
  # "! NAME ..." (partially deployed) rows.
  printf '%s\n' "$EXISTING_SECRETS" | grep -E "(^|[[:space:]])$1([[:space:]]|$)" >/dev/null
}

log "Creating the app"
if app_exists "$APP_NAME"; then
  echo "App $APP_NAME already exists; reusing it."
else
  $FLY apps create "$APP_NAME" --org "$ORG"
fi

log "Creating Fly Postgres ($PG_APP)"
if app_exists "$PG_APP"; then
  # Verify at least one machine is running. fly postgres create can create the
  # app record but fail on volume allocation, leaving zero machines. Attaching
  # to that app fails with a confusing "no active machines" error; die early
  # with recovery instructions instead.
  machine_list_out=""
  machine_list_rc=0
  machine_list_out="$($FLY machine list --app "$PG_APP" --json 2>&1)" || machine_list_rc=$?
  if [ "$machine_list_rc" -ne 0 ]; then
    die "Could not list machines for $PG_APP (flyctl exited $machine_list_rc: $machine_list_out). Check your Fly.io credentials and rerun."
  fi
  if ! printf '%s' "$machine_list_out" | python3 -c "
import json, sys
try:
    machines = json.load(sys.stdin)
    sys.exit(0 if any(m.get('state') == 'started' for m in machines) else 1)
except Exception:
    sys.exit(1)
" 2>/dev/null; then
    die "Postgres app $PG_APP exists but has no running machines. It may be in a failed creation state.
Destroy it and rerun:
  fly apps destroy $PG_APP --yes"
  fi
  echo "Postgres app $PG_APP already exists; reusing it."
else
  $FLY postgres create \
    --name "$PG_APP" \
    --org "$ORG" \
    --region "$REGION" \
    --vm-size "$PG_VM_SIZE" \
    --volume-size "$PG_VOLUME_GB" \
    --initial-cluster-size 1
fi

log "Attaching Postgres (sets DATABASE_URL on $APP_NAME)"
if has_secret DATABASE_URL; then
  echo "DATABASE_URL already set; skipping attach."
else
  attach_err=""
  if ! attach_err="$($FLY postgres attach "$PG_APP" --app "$APP_NAME" --yes 2>&1)"; then
    if printf '%s' "$attach_err" | grep -qi 'already exist'; then
      die "Postgres attach failed: the database user already exists but DATABASE_URL was not saved to secrets.
Set DATABASE_URL manually with the connection string from the Fly Postgres dashboard, then rerun:
  fly secrets set DATABASE_URL='postgres://bifrost:<password>@$PG_APP.internal:5432/bifrost' --app $APP_NAME"
    fi
    die "Postgres attach failed: $attach_err"
  fi
fi

log "Setting configuration and generated secrets"
if has_secret BIFROST_ENCRYPTION_KEY; then
  echo "BIFROST_ENCRYPTION_KEY already set; keeping it (changing it would orphan encrypted data)."
  # Fly secrets are write-only, so a rerun cannot show the earlier token (for
  # example after a failed first deploy). Stage a fresh one so the operator
  # always has a usable token. The token stays active until dashboard auth is
  # enabled in Settings, not just until the first admin account is created.
  SETUP_TOKEN="$(random_secret)"
  printf 'BIFROST_SETUP_TOKEN=%s\n' "$SETUP_TOKEN" \
    | $FLY secrets import --app "$APP_NAME" --stage
  $FLY secrets set --app "$APP_NAME" --stage \
    "BIFROST_CONFIG_JSON=$(cat "$BIFROST_CONFIG_FILE")"
else
  SETUP_TOKEN="$(random_secret)"
  ENCRYPTION_KEY="$(random_secret)"
  printf 'BIFROST_ENCRYPTION_KEY=%s\nBIFROST_SETUP_TOKEN=%s\n' "$ENCRYPTION_KEY" "$SETUP_TOKEN" \
    | $FLY secrets import --app "$APP_NAME" --stage
  $FLY secrets set --app "$APP_NAME" --stage \
    "BIFROST_CONFIG_JSON=$(cat "$BIFROST_CONFIG_FILE")"
fi

log "Deploying $IMAGE"
$FLY deploy --config "$CONFIG_FILE" --app "$APP_NAME" --image "$IMAGE" --primary-region "$REGION" --ha=false

log "Bifrost is deployed"
cat <<NEXT
Dashboard:    https://$APP_NAME.fly.dev
Health:       https://$APP_NAME.fly.dev/health
NEXT
echo "Setup token:  $SETUP_TOKEN (regenerated on every run; active until dashboard auth is enabled in Settings)"
cat <<NEXT

Next steps:
  1. Open the dashboard and create the first admin account with the setup token.
  2. Add a provider key, then create a virtual key for your clients.
  3. Pin the image: rerun with BIFROST_IMAGE=maximhq/bifrost:vX.Y.Z.

Tear down with: fly apps destroy $APP_NAME && fly apps destroy $PG_APP
NEXT
