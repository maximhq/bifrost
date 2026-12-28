#!/usr/bin/env bash

# Bifrost Routing Wiring Test Runner
# Drives the routing wiring collection: each scenario gates real providers with keys
# and a virtual key, then asserts the route each request took and the stored log.
# Some scenarios create the global standard providers (openai, azure, bedrock,
# vertex), so the collection needs an instance nothing else has configured: with
# --binary the runner boots a clean one for the run (CI does this); without it,
# it runs against BIFROST_BASE_URL, else the environment file's base_url.
# The retry scenarios point a provider at a scripted upstream, provider-error-fixture.mjs,
# which the runner starts on PROVIDER_ERROR_FIXTURE_PORT (default 8791) and stops on exit.
# The server under test must reach it on 127.0.0.1, or set PROVIDER_ERROR_FIXTURE_URL to a running one.
# --folder runs only the scenario with that exact title (repeatable); the setup folder that clears
# every provider is then left out, which a clean server does not need.
#
# Usage: run-newman-routing-wiring-tests.sh [--binary <bifrost-http> [--port <port>]] [--folder <scenario title>]...

set -e
set -o pipefail

# Associative arrays (declare -A), SEED_ENV_PATH parsing, and add_env_var_if_set
# all require Bash 4.0+. macOS still ships Bash 3.2 as /bin/bash, which would
# fail partway through with a cryptic "declare: -A: invalid option".
if [ "${BASH_VERSINFO[0]:-0}" -lt 4 ]; then
    echo "Error: this script requires Bash 4.0+ (uses 'declare -A seed_env_values' and SEED_ENV_PATH parsing)." >&2
    echo "Detected Bash version: ${BASH_VERSION:-unknown}" >&2
    echo "On macOS, install a newer bash (e.g. 'brew install bash') and run the script with that interpreter." >&2
    exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
API_DIR="$(cd "$SCRIPT_DIR/../.." && pwd)"
CALLER_DIR="$PWD"
cd "$API_DIR"

COLLECTION="collections/bifrost-routing-wiring.postman_collection.json"
ENVIRONMENT="bifrost-v1.postman_environment.json"
REPORT_DIR="newman-reports/routing-wiring"

GREEN='\033[0;32m'
YELLOW='\033[1;33m'
RED='\033[0;31m'
NC='\033[0m'

BIFROST_BINARY=""
PORT="8094"
FOLDERS=()
while [ $# -gt 0 ]; do
    case "$1" in
        --binary) BIFROST_BINARY="$2"; shift 2 ;;
        --port) PORT="$2"; shift 2 ;;
        --folder)
            if [ -z "${2:-}" ] || [[ "$2" == --* ]]; then
                echo -e "${RED}Error: --folder needs a scenario title${NC}" >&2
                exit 1
            fi
            FOLDERS+=("$2"); shift 2 ;;
        -h|--help)
            echo "Usage: $0 [--binary <bifrost-http> [--port <port>]] [--folder <scenario title>]..."
            echo "  --binary <path>   Boot a clean server from this binary for the run"
            echo "  --port <port>     Port for that server (default: 8094)"
            echo "  --folder <title>  Run only the scenario with this exact title (repeatable)"
            echo "Example, one scenario that calls no real provider:"
            echo "  $0 --binary <path> --folder \"A Cloudflare 520 from the upstream is retried on the same key\""
            exit 0 ;;
        *) echo -e "${RED}Unknown option: $1${NC}" >&2; exit 1 ;;
    esac
done
# A relative --binary names a path from where the runner was started, not from tests/e2e/api.
if [ -n "$BIFROST_BINARY" ] && [[ "$BIFROST_BINARY" != /* ]]; then
    BIFROST_BINARY="$CALLER_DIR/$BIFROST_BINARY"
fi

echo -e "${GREEN}========================================${NC}"
echo -e "${GREEN}Bifrost Routing Wiring Tests${NC}"
echo -e "${GREEN}========================================${NC}"
echo ""

if ! command -v newman &> /dev/null; then
    echo -e "${RED}Error: Newman is not installed${NC}"
    echo "Install it with: npm install -g newman newman-reporter-htmlextra"
    exit 1
fi

if [ ! -f "$COLLECTION" ]; then
    echo -e "${RED}Error: Collection file not found: $COLLECTION${NC}"
    exit 1
fi

ENV_FLAG=()
if [ -f "$ENVIRONMENT" ]; then
    ENV_FLAG=(-e "$ENVIRONMENT")
else
    echo -e "${YELLOW}Warning: Environment file not found: $ENVIRONMENT (using collection variables only)${NC}"
fi

# Seed env loading: prefer an explicit BIFROST_E2E_SEED_ENV, else the standard
# generated/seed.env that CI writes.
SEED_ENV_PATH="${BIFROST_E2E_SEED_ENV:-}"
if [ -z "$SEED_ENV_PATH" ] && [ -f "$API_DIR/generated/seed.env" ]; then
    SEED_ENV_PATH="$API_DIR/generated/seed.env"
fi

declare -A seed_env_values
if [ -n "$SEED_ENV_PATH" ] && [ -f "$SEED_ENV_PATH" ]; then
    # Parse the seed env as data, never source it — values may contain command
    # substitution that sourcing would execute.
    while IFS= read -r line || [ -n "$line" ]; do
        [[ "$line" =~ ^[[:space:]]*# ]] && continue
        [[ -z "${line//[[:space:]]/}" ]] && continue
        [[ "$line" != *=* ]] && continue
        key="${line%%=*}"
        value="${line#*=}"
        [[ ! "$key" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] && continue
        # Unwrap outer single quotes written by the seed writer and undo its
        # '\''-escape; also tolerate plain double-quoted values.
        if [[ "$value" == \'*\' ]]; then
            value="${value:1:${#value}-2}"
            value="${value//\'\"\'\"\'/\'}"
        elif [[ "$value" == \"*\" ]]; then
            value="${value:1:${#value}-2}"
        fi
        seed_env_values["$key"]="$value"
    done < "$SEED_ENV_PATH"
fi

mkdir -p "$REPORT_DIR"

cmd=(newman run "$COLLECTION" "${ENV_FLAG[@]}" -r cli,htmlextra)
for f in "${FOLDERS[@]}"; do
    cmd+=(--folder "$f")
done

# Forward a seed-env value if present, falling back to the process environment
# so local runs work with credentials exported in the shell.
add_env_var_if_set() {
    local name="$1"
    local value="${seed_env_values[$name]:-}"
    if [ -z "$value" ]; then
        value="${!name:-}"
    fi
    if [ -n "$value" ]; then
        cmd+=(--env-var "$name=$value")
    fi
}

# Forward the run-id prefix only. Provider credentials are NOT injected here:
# the collection's keys use Bifrost's `env.<NAME>` resolution, so each key reads
# its credential from the Bifrost process env at request time (the Bifrost server
# must have the provider env vars, e.g. OPENAI_API_KEY/ANTHROPIC_API_KEY/...).
# bedrock_s3_media_bucket names a bucket the Bedrock credentials can read, holding jobs/img.png.
for v in e2e_seed_prefix bedrock_s3_media_bucket; do
    add_env_var_if_set "$v"
done

# The live-model cache populates with one upstream round-trip's latency, and the
# in-collection poll loop can busy-wait up to ~4s per attempt. Give scripts and
# requests generous ceilings.
cmd+=(--timeout-script 120000 --timeout 900000)

# In CI keep going past failures so every scenario's cleanup folder runs.
ci_normalized="$(printf '%s' "${CI:-}" | tr '[:upper:]' '[:lower:]')"
if [ "$ci_normalized" = "1" ] || [ "$ci_normalized" = "true" ]; then
    cmd+=(--reporter-cli-no-failures false)
fi

# The scripted upstream. stop_fixture returns the run's exit status, which stop_clean_bifrost reads next.
# PROVIDER_ERROR_FIXTURE_URL names a fixture already running that both Newman and the server under
# test can reach (a gateway on another host or in a container); the runner then starts none.
FIXTURE_PORT="${PROVIDER_ERROR_FIXTURE_PORT:-8791}"
FIXTURE_URL="${PROVIDER_ERROR_FIXTURE_URL:-http://127.0.0.1:$FIXTURE_PORT}"
FIXTURE_URL="${FIXTURE_URL%/}" # a trailing slash would make the hit counter request //__hits
FIXTURE_PID=""
stop_fixture() {
    [ -n "$FIXTURE_PID" ] && kill "$FIXTURE_PID" 2>/dev/null
    return "$1"
}
trap 'code=$?; set +e; stop_fixture "$code"' EXIT
if [ -z "${PROVIDER_ERROR_FIXTURE_URL:-}" ]; then
    if [ -n "$BIFROST_BINARY" ] && [ "$PORT" = "$FIXTURE_PORT" ]; then
        echo -e "${RED}Error: --port and PROVIDER_ERROR_FIXTURE_PORT are both $PORT; the server and the provider error fixture each need their own port${NC}" >&2
        exit 1
    fi
    if (echo >/dev/tcp/127.0.0.1/"$FIXTURE_PORT") 2>/dev/null; then
        echo -e "${RED}Error: port $FIXTURE_PORT is already in use; set PROVIDER_ERROR_FIXTURE_PORT to use another${NC}" >&2
        exit 1
    fi
    PROVIDER_ERROR_FIXTURE_PORT="$FIXTURE_PORT" node "$SCRIPT_DIR/../provider-error-fixture.mjs" > "$REPORT_DIR/provider-error-fixture.log" 2>&1 &
    FIXTURE_PID=$!
    waited=0
    until (echo >/dev/tcp/127.0.0.1/"$FIXTURE_PORT") 2>/dev/null; do
        if ! kill -0 "$FIXTURE_PID" 2>/dev/null || [ $waited -ge 40 ]; then
            echo -e "${RED}Error: the provider error fixture did not start on port $FIXTURE_PORT${NC}" >&2
            cat "$REPORT_DIR/provider-error-fixture.log" >&2
            exit 1
        fi
        sleep 0.5; waited=$((waited + 1))
    done
fi
cmd+=(--env-var "fixture_url=$FIXTURE_URL")

if [ -n "$BIFROST_BINARY" ]; then
    source "$SCRIPT_DIR/../lib/clean-bifrost.sh"
    trap 'code=$?; set +e; stop_fixture "$code"; stop_clean_bifrost "$API_DIR/$REPORT_DIR"' EXIT
    boot_clean_bifrost "$BIFROST_BINARY" "$PORT" || exit 1
    BIFROST_BASE_URL="http://localhost:$PORT"
fi
if [ -n "${BIFROST_BASE_URL:-}" ]; then
    cmd+=(--env-var "base_url=$BIFROST_BASE_URL")
fi
# The collection sends the setup token on /api calls; its default matches CI's, so
# forward the server's own only when one is set.
if [ -n "${BIFROST_SETUP_TOKEN:-}" ]; then
    cmd+=(--env-var "setup_token=$BIFROST_SETUP_TOKEN")
fi

echo -e "Collection: ${YELLOW}$COLLECTION${NC}"
echo -e "Reports:    ${YELLOW}$REPORT_DIR${NC}"
if [ -n "$SEED_ENV_PATH" ]; then
    echo -e "Seed env:   ${YELLOW}$SEED_ENV_PATH${NC}"
fi
echo ""
echo -e "${GREEN}Running tests...${NC}"
echo ""

set +e
"${cmd[@]}" --reporter-htmlextra-export "$REPORT_DIR/report.html" --reporter-htmlextra-title "Bifrost Routing Wiring"
EXIT_CODE=$?
set -e

echo ""
if [ $EXIT_CODE -eq 0 ]; then
    echo -e "${GREEN}✓ All tests passed!${NC}"
else
    echo -e "${RED}✗ Some tests failed${NC}"
fi
echo -e "Report: ${YELLOW}$REPORT_DIR/report.html${NC}"
exit $EXIT_CODE
