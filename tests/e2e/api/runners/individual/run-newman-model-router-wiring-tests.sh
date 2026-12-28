#!/usr/bin/env bash

# Bifrost Model Router Wiring Tests
#
# Runs collections/bifrost-model-router-wiring.postman_collection.json. The collection is generated
# from runners/build-model-router-wiring.mjs at the start of each run and is not committed.
# Every upstream, the classifiers included, is
# runners/provider-error-fixture.mjs, which this runner starts, so the run needs no provider
# credentials.
#
# With --binary it also checks how the gateway boots from config.json: a file that still declares
# routing rules, the Complexity Router settings or a model router's tier_boundaries is refused with
# the migration command, and model routers declared in the file are loaded and route: a conditional
# router whose routing leaves enabled out is on.
#
# The collection starts by deleting every provider, as the other wiring collections do, so it needs
# an instance nothing else has configured: with --binary the runner boots a clean one for the run;
# without it, it runs against BIFROST_BASE_URL, else the environment file's base_url.
#
# Usage: run-newman-model-router-wiring-tests.sh [--binary <bifrost-http> [--port <port>]] [--fixture-port <port>]

set -e
set -o pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
API_DIR="$(cd "$SCRIPT_DIR/../.." && pwd)"
CALLER_DIR="$PWD"
cd "$API_DIR"

COLLECTION="collections/bifrost-model-router-wiring.postman_collection.json"
ENVIRONMENT="bifrost-v1.postman_environment.json"
REPORT_DIR="newman-reports/model-router-wiring"
FIXTURE="$API_DIR/runners/provider-error-fixture.mjs"
NEWMAN="${NEWMAN:-newman}"

GREEN='\033[0;32m'
YELLOW='\033[1;33m'
RED='\033[0;31m'
NC='\033[0m'

BIFROST_BINARY=""
PORT="8096"
FIXTURE_PORT="8797"

while [ $# -gt 0 ]; do
    case "$1" in
        --binary) BIFROST_BINARY="$2"; shift 2 ;;
        --port) PORT="$2"; shift 2 ;;
        --fixture-port) FIXTURE_PORT="$2"; shift 2 ;;
        -h|--help)
            echo "Usage: $0 [--binary <bifrost-http> [--port <port>]] [--fixture-port <port>]"
            echo "  --binary <path>        Boot a clean server from this binary for the run"
            echo "  --port <port>          Port for that server (default: 8096)"
            echo "  --fixture-port <port>  Port for the upstream fixture (default: 8797)"
            exit 0 ;;
        *) echo -e "${RED}Unknown option: $1${NC}" >&2; exit 1 ;;
    esac
done

if [ -n "$BIFROST_BINARY" ] && [[ "$BIFROST_BINARY" != /* ]]; then
    BIFROST_BINARY="$CALLER_DIR/$BIFROST_BINARY"
fi

# The run id ends every router id, which is at most 255 characters, and the collection puts router
# ids unencoded in request paths, so the seed that starts the run id is short and uses only letters,
# digits, '-' and '_'. The generator test pins the longest router id with a seed of MAX_SEED_PREFIX
# characters.
MAX_SEED_PREFIX=9
if [ -n "${e2e_seed_prefix:-}" ] && { [ "${#e2e_seed_prefix}" -gt "$MAX_SEED_PREFIX" ] || [[ ! "$e2e_seed_prefix" =~ ^[A-Za-z0-9_-]+$ ]]; }; then
    echo -e "${RED}e2e_seed_prefix must be at most $MAX_SEED_PREFIX letters, digits, '-' and '_': router ids hold the run id and go unencoded in request paths${NC}" >&2
    exit 2
fi

echo -e "${GREEN}========================================${NC}"
echo -e "${GREEN}Bifrost Model Router Wiring Tests${NC}"
echo -e "${GREEN}========================================${NC}"
echo ""

if ! command -v "${NEWMAN%% *}" &> /dev/null; then
    echo -e "${RED}Error: Newman is not installed${NC}"
    echo "Install it with: npm install -g newman newman-reporter-htmlextra"
    exit 1
fi
if ! node runners/build-model-router-wiring.mjs --out "$COLLECTION" > /dev/null; then
    echo -e "${RED}Error: could not generate $COLLECTION from runners/build-model-router-wiring.mjs${NC}"
    exit 1
fi

ENV_FLAG=()
if [ -f "$ENVIRONMENT" ]; then
    ENV_FLAG=(-e "$ENVIRONMENT")
else
    echo -e "${YELLOW}Warning: Environment file not found: $ENVIRONMENT (using collection variables only)${NC}"
fi

mkdir -p "$REPORT_DIR"

port_in_use() {
    (echo >"/dev/tcp/127.0.0.1/$1") 2>/dev/null
}

FIXTURE_PID=""
BOOT_PID=""
cleanup_processes() {
    [ -n "$BOOT_PID" ] && kill "$BOOT_PID" 2>/dev/null || true
    [ -n "$FIXTURE_PID" ] && kill "$FIXTURE_PID" 2>/dev/null || true
}

if port_in_use "$FIXTURE_PORT"; then
    echo -e "${RED}Error: fixture port $FIXTURE_PORT is already in use; pass --fixture-port${NC}" >&2
    exit 1
fi
PROVIDER_ERROR_FIXTURE_PORT="$FIXTURE_PORT" node "$FIXTURE" > "$API_DIR/$REPORT_DIR/fixture.log" 2>&1 &
FIXTURE_PID=$!
trap cleanup_processes EXIT
waited=0
until port_in_use "$FIXTURE_PORT"; do
    if ! kill -0 "$FIXTURE_PID" 2>/dev/null || [ $waited -ge 40 ]; then
        echo -e "${RED}The upstream fixture did not start${NC}" >&2
        cat "$API_DIR/$REPORT_DIR/fixture.log" >&2
        exit 1
    fi
    sleep 0.5; waited=$((waited + 1))
done
FIXTURE_URL="http://127.0.0.1:$FIXTURE_PORT"
echo -e "Fixture:    ${YELLOW}$FIXTURE_URL${NC}"

# boot_from_config boots the binary from a config.json written into a fresh app dir and waits until it
# is ready or exits. It sets BOOT_DIR, and BOOT_EXITED=1 when the process stopped by itself.
boot_from_config() {
    local config="$1" port="$2" elapsed=0
    BOOT_DIR="$(mktemp -d)"
    BOOT_EXITED=0
    printf '%s\n' "$config" > "$BOOT_DIR/config.json"
    BIFROST_SETUP_TOKEN="${BIFROST_SETUP_TOKEN:-bifrost-e2e-setup-token}" "$BIFROST_BINARY" --app-dir "$BOOT_DIR" --port "$port" --log-level info > "$BOOT_DIR/server.log" 2>&1 &
    BOOT_PID=$!
    until grep -q "successfully started bifrost" "$BOOT_DIR/server.log" 2>/dev/null; do
        if ! kill -0 "$BOOT_PID" 2>/dev/null; then
            BOOT_EXITED=1
            BOOT_PID=""
            return 0
        fi
        if [ $elapsed -ge 90 ]; then
            echo -e "${RED}bifrost did not start within 90s${NC}" >&2
            cat "$BOOT_DIR/server.log" >&2
            return 1
        fi
        sleep 1; elapsed=$((elapsed + 1))
    done
}

stop_boot() {
    if [ -n "$BOOT_PID" ]; then
        kill "$BOOT_PID" 2>/dev/null || true
        wait "$BOOT_PID" 2>/dev/null || true
        BOOT_PID=""
    fi
}

stores_json() {
    printf '"config_store": { "enabled": true, "type": "sqlite", "config": { "path": "%s/config.db" } }, "logs_store": { "enabled": true, "type": "sqlite", "config": { "path": "%s/logs.db" } }' "$1" "$1"
}

# datasheets_json points a booted gateway at the fixture's pricing and model-parameters datasheets,
# which a fresh one downloads before it starts, so the boot checks need no network.
datasheets_json() {
    printf '"framework": { "pricing": { "pricing_url": "%s/pricing.json", "model_parameters_url": "%s/model-parameters.json" } }' "$FIXTURE_URL" "$FIXTURE_URL"
}

if [ -n "$BIFROST_BINARY" ]; then
    echo ""
    echo -e "${GREEN}Boot checks${NC}"

    # A config.json that still declares routing rules, the Complexity Router settings or a model
    # router's tier_boundaries is refused at boot: v3.0.0 removed them, and the error names each and
    # gives the migration command.
    refused_dir="$(mktemp -d)"
    boot_from_config "{
  \"client\": { \"enable_logging\": true, \"enforce_auth_on_inference\": false },
  $(stores_json "$refused_dir"),
  $(datasheets_json),
  \"governance\": {
    \"roles\": [{\"name\": \"editor\", \"permissions\": [{\"resource\": \"RoutingRules\", \"operation\": \"View\"}]}],
    \"routing_rules\": [ { \"id\": \"old-rule\", \"name\": \"Old rule\", \"cel_expression\": \"true\", \"targets\": [ { \"provider\": \"openai\", \"model\": \"gpt-4o-mini\", \"weight\": 1 } ] } ],
    \"complexity_analyzer_config\": { \"keywords\": { \"simple_keywords\": [\"hi\"], \"medium_keywords\": [\"build\"], \"complex_keywords\": [\"design a system\"] } }
  },
  \"model_routers\": [ { \"id\": \"old-router\", \"name\": \"Old router\", \"keywords\": { \"simple_keywords\": [\"hi\"], \"medium_keywords\": [\"build\"], \"complex_keywords\": [\"design a system\"] }, \"tier_boundaries\": { \"simple_medium\": 0.2, \"medium_complex\": 0.4 } } ]
}" "$PORT"
    if [ "$BOOT_EXITED" != "1" ] \
        || ! grep -q 'declares governance.routing_rules, governance.complexity_analyzer_config, RoutingRules in governance.roles\[0\] and tier_boundaries on model router .*old-router.*, which v3.0.0 removed' "$BOOT_DIR/server.log" \
        || ! grep -q "To update config.json, run: npx @maximhq/bifrost-migration-cli routers --config" "$BOOT_DIR/server.log"; then
        stop_boot
        echo -e "${RED}FAIL: a config.json with governance.routing_rules and tier_boundaries was not refused at boot with the migration command${NC}" >&2
        cat "$BOOT_DIR/server.log" >&2
        exit 1
    fi
    echo -e "${GREEN}PASS${NC}: a config.json with governance.routing_rules and tier_boundaries is refused at boot with the migration command"

    # Model routers declared in config.json are loaded and route, as a router created through the API
    # does. The router's routing leaves enabled out, so the request it routes shows a conditional
    # router from the file is on unless it says otherwise.
    routed_dir="$(mktemp -d)"
    boot_from_config "{
  \"client\": { \"enable_logging\": true, \"enforce_auth_on_inference\": false },
  $(stores_json "$routed_dir"),
  $(datasheets_json),
  \"providers\": {
    \"mr-boot-a\": { \"keys\": [ { \"name\": \"mr-boot-a-k1\", \"value\": \"test-key\", \"models\": [\"upstream-ok~boot-a\"], \"weight\": 1 } ], \"network_config\": { \"base_url\": \"$FIXTURE_URL\" }, \"custom_provider_config\": { \"base_provider_type\": \"openai\" } },
    \"mr-boot-b\": { \"keys\": [ { \"name\": \"mr-boot-b-k1\", \"value\": \"test-key\", \"models\": [\"upstream-ok~boot-b\"], \"weight\": 1 } ], \"network_config\": { \"base_url\": \"$FIXTURE_URL\" }, \"custom_provider_config\": { \"base_provider_type\": \"openai\" } }
  },
  \"model_routers\": [ {
    \"id\": \"mr-boot-router\", \"name\": \"Boot router\", \"mode\": \"conditional\",
    \"targets\": [ { \"provider\": \"mr-boot-b\", \"model\": \"upstream-ok~boot-b\", \"weight\": 1 } ],
    \"routing\": { \"scope\": \"global\", \"cel_expression\": \"headers[\\\"x-mr-case\\\"] == \\\"boot\\\"\", \"priority\": 10 }
  } ]
}" "$PORT"
    if [ "$BOOT_EXITED" = "1" ]; then
        echo -e "${RED}FAIL: bifrost did not boot from a config.json with model_routers${NC}" >&2
        cat "$BOOT_DIR/server.log" >&2
        exit 1
    fi
    # Sent once, judged once: the request is repeated only while curl gets no complete reply (it
    # could not connect, or the reply did not finish in 15 s), and the first complete reply is the
    # one judged. It must be a 200 the router routed, so a router that loads after the gateway
    # serves is caught.
    boot_reply="$BOOT_DIR/boot-route.json"
    status="000"
    for attempt in 1 2 3 4 5 6 7 8 9 10; do
        status="$(curl -s --max-time 15 -o "$boot_reply" -w '%{http_code}' -X POST "http://localhost:$PORT/v1/chat/completions" -H 'Content-Type: application/json' -H 'x-mr-case: boot' \
            -d '{"model":"mr-boot-a/upstream-ok~boot-a","messages":[{"role":"user","content":"hi"}]}')" || status="000"
        [ "$status" != "000" ] && break
        sleep 1
    done
    if [ "$status" != "200" ]; then
        stop_boot
        echo -e "${RED}FAIL: the request to the model router declared in config.json answered $status, want 200${NC}" >&2
        if [ -s "$boot_reply" ]; then cat "$boot_reply" >&2; echo >&2; fi
        cat "$BOOT_DIR/server.log" >&2
        exit 1
    fi
    routed="$(node -e 'try{const r=(JSON.parse(require("fs").readFileSync(process.argv[1],"utf8")).extra_fields||{}).routing_info||{};console.log(r.provider+"/"+r.model)}catch(e){console.log("")}' "$boot_reply")"
    stop_boot
    if [ "$routed" != "mr-boot-b/upstream-ok~boot-b" ]; then
        echo -e "${RED}FAIL: the model router declared in config.json did not route (status $status, got '$routed')${NC}" >&2
        cat "$BOOT_DIR/server.log" >&2
        exit 1
    fi
    echo -e "${GREEN}PASS${NC}: a model router declared in config.json loads and routes"
    echo ""

    source "$SCRIPT_DIR/../lib/clean-bifrost.sh"
    # The fixture stops first, whatever the run's outcome; the server's stop then sees that outcome,
    # so it keeps the server log of a failed run. errexit is off inside the trap, or handing the
    # failed status on would end the trap before the server is stopped.
    trap 'rc=$?; set +e; cleanup_processes; (exit $rc); stop_clean_bifrost "$API_DIR/$REPORT_DIR"' EXIT
    boot_clean_bifrost "$BIFROST_BINARY" "$PORT" || exit 1
    BIFROST_BASE_URL="http://localhost:$PORT"
fi

# Credentials reach newman through ../lib/newman-env.mjs exec, which reads them on
# stdin and hands them over in a private environment file (merged over any -e
# file), never on a command line any local user can read, and cleans every report
# newman exports before publishing it 0600.
private_pairs=()
cmd=($NEWMAN run "$COLLECTION" "${ENV_FLAG[@]}" -r cli,htmlextra --env-var "fixture_url=$FIXTURE_URL")
if [ -n "${e2e_seed_prefix:-}" ]; then
    cmd+=(--env-var "e2e_seed_prefix=$e2e_seed_prefix")
fi
cmd+=(--timeout-script 120000 --timeout 900000)
ci_normalized="$(printf '%s' "${CI:-}" | tr '[:upper:]' '[:lower:]')"
if [ "$ci_normalized" = "1" ] || [ "$ci_normalized" = "true" ]; then
    cmd+=(--reporter-cli-no-failures false)
fi
if [ -n "${BIFROST_BASE_URL:-}" ]; then
    cmd+=(--env-var "base_url=$BIFROST_BASE_URL")
fi
if [ -n "${BIFROST_SETUP_TOKEN:-}" ]; then
    private_pairs+=("secret:setup_token=$BIFROST_SETUP_TOKEN")
fi

echo -e "Collection: ${YELLOW}$COLLECTION${NC}"
echo -e "Reports:    ${YELLOW}$REPORT_DIR${NC}"
echo ""
echo -e "${GREEN}Running tests...${NC}"
echo ""

set +e
printf '%s\0' "${private_pairs[@]}" | node "$SCRIPT_DIR/../lib/newman-env.mjs" exec -- "${cmd[@]}" --reporter-htmlextra-export "$REPORT_DIR/report.html" --reporter-htmlextra-title "Bifrost Model Router Wiring"
EXIT_CODE=$?
set -e

echo ""
if [ $EXIT_CODE -eq 0 ]; then
    echo -e "${GREEN}All model router wiring tests passed${NC}"
else
    echo -e "${RED}Some model router wiring tests failed${NC}"
fi
exit $EXIT_CODE
