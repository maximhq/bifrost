#!/usr/bin/env bash
set -euo pipefail

# Exercise deploy/fly/deploy.sh offline with a stubbed fly CLI that keeps
# state between invocations: first deployment, a rerun that reuses the apps
# and keeps the encryption key, and a failed deploy followed by a rerun that
# still hands the operator a usable setup token.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
mkdir -p "$WORK/bin" "$WORK/state" "$WORK/repo/deploy/fly" "$WORK/repo/deploy"
cp "$SCRIPT_DIR/deploy.sh" "$SCRIPT_DIR/fly.toml" "$WORK/repo/deploy/fly/"
cp "$SCRIPT_DIR/../config.postgres.json" "$WORK/repo/deploy/config.postgres.json"

cat > "$WORK/bin/fly" <<'STUB'
#!/usr/bin/env bash
# Minimal flyctl: records every call and keeps apps and secret names in $STATE.
set -euo pipefail
echo "fly $*" >> "$STATE/calls"
case "$1 ${2:-}" in
  "auth whoami") echo dev@example.com ;;
  "apps list")
    echo "["; [ -f "$STATE/apps" ] && while read -r a; do echo "  {\"Name\": \"$a\"},"; done < "$STATE/apps"; echo "  {\"Name\": \"-\"}]" ;;
  "apps create") echo "$3" >> "$STATE/apps" ;;
  "postgres create")
    shift 2; while [ $# -gt 0 ]; do case "$1" in --name) echo "$2" >> "$STATE/apps"; shift 2 ;; *) shift ;; esac; done ;;
  "postgres attach")
    app=""; shift 2; while [ $# -gt 0 ]; do case "$1" in --app) app="$2"; shift 2 ;; *) shift ;; esac; done
    if [ "${TEST_POSTGRES_ATTACH_FAIL:-0}" = 1 ]; then echo "Error: user bifrost already exists in postgres" >&2; exit 1; fi
    echo "DATABASE_URL" >> "$STATE/secrets.$app" ;;
  "secrets list")
    app=""; shift 2; while [ $# -gt 0 ]; do case "$1" in --app) app="$2"; shift 2 ;; *) shift ;; esac; done
    if [ "${TEST_SECRETS_FAIL:-0}" = "1" ]; then echo "Error: could not connect to Fly.io API" >&2; exit 1; fi
    echo "NAME DIGEST CREATED"
    # Lines starting with "* " or "! " are staged/partial; output them with their prefix preserved.
    [ -f "$STATE/secrets.$app" ] && awk '{
      if (NF >= 2 && ($1 == "*" || $1 == "!")) printf "%s %s abcd 1m ago\n", $1, $2;
      else printf "%s abcd 1m ago\n", $1;
    }' "$STATE/secrets.$app" || true ;;
  "secrets set")
    app=""; shift 2; while [ $# -gt 0 ]; do case "$1" in --app) app="$2"; shift 2 ;; --stage) shift ;; *) echo "${1%%=*}" >> "$STATE/secrets.$app"; echo "$1" >> "$STATE/values.$app"; shift ;; esac; done ;;
  "secrets import")
    app=""; shift 2; while [ $# -gt 0 ]; do case "$1" in --app) app="$2"; shift 2 ;; --stage) shift ;; *) shift ;; esac; done
    while IFS='=' read -r k v; do
      [ -n "$k" ] || continue
      echo "$k" >> "$STATE/secrets.$app"
      printf '%s=%s\n' "$k" "$v" >> "$STATE/values.$app"
    done ;;
  "machine list")
    app=""; shift 2; while [ $# -gt 0 ]; do case "$1" in --app) app="$2"; shift 2 ;; --json) shift ;; *) shift ;; esac; done
    if [ "${TEST_MACHINE_LIST_FAIL:-0}" = 1 ] && [ "$app" = "${FLY_APP_NAME:-acme-bifrost}-db" ]; then
      echo "Error: failed to connect to Fly.io API" >&2; exit 1
    fi
    if [ "${TEST_PG_NO_MACHINES:-0}" = 1 ] && [ "$app" = "${FLY_APP_NAME:-acme-bifrost}-db" ]; then
      echo "[]"
    elif [ "$app" = "${FLY_APP_NAME:-acme-bifrost}" ] && [ "${TEST_APP_MACHINE_LIST_FAIL:-0}" = 1 ]; then
      echo "Error: failed to connect to Fly.io API" >&2; exit 1
    elif [ "$app" = "${FLY_APP_NAME:-acme-bifrost}" ] && [ -f "$STATE/machines.$app" ]; then
      [ "${TEST_APP_MACHINE_LIST_NOISE:-0}" = 1 ] && echo "A new release of flyctl is available: v0.4.1 -> v0.4.2" >&2
      cat "$STATE/machines.$app"
    elif [ "$app" = "${FLY_APP_NAME:-acme-bifrost}" ]; then
      [ "${TEST_APP_MACHINE_LIST_NOISE:-0}" = 1 ] && echo "A new release of flyctl is available: v0.4.1 -> v0.4.2" >&2
      echo "[]"
    else
      echo '[{"id":"abc123","state":"started","region":"iad"}]'
    fi ;;
  "deploy "*|"deploy")
    if [ "${TEST_DEPLOY_FAIL:-0}" = 1 ]; then echo "Error: deploy failed" >&2; exit 1; fi
    # A deploy that succeeds leaves one machine running the image.
    app=""; image=""; shift; while [ $# -gt 0 ]; do case "$1" in --app) app="$2"; shift 2 ;; --image) image="$2"; shift 2 ;; *) shift ;; esac; done
    printf '[{"id":"m1","state":"started","region":"iad","config":{"image":"%s"}}]\n' "$image" > "$STATE/machines.$app" ;;
  *) echo "unexpected: fly $*" >&2; exit 1 ;;
esac
STUB
chmod +x "$WORK/bin/fly"

FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }

run() {
  : > "$WORK/state/calls"
  PATH="$WORK/bin:$PATH" STATE="$WORK/state" FLY_APP_NAME=acme-bifrost FLY_ORG=acme \
    bash "$WORK/repo/deploy/fly/deploy.sh" > "$WORK/log" 2>&1
}
calls() { awk -v p="$1" 'index($0,p)==1' "$WORK/state/calls" | wc -l | tr -d ' '; }
staged_value() { awk -F= -v k="$1" '$1==k {sub(/^[^=]*=/,""); v=$0} END {print v}' "$WORK/state/values.acme-bifrost"; }
printed_token() { awk '/^Setup token:/ {print $3}' "$WORK/log"; }

# 1. First run: apps and Postgres created, attached, three secrets staged, deploy runs, token printed.
if run; then
  [[ "$(calls 'fly apps create acme-bifrost')" == 1 ]] || fail "first run: app not created"
  [[ "$(calls 'fly postgres create')" == 1 ]] || fail "first run: postgres not created"
  [[ "$(calls 'fly postgres attach acme-bifrost-db')" == 1 ]] || fail "first run: postgres not attached"
  [[ "$(calls 'fly deploy')" == 1 ]] || fail "first run: deploy not called"
  [[ -n "$(staged_value BIFROST_ENCRYPTION_KEY)" ]] || fail "first run: encryption key not staged"
  [[ "$(printed_token)" == "$(staged_value BIFROST_SETUP_TOKEN)" ]] || fail "first run: printed token '$(printed_token)' differs from staged '$(staged_value BIFROST_SETUP_TOKEN)'"
else
  cat "$WORK/log" >&2; fail "first run: script exited non-zero"
fi
FIRST_KEY="$(staged_value BIFROST_ENCRYPTION_KEY)"
FIRST_TOKEN="$(staged_value BIFROST_SETUP_TOKEN)"

# 2. Rerun: apps reused, encryption key kept, a fresh setup token staged and printed.
if run; then
  [[ "$(calls 'fly apps create')" == 0 ]] || fail "rerun: app created again"
  [[ "$(calls 'fly postgres attach')" == 0 ]] || fail "rerun: postgres attached again"
  [[ "$(staged_value BIFROST_ENCRYPTION_KEY)" == "$FIRST_KEY" ]] || fail "rerun: encryption key changed"
  [[ -n "$(printed_token)" && "$(printed_token)" != "$FIRST_TOKEN" ]] || fail "rerun: expected a fresh setup token to be printed, got '$(printed_token)'"
  [[ "$(printed_token)" == "$(staged_value BIFROST_SETUP_TOKEN)" ]] || fail "rerun: printed token is not the staged one"
else
  cat "$WORK/log" >&2; fail "rerun: script exited non-zero"
fi

# 3. A failed deploy exits non-zero; the following rerun still prints a usable token.
if TEST_DEPLOY_FAIL=1 run; then
  fail "failed deploy: script should exit non-zero"
fi
if run; then
  [[ -n "$(printed_token)" && "$(printed_token)" == "$(staged_value BIFROST_SETUP_TOKEN)" ]] || fail "recovery rerun: no usable setup token printed"
  [[ "$(staged_value BIFROST_ENCRYPTION_KEY)" == "$FIRST_KEY" ]] || fail "recovery rerun: encryption key changed"
else
  cat "$WORK/log" >&2; fail "recovery rerun: script exited non-zero"
fi

# 4. A failed secrets lookup for an existing app is a hard error (not silent empty).
# If fly secrets list exits non-zero for an existing app, the script must die
# instead of treating the error as "no secrets" and regenerating the encryption key.
mkdir -p "$WORK/fail-bin"
cat > "$WORK/fail-bin/fly" <<'FAIL_STUB'
#!/usr/bin/env bash
case "$1 ${2:-}" in
  "secrets list") echo "Error: could not connect to Fly.io API" >&2; exit 1 ;;
  *) exec "$REAL_FLY" "$@" ;;
esac
FAIL_STUB
chmod +x "$WORK/fail-bin/fly"
if REAL_FLY="$WORK/bin/fly" PATH="$WORK/fail-bin:$WORK/bin:$PATH" STATE="$WORK/state" \
   FLY_APP_NAME=acme-bifrost FLY_ORG=acme \
   bash "$WORK/repo/deploy/fly/deploy.sh" > "$WORK/log" 2>&1; then
  fail "failed secrets lookup: script should exit non-zero when secrets list fails for an existing app"
else
  grep -qi "secret\|credential" "$WORK/log" || fail "failed secrets lookup: no error message mentioning secrets in output, got: $(tail -3 "$WORK/log")"
fi

# 5. Staged secrets (fly secrets list outputs "* NAME ...") must be recognised as
#    already-set so the script does not call postgres attach again on a rerun.
#    Scenario: DATABASE_URL was staged during a failed first deploy.
rm -f "$WORK/state/secrets.acme-bifrost" "$WORK/state/values.acme-bifrost"
printf '* DATABASE_URL\n' > "$WORK/state/secrets.acme-bifrost"
: > "$WORK/state/calls"
if run; then
  grep -q '^fly postgres attach' "$WORK/state/calls" \
    && fail "staged secret: postgres attach called again when DATABASE_URL is staged (would fail: secret already exists)" \
    || true
else
  cat "$WORK/log" >&2; fail "staged secret: script exited non-zero"
fi

# 6. The setup token message must tell the operator the token stays active until
#    dashboard auth is enabled, not just until the first admin account is created.
grep -q 'dashboard auth' "$WORK/log" \
  || fail "setup-token-docs: printed message must mention dashboard auth (token is active until auth is enabled in Settings, not just until an admin exists)"

# 7. Sensitive values (BIFROST_ENCRYPTION_KEY, BIFROST_SETUP_TOKEN) must NOT be
#    passed as fly secrets set arguments (visible in ps on Linux); they must reach
#    fly via fly secrets import --stage read from stdin instead.
#    Inspect the recorded calls file: fly secrets set args appear on the command line there.
run || { cat "$WORK/log" >&2; fail "stdin-secrets: fresh run exited non-zero"; }
grep -F 'BIFROST_ENCRYPTION_KEY=' "$WORK/state/calls" \
  && fail "stdin-secrets: BIFROST_ENCRYPTION_KEY must not appear in fly secrets set command-line args" || true
grep -F 'BIFROST_SETUP_TOKEN=' "$WORK/state/calls" \
  && fail "stdin-secrets: BIFROST_SETUP_TOKEN must not appear in fly secrets set command-line args" || true
grep -q '^fly secrets import' "$WORK/state/calls" \
  || fail "stdin-secrets: fly secrets import must be called (sensitive values must go via stdin)"

# 8. Partial postgres attach: user created but DATABASE_URL not saved.
#    flyctl creates the database user before writing DATABASE_URL to secrets.
#    If it fails mid-way, reruns find the user already exists but DATABASE_URL
#    is still missing, so plain retry fails.  The script must detect the
#    "already exists" error and die with actionable recovery guidance.
rm -f "$WORK/state/secrets.acme-bifrost" "$WORK/state/values.acme-bifrost" "$WORK/state/apps"
: > "$WORK/state/calls"
if TEST_POSTGRES_ATTACH_FAIL=1 run; then
  fail "partial-attach: script should have exited non-zero when postgres attach fails mid-way"
else
  grep -qi "already exists\|DATABASE_URL\|manually" "$WORK/log" \
    || fail "partial-attach: log must explain the DATABASE_URL is missing and how to fix it, got: $(cat "$WORK/log")"
fi

# 9. Organization.Name must not match as the app's own Name.
#    fly apps list --json includes Organization.Name; if the user's org name
#    matches FLY_APP_NAME, the shell substring match false-positives and skips
#    app creation. Only top-level Name fields must be compared.
mkdir -p "$WORK/orgname-bin"
cat > "$WORK/orgname-bin/fly" <<'ORG_STUB'
#!/usr/bin/env bash
echo "fly $*" >> "$STATE/calls"
case "$1 ${2:-}" in
  "auth whoami") echo dev@example.com ;;
  "apps list")
    printf '[{"Name":"other-app","Organization":{"Name":"acme-bifrost"}},{"Name":"-"}]\n' ;;
  *) exec "$REAL_FLY" "$@" ;;
esac
ORG_STUB
chmod +x "$WORK/orgname-bin/fly"
rm -f "$WORK/state/apps" "$WORK/state/secrets.acme-bifrost"
: > "$WORK/state/calls"
if REAL_FLY="$WORK/bin/fly" PATH="$WORK/orgname-bin:$WORK/bin:$PATH" STATE="$WORK/state" \
   FLY_APP_NAME=acme-bifrost FLY_ORG=acme \
   bash "$WORK/repo/deploy/fly/deploy.sh" > "$WORK/log" 2>&1; then
  grep -q '^fly apps create acme-bifrost' "$WORK/state/calls" \
    || fail "org-name: app was not created when Organization.Name matches FLY_APP_NAME; got calls: $(cat "$WORK/state/calls")"
else
  cat "$WORK/log" >&2; fail "org-name: script exited non-zero"
fi

# 10. Postgres app with no running machines must die with actionable guidance.
#     fly postgres create can create the app record but fail on volume
#     allocation, leaving the app with no machines. The script must detect
#     this and die with recovery instructions instead of letting
#     fly postgres attach fail with a confusing "no active machines" error.
rm -f "$WORK/state/apps" "$WORK/state/secrets.acme-bifrost"
echo "acme-bifrost-db" > "$WORK/state/apps"
: > "$WORK/state/calls"
if TEST_PG_NO_MACHINES=1 run; then
  fail "pg-no-machines: script should exit non-zero when PG app has no running machines"
else
  grep -qi "machine\|machines\|destroy\|recreat" "$WORK/log" \
    || fail "pg-no-machines: log must explain the PG app has no machines and how to fix it, got: $(cat "$WORK/log")"
  grep -q 'fly apps destroy' "$WORK/log" \
    || fail "pg-no-machines: recovery instructions must use 'fly apps destroy', not 'fly postgres destroy'; got: $(grep -i destroy "$WORK/log" || echo none)"
fi

# 11. deploy.sh must guard with 'command -v python3' before calling python3.
#     Without the guard, a missing python3 makes app_exists always return false,
#     so a rerun creates a new app that already exists (and then fails).
grep -q 'command -v python3' "$WORK/repo/deploy/fly/deploy.sh" \
  || fail "python3-guard: deploy.sh must check 'command -v python3' before using it; a missing python3 silently breaks app_exists and causes spurious app creation"

# 12. fly machine list failure (network/auth) must die with a lookup-failure message
#     instead of the "no running machines / destroy it" guidance (misleading for a live app).
rm -f "$WORK/state/apps" "$WORK/state/secrets.acme-bifrost"
echo "acme-bifrost-db" > "$WORK/state/apps"
: > "$WORK/state/calls"
if TEST_MACHINE_LIST_FAIL=1 run; then
  fail "ml-fail: script should exit non-zero when fly machine list fails"
else
  grep -qi "destroy\|no running machines" "$WORK/log" \
    && fail "ml-fail: must not suggest destroying a database when machine list itself failed; got: $(cat "$WORK/log")" || true
  grep -qiE "machine list|credentials|lookup|could not" "$WORK/log" \
    || fail "ml-fail: must report that machine list failed; got: $(cat "$WORK/log")"
fi

# 13. When secrets list fails for an existing app, the error must fire BEFORE postgres
#     operations so that a concurrent postgres-attach failure cannot mask the real cause.
rm -f "$WORK/state/apps" "$WORK/state/secrets.acme-bifrost" "$WORK/state/values.acme-bifrost"
echo "acme-bifrost" > "$WORK/state/apps"
echo "acme-bifrost-db" >> "$WORK/state/apps"
: > "$WORK/state/calls"
if TEST_SECRETS_FAIL=1 run; then
  fail "secrets-order: script should exit non-zero when secrets list fails"
else
  grep -q '^fly postgres attach' "$WORK/state/calls" \
    && fail "secrets-order: postgres attach must NOT be called before the secrets-list error fires" || true
  grep -qi "secret\|credential" "$WORK/log" \
    || fail "secrets-order: error must mention secrets; got: $(cat "$WORK/log")"
fi

# 11. The Fly.io deployment guide must not say the setup token is "inert afterwards";
#    it stays active until dashboard auth is enabled in Settings.
grep -q 'inert' "$SCRIPT_DIR/../../docs/deployment-guides/fly.mdx" \
  && fail "fly-docs-token: fly.mdx must not say the setup token is 'inert'; update to say it stays active until dashboard auth is enabled" || true

# 12. The Enterprise script invocation example must include FLY_ORG so a team-org deploy
#     doesn't silently fall back to the personal org and fail on a name-collision create.
#     The fix is a single line containing both FLY_APP_NAME and FLY_ORG.
grep 'FLY_APP_NAME' "$SCRIPT_DIR/../../docs/deployment-guides/fly.mdx" | grep -q 'FLY_ORG' \
  || fail "fly-docs-org: the fly.mdx Enterprise example that sets FLY_APP_NAME must also set FLY_ORG=<org>"

# 13. has_secret must recognise padded output: flyctl versions that add leading
#     whitespace to column values ("  BIFROST_ENCRYPTION_KEY ..."). If it does
#     not, a rerun treats the existing key as missing and stages a new one,
#     overwriting the key that encrypts the existing database configuration.
mkdir -p "$WORK/pad-bin"
cat > "$WORK/pad-bin/fly" <<'PAD_STUB'
#!/usr/bin/env bash
set -euo pipefail
echo "fly $*" >> "$STATE/pad-calls"
case "$1 ${2:-}" in
  "auth whoami") echo dev@example.com ;;
  "apps list") echo '[{"Name": "acme-bifrost"},{"Name": "acme-bifrost-db"},{"Name": "-"}]' ;;
  "secrets list")
    echo "  NAME DIGEST CREATED"
    echo "  DATABASE_URL          abcd   1m ago"
    echo "  BIFROST_ENCRYPTION_KEY  abcd   1m ago"
    echo "  BIFROST_SETUP_TOKEN   abcd   1m ago" ;;
  "secrets import")
    app=""; shift 2; while [ $# -gt 0 ]; do case "$1" in --app) app="$2"; shift 2 ;; --stage) shift ;; *) shift ;; esac; done
    cat > "$STATE/pad-import-stdin" ;;
  "secrets set") ;;
  "machine list") echo '[{"state":"started","config":{"image":"maximhq/bifrost:latest"}}]' ;;
  "deploy "*|"deploy") ;;
  *) echo "unexpected: fly $*" >&2; exit 1 ;;
esac
PAD_STUB
chmod +x "$WORK/pad-bin/fly"
: > "$WORK/state/pad-calls"
if PATH="$WORK/pad-bin:$PATH" STATE="$WORK/state" FLY_APP_NAME=acme-bifrost FLY_ORG=acme \
   bash "$WORK/repo/deploy/fly/deploy.sh" > "$WORK/log" 2>&1; then
  grep -c '^fly secrets import' "$WORK/state/pad-calls" | grep -qxF '1' \
    || fail "padded-secrets: expected exactly one 'secrets import' call (token only); encryption key must not be regenerated when it already exists in padded output"
  # Verify what was imported: when the key already exists the import must not
  # carry BIFROST_ENCRYPTION_KEY (that would silently replace the live key and
  # make existing encrypted credentials unreadable).
  grep -qF 'BIFROST_ENCRYPTION_KEY=' "$WORK/state/pad-import-stdin" \
    && fail "padded-secrets: existing BIFROST_ENCRYPTION_KEY must not be re-imported; has_secret must recognise padded output" || true
else
  cat "$WORK/log" >&2; fail "padded-secrets: script must not fail when all secrets already exist in padded output"
fi

# --- Image for a first deploy ---------------------------------------------
# Order: an explicit BIFROST_IMAGE, which skips the machine lookup. Otherwise
# an existing app's machine list decides. No machine ([] or null): a first
# deploy, like a new app, which runs the default public image at the stable
# tag shipped in deploy/image-tag (maximhq/bifrost:latest with a warning naming
# deploy/image-tag when the pin file is missing or unreadable). Machines that
# name an image: that image, without its digest. Anything else (the list
# fails, is not a JSON array of machines, or names no image in a known key):
# the run stops before any secret, Postgres or deploy step, names the app and
# says BIFROST_IMAGE skips the lookup.
PIN_FILE="$WORK/repo/deploy/image-tag"
# fly_pin_run <state-dir> [VAR=value ...]: a run against its own stub state.
fly_pin_run() {
  local st="$1"; shift
  mkdir -p "$st"; : > "$st/calls"
  env -u BIFROST_IMAGE PATH="$WORK/bin:$PATH" STATE="$st" FLY_APP_NAME=acme-bifrost FLY_ORG=acme "$@" \
    bash "$WORK/repo/deploy/fly/deploy.sh" > "$WORK/log" 2>&1
}
deployed_image() { sed -n 's/^fly deploy .*--image \([^ ]*\).*/\1/p' "$1/calls" | tail -n 1; }
# existing_app <state-dir> <image> [ref|config]: an app, its database and
# their secrets already exist, and the app's machine runs <image> (no machine
# when <image> is empty). flyctl reports the image twice: image_ref split into
# parts with the digest, and config.image with the digest appended; "config"
# leaves image_ref out.
existing_app() {
  rm -rf "${1:?}"; mkdir -p "$1"
  printf 'acme-bifrost\nacme-bifrost-db\n' > "$1/apps"
  printf 'DATABASE_URL\nBIFROST_ENCRYPTION_KEY\nBIFROST_SETUP_TOKEN\nBIFROST_CONFIG_JSON\n' > "$1/secrets.acme-bifrost"
  if [ -z "$2" ]; then echo "[]" > "$1/machines.acme-bifrost"; return; fi
  local reg="${2%%/*}" rest="${2#*/}" digest="sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
  local repo="${rest%:*}" tag="${rest##*:}" ref=""
  [ "${3:-ref}" = ref ] && ref=",\"image_ref\":{\"registry\":\"$reg\",\"repository\":\"$repo\",\"tag\":\"$tag\",\"digest\":\"$digest\"}"
  printf '[{"id":"m1","state":"started","region":"iad","config":{"image":"%s@%s"}%s}]\n' "$2" "$digest" "$ref" > "$1/machines.acme-bifrost"
}
printf 'v9.9.9\n' > "$PIN_FILE"

# FLY-PIN-1: a first deploy runs the shipped pin.
rm -rf "${WORK:?}/pin1"
if fly_pin_run "$WORK/pin1"; then
  [[ "$(deployed_image "$WORK/pin1")" == maximhq/bifrost:v9.9.9 ]] || fail "FLY-PIN-1: first deploy must run maximhq/bifrost:v9.9.9, ran '$(deployed_image "$WORK/pin1")'"
  grep -q 'Image: *maximhq/bifrost:v9.9.9' "$WORK/log" || fail "FLY-PIN-1: the settings block must show maximhq/bifrost:v9.9.9"
else
  cat "$WORK/log" >&2; fail "FLY-PIN-1: script exited non-zero"
fi

# FLY-PIN-2: an explicit BIFROST_IMAGE wins, on a first deploy and on an
# existing app.
rm -rf "${WORK:?}/pin2"
if fly_pin_run "$WORK/pin2" BIFROST_IMAGE=registry.fly.io/acme-bifrost:ent-1; then
  [[ "$(deployed_image "$WORK/pin2")" == registry.fly.io/acme-bifrost:ent-1 ]] || fail "FLY-PIN-2: first deploy ran '$(deployed_image "$WORK/pin2")'"
else
  cat "$WORK/log" >&2; fail "FLY-PIN-2: first deploy exited non-zero"
fi
existing_app "$WORK/pin2b" registry-1.docker.io/maximhq/bifrost:v2.7.0
if fly_pin_run "$WORK/pin2b" BIFROST_IMAGE=maximhq/bifrost:v3.0.0; then
  [[ "$(deployed_image "$WORK/pin2b")" == maximhq/bifrost:v3.0.0 ]] || fail "FLY-PIN-2: existing app ran '$(deployed_image "$WORK/pin2b")', expected the explicit image"
else
  cat "$WORK/log" >&2; fail "FLY-PIN-2: existing app exited non-zero"
fi

# rerun_image <id> <expected-image> <state-dir> [VAR=value ...]: a run on an
# app that already exists deploys <expected-image>.
rerun_image() {
  local id="$1" want="$2" st="$3"; shift 3
  if fly_pin_run "$st" "$@"; then
    [[ "$(deployed_image "$st")" == "$want" ]] \
      || fail "$id: expected $want, ran '$(deployed_image "$st")'"
  else
    cat "$WORK/log" >&2; fail "$id: script exited non-zero"
  fi
  return 0
}

# FLY-PIN-3: an existing app keeps the image its machine runs, without the
# digest. The public image on Docker Hub is passed by its short name.
existing_app "$WORK/pin3" registry-1.docker.io/maximhq/bifrost:v2.7.0
rerun_image FLY-PIN-3 maximhq/bifrost:v2.7.0 "$WORK/pin3"
grep -q 'Image: *maximhq/bifrost:v2.7.0$' "$WORK/log" || fail "FLY-PIN-3: the settings block must show the kept image"

# FLY-PIN-3b: the same when flyctl reports only config.image.
existing_app "$WORK/pin3b" registry-1.docker.io/maximhq/bifrost:v2.7.0 config
rerun_image FLY-PIN-3b maximhq/bifrost:v2.7.0 "$WORK/pin3b"

# FLY-PIN-3c: and when it reports only image_ref.
existing_app "$WORK/pin3c" registry-1.docker.io/maximhq/bifrost:v2.7.0
python3 -c "
import json, sys
m = json.load(open(sys.argv[1])); del m[0]['config']; json.dump(m, open(sys.argv[1], 'w'))
" "$WORK/pin3c/machines.acme-bifrost"
rerun_image FLY-PIN-3c maximhq/bifrost:v2.7.0 "$WORK/pin3c"

# FLY-PIN-3d: image_ref wins over config.image when both are there.
existing_app "$WORK/pin3d" registry-1.docker.io/maximhq/bifrost:v2.7.0
python3 -c "
import json, sys
m = json.load(open(sys.argv[1])); m[0]['config']['image'] = 'maximhq/bifrost:v1.0.0'; json.dump(m, open(sys.argv[1], 'w'))
" "$WORK/pin3d/machines.acme-bifrost"
rerun_image FLY-PIN-3d maximhq/bifrost:v2.7.0 "$WORK/pin3d"

# FLY-PIN-3e: an image deployed by digest alone is kept by that digest.
existing_app "$WORK/pin3e" ""
echo '[{"id":"m1","state":"started","config":{"image":"registry.fly.io/acme-bifrost@sha256:aaaa"}}]' > "$WORK/pin3e/machines.acme-bifrost"
rerun_image FLY-PIN-3e registry.fly.io/acme-bifrost@sha256:aaaa "$WORK/pin3e"

# FLY-PIN-3f: several machines on one image keep it when the digests they
# report agree: the same digest on each, or a digest on some and none on the
# others.
existing_app "$WORK/pin3f" ""
echo '[{"id":"m1","state":"started","config":{"image":"registry.fly.io/acme-bifrost:ent-7@sha256:aaaa"}},{"id":"m2","state":"stopped","config":{"image":"registry.fly.io/acme-bifrost:ent-7@sha256:aaaa"}},{"id":"m3","state":"created","config":{"image":"registry.fly.io/acme-bifrost:ent-7"}}]' > "$WORK/pin3f/machines.acme-bifrost"
rerun_image FLY-PIN-3f registry.fly.io/acme-bifrost:ent-7 "$WORK/pin3f"
existing_app "$WORK/pin3f2" ""
echo '[{"id":"m1","image_ref":{"registry":"registry.fly.io","repository":"acme-bifrost","tag":"ent-7","digest":"sha256:aaaa"}},{"id":"m2","image_ref":{"registry":"registry.fly.io","repository":"acme-bifrost","tag":"ent-7","digest":"sha256:aaaa"}}]' > "$WORK/pin3f2/machines.acme-bifrost"
rerun_image "FLY-PIN-3f (image_ref)" registry.fly.io/acme-bifrost:ent-7 "$WORK/pin3f2"

# FLY-PIN-3g: the public Bifrost image on Docker Hub is passed as
# maximhq/bifrost:<tag> under every spelling of the Docker Hub host, in
# image_ref and in config.image. The same repository on another registry keeps
# its full reference.
for host in registry-1.docker.io docker.io index.docker.io; do
  existing_app "$WORK/pin3g" "$host/maximhq/bifrost:v2.7.0"
  rerun_image "FLY-PIN-3g ($host, image_ref)" maximhq/bifrost:v2.7.0 "$WORK/pin3g"
  existing_app "$WORK/pin3g" "$host/maximhq/bifrost:v2.7.0" config
  rerun_image "FLY-PIN-3g ($host, config.image)" maximhq/bifrost:v2.7.0 "$WORK/pin3g"
done
existing_app "$WORK/pin3g" ""
echo '[{"id":"m1","config":{"image":"maximhq/bifrost:v2.7.0@sha256:aaaa"}},{"id":"m2","image_ref":{"registry":"","repository":"maximhq/bifrost","tag":"v2.7.0","digest":"sha256:aaaa"}}]' > "$WORK/pin3g/machines.acme-bifrost"
rerun_image "FLY-PIN-3g (no host)" maximhq/bifrost:v2.7.0 "$WORK/pin3g"
for form in ref config; do
  existing_app "$WORK/pin3g" ghcr.io/maximhq/bifrost:v2.7.0 "$form"
  rerun_image "FLY-PIN-3g (other registry, $form)" ghcr.io/maximhq/bifrost:v2.7.0 "$WORK/pin3g"
  existing_app "$WORK/pin3g" registry-1.docker.io/acme/bifrost:v2.7.0 "$form"
  rerun_image "FLY-PIN-3g (other repository, $form)" registry-1.docker.io/acme/bifrost:v2.7.0 "$WORK/pin3g"
done

# FLY-PIN-4: an existing app running latest keeps latest, and an app on a
# private image keeps that image.
existing_app "$WORK/pin4" registry-1.docker.io/maximhq/bifrost:latest
rerun_image FLY-PIN-4 maximhq/bifrost:latest "$WORK/pin4"
existing_app "$WORK/pin4b" registry.fly.io/acme-bifrost:ent-7
rerun_image "FLY-PIN-4 (private image)" registry.fly.io/acme-bifrost:ent-7 "$WORK/pin4b"

# FLY-PIN-5: an existing app with no machine has never run an image, so the
# run is a first deploy and takes the shipped pin. flyctl prints an empty list
# as [] or as null.
existing_app "$WORK/pin5" ""
rerun_image FLY-PIN-5 maximhq/bifrost:v9.9.9 "$WORK/pin5"
grep -q 'Image: *maximhq/bifrost:v9.9.9' "$WORK/log" || fail "FLY-PIN-5: the settings block must show maximhq/bifrost:v9.9.9"
existing_app "$WORK/pin5n" ""
echo 'null' > "$WORK/pin5n/machines.acme-bifrost"
rerun_image "FLY-PIN-5 (null)" maximhq/bifrost:v9.9.9 "$WORK/pin5n"

# FLY-PIN-5c: a first attempt that stops after the app is created and before
# fly deploy leaves an app without machines; the retry takes the shipped pin,
# and the run after that successful deploy keeps the image it deployed, even
# when the shipped pin has moved since.
rm -rf "${WORK:?}/pin5c"
if fly_pin_run "$WORK/pin5c" TEST_POSTGRES_ATTACH_FAIL=1; then
  fail "FLY-PIN-5c: the first attempt must fail at postgres attach"
fi
grep -q '^acme-bifrost$' "$WORK/pin5c/apps" || fail "FLY-PIN-5c: the failed first attempt did not leave the app behind"
grep -q '^fly deploy' "$WORK/pin5c/calls" && fail "FLY-PIN-5c: the failed first attempt must not reach fly deploy"
rerun_image "FLY-PIN-5c (retry)" maximhq/bifrost:v9.9.9 "$WORK/pin5c"
printf 'v9.9.10\n' > "$PIN_FILE"
rerun_image "FLY-PIN-5c (after a deploy)" maximhq/bifrost:v9.9.9 "$WORK/pin5c"
printf 'v9.9.9\n' > "$PIN_FILE"

# stops_unchanged <id> <state-dir> [VAR=value ...]: the run exits non-zero
# before it changes anything: no app, secret, Postgres or deploy call, and no
# secret staged. The message names the app and BIFROST_IMAGE.
stops_unchanged() {
  local id="$1" st="$2"; shift 2
  cp "$st/secrets.acme-bifrost" "$WORK/secrets.before"
  if fly_pin_run "$st" "$@"; then
    fail "$id: the script must exit non-zero, deployed '$(deployed_image "$st")'"
  fi
  grep -E '^fly (deploy|secrets (set|import)|postgres|apps create)' "$st/calls" \
    && fail "$id: the run changed something before it stopped"
  cmp -s "$st/secrets.acme-bifrost" "$WORK/secrets.before" || fail "$id: the app's secrets changed"
  [ ! -e "$st/values.acme-bifrost" ] || fail "$id: secret values were staged"
  grep -q 'existing app acme-bifrost' "$WORK/log" || fail "$id: the message does not name the app; got: $(tail -2 "$WORK/log")"
  grep -q 'BIFROST_IMAGE=<image>' "$WORK/log" || fail "$id: the message does not say BIFROST_IMAGE=<image> skips the lookup; got: $(tail -2 "$WORK/log")"
  return 0
}

# FLY-PIN-6: an existing app whose machines cannot be listed stops unchanged.
existing_app "$WORK/pin6" registry-1.docker.io/maximhq/bifrost:v2.7.0
stops_unchanged FLY-PIN-6 "$WORK/pin6" TEST_APP_MACHINE_LIST_FAIL=1
grep -qi 'could not list machines for existing app acme-bifrost' "$WORK/log" || fail "FLY-PIN-6: no message naming the machine list; got: $(tail -3 "$WORK/log")"

# FLY-PIN-12: a notice flyctl writes on stderr next to the machine JSON is not
# read as part of the list: an app running an image keeps it, an app without
# machines takes the shipped pin.
existing_app "$WORK/pin12" registry-1.docker.io/maximhq/bifrost:v2.7.0
rerun_image FLY-PIN-12 maximhq/bifrost:v2.7.0 "$WORK/pin12" TEST_APP_MACHINE_LIST_NOISE=1
existing_app "$WORK/pin12b" ""
rerun_image "FLY-PIN-12 (no machine)" maximhq/bifrost:v9.9.9 "$WORK/pin12b" TEST_APP_MACHINE_LIST_NOISE=1

# FLY-PIN-13: machine output the script cannot read, or cannot settle on one
# image (a machine among others that names none, machines on one tag that
# report different digests), stops the run unchanged,
# whatever the app runs: an app that was never deployed is not given latest or
# the pin on a guess, and an app on a private image is never moved to the
# public image. Each shape is tried on both.
# unknown_output <state-dir> <shape>: replaces the app's machine list.
unknown_output() {
  local f="$1/machines.acme-bifrost"
  case "$2" in
    object) printf '{"machines":[]}\n' > "$f" ;;
    text) echo 'No machines are available on this app' > "$f" ;;
    empty) : > "$f" ;;
    truncated) printf '[{"id":"m1","config":{"image":"registry.fly.io/acme-bifrost:ent-7"}\n' > "$f" ;;
    scalars) echo '["m1","m2"]' > "$f" ;;
    no-image) echo '[{"id":"m1","state":"created","region":"iad"},{"id":"m2","state":"stopped","config":{}}]' > "$f" ;;
    other-key) echo '[{"id":"m1","state":"started","image":"registry.fly.io/acme-bifrost:ent-7"}]' > "$f" ;;
    mixed-first) echo '[{"id":"m1","state":"started"},{"id":"m2","state":"started","config":{"image":"registry.fly.io/acme-bifrost:ent-7@sha256:aaaa"}}]' > "$f" ;;
    mixed-last) echo '[{"id":"m1","state":"started","image_ref":{"registry":"registry.fly.io","repository":"acme-bifrost","tag":"ent-7","digest":"sha256:aaaa"}},{"id":"m2","state":"started","image_ref":{}}]' > "$f" ;;
    digests) echo '[{"id":"m1","config":{"image":"registry.fly.io/acme-bifrost:ent-7@sha256:aaaa"}},{"id":"m2","config":{"image":"registry.fly.io/acme-bifrost:ent-7@sha256:bbbb"}}]' > "$f" ;;
    digests-ref) echo '[{"id":"m1","image_ref":{"registry":"registry.fly.io","repository":"acme-bifrost","tag":"ent-7","digest":"sha256:bbbb"}},{"id":"m2","image_ref":{"registry":"registry.fly.io","repository":"acme-bifrost","tag":"ent-7","digest":"sha256:aaaa"}}]' > "$f" ;;
    two-images) echo '[{"id":"m1","config":{"image":"maximhq/bifrost:v2.7.0"}},{"id":"m2","config":{"image":"maximhq/bifrost:v2.8.0"}}]' > "$f" ;;
  esac
}
for shape in object text empty truncated scalars no-image other-key two-images mixed-first mixed-last digests digests-ref; do
  existing_app "$WORK/pin13" ""
  unknown_output "$WORK/pin13" "$shape"
  stops_unchanged "FLY-PIN-13 (never deployed, $shape)" "$WORK/pin13"
  existing_app "$WORK/pin13p" registry.fly.io/acme-bifrost:ent-7
  unknown_output "$WORK/pin13p" "$shape"
  stops_unchanged "FLY-PIN-13 (private image, $shape)" "$WORK/pin13p"
  grep -q 'maximhq/bifrost:latest' "$WORK/pin13p/calls" && fail "FLY-PIN-13 (private image, $shape): the public latest image was deployed"
  # An explicit BIFROST_IMAGE skips the lookup, so the same output is never read.
  if fly_pin_run "$WORK/pin13p" BIFROST_IMAGE=registry.fly.io/acme-bifrost:ent-8; then
    [[ "$(deployed_image "$WORK/pin13p")" == registry.fly.io/acme-bifrost:ent-8 ]] || fail "FLY-PIN-13 ($shape, BIFROST_IMAGE): ran '$(deployed_image "$WORK/pin13p")'"
    grep -q 'machine list --app acme-bifrost ' "$WORK/pin13p/calls" && fail "FLY-PIN-13 ($shape, BIFROST_IMAGE): the app's machines were read"
  else
    cat "$WORK/log" >&2; fail "FLY-PIN-13 ($shape, BIFROST_IMAGE): script exited non-zero"
  fi
done

# FLY-PIN-7: without a usable pin file a first deploy runs latest and warns.
for bad in missing latest v2.6.0-rc1; do
  if [ "$bad" = missing ]; then rm -f "$PIN_FILE"; else printf '%s\n' "$bad" > "$PIN_FILE"; fi
  rm -rf "${WORK:?}/pin7"
  if fly_pin_run "$WORK/pin7"; then
    [[ "$(deployed_image "$WORK/pin7")" == maximhq/bifrost:latest ]] || fail "FLY-PIN-7 ($bad): ran '$(deployed_image "$WORK/pin7")', expected maximhq/bifrost:latest"
    grep -qi 'warning.*deploy/image-tag' "$WORK/log" || fail "FLY-PIN-7 ($bad): no warning naming deploy/image-tag"
  else
    cat "$WORK/log" >&2; fail "FLY-PIN-7 ($bad): script exited non-zero"
  fi
done
# FLY-PIN-10: an explicit BIFROST_IMAGE on an existing app is used as given
# without reading the app's machines, so it works when they cannot be listed.
existing_app "$WORK/pin10" registry-1.docker.io/maximhq/bifrost:v2.7.0
if fly_pin_run "$WORK/pin10" BIFROST_IMAGE=maximhq/bifrost:v3.0.0 TEST_APP_MACHINE_LIST_FAIL=1; then
  [[ "$(deployed_image "$WORK/pin10")" == maximhq/bifrost:v3.0.0 ]] || fail "FLY-PIN-10: ran '$(deployed_image "$WORK/pin10")'"
  grep -q 'machine list --app acme-bifrost ' "$WORK/pin10/calls" && fail "FLY-PIN-10: the app's machines must not be read when BIFROST_IMAGE is set"
else
  cat "$WORK/log" >&2; fail "FLY-PIN-10: script exited non-zero"
fi

# FLY-PIN-11: an explicit custom reference without a tag is passed verbatim.
rm -rf "${WORK:?}/pin11"
if fly_pin_run "$WORK/pin11" BIFROST_IMAGE=registry.fly.io/acme-bifrost; then
  [[ "$(deployed_image "$WORK/pin11")" == registry.fly.io/acme-bifrost ]] || fail "FLY-PIN-11: ran '$(deployed_image "$WORK/pin11")'"
  grep -qi 'warning.*deploy/image-tag' "$WORK/log" && fail "FLY-PIN-11: an explicit image must not warn about the pin file"
else
  cat "$WORK/log" >&2; fail "FLY-PIN-11: script exited non-zero"
fi

rm -f "$PIN_FILE"
# The stub machine lists above are valid JSON, so a failure is the script's.
cat "$WORK/pin3/machines.acme-bifrost" "$WORK/pin3b/machines.acme-bifrost" | python3 -c "import sys,json;[json.loads(l) for l in sys.stdin]" || fail "FLY-PIN: stub machine JSON does not parse"

if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: deploy/fly/deploy.sh"
