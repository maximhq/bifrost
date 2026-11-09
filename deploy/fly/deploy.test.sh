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
    else
      echo '[{"id":"abc123","state":"started","region":"iad"}]'
    fi ;;
  "deploy "*|"deploy")
    if [ "${TEST_DEPLOY_FAIL:-0}" = 1 ]; then echo "Error: deploy failed" >&2; exit 1; fi ;;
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
  "machine list") echo '[{"state":"started"}]' ;;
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

<<<<<<< HEAD

=======
>>>>>>> efa7611 (Document the Azure and Fly.io one-click paths)
if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: deploy/fly/deploy.sh"
