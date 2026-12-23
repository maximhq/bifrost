#!/bin/bash

# Bifrost Relay Harness Newman Test Runner
#
# Runs collections/relay-harness.json against a Bifrost loaded with the harness-relay-* relays.
# The collection is generated from runners/build-relay-harness.mjs at the start of each run and is
# not committed; FOLDERS="Access|Routing" generates only the folders whose names start with those.
#
# Every relay points at the local upstream fixture (runners/relay-upstream-fixture.mjs), started
# here unless one already answers on the fixture port, so no third party is called.
#
# By default the runner boots its own server from --binary: a throwaway app dir holding the shared
# profile (tests/integrations/python/config.json) with its stores moved into that dir, no vector
# store, and its relays pointed at the fixture port. No case calls a provider. RELAY_E2E_HEADER is
# set for the relay whose extra header reads it. --base-url runs against a gateway that is already
# up instead; it must have loaded the same relays and RELAY_E2E_HEADER.
#
# Folders run in order and share counters and logs, so run the whole collection or one folder at a time.

set -e

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
API_DIR="$(cd "$SCRIPT_DIR/../.." && pwd)"
REPO_ROOT="$(cd "$API_DIR/../../.." && pwd)"
cd "$API_DIR"

COLLECTION="collections/relay-harness.json"
REPORT_DIR="newman-reports/relay-harness"
PROFILE="$REPO_ROOT/tests/integrations/python/config.json"

GREEN='\033[0;32m'
YELLOW='\033[1;33m'
RED='\033[0;31m'
NC='\033[0m'

BIFROST_BINARY=""
BASE_URL=""
PORT="8794"
FIXTURE_PORT="8783"
FOLDER=""
REPORTERS="cli"
VERBOSE=""
BAIL=""

# The token /api calls carry. A booted server takes the profile's; --base-url reads BIFROST_SETUP_TOKEN.
SETUP_TOKEN="${BIFROST_SETUP_TOKEN:-bifrost-e2e-setup-token}"
# Fixed, non-secret value one relay's extra header reads through env.RELAY_E2E_HEADER, which the cases assert.
RELAY_E2E_HEADER_VALUE="relay-e2e-header-value"

while [[ $# -gt 0 ]]; do
    case "$1" in
        --binary) BIFROST_BINARY="$2"; shift 2 ;;
        --base-url) BASE_URL="$2"; shift 2 ;;
        --port) PORT="$2"; shift 2 ;;
        --fixture-port) FIXTURE_PORT="$2"; shift 2 ;;
        --folder) FOLDER="$2"; shift 2 ;;
        --html) REPORTERS="${REPORTERS},html"; shift ;;
        --json) REPORTERS="${REPORTERS},json"; shift ;;
        --verbose) VERBOSE="--verbose"; shift ;;
        --bail) BAIL="--bail"; shift ;;
        --help)
            echo "Usage: $0 --binary <path-to-bifrost-http> [OPTIONS]"
            echo "       $0 --base-url <url> [OPTIONS]"
            echo ""
            echo "Options:"
            echo "  --binary <path>     Path to a built bifrost-http binary to boot"
            echo "  --base-url <url>    Run against a gateway that is already up instead of booting one"
            echo "  --port <port>       Port to boot the server on (default: 8794)"
            echo "  --fixture-port <p>  Port for the relay upstream fixture (default: 8783)"
            echo "  --folder <name>     Run only this collection folder or request (e.g. \"Access: relay grants on virtual keys\")"
            echo "  --html              Generate HTML report"
            echo "  --json              Generate JSON report"
            echo "  --verbose           Show detailed Newman output"
            echo "  --bail              Stop on first failure"
            echo "  --help              Show this help message"
            exit 0 ;;
        *) echo -e "${RED}Unknown option: $1${NC}"; exit 1 ;;
    esac
done

echo -e "${GREEN}==============================================${NC}"
echo -e "${GREEN}Bifrost Relay Harness Test Runner${NC}"
echo -e "${GREEN}==============================================${NC}"
echo ""

if ! command -v newman &>/dev/null; then
    echo -e "${RED}Error: Newman is not installed${NC}"
    echo "Install it with: npm install -g newman"
    exit 1
fi
if ! command -v node &>/dev/null; then
    echo -e "${RED}Error: node is required to generate the collection and run the fixture${NC}"
    exit 1
fi
if [ -z "$BASE_URL" ] && { [ -z "$BIFROST_BINARY" ] || [ ! -x "$BIFROST_BINARY" ]; }; then
    echo -e "${RED}Error: --binary must point to an executable bifrost-http binary (or pass --base-url)${NC}"
    exit 1
fi
if ! node runners/build-relay-harness.mjs --out "$COLLECTION" --fixture-port "$FIXTURE_PORT" > /dev/null; then
    echo -e "${RED}Error: could not generate $COLLECTION from runners/build-relay-harness.mjs${NC}"
    exit 1
fi

mkdir -p "$REPORT_DIR"

SERVER_PID=""
SERVER_DIR=""
FIXTURE_PID=""

cleanup() {
    for pid in "$SERVER_PID" "$FIXTURE_PID"; do
        if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
            kill "$pid" 2>/dev/null || true
            wait "$pid" 2>/dev/null || true
        fi
    done
    [ -n "$SERVER_DIR" ] && rm -rf "$SERVER_DIR"
}
trap cleanup EXIT

port_in_use() {
    (command -v nc &>/dev/null && nc -z 127.0.0.1 "$1" 2>/dev/null) \
        || (echo >/dev/tcp/127.0.0.1/"$1") 2>/dev/null
}

# fixture_answers reports whether the relay upstream fixture is what listens on the fixture port.
fixture_answers() {
    curl -fsS --noproxy '*' --max-time 2 "http://127.0.0.1:$FIXTURE_PORT/__relay/health" 2>/dev/null | grep -q '"fixture":"relay-upstream"'
}

if [ -z "$BASE_URL" ]; then
    if port_in_use "$PORT"; then
        echo -e "${RED}Error: port $PORT is already in use; pass --port to use another${NC}"
        exit 1
    fi
    if [[ "$PORT" == "$FIXTURE_PORT" ]]; then
        echo -e "${RED}Error: --port and --fixture-port must differ${NC}"
        exit 1
    fi
fi

# start_fixture starts the relay upstream fixture, or reuses one already on the fixture port.
start_fixture() {
    if fixture_answers; then
        echo -e "${GREEN}Relay upstream fixture already listening on :$FIXTURE_PORT${NC}"
        return
    fi
    if port_in_use "$FIXTURE_PORT"; then
        echo -e "${RED}Error: port $FIXTURE_PORT is taken by something other than the relay upstream fixture; pass --fixture-port${NC}"
        exit 1
    fi
    local log="$API_DIR/$REPORT_DIR/relay-upstream-fixture.log"
    RELAY_UPSTREAM_FIXTURE_PORT="$FIXTURE_PORT" node "$API_DIR/runners/relay-upstream-fixture.mjs" > "$log" 2>&1 &
    FIXTURE_PID=$!
    local waited=0
    while [ $waited -lt 40 ]; do
        fixture_answers && break
        if ! kill -0 "$FIXTURE_PID" 2>/dev/null; then
            echo -e "${RED}relay-upstream-fixture exited during startup${NC}"; cat "$log"; exit 1
        fi
        sleep 0.25; waited=$((waited + 1))
    done
    if ! fixture_answers; then
        echo -e "${RED}relay-upstream-fixture did not become ready${NC}"; cat "$log"; exit 1
    fi
    echo -e "${GREEN}Relay upstream fixture ready on :$FIXTURE_PORT${NC}"
}

# write_config copies the shared profile into dir, keeping what the relay cases use.
write_config() {
    node - "$PROFILE" "$1" "$FIXTURE_PORT" <<'EOF'
const fs = require("fs");
const [profile, dir, port] = process.argv.slice(2);
const c = JSON.parse(fs.readFileSync(profile, "utf8"));
// The vector store needs a server of its own; nothing here uses it.
delete c.vector_store;
c.config_store.config.path = dir + "/config.db";
c.logs_store.config.path = dir + "/logs.db";
c.relays = (c.relays || []).map((r) => ({ ...r, base_url: r.base_url.replace("127.0.0.1:8783", "127.0.0.1:" + port) }));
fs.writeFileSync(dir + "/config.json", JSON.stringify(c, null, 2));
EOF
}

start_bifrost() {
    SERVER_DIR="$(mktemp -d)"
    write_config "$SERVER_DIR"
    local log="$SERVER_DIR/server.log"
    SETUP_TOKEN="$(node -e 'console.log(JSON.parse(require("fs").readFileSync(process.argv[1], "utf8")).setup_token)' "$PROFILE")"
    # The setup token is a well-known test value, so the server must not inherit a wider
    # BIFROST_HOST (such as 0.0.0.0) from the caller's environment.
    RELAY_E2E_HEADER="$RELAY_E2E_HEADER_VALUE" BIFROST_SETUP_TOKEN="$SETUP_TOKEN" "$BIFROST_BINARY" --app-dir "$SERVER_DIR" --host 127.0.0.1 --port "$PORT" --log-level info > "$log" 2>&1 &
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
    BASE_URL="http://localhost:$PORT"
    echo -e "${GREEN}Bifrost ready on :$PORT${NC}"
}

start_fixture
if [ -z "$BASE_URL" ]; then
    start_bifrost
elif ! curl -fsS --noproxy '*' --max-time 5 "$BASE_URL/health" > /dev/null; then
    echo -e "${RED}Error: no gateway answers on $BASE_URL${NC}"
    exit 1
fi

# Credentials reach newman through ../lib/newman-env.mjs exec, which reads them on
# stdin and hands them over in a private environment file (merged over any -e
# file), never on a command line any local user can read, and cleans every report
# newman exports before publishing it 0600.
private_pairs=("secret:setupToken=$SETUP_TOKEN")
cmd=(newman run "$COLLECTION"
    --env-var "baseUrl=$BASE_URL"
    -r "$REPORTERS")
[ -n "$FOLDER" ] && cmd+=(--folder "$FOLDER")
[[ "$REPORTERS" == *"html"* ]] && cmd+=(--reporter-html-export "${REPORT_DIR}/report.html")
[[ "$REPORTERS" == *"json"* ]] && cmd+=(--reporter-json-export "${REPORT_DIR}/report.json")
[ -n "$VERBOSE" ] && cmd+=("$VERBOSE")
[ -n "$BAIL" ] && cmd+=("$BAIL")

set +e
printf '%s\0' "${private_pairs[@]}" | node "$SCRIPT_DIR/../lib/newman-env.mjs" exec -- "${cmd[@]}"
EXIT_CODE=$?
set -e

echo ""
if [ $EXIT_CODE -eq 0 ]; then
    echo -e "${GREEN}✓ All relay harness tests passed!${NC}"
else
    echo -e "${RED}✗ Some relay harness tests failed${NC}"
    if [ -n "$SERVER_DIR" ]; then
        cp "$SERVER_DIR/server.log" "$API_DIR/$REPORT_DIR/server.log" 2>/dev/null || true
        echo -e "Server log saved to: ${YELLOW}$REPORT_DIR/server.log${NC}"
    fi
fi

exit $EXIT_CODE
