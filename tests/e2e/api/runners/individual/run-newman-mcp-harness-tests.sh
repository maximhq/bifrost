#!/bin/bash

# Bifrost MCP Harness Newman Test Runner
#
# Boots a fresh Bifrost server and runs collections/mcp-harness.json against it.
# Each folder in the collection is one test case, named by its ID (ADM-05,
# LOG-27, ...), and its requests carry that ID as a prefix.
# The collection is generated from runners/build-mcp-harness.mjs at the start of each run and is
# not committed; TESTS=ID,ID runs only those tests.
#
# The server starts empty: SQLite config and logs stores in a throwaway app dir,
# no providers and no MCP clients at boot. Dashboard auth is enabled before the
# collection runs, so requests prove admin access with Basic credentials the
# runner passes in as admin_auth_header. The setup token the server boots with
# is what lets the runner create that first admin account.
#
# The MCP library syncs at boot from a five-entry mock catalog the mcpchaos fleet
# serves over HTTP (server library, GET /catalog.json), not from the public
# catalog, so library tests start from known entries and can change the catalog
# while the run goes on. A test that changes it resets the library server, which
# restores this catalog.
#
# bifrost_url is the server's own address: the Bifrost MCP on /v1/mcp (and Warp's
# management tools, which reach it in process) take their host from it and do not run without it.
# The vector store is chromem in memory, in process: Warp cannot be configured without one, and the
# WMG tests configure it.
#
# The openai, anthropic and gemini providers point at the fleet's LLM surface
# (server llm), which answers model requests with replies each test scripts and
# records what it was sent, and the pricing and model-parameter datasheets come
# from routes on that server, so a run calls nothing outside this machine.
#
# config.json also declares a few MCP clients, because a client that boots pending
# verification (an OAuth or per-user headers client nobody has verified yet), or one
# whose aws_sigv4 block is loaded from the file at boot, can only come from config.json.
# AUTH-75's aws_sigv4 clients expose no tools until that test widens them, so a run that
# leaves it out never sees them, and their servers are seeded with SigV4 already on, so
# they connect signed from boot. Each belongs to one test, which its id names, and
# points at a fleet server of the same name that the test sets up.
#
# Bifrost is built with the harness tag and started with BIFROST_HARNESS_CLIENT_METADATA_PRIVATE_ALLOWLIST
# 127.0.0.1, so its OAuth server fetches Client ID Metadata Documents from the fleet over http: real
# clients' documents, served from fleet routes, then sign in as those clients. Any other private host
# stays refused, and a release build has no such switch (a --binary built without the tag fails OAS-45).
# It is also started with BIFROST_HARNESS_OAUTH_HOSTS, so the check that vets a proxied OAuth destination
# answers the proxy-only names the same way on every machine, without asking the host's resolver:
# private.proxy.test resolves to the loopback fleet (NET-15) and the other *.proxy.test names are not found,
# as on a proxy-only network, while the mock proxy forwards them all to the fleet. A release build has no
# such switch either.
#
# The upstream MCP servers are an mcpchaos fleet (tests/cmd/mcpconsole), built
# and started here. Tests reach it through two collection variables: chaos_url,
# the fleet's base URL for both its MCP endpoints and its control API, and
# chaos_bin, the binary a STDIO client spawns to bridge to the fleet. Each test
# resets the servers it uses through the control API, so tests do not depend on
# one another.
#
# Tools that ask the caller for input mid-call (2026-07-28 input_required) come from
# examples/mcps/input-required-server, a real mcp-go server built and started here
# beside the fleet, since the fleet's hand-rolled protocol predates 2026-07-28. Tests
# reach it through input_url and register their own client against it.
#
# MCP Apps tools and ui:// resources come from examples/mcps/apps-server, started the
# same way and reached through apps_url (server dash on /mcp, server board on /mcp2).
#
# Requires a built bifrost-http binary; this runner boots its own server so the
# state each test starts from is exactly what its assertions expect.

set -e

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
API_DIR="$(cd "$SCRIPT_DIR/../.." && pwd)"
REPO_ROOT="$(cd "$API_DIR/../../.." && pwd)"
cd "$API_DIR"

COLLECTION="collections/mcp-harness.json"
REPORT_DIR="newman-reports/mcp-harness"

GREEN='\033[0;32m'
YELLOW='\033[1;33m'
RED='\033[0;31m'
NC='\033[0m'

BIFROST_BINARY=""
PORT="8093"
CHAOS_PORT="8494"
CHAOS_TLS_PORT=""
INPUT_PORT="8496"
APPS_PORT="8497"
PROXY_PORT="8498"
WELLKNOWN_AS_PORT="8499"
FOLDER=""
REPORTERS="cli"
VERBOSE=""
BAIL=""

SETUP_TOKEN="${BIFROST_SETUP_TOKEN:-bifrost-mcp-harness-setup-token}"
ADMIN_USERNAME="${BIFROST_E2E_ADMIN_USERNAME:-admin}"
ADMIN_PASSWORD="${BIFROST_E2E_ADMIN_PASSWORD:-Bifrost-E2E-Admin-Pass1!}"

while [[ $# -gt 0 ]]; do
    case "$1" in
        --binary) BIFROST_BINARY="$2"; shift 2 ;;
        --port) PORT="$2"; shift 2 ;;
        --chaos-port) CHAOS_PORT="$2"; shift 2 ;;
        --chaos-tls-port) CHAOS_TLS_PORT="$2"; shift 2 ;;
        --input-port) INPUT_PORT="$2"; shift 2 ;;
        --apps-port) APPS_PORT="$2"; shift 2 ;;
        --proxy-port) PROXY_PORT="$2"; shift 2 ;;
        --wellknown-as-port) WELLKNOWN_AS_PORT="$2"; shift 2 ;;
        --folder) FOLDER="$2"; shift 2 ;;
        --html) REPORTERS="${REPORTERS},html"; shift ;;
        --json) REPORTERS="${REPORTERS},json"; shift ;;
        --verbose) VERBOSE="--verbose"; shift ;;
        --bail) BAIL="--bail"; shift ;;
        --help)
            echo "Usage: $0 --binary <path-to-bifrost-http> [OPTIONS]"
            echo ""
            echo "Options:"
            echo "  --binary <path>   Path to a built bifrost-http binary (required)"
            echo "  --port <port>     Port to boot the server on (default: 8093)"
            echo "  --chaos-port <p>  Port for the mcpchaos fleet (default: 8494)"
            echo "  --chaos-tls-port <p>  HTTPS fleet port (default: fleet port + 1)"
            echo "  --input-port <p>  Port for the input-required MCP server (default: 8496)"
            echo "  --apps-port <p>   Port for the MCP Apps server (default: 8497)"
            echo "  --proxy-port <p>  Port for the mcpchaos forward proxy (default: 8498)"
            echo "  --wellknown-as-port <p>  Port for the Auth0 and Entra token endpoint stand-ins (default: 8499)"
            echo "  --folder <name>   Run only this collection folder (e.g. \"ADM\" or \"ADM-05 ...\")"
            echo "  --html            Generate HTML report"
            echo "  --json            Generate JSON report"
            echo "  --verbose         Show detailed Newman output"
            echo "  --bail            Stop on first failure"
            echo "  --help            Show this help message"
            exit 0 ;;
        *) echo -e "${RED}Unknown option: $1${NC}"; exit 1 ;;
    esac
done

echo -e "${GREEN}==============================================${NC}"
echo -e "${GREEN}Bifrost MCP Harness Test Runner${NC}"
echo -e "${GREEN}==============================================${NC}"
echo ""

if ! command -v newman &>/dev/null; then
    echo -e "${RED}Error: Newman is not installed${NC}"
    echo "Install it with: npm install -g newman"
    exit 1
fi
if ! command -v node &>/dev/null; then
    echo -e "${RED}Error: node is required to enable dashboard auth${NC}"
    exit 1
fi
if [ -z "$BIFROST_BINARY" ] || [ ! -x "$BIFROST_BINARY" ]; then
    echo -e "${RED}Error: --binary must point to an executable bifrost-http binary${NC}"
    exit 1
fi
if ! node runners/build-mcp-harness.mjs --out "$COLLECTION" > /dev/null; then
    echo -e "${RED}Error: could not generate $COLLECTION from runners/build-mcp-harness.mjs${NC}"
    exit 1
fi

mkdir -p "$REPORT_DIR"

SERVER_PID=""
SERVER_DIR=""
CHAOS_PID=""
CHAOS_DIR=""
INPUT_PID=""
APPS_PID=""
WELLKNOWN_AS_PID=""

cleanup() {
    for pid in "$SERVER_PID" "$CHAOS_PID" "$INPUT_PID" "$APPS_PID" "$WELLKNOWN_AS_PID"; do
        if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
            kill "$pid" 2>/dev/null || true
            wait "$pid" 2>/dev/null || true
        fi
    done
    [ -n "$SERVER_DIR" ] && rm -rf "$SERVER_DIR"
    [ -n "$CHAOS_DIR" ] && rm -rf "$CHAOS_DIR"
}
trap cleanup EXIT

port_in_use() {
    (command -v nc &>/dev/null && nc -z 127.0.0.1 "$1" 2>/dev/null) \
        || (echo >/dev/tcp/127.0.0.1/"$1") 2>/dev/null
}

if port_in_use "$PORT"; then
    echo -e "${RED}Error: port $PORT is already in use; pass --port to use another${NC}"
    exit 1
fi
if port_in_use "$CHAOS_PORT"; then
    echo -e "${RED}Error: port $CHAOS_PORT is already in use; pass --chaos-port to use another${NC}"
    exit 1
fi
if port_in_use "$INPUT_PORT"; then
    echo -e "${RED}Error: port $INPUT_PORT is already in use; pass --input-port to use another${NC}"
    exit 1
fi
if port_in_use "$APPS_PORT"; then
    echo -e "${RED}Error: port $APPS_PORT is already in use; pass --apps-port to use another${NC}"
    exit 1
fi

CHAOS_TLS_PORT="${CHAOS_TLS_PORT:-$((CHAOS_PORT + 1))}"
if port_in_use "$CHAOS_TLS_PORT"; then
    echo "Error: TLS port $CHAOS_TLS_PORT is already in use; pass --chaos-tls-port"
    exit 1
fi
if [[ "$INPUT_PORT" == "$CHAOS_PORT" || "$INPUT_PORT" == "$CHAOS_TLS_PORT" || "$INPUT_PORT" == "$PORT" ]]; then
    echo -e "${RED}Error: --input-port $INPUT_PORT is also an mcpchaos fleet port or the gateway port; pass another${NC}"
    exit 1
fi
if [[ "$APPS_PORT" == "$CHAOS_PORT" || "$APPS_PORT" == "$CHAOS_TLS_PORT" || "$APPS_PORT" == "$INPUT_PORT" || "$APPS_PORT" == "$PORT" ]]; then
    echo -e "${RED}Error: --apps-port $APPS_PORT is already another server's port; pass another${NC}"
    exit 1
fi
if port_in_use "$PROXY_PORT"; then
    echo -e "${RED}Error: port $PROXY_PORT is already in use; pass --proxy-port to use another${NC}"
    exit 1
fi
if port_in_use "$WELLKNOWN_AS_PORT"; then
    echo -e "${RED}Error: port $WELLKNOWN_AS_PORT is already in use; pass --wellknown-as-port to use another${NC}"
    exit 1
fi
if [[ "$WELLKNOWN_AS_PORT" == "$CHAOS_PORT" || "$WELLKNOWN_AS_PORT" == "$CHAOS_TLS_PORT" || "$WELLKNOWN_AS_PORT" == "$INPUT_PORT" || "$WELLKNOWN_AS_PORT" == "$APPS_PORT" || "$WELLKNOWN_AS_PORT" == "$PROXY_PORT" || "$WELLKNOWN_AS_PORT" == "$PORT" ]]; then
    echo -e "${RED}Error: --wellknown-as-port $WELLKNOWN_AS_PORT is already another server's port; pass another${NC}"
    exit 1
fi
if [[ "$PROXY_PORT" == "$CHAOS_PORT" || "$PROXY_PORT" == "$CHAOS_TLS_PORT" || "$PROXY_PORT" == "$INPUT_PORT" || "$PROXY_PORT" == "$APPS_PORT" || "$PROXY_PORT" == "$PORT" ]]; then
    echo -e "${RED}Error: --proxy-port $PROXY_PORT is already another server's port; pass another${NC}"
    exit 1
fi

# write_chaos_seed writes the fleet mcpchaos boots with: alpha and beta, which
# are only placeholders, since every test re-adds the servers it uses (resetting
# their tools, faults, auth and counters); and library, which serves the boot
# catalog; and llm, the model provider every configured provider points at, which
# also serves the datasheets. The catalog's array order differs from name order,
# it has no stdio entry, and its URLs sit under mcp.example.invalid, so no test
# client can mark an entry installed. The pricing datasheet prices mock-model on
# each provider, so a model request has a known cost.
write_chaos_seed() {
    cat > "$1" <<'EOF'
{"servers": {
  "alpha": {"tools": [{"name": "echo_tool"}, {"name": "add_tool"}]},
  "beta": {"tools": [{"name": "echo_tool"}, {"name": "add_tool"}]},
  "auth83": {"tools": [{"name": "echo_tool"}, {"name": "add_tool"}], "auth": {"oauth": {"client_credentials": true, "clients": [{"client_id": "B1", "client_secret": "SB1"}]}}},
  "auth75": {"tools": [{"name": "echo_tool"}], "auth": {"sigv4": {"region": "us-west-1", "service": "bedrock-agentcore"}}},
  "auth75o": {"tools": [{"name": "echo_tool"}], "auth": {"sigv4": {"region": "us-west-1", "service": "execute-api"}}},
  "library": {"tools": [], "routes": [{"method": "GET", "path": "/catalog.json", "json": {"servers": [
    {"name": "Harness Catalog Server", "description": "Mock catalog entry for the MCP harness", "category": "testing", "connection_type": "http", "connection_url": "https://mcp.example.invalid/harness/mcp", "auth_type": "none", "publisher": "Harness Labs", "tags": ["x"]},
    {"name": "Delta Files", "description": "File access, maintained by Acme", "category": "files", "connection_type": "sse", "connection_url": "https://mcp.example.invalid/delta/sse", "auth_type": "headers", "required_header_keys": ["X-Api-Key"], "publisher": "Delta Org", "tags": ["y"]},
    {"name": "Bravo Search", "description": "Web search", "category": "search", "connection_type": "http", "connection_url": "https://mcp.example.invalid/bravo/mcp", "auth_type": "oauth", "publisher": "ACME Corp", "tags": ["x", "y"]},
    {"name": "Acme Notes", "description": "Notes", "category": "files", "connection_type": "http", "connection_url": "https://mcp.example.invalid/acme/mcp", "auth_type": "none", "publisher": "Notes Inc"},
    {"name": "Echo Tickets", "description": "", "category": "", "connection_type": "sse", "connection_url": "https://mcp.example.invalid/echo/sse", "auth_type": "headers", "publisher": "", "tags": [""]}
  ]}}]},
  "llm": {"tools": [], "llm_models": ["mock-model"], "routes": [
    {"method": "GET", "path": "/pricing.json", "json": {
      "openai/mock-model": {"provider": "openai", "mode": "chat", "input_cost_per_token": 0.000001, "output_cost_per_token": 0.000002},
      "anthropic/mock-model": {"provider": "anthropic", "mode": "chat", "input_cost_per_token": 0.000001, "output_cost_per_token": 0.000002},
      "gemini/mock-model": {"provider": "gemini", "mode": "chat", "input_cost_per_token": 0.000001, "output_cost_per_token": 0.000002}}},
    {"method": "GET", "path": "/model-parameters.json", "json": {}}
  ]}
}}
EOF
}

# start_chaos builds mcpchaos and starts its fleet from the seed above.
start_chaos() {
    echo -e "${YELLOW}Building mcpchaos...${NC}"
    CHAOS_DIR="$(mktemp -d)"
    # GOWORK=off: the mock has its own module and is not part of the repo workspace.
    ( cd "$REPO_ROOT/tests/cmd/mcpconsole" && GOWORK=off go build -o "$CHAOS_DIR/mcpchaos" ./cmd/mcpchaos ) || {
        echo -e "${RED}Error: failed to build mcpchaos${NC}"; exit 1; }
    local log="$API_DIR/$REPORT_DIR/mcpchaos.log"
    write_chaos_seed "$CHAOS_DIR/seed.json"
    "$CHAOS_DIR/mcpchaos" -addr "127.0.0.1:$CHAOS_PORT" -seed "$CHAOS_DIR/seed.json" -tls-addr "127.0.0.1:$CHAOS_TLS_PORT" -proxy-addr "127.0.0.1:$PROXY_PORT" > "$log" 2>&1 &
    CHAOS_PID=$!
    local waited=0
    while [ $waited -lt 40 ]; do
        port_in_use "$CHAOS_PORT" && port_in_use "$CHAOS_TLS_PORT" && port_in_use "$PROXY_PORT" && break
        if ! kill -0 "$CHAOS_PID" 2>/dev/null; then
            echo -e "${RED}mcpchaos exited during startup${NC}"; cat "$log"; exit 1
        fi
        sleep 0.5; waited=$((waited + 1))
    done
    if ! port_in_use "$CHAOS_PORT" || ! port_in_use "$CHAOS_TLS_PORT" || ! port_in_use "$PROXY_PORT"; then
        echo -e "${RED}mcpchaos did not become ready${NC}"; cat "$log"; exit 1
    fi
    echo -e "${GREEN}mcpchaos ready on :$CHAOS_PORT${NC}"
}

# start_example_server builds examples/mcps/<name>, starts it on port and prints its pid.
start_example_server() {
    local name="$1" port="$2"
    echo -e "${YELLOW}Building $name...${NC}" >&2
    # GOWORK=off: the example has its own module and pins the mcp-go release it needs.
    ( cd "$REPO_ROOT/examples/mcps/$name" && GOWORK=off go build -o "$CHAOS_DIR/$name" . ) >&2 || {
        echo -e "${RED}Error: failed to build $name${NC}" >&2; exit 1; }
    local log="$API_DIR/$REPORT_DIR/$name.log"
    MCP_HTTP_PORT="$port" "$CHAOS_DIR/$name" > "$log" 2>&1 &
    local pid=$!
    local waited=0
    while [ $waited -lt 40 ]; do
        port_in_use "$port" && break
        if ! kill -0 "$pid" 2>/dev/null; then
            echo -e "${RED}$name exited during startup${NC}" >&2; cat "$log" >&2; exit 1
        fi
        sleep 0.5; waited=$((waited + 1))
    done
    if ! port_in_use "$port"; then
        echo -e "${RED}$name did not become ready${NC}" >&2; cat "$log" >&2; kill "$pid" 2>/dev/null; exit 1
    fi
    echo -e "${GREEN}$name ready on :$port${NC}" >&2
    echo "$pid"
}

# start_wellknown_as starts the Auth0 and Entra token endpoint stand-ins (AUTH-68) and prints their pid.
start_wellknown_as() {
    local log="$API_DIR/$REPORT_DIR/wellknown-as-fixture.log"
    node "$API_DIR/runners/wellknown-as-fixture.mjs" --port "$WELLKNOWN_AS_PORT" > "$log" 2>&1 &
    local pid=$!
    local waited=0
    while [ $waited -lt 40 ]; do
        port_in_use "$WELLKNOWN_AS_PORT" && break
        if ! kill -0 "$pid" 2>/dev/null; then
            echo -e "${RED}wellknown-as-fixture exited during startup${NC}" >&2; cat "$log" >&2; exit 1
        fi
        sleep 0.5; waited=$((waited + 1))
    done
    if ! port_in_use "$WELLKNOWN_AS_PORT"; then
        echo -e "${RED}wellknown-as-fixture did not become ready${NC}" >&2; cat "$log" >&2; kill "$pid" 2>/dev/null; exit 1
    fi
    echo -e "${GREEN}wellknown-as-fixture ready on :$WELLKNOWN_AS_PORT${NC}" >&2
    echo "$pid"
}

write_config() {
    local dir="$1"
    local chaos_tls_ca_escaped=""
    chaos_tls_ca_escaped="$(node -e 'fetch("http://127.0.0.1:" + process.argv[1] + "/control").then(r => r.json()).then(b => process.stdout.write(JSON.stringify(b.tls_cert_pem || "").slice(1, -1)))' "$CHAOS_PORT")"
    cat > "$dir/config.json" <<EOF
{
  "\$schema": "https://www.getbifrost.ai/schema",
  "client": {
    "drop_excess_requests": false,
    "initial_pool_size": 50,
    "allowed_origins": ["*"],
    "enable_logging": true,
    "enforce_auth_on_inference": false,
    "max_request_body_size_mb": 100,
    "mcp_oauth_private_allowlist": ["127.0.0.1"],
    "bifrost_url": "http://127.0.0.1:$PORT"
  },
  "config_store": { "enabled": true, "type": "sqlite", "config": { "path": "$dir/config.db" } },
  "logs_store": { "enabled": true, "type": "sqlite", "config": { "path": "$dir/logs.db" } },
  "vector_store": { "enabled": true, "type": "chromem", "config": {} },
  "mcp": { "client_configs": [
    { "client_id": "adm30-p", "name": "adm30_p", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/adm30/mcp", "auth_type": "oauth", "tools_to_execute": ["*"] },
    { "client_id": "adm35-p", "name": "adm35_p", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/adm35/mcp", "auth_type": "oauth", "tools_to_execute": ["*"] },
    { "client_id": "adm37-p", "name": "adm37_p", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/adm37/mcp", "auth_type": "oauth", "tools_to_execute": ["*"] },
    { "client_id": "adm43-p", "name": "adm43_p", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/adm43/mcp", "auth_type": "oauth", "needs_session_stickiness": true, "tools_to_execute": ["*"] },
    { "client_id": "adm45-h", "name": "adm45_h", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/adm45/mcp", "auth_type": "per_user_headers", "per_user_header_keys": ["x-key"], "tools_to_execute": ["*"] },
    { "client_id": "adm68-h", "name": "adm68_h", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/adm68/mcp", "auth_type": "per_user_headers", "per_user_header_keys": ["x-key"], "tools_to_execute": ["*"] },
    { "client_id": "adm86-h", "name": "adm86_h", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/adm86h/mcp", "auth_type": "per_user_headers", "per_user_header_keys": ["x-key"], "tool_sync_interval": "5s", "tools_to_execute": ["*"] },
    { "client_id": "adm86-o", "name": "adm86_o", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/adm86o/mcp", "auth_type": "per_user_oauth", "tool_sync_interval": "5s", "tools_to_execute": ["*"] },
    { "client_id": "adm86-c", "name": "adm86_c", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/adm86h/mcp", "auth_type": "headers", "headers": { "x-key": "good" }, "tool_sync_interval": "5s", "tools_to_execute": ["*"] },
    { "client_id": "adm85-h", "name": "adm85_h", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/adm85/mcp", "auth_type": "per_user_headers", "per_user_header_keys": ["x-key"], "tools_to_execute": ["*"] },
    { "client_id": "adm93-h", "name": "adm93_h", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/adm93/mcp", "auth_type": "per_user_headers", "per_user_header_keys": ["X-Key"], "tool_sync_interval": "5s", "tools_to_execute": ["*"] },
    { "client_id": "auth47-t", "name": "auth47_t", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/auth47/mcp", "auth_type": "token_exchange", "token_exchange": { "audience": "auth47" }, "tools_to_execute": ["*"] },
    { "client_id": "auth66-b", "name": "auth66_b", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/auth66/mcp", "auth_type": "client_credentials", "client_credentials": { "client_id": "B1", "client_secret": "SB1", "token_url": "http://127.0.0.1:$CHAOS_PORT/s/auth66/as/token" }, "tools_to_execute": ["*"] },
    { "client_id": "pud10-h", "name": "pud10_h", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/pud10/mcp", "auth_type": "per_user_headers", "per_user_header_keys": ["x-api-key"], "per_user_discovery": true, "tools_to_execute": ["*"] },
    { "client_id": "pud10-x", "name": "pud10_x", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/pud10/mcp", "auth_type": "headers", "headers": { "X-Api-Key": "admin-key" }, "per_user_discovery": true, "tools_to_execute": ["*"] },
    { "client_id": "pud11-p", "name": "pud11_p", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/pud11p/mcp", "auth_type": "per_user_headers", "per_user_header_keys": ["x-api-key"], "per_user_discovery": true, "tools_to_execute": ["*"] },
    { "client_id": "set35-c", "name": "set35_c", "endpoint_slug": "set35", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/set35/mcp", "auth_type": "none", "tool_sync_interval": "5s", "tools_to_execute": ["*"], "is_code_mode_client": true, "server_type_on_slug": "disabled" },
    { "client_id": "set36-d", "name": "set36_d", "description": "SET-36 boot description", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/set36/mcp", "auth_type": "none", "tools_to_execute": [] },
    { "client_id": "set37-c", "name": "set37_c", "description": "SET-37 boot description", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/set37/mcp", "auth_type": "none", "tool_sync_interval": "5s", "tools_to_execute": ["*"], "is_code_mode_client": true },
    { "client_id": "pud68-o", "name": "pud68_o", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/pud68/mcp", "auth_type": "per_user_oauth", "per_user_discovery": true, "tools_to_execute": ["*"] },
    { "client_id": "auth75-h", "name": "auth75h", "connection_type": "http", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/auth75/mcp", "auth_type": "aws_sigv4", "aws_sigv4": { "region": "us-west-1" }, "tools_to_execute": [] },
    { "client_id": "auth75-s", "name": "auth75s", "connection_type": "sse", "connection_string": "http://127.0.0.1:$CHAOS_PORT/s/auth75/sse", "auth_type": "aws_sigv4", "aws_sigv4": { "region": "us-west-1" }, "tools_to_execute": [] },
    { "client_id": "auth75-o", "name": "auth75o", "connection_type": "openapi", "openapi_config": { "spec_file": "auth75-pets.json", "base_url": "http://127.0.0.1:$CHAOS_PORT/s/auth75o/rest" }, "auth_type": "aws_sigv4", "aws_sigv4": { "region": "us-west-1", "service": "execute-api" }, "tools_to_execute": [] },
    { "client_id": "auth80-p", "name": "auth80_p", "connection_type": "http", "connection_string": "https://127.0.0.1:$CHAOS_TLS_PORT/s/auth80/mcp", "auth_type": "oauth", "tls_config": { "ca_cert_pem": "$chaos_tls_ca_escaped" }, "tools_to_execute": ["*"] },
    { "client_id": "auth83-b", "name": "auth83_b", "connection_type": "http", "connection_string": "https://127.0.0.1:$CHAOS_TLS_PORT/s/auth83/mcp", "auth_type": "client_credentials", "client_credentials": { "client_id": "B1", "client_secret": "SB1" }, "tls_config": { "ca_cert_pem": "$chaos_tls_ca_escaped" }, "tools_to_execute": [] },
    { "client_id": "auth81-b", "name": "auth81_b", "connection_type": "http", "connection_string": "https://127.0.0.1:$CHAOS_TLS_PORT/s/auth81/mcp", "auth_type": "client_credentials", "client_credentials": { "client_id": "B1", "client_secret": "SB1", "token_url": "https://127.0.0.1:$CHAOS_TLS_PORT/s/auth81/as/token" }, "tls_config": { "ca_cert_pem": "$chaos_tls_ca_escaped" }, "tools_to_execute": ["*"] }
  ] },
  "providers": {
    "openai": { "keys": [{ "name": "openai-mock", "value": "sk-mock", "models": ["*"], "weight": 1 }],
      "network_config": { "base_url": "http://127.0.0.1:$CHAOS_PORT/s/llm/llm/openai", "max_retries": 0, "default_request_timeout_in_seconds": 30 } },
    "anthropic": { "keys": [{ "name": "anthropic-mock", "value": "sk-ant-mock", "models": ["*"], "weight": 1 }],
      "network_config": { "base_url": "http://127.0.0.1:$CHAOS_PORT/s/llm/llm/anthropic", "max_retries": 0, "default_request_timeout_in_seconds": 30 } },
    "gemini": { "keys": [{ "name": "gemini-mock", "value": "mock-gemini-key", "models": ["*"], "weight": 1 }],
      "network_config": { "base_url": "http://127.0.0.1:$CHAOS_PORT/s/llm/llm/genai/v1beta", "max_retries": 0, "default_request_timeout_in_seconds": 30 } }
  },
  "framework": { "pricing": {
    "mcp_library_url": "http://127.0.0.1:$CHAOS_PORT/s/library/rest/catalog.json",
    "pricing_url": "http://127.0.0.1:$CHAOS_PORT/s/llm/rest/pricing.json",
    "model_parameters_url": "http://127.0.0.1:$CHAOS_PORT/s/llm/rest/model-parameters.json"
  } }
}
EOF
    # AUTH-75's boot-declared OpenAPI client reads its document from a file beside config.json.
    cat > "$dir/auth75-pets.json" <<'PETS'
{"openapi":"3.0.3","info":{"title":"Pets","version":"1.0.0"},"paths":{"/pets":{"get":{"operationId":"listPets","parameters":[{"name":"limit","in":"query","schema":{"type":"integer"}}],"responses":{"200":{"description":"ok"}}},"post":{"operationId":"createPet","requestBody":{"required":true,"content":{"application/json":{"schema":{"type":"object","properties":{"name":{"type":"string"}}}}}},"responses":{"201":{"description":"created"}}}},"/pets/{petId}":{"get":{"operationId":"getPetById","parameters":[{"name":"petId","in":"path","required":true,"schema":{"type":"string"}}],"responses":{"200":{"description":"ok"}}}}}}
PETS
}

start_bifrost() {
    if [ -z "$SERVER_DIR" ]; then
        SERVER_DIR="$(mktemp -d)"
        write_config "$SERVER_DIR"
    fi
    local log="$SERVER_DIR/server.log"
    # Clear any previous readiness line before the background process gets scheduled.
    : > "$log"
    # The setup token is what lets enable_dashboard_auth create the first admin account.
    # SET-23 reads a header value from this variable; MCP_E2E_UNSET_KEY stays unset.
    # The admin password and setup token are well-known test values, so the server must not
    # inherit a wider BIFROST_HOST (such as 0.0.0.0) from the caller's environment.
    # AUTH-67: the default AWS credential chain is the fleet's fake account (Pod Identity and STS), never the caller's.
    AWS_ACCESS_KEY_ID="" AWS_SECRET_ACCESS_KEY="" AWS_ACCESS_KEY="" AWS_SECRET_KEY="" AWS_SESSION_TOKEN="" AWS_PROFILE="" AWS_ROLE_ARN="" AWS_WEB_IDENTITY_TOKEN_FILE="" \
    AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null AWS_EC2_METADATA_DISABLED=true \
    AWS_CONTAINER_CREDENTIALS_RELATIVE_URI="" AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE="" \
    AWS_CONTAINER_CREDENTIALS_FULL_URI="http://127.0.0.1:$CHAOS_PORT/aws/credentials" AWS_CONTAINER_AUTHORIZATION_TOKEN="chaos-pod-identity" \
    AWS_ENDPOINT_URL_STS="http://127.0.0.1:$CHAOS_PORT/aws/sts" AWS_IGNORE_CONFIGURED_ENDPOINT_URLS=false \
    MCP_E2E_HEADER_KEY="mcp-e2e-header-key" BIFROST_SETUP_TOKEN="$SETUP_TOKEN" BIFROST_HARNESS_CLIENT_METADATA_PRIVATE_ALLOWLIST="127.0.0.1" BIFROST_HARNESS_OAUTH_HOSTS="private.proxy.test=127.0.0.1,chaos.proxy.test=,blocked.proxy.test=,dark.proxy.test=,doc.proxy.test=" "$BIFROST_BINARY" --app-dir "$SERVER_DIR" --host 127.0.0.1 --port "$PORT" --log-level info > "$log" 2>&1 &
    SERVER_PID=$!
    local elapsed=0
    while [ $elapsed -lt 60 ]; do
        grep -q "successfully started bifrost" "$log" 2>/dev/null && break
        if ! kill -0 "$SERVER_PID" 2>/dev/null; then
            echo -e "${RED}Server exited before becoming ready${NC}"; cat "$log"; exit 1
        fi
        sleep 1; elapsed=$((elapsed + 1))
    done
    if [ $elapsed -ge 60 ]; then
        echo -e "${RED}Server did not start within 60s${NC}"; cat "$log"; exit 1
    fi
    cp "$log" "$API_DIR/$REPORT_DIR/server-boot.log"
    echo -e "${GREEN}Bifrost ready on :$PORT${NC}"
}

# enable_dashboard_auth creates the admin account and turns dashboard auth on,
# so every test runs against a server that requires admin credentials.
enable_dashboard_auth() {
    BIFROST_E2E_BASE_URL="http://localhost:$PORT" \
        BIFROST_E2E_SETUP_TOKEN="$SETUP_TOKEN" \
        BIFROST_E2E_ADMIN_USERNAME="$ADMIN_USERNAME" \
        BIFROST_E2E_ADMIN_PASSWORD="$ADMIN_PASSWORD" \
        node "$API_DIR/runners/set-auth-config.mjs" enable || {
            echo -e "${RED}Error: could not enable dashboard auth${NC}"; exit 1; }
}

start_chaos
INPUT_PID=$(start_example_server input-required-server "$INPUT_PORT") || exit 1
APPS_PID=$(start_example_server apps-server "$APPS_PORT") || exit 1
WELLKNOWN_AS_PID=$(start_wellknown_as) || exit 1
start_bifrost
enable_dashboard_auth
# AUTH-83 needs an existing SQLite row, with TLS omitted from the next file config.
# Keep the fleet and its certificate alive across the two Bifrost processes.
if [ -z "${TESTS:-}" ] || [[ ",${TESTS}," =~ ,[[:space:]]*AUTH-83[[:space:]]*, ]]; then
    node --input-type=module - "$PORT" "$ADMIN_USERNAME" "$ADMIN_PASSWORD" <<'WAIT'
const port = process.argv[2];
let ready = false;
for (let i = 0; i < 80; i++) {
    const response = await fetch(`http://127.0.0.1:${port}/api/mcp/clients?server=auth83-b`, {headers: {Authorization: "Basic " + Buffer.from(process.argv[3] + ":" + process.argv[4]).toString("base64")}});
    if (!response.ok) throw new Error(`AUTH-83 initial read: ${response.status}`);
    const data = await response.json();
    if (data.clients?.some(c => c.config.client_id === "auth83-b" && c.state === "healthy")) { ready = true; break; }
    await new Promise(resolve => setTimeout(resolve, 250));
}
if (!ready) throw new Error("AUTH-83 initial TLS client never became healthy");
WAIT
    kill "$SERVER_PID"
    wait "$SERVER_PID" || true
    cp "$SERVER_DIR/server.log" "$API_DIR/$REPORT_DIR/auth83-first-boot.log"
    node --input-type=module - "$SERVER_DIR/config.json" <<'RELOAD'
import fs from "node:fs";
const file = process.argv[2], config = JSON.parse(fs.readFileSync(file, "utf8"));
const client = config.mcp.client_configs.find(c => c.client_id === "auth83-b");
if (!client?.tls_config || client.client_credentials.token_url) throw new Error("AUTH-83 requires a CA and boot discovery");
delete client.tls_config;
client.description = "reloaded without tls_config";
fs.writeFileSync(file, JSON.stringify(config));
RELOAD
    start_bifrost
fi
node --input-type=module - "$PORT" "$ADMIN_USERNAME" "$ADMIN_PASSWORD" <<'POLICY'
const origin = "http://127.0.0.1:" + process.argv[2];
const headers = {Authorization: "Basic " + Buffer.from(process.argv[3] + ":" + process.argv[4]).toString("base64"), "Content-Type": "application/json"};
const response = await fetch(origin + "/api/config", {headers});
if (!response.ok) throw new Error(`read policy: ${response.status}`);
const data = await response.json();
const config = data.client_config || data;
config.mcp_oauth_private_allowlist = [];
const update = await fetch(origin + "/api/config", {method: "PUT", headers, body: JSON.stringify({client_config: config})});
if (!update.ok) throw new Error(`restore policy: ${update.status}: ${await update.text()}`);
POLICY

ADMIN_AUTH_HEADER="Basic $(printf '%s:%s' "$ADMIN_USERNAME" "$ADMIN_PASSWORD" | base64 | tr -d '\n')"

cmd=(newman run "$COLLECTION"
    --env-var "base_url=http://localhost:$PORT"
    --env-var "admin_auth_header=$ADMIN_AUTH_HEADER"
    --env-var "chaos_url=http://127.0.0.1:$CHAOS_PORT"
    --env-var "chaos_bin=$CHAOS_DIR/mcpchaos"
    --env-var "input_url=http://127.0.0.1:$INPUT_PORT"
    --env-var "apps_url=http://127.0.0.1:$APPS_PORT"
    --env-var "wellknown_as_url=http://127.0.0.1:$WELLKNOWN_AS_PORT"
    --env-var "setup_token=$SETUP_TOKEN"
    --timeout-script 60000 --timeout-request 120000
    -r "$REPORTERS")
[ -n "$FOLDER" ] && cmd+=(--folder "$FOLDER")
[[ "$REPORTERS" == *"html"* ]] && cmd+=(--reporter-html-export "${REPORT_DIR}/report.html")
[[ "$REPORTERS" == *"json"* ]] && cmd+=(--reporter-json-export "${REPORT_DIR}/report.json")
[ -n "$VERBOSE" ] && cmd+=("$VERBOSE")
[ -n "$BAIL" ] && cmd+=("$BAIL")

set +e
"${cmd[@]}"
EXIT_CODE=$?
set -e

echo ""
if [ $EXIT_CODE -eq 0 ]; then
    echo -e "${GREEN}✓ All MCP harness tests passed!${NC}"
else
    echo -e "${RED}✗ Some MCP harness tests failed${NC}"
    cp "$SERVER_DIR/server.log" "$API_DIR/$REPORT_DIR/server.log" 2>/dev/null || true
    echo -e "Server log saved to: ${YELLOW}$REPORT_DIR/server.log${NC}"
fi

exit $EXIT_CODE
