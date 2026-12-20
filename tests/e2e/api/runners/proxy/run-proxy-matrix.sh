#!/usr/bin/env bash
set -euo pipefail

# Proxy e2e: real provider calls through real proxies, for every way Bifrost can be
# told to use one.
#
# It starts squid (http://), stunnel in front of squid (https://, TLS to the proxy) and
# microsocks (socks5://), all requiring credentials, then runs one cell per
# (mode, proxy):
#
#   global-http  global-https  global-socks5         PUT /api/proxy-config, Inference + API on
#   provider-http  provider-https  provider-socks5   proxy_config on every provider
#   env-http  env-https  env-socks5                  proxy_config type environment + HTTPS_PROXY
#
# Each cell boots a fresh gateway (harness-gateway.sh), runs the provider harness on
# proxy-smoke-manifest.json (one upstream-reaching row per provider), and then requires
# every provider host in the manifest to appear in the log of that cell's proxy. The
# gateway's own HTTPS_PROXY points at a separate squid port (the infra proxy) in the
# global and provider cells, so traffic that fell back to the environment shows up on
# the wrong port and fails the cell instead of passing it.
#
# Relays ride the same proxies: the profile's harness-relay-* relays get the cell's proxy the
# same way the providers do (proxy_config per relay, type environment, or the inherited global
# proxy), the relay pillar's rows run from the relay harness, and the pillar must show up in the
# cell proxy's log. The relay
# fixture is addressed by this host's own IPv4 (RELAY_UPSTREAM_IP), not 127.0.0.1: Go never
# sends a loopback target through an environment proxy, and the global proxy's no_proxy lists
# 127.0.0.1, so a loopback relay would bypass the proxy in those cells. The pillar's host
# pattern RELAY_UPSTREAM stands for that address.
#
# Strict egress (PROXY_E2E_STRICT_EGRESS=1, Linux + sudo): the gateway runs in its own
# group and iptables rejects anything it sends off loopback, so a connection that skips
# the proxy fails the request outright. CI turns this on.
#
# Environment:
#   PROXY_CELLS               cells to run (default: all nine)
#   PORT                      gateway port (default 8080; must be free)
#   SKIP_GATEWAY_BUILD=1      reuse tmp/bifrost-http (or HARNESS_BINARY)
#   HARNESS_BINARY            gateway binary to boot (bifrost-enterprise passes its own)
#   PROXY_E2E_STRICT_EGRESS   1 to confine the gateway with iptables (Linux only)
#   PROXY_E2E_ADMIN_AUTH      Authorization header value for /api calls, when the
#                             gateway enforces auth
#   BIFROST_SETUP_TOKEN       setup token for /api calls (default: the python profile's)
#   RERUN_ATTEMPTS            re-runs of only the failed items per cell (default 1)
#   RELAY_UPSTREAM_IP         address the relays reach the relay fixture on (default: the
#                             first non-internal IPv4 of this host)
#
# Provider secrets come from the environment, as for `make run-provider-harness-test`;
# `make run-e2e-api PROXY=1` loads them from Infisical or .env first.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../../../../.." && pwd -P)"
cd "$REPO_ROOT"

PORT="${PORT:-8080}"
BASE_URL="http://localhost:$PORT"
WORK_DIR_REL="tmp/proxy-e2e"
WORK_DIR="$REPO_ROOT/$WORK_DIR_REL"
APP_DIR_REL="$WORK_DIR_REL/app"
APP_DIR="$REPO_ROOT/$APP_DIR_REL"
MANIFEST="tests/e2e/api/collections/proxy-smoke-manifest.json"
ALL_CELLS="global-http global-https global-socks5 provider-http provider-https provider-socks5 env-http env-https env-socks5"
PROXY_CELLS="${PROXY_CELLS:-$ALL_CELLS}"
RERUN_ATTEMPTS="${RERUN_ATTEMPTS:-1}"
EGRESS_GROUP="bifrost-egress"

for tool in jq curl openssl newman node; do
  command -v "$tool" >/dev/null 2>&1 || { echo "❌ $tool is required" >&2; exit 1; }
done
for cell in $PROXY_CELLS; do
  case " $ALL_CELLS " in *" $cell "*) ;; *) echo "❌ unknown cell '$cell' (known: $ALL_CELLS)" >&2; exit 1 ;; esac
done
if (echo >"/dev/tcp/127.0.0.1/$PORT") >/dev/null 2>&1; then
  echo "❌ Port $PORT is already in use. The harness would test whatever answers there, not this build." >&2
  exit 1
fi

# shellcheck source=../../../../../.github/workflows/scripts/harness-gateway.sh
source "$REPO_ROOT/.github/workflows/scripts/harness-gateway.sh"
# shellcheck source=./proxy-lib.sh
source "$SCRIPT_DIR/proxy-lib.sh"
# The management API values are written into curl config lines, which cannot
# carry a line break.
curl_config_single_line BIFROST_SETUP_TOKEN "${BIFROST_SETUP_TOKEN:-}" || exit 1
curl_config_single_line PROXY_E2E_ADMIN_AUTH "${PROXY_E2E_ADMIN_AUTH:-}" || exit 1

# One flag per installed rule, each set right after its insert, so a failed second
# insert (set -e) still leaves the first one for cleanup to remove.
STRICT_RULE_V4_ADDED=0
STRICT_RULE_V6_ADDED=0
RELAY_FIXTURE_PID=""
# The egress check's proxy credential file, removed on every exit once set.
EGRESS_CURLRC=""
cleanup() {
  local exit_code=$?
  harness_stop_gateway
  proxy_stop
  if [ -n "$RELAY_FIXTURE_PID" ]; then
    kill "$RELAY_FIXTURE_PID" 2>/dev/null || true
  fi
  if [ "$STRICT_RULE_V4_ADDED" = "1" ]; then
    sudo iptables -D OUTPUT -m owner --gid-owner "$EGRESS_GROUP" ! -o lo -j REJECT 2>/dev/null || true
  fi
  if [ "$STRICT_RULE_V6_ADDED" = "1" ]; then
    sudo ip6tables -D OUTPUT -m owner --gid-owner "$EGRESS_GROUP" ! -o lo -j REJECT 2>/dev/null || true
  fi
  if [ -n "$EGRESS_CURLRC" ]; then
    rm -f "$EGRESS_CURLRC"
  fi
  exit "$exit_code"
}
trap cleanup EXIT

if [ -f "$REPO_ROOT/.github/workflows/scripts/setup-go-workspace.sh" ] && [ "${SKIP_GATEWAY_BUILD:-0}" != "1" ]; then
  source "$REPO_ROOT/.github/workflows/scripts/setup-go-workspace.sh"
fi
harness_build_gateway

proxy_setup "$WORK_DIR/proxies"
proxy_start

# relay_upstream_ip prints this host's first non-internal IPv4: the address the relays reach the
# relay fixture on, so their traffic is never exempt from a proxy as loopback.
relay_upstream_ip() {
  node -e 'for (const a of Object.values(require("os").networkInterfaces()).flat()) if (a && a.family === "IPv4" && !a.internal) { console.log(a.address); process.exit(0) }'
}

RELAY_UPSTREAM_IP="${RELAY_UPSTREAM_IP:-$(relay_upstream_ip)}"
if [ -z "$RELAY_UPSTREAM_IP" ]; then
  echo "❌ no non-loopback IPv4 for the relay fixture; set RELAY_UPSTREAM_IP" >&2
  exit 1
fi
if (echo >/dev/tcp/127.0.0.1/8783) >/dev/null 2>&1; then
  echo "❌ Port 8783 is already in use. The proxy matrix starts the relay fixture on every interface; stop the one on 8783 first." >&2
  exit 1
fi
RELAY_UPSTREAM_FIXTURE_HOST=0.0.0.0 RELAY_UPSTREAM_FIXTURE_PORT=8783 node "$REPO_ROOT/tests/e2e/api/runners/relay-upstream-fixture.mjs" > "$WORK_DIR/relay-fixture.log" 2>&1 &
RELAY_FIXTURE_PID=$!
for _ in $(seq 1 40); do
  curl -fsS --noproxy '*' --max-time 2 "http://$RELAY_UPSTREAM_IP:8783/__relay/health" >/dev/null 2>&1 && break
  sleep 0.25
done
if ! curl -fsS --noproxy '*' --max-time 2 "http://$RELAY_UPSTREAM_IP:8783/__relay/health" >/dev/null 2>&1; then
  echo "❌ the relay fixture did not answer on $RELAY_UPSTREAM_IP:8783 (log: $WORK_DIR/relay-fixture.log)" >&2
  exit 1
fi
echo "✅ Relay fixture on $RELAY_UPSTREAM_IP:8783"

if [ "${PROXY_E2E_STRICT_EGRESS:-0}" = "1" ]; then
  if [ "$(uname -s)" != "Linux" ]; then
    echo "❌ PROXY_E2E_STRICT_EGRESS=1 needs Linux (iptables owner match)" >&2
    exit 1
  fi
  echo "🔒 Confining the gateway: group $EGRESS_GROUP may only reach loopback..."
  sudo groupadd -f "$EGRESS_GROUP"
  sudo usermod -aG "$EGRESS_GROUP" "$(id -un)"
  sudo iptables -I OUTPUT -m owner --gid-owner "$EGRESS_GROUP" ! -o lo -j REJECT
  STRICT_RULE_V4_ADDED=1
  sudo ip6tables -I OUTPUT -m owner --gid-owner "$EGRESS_GROUP" ! -o lo -j REJECT
  STRICT_RULE_V6_ADDED=1
  # Prove the rule bites before trusting it: a direct call from the group must fail
  # and the same call through the proxy must succeed.
  if sg "$EGRESS_GROUP" -c "curl -s -o /dev/null --max-time 5 https://api.openai.com/v1/models"; then
    echo "❌ strict egress is not in force: a direct call from $EGRESS_GROUP succeeded" >&2
    exit 1
  fi
  # The proxy credentials reach curl in a private config file, not in sg's command string.
  EGRESS_CURLRC="$PROXY_DIR/egress-check.curlrc"
  ( umask 077; proxy_curl_auth > "$EGRESS_CURLRC" )
  if ! sg "$EGRESS_GROUP" -c "curl -s -o /dev/null --noproxy \"\" --max-time 10 -K $(printf '%q' "$EGRESS_CURLRC") -x http://127.0.0.1:$PROXY_HTTP_PORT https://api.openai.com/v1/models"; then
    rm -f "$EGRESS_CURLRC"
    echo "❌ strict egress blocks the proxy path too" >&2
    exit 1
  fi
  rm -f "$EGRESS_CURLRC"
  echo "✅ Direct egress refused, proxied egress allowed"
  export HARNESS_GATEWAY_GROUP="$EGRESS_GROUP"
fi

# cell_proxy_url <kind> [with-credentials] prints the proxy URL a cell names.
cell_proxy_url() {
  local kind="$1" creds="${2:-}" userinfo=""
  [ -n "$creds" ] && userinfo="$PROXY_USER:$PROXY_PASS@"
  case "$kind" in
    http) echo "http://${userinfo}127.0.0.1:$PROXY_HTTP_PORT" ;;
    https) echo "https://${userinfo}127.0.0.1:$PROXY_TLS_PORT" ;;
    socks5) echo "socks5://${userinfo}127.0.0.1:$PROXY_SOCKS_PORT" ;;
  esac
}

INFRA_PROXY="http://$PROXY_USER:$PROXY_PASS@127.0.0.1:$PROXY_INFRA_PORT"
NO_PROXY_LIST="localhost,127.0.0.1,::1"

# seed_cell <mode> <kind> writes the cell's config.json and sets HARNESS_GATEWAY_ENV.
seed_cell() {
  local mode="$1" kind="$2" config="$APP_DIR/config.json" ca=""
  harness_seed_app_dir "$APP_DIR"
  # The profile's vector store is a Weaviate this job never starts, and the gateway exits
  # when it cannot reach it. No pillar uses it.
  jq '.vector_store.enabled = false' "$config" > "$config.tmp" && mv "$config.tmp" "$config"
  [ "$kind" = "https" ] && ca="$(cat "$PROXY_DIR/ca.pem")"
  local gateway_env="NO_PROXY=$NO_PROXY_LIST no_proxy=$NO_PROXY_LIST"
  case "$mode" in
    global)
      jq 'del(.providers[].proxy_config)' "$config" > "$config.tmp"
      gateway_env="$gateway_env HTTPS_PROXY=$INFRA_PROXY HTTP_PROXY=$INFRA_PROXY"
      ;;
    provider)
      PROXY_JQ_PASS="$PROXY_PASS" jq --arg type "$([ "$kind" = socks5 ] && echo socks5 || echo http)" \
        --arg url "$(cell_proxy_url "$kind")" --arg user "$PROXY_USER" --arg ca "$ca" \
        '.providers |= map_values(.proxy_config = ({type: $type, url: $url, username: $user, password: $ENV.PROXY_JQ_PASS} + (if $ca != "" then {ca_cert_pem: $ca} else {} end)))' \
        "$config" > "$config.tmp"
      gateway_env="$gateway_env HTTPS_PROXY=$INFRA_PROXY HTTP_PROXY=$INFRA_PROXY"
      ;;
    env)
      jq --arg ca "$ca" \
        '.providers |= map_values(.proxy_config = ({type: "environment"} + (if $ca != "" then {ca_cert_pem: $ca} else {} end)))' \
        "$config" > "$config.tmp"
      local url
      url="$(cell_proxy_url "$kind" creds)"
      gateway_env="$gateway_env HTTPS_PROXY=$url HTTP_PROXY=$url"
      ;;
  esac
  mv "$config.tmp" "$config"
  # The relays take the cell's proxy the way the providers do, and reach the fixture by
  # RELAY_UPSTREAM_IP so no proxy exempts them as loopback.
  local relay_proxy='del(.proxy_config)'
  case "$mode" in
    provider)
      relay_proxy='.proxy_config = ({type: $type, url: $url, username: $user, password: $ENV.PROXY_JQ_PASS} + (if $ca != "" then {ca_cert_pem: $ca} else {} end))'
      ;;
    env)
      relay_proxy='.proxy_config = ({type: "environment"} + (if $ca != "" then {ca_cert_pem: $ca} else {} end))'
      ;;
  esac
  PROXY_JQ_PASS="$PROXY_PASS" jq --arg host "${RELAY_UPSTREAM_IP:-127.0.0.1}" --arg type "$([ "$kind" = socks5 ] && echo socks5 || echo http)" \
    --arg url "$(cell_proxy_url "$kind")" --arg user "$PROXY_USER" --arg ca "$ca" \
    "if .relays then .relays |= map((.base_url |= sub(\"^http://127\\\\.0\\\\.0\\\\.1:\"; \"http://\\(\$host):\")) | $relay_proxy) else . end" \
    "$config" > "$config.tmp"
  mv "$config.tmp" "$config"
  export HARNESS_GATEWAY_ENV="$gateway_env"
}

# api_curl calls the management API. The python profile sets setup_token and has no admin
# account, so SetupLockMiddleware refuses any /api call that does not carry the token.
# The headers reach curl as config on a pipe (-K), never on its command line.
api_curl() {
  curl -fsS --max-time 30 -K <(api_curl_headers) "$@"
}

# api_curl_headers prints the management API headers as curl config lines, each
# value escaped so curl sends it exactly.
api_curl_headers() {
  local token="${BIFROST_SETUP_TOKEN:-bifrost-e2e-setup-token}"
  printf 'header = "X-Bifrost-Setup-Token: %s"\n' "$(curl_config_quote "$token")"
  if [ -n "${PROXY_E2E_ADMIN_AUTH:-}" ]; then
    printf 'header = "Authorization: %s"\n' "$(curl_config_quote "$PROXY_E2E_ADMIN_AUTH")"
  fi
}

# enable_global_proxy <kind> turns the global proxy on for Inference and API traffic.
enable_global_proxy() {
  local kind="$1" ca=""
  # An https:// global proxy is trusted through its CA (ca_cert_pem), the way an
  # operator configures a private proxy; skip_tls_verify stays off.
  [ "$kind" = "https" ] && ca="$(cat "$PROXY_DIR/ca.pem")"
  # run_cell calls this inside "if !", where errexit is off: check every step.
  local payload
  # The password reaches jq in its environment and the body reaches curl on stdin.
  if ! payload="$(PROXY_JQ_PASS="$PROXY_PASS" jq -n --arg type "$([ "$kind" = socks5 ] && echo socks5 || echo http)" \
    --arg url "$(cell_proxy_url "$kind")" --arg user "$PROXY_USER" \
    --arg no_proxy "$NO_PROXY_LIST" --arg ca "$ca" \
    '{enabled: true, type: $type, url: $url, username: $user, password: $ENV.PROXY_JQ_PASS, no_proxy: $no_proxy, timeout: 30, skip_tls_verify: false, ca_cert_pem: $ca, enable_for_scim: false, enable_for_inference: true, enable_for_api: true}')"; then
    echo "❌ could not build the global proxy payload" >&2
    return 1
  fi
  if ! api_curl -X PUT -H "Content-Type: application/json" --data @- "$BASE_URL/api/proxy-config" <<<"$payload" >/dev/null; then
    echo "❌ PUT /api/proxy-config failed" >&2
    return 1
  fi
  local stored
  if ! stored="$(api_curl "$BASE_URL/api/proxy-config")"; then
    echo "❌ GET /api/proxy-config failed" >&2
    return 1
  fi
  if [ "$(jq -r '.enabled and .enable_for_inference' <<<"$stored")" != "true" ]; then
    echo "❌ the global proxy did not stick: $stored" >&2
    return 1
  fi
}

# reset_cell_artifacts deletes the harness's shared outputs before a cell runs. They live
# in tmp/ for every cell, so a cell whose harness dies before newman writes would
# otherwise read the previous cell's report: the retry guard would re-run that cell's
# failed items and skip the "infrastructure, not a flaky row" check, and the old
# reports would be filed under this cell.
reset_cell_artifacts() {
  rm -f "$REPO_ROOT/tmp/newman-report.json" "$REPO_ROOT/tmp/harness-failures.md" "$REPO_ROOT/tmp/newman-cli.log" \
    "$REPO_ROOT"/tmp/newman-report-*.json "$REPO_ROOT"/tmp/newman-cli-*.log \
    "$REPO_ROOT/tmp/stream-cancel-cli.log" "$REPO_ROOT/tmp/stream-cancel-report.json"
}

# stream_cancel_failed reports whether the last harness run ran the stream-cancellation
# probes and they did not all pass. A RERUN_FAILED retry skips the probes.
stream_cancel_failed() {
  local log="$REPO_ROOT/tmp/stream-cancel-cli.log"
  [ -f "$log" ] && ! grep -q '^\[stream-cancel\] all .* passed' "$log"
}

item_failure_count() {
  local report="$REPO_ROOT/tmp/newman-report.json"
  [ -f "$report" ] || { echo 0; return; }
  jq -r '((.run.stats.assertions.failed // 0) + (.run.stats.requests.failed // 0))' "$report" 2>/dev/null || echo 0
}

run_harness() {
  local rerun="$1" status=0 name
  make run-provider-harness-test \
    CI=1 \
    USE_INFISICAL=0 \
    PARALLEL=0 \
    SMOKE="$MANIFEST" \
    BASE_URL="$BASE_URL" \
    APP_DIR="$APP_DIR_REL" \
    ${rerun:+RERUN_FAILED=1} || status=$?
  # The relay pillar's rows live in the relay harness: run each by name against this cell's
  # gateway, on the fixture started above.
  while IFS= read -r name; do
    "$REPO_ROOT/tests/e2e/api/runners/individual/run-newman-relay-harness-tests.sh" \
      --base-url "$BASE_URL" --folder "$name" || status=1
  done < <(jq -r '.pillars[] | select(.harness == "relay") | .requests[].name' "$MANIFEST")
  return "$status"
}

# assert_cell_routes <mode> <kind> requires every manifest host in the cell proxy's log,
# and none on the infra proxy when the cell is not the environment.
# cell_proxy_hosts <kind> prints the targets the cell's proxy logged since its last reset.
cell_proxy_hosts() {
  case "$1" in
    http) proxy_hosts_on_port "$PROXY_HTTP_PORT" ;;
    https) proxy_hosts_on_port "$PROXY_TLS_BACKEND" ;;
    socks5) proxy_socks_hosts ;;
  esac
}

assert_cell_routes() {
  local mode="$1" kind="$2" seen leaked="" missing="" key field host haystack
  seen="$(cell_proxy_hosts "$kind")"
  if [ "$kind" = "https" ] && [ "$(proxy_tls_sessions)" -eq 0 ]; then
    echo "❌ no TLS session reached stunnel: the https:// proxy was never used" >&2
    return 1
  fi
  local infra=""
  # Startup runs on the infra proxy in global cells, and squid logs a tunnel when it
  # closes: only tunnels opened after the reset are smoke traffic.
  [ "$mode" != "env" ] && infra="$(proxy_hosts_on_port_since "$PROXY_INFRA_PORT" "${CELL_SMOKE_START:-0}")"
  while IFS=$'\t' read -r key field host; do
    # RELAY_UPSTREAM stands for the address the relays reach their fixture on. It is anchored at
    # the start of the logged target: unlike a provider's host suffix, 10.1.2.3 must not also
    # match 110.1.2.3.
    if [ -n "${RELAY_UPSTREAM_IP:-}" ]; then
      host="${host//RELAY_UPSTREAM/^${RELAY_UPSTREAM_IP//./\\.}}"
    fi
    # A token exchange may happen only at startup and be cached for the inference
    # requests, so token_hosts also count from the startup traffic. microsocks logs a
    # connection when it opens, so a smoke request reusing a pooled startup connection
    # leaves no record after the reset: in a SOCKS5 cell every host counts from startup.
    haystack="$seen"
    if [ "$field" = "token_hosts" ] || [ "$kind" = "socks5" ]; then
      haystack="$seen"$'\n'"${CELL_STARTUP_HOSTS:-}"
    fi
    if ! grep -Eq "($host):[0-9]+$" <<<"$haystack"; then
      missing="$missing $key($host)"
    fi
    if [ -n "$infra" ] && grep -Eq "($host):[0-9]+$" <<<"$infra"; then
      leaked="$leaked $key($host)"
    fi
  # Not @tsv: it escapes the patterns' backslashes, and grep needs them as written.
  done < <(jq -r '.pillars[] | .key as $k | (.hosts[] | "\($k)\thosts\t\(.)"), ((.token_hosts // [])[] | "\($k)\ttoken_hosts\t\(.)")' "$MANIFEST")
  echo "   cell proxy saw: $(sort -u <<<"$seen" | tr '\n' ' ')"
  if [ -n "$missing" ]; then
    echo "❌ provider traffic missing from the cell's proxy:$missing" >&2
  fi
  if [ -n "$leaked" ]; then
    echo "❌ provider traffic went to the environment proxy instead of the cell's:$leaked" >&2
  fi
  [ -z "$missing" ] && [ -z "$leaked" ]
}

# await_cell_routes <mode> <kind> gives the proxies up to PROXY_LOG_SETTLE_SECONDS (default
# 10) to write the records of the tunnels the gateway's exit closed, then reports the routes.
await_cell_routes() {
  local i
  for i in $(seq 1 "${PROXY_LOG_SETTLE_SECONDS:-10}"); do
    assert_cell_routes "$1" "$2" >/dev/null 2>&1 && break
    sleep 1
  done
  assert_cell_routes "$1" "$2"
}

# Bash 3.2 (macOS /bin/bash) has no associative arrays: one variable per cell.
set_cell_result() { printf -v "CELL_RESULT_${1//-/_}" '%s' "$2"; }
get_cell_result() { local v="CELL_RESULT_${1//-/_}"; printf '%s' "${!v:-not run}"; }
# collect_cell_artifacts copies the cell's newman reports and proxy logs into its
# directory, whether the cell ran or failed during setup.
collect_cell_artifacts() {
  local cell_dir="$1"
  for artifact in newman-report.json harness-failures.md newman-cli.log stream-cancel-cli.log stream-cancel-report.json; do
    cp "$REPO_ROOT/tmp/$artifact" "$cell_dir/" 2>/dev/null || true
  done
  cp "$PROXY_DIR/squid-access.log" "$PROXY_DIR/microsocks.log" "$PROXY_DIR/stunnel.log" "$cell_dir/" 2>/dev/null || true
}

# run_cell runs one cell and records its result. A setup failure (the gateway never
# comes up, or the global proxy cannot be configured) is recorded as that cell's
# failure with its artifacts kept, and the matrix goes on to the next cell.
run_cell() {
  local cell="$1"
  mode="${cell%%-*}"
  kind="${cell#*-}"
  cell_dir="$WORK_DIR/cells/$cell"
  mkdir -p "$cell_dir"
  echo ""
  echo "════════ cell $cell ════════"

  # Start from empty proxy logs and harness outputs, so a cell that fails setup does not
  # file the previous cell's traffic or reports under its own name. The reset after setup
  # drops startup traffic, keeping its hosts for token_hosts and for SOCKS5 cells.
  proxy_reset_logs
  reset_cell_artifacts
  CELL_STARTUP_HOSTS=""
  CELL_SMOKE_START=0
  seed_cell "$mode" "$kind"
  export BIFROST_LOGS_DB_URL="sqlite://$APP_DIR/logs.db"
  local setup_failure=""
  if ! harness_start_gateway "$APP_DIR" "$PORT" "$cell_dir/gateway.log"; then
    setup_failure="gateway start"
  elif [ "$mode" = "global" ] && ! enable_global_proxy "$kind"; then
    setup_failure="global proxy setup"
  fi
  if [ -n "$setup_failure" ]; then
    harness_stop_gateway || true
    collect_cell_artifacts "$cell_dir"
    set_cell_result "$cell" "fail ($setup_failure)"
    OVERALL=1
    echo "❌ $cell: $(get_cell_result "$cell")"
    tail -n 40 "$cell_dir/gateway.log" 2>/dev/null || true
    return 0
  fi
  CELL_STARTUP_HOSTS="$(cell_proxy_hosts "$kind")"
  # The second's wait keeps every startup tunnel opened before the mark.
  sleep 1
  CELL_SMOKE_START="$(date +%s)"
  proxy_reset_logs

  cell_exit=0
  run_harness "" || cell_exit=$?
  cancel_failed=0
  stream_cancel_failed && cancel_failed=1
  attempt=1
  while [ "$cell_exit" -ne 0 ] && [ "$attempt" -le "$RERUN_ATTEMPTS" ]; do
    if [ "$(item_failure_count)" -eq 0 ]; then
      echo "❌ harness exited $cell_exit with no item failures: infrastructure, not a flaky row. Not retrying."
      break
    fi
    echo "🔁 $cell: re-running only the failed items (attempt $attempt of $RERUN_ATTEMPTS)..."
    cell_exit=0
    run_harness 1 || cell_exit=$?
    attempt=$((attempt + 1))
  done
  # The retries skip the probes, so a green retry says nothing about them.
  if [ "$cancel_failed" = "1" ] && [ "$cell_exit" -eq 0 ]; then
    echo "❌ $cell: the stream cancellation probes failed in the first run, and a retry does not run them"
    cell_exit=1
  fi

  # Squid logs a CONNECT when its tunnel closes, and the gateway keeps idle provider
  # connections open: stop it first so every tunnel closes, then read the routes.
  harness_stop_gateway
  routes_ok=1
  await_cell_routes "$mode" "$kind" || routes_ok=0
  collect_cell_artifacts "$cell_dir"

  if [ "$cell_exit" -eq 0 ] && [ "$routes_ok" = "1" ]; then
    set_cell_result "$cell" "pass"
    echo "✅ $cell"
  else
    set_cell_result "$cell" "fail (harness exit $cell_exit, routes $([ "$routes_ok" = 1 ] && echo ok || echo wrong))"
    OVERALL=1
    echo "❌ $cell: $(get_cell_result "$cell")"
    tail -n 40 "$cell_dir/gateway.log" || true
  fi
}

OVERALL=0
for cell in $PROXY_CELLS; do
  run_cell "$cell"
done

summary="$(
  echo "## Proxy e2e"
  echo ""
  echo "| Cell | Result |"
  echo "|---|---|"
  for cell in $PROXY_CELLS; do
    echo "| $cell | $(get_cell_result "$cell") |"
  done
  echo ""
  echo "Per-cell reports, gateway logs and proxy logs: \`$WORK_DIR_REL/cells/<cell>/\`."
)"
echo ""
echo "$summary"
if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
  echo "$summary" >> "$GITHUB_STEP_SUMMARY"
fi
exit "$OVERALL"
