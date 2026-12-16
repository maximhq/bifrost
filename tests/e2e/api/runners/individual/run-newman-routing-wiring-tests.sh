#!/usr/bin/env bash

# Bifrost Routing Wiring Test Runner
# Drives the routing wiring collection: each scenario gates real providers with keys
# and a virtual key, then asserts the route each request took and the stored log.
# Some scenarios create the global standard providers (openai, azure, bedrock,
# vertex), so the collection needs an instance nothing else has configured: with
# --binary the runner boots a clean one for the run (CI does this); without it,
# it runs against BIFROST_BASE_URL, else the environment file's base_url.
#
# Usage: run-newman-routing-wiring-tests.sh [--binary <bifrost-http> [--port <port>]]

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
while [ $# -gt 0 ]; do
    case "$1" in
        --binary) BIFROST_BINARY="$2"; shift 2 ;;
        --port) PORT="$2"; shift 2 ;;
        -h|--help)
            echo "Usage: $0 [--binary <bifrost-http> [--port <port>]]"
            echo "  --binary <path>   Boot a clean server from this binary for the run"
            echo "  --port <port>     Port for that server (default: 8094)"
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

# The collection sends the setup token on /api calls; its default matches CI's, so
# forward the server's own only when one is set.
SETUP_TOKEN="${BIFROST_SETUP_TOKEN:-bifrost-e2e-setup-token}"
if [ -n "${BIFROST_SETUP_TOKEN:-}" ]; then
    cmd+=(--env-var "setup_token=$BIFROST_SETUP_TOKEN")
fi

if [ -n "$BIFROST_BINARY" ]; then
    source "$SCRIPT_DIR/../lib/clean-bifrost.sh"
    trap 'stop_clean_bifrost "$API_DIR/$REPORT_DIR"' EXIT
    boot_clean_bifrost "$BIFROST_BINARY" "$PORT" || exit 1
    BIFROST_BASE_URL="http://localhost:$PORT"
    cmd+=(--env-var "base_url=$BIFROST_BASE_URL")
else
    # Against an existing server, the decision scenarios change the global compat setting
    # convert_decision_to_responses and put it back in their cleanup, which newman skips when it
    # stops early (its --timeout, Ctrl-C). This trap repeats that restore on every exit, with the
    # value read before newman starts, so a stopped run never leaves decision emulation changed.
    # Without that value the run does not start. The restore is skipped only when both the saved
    # setting (from_db) and the applied one agree with it: a change saved but not applied still
    # needs the PUT. PUT /api/config replaces the whole client config, so it sends the stored one
    # back with only that field set (jq keeps the key order). Every config call has a connect and a
    # total timeout, so an unresponsive server cannot hold the trap. A server started with emulation
    # on answers the decision scenarios' first bare requests with a 400, so start it with emulation off.
    for tool in curl jq; do
        if ! command -v "$tool" &> /dev/null; then
            echo -e "${RED}Error: $tool is required to restore the compat config of an existing server${NC}"
            exit 1
        fi
    done
    if [ -n "${BIFROST_BASE_URL:-}" ]; then
        base_url="$BIFROST_BASE_URL"
    elif [ -f "$ENVIRONMENT" ]; then
        base_url="$(jq -r '(.values // [])[] | select(.key == "base_url") | .value' "$ENVIRONMENT")"
    fi
    base_url="${base_url:-http://localhost:8080}"
    cmd+=(--env-var "base_url=$base_url")
    CURL_LIMITS=(--connect-timeout 5 --max-time 30)
    # decision_emulation_of <query>: the convert_decision_to_responses value GET /api/config<query>
    # reports (true or false); fails when the read fails or answers anything else.
    decision_emulation_of() {
        local v
        v="$(curl -sf "${CURL_LIMITS[@]}" -H "X-Bifrost-Setup-Token: $SETUP_TOKEN" "$base_url/api/config$1" | jq -r '.client_config.compat.convert_decision_to_responses // false')" || return 1
        [ "$v" = true ] || [ "$v" = false ] || return 1
        printf '%s' "$v"
    }
    if ! ORIG_DECISION_EMULATION="$(decision_emulation_of '?from_db=true')"; then
        echo -e "${RED}Error: could not read convert_decision_to_responses from $base_url/api/config?from_db=true; not starting a run it could not restore${NC}"
        exit 1
    fi
    restore_decision_emulation() {
        local saved applied cfg
        if ! saved="$(decision_emulation_of '?from_db=true')" || ! applied="$(decision_emulation_of '')"; then
            echo -e "${RED}Could not read the client config to verify convert_decision_to_responses; it may still need setting back to $ORIG_DECISION_EMULATION by hand${NC}"
            return 0
        fi
        [ "$saved" = "$ORIG_DECISION_EMULATION" ] && [ "$applied" = "$ORIG_DECISION_EMULATION" ] && return 0
        echo -e "${YELLOW}Restoring convert_decision_to_responses to $ORIG_DECISION_EMULATION (saved $saved, applied $applied; newman stopped before a scenario cleanup)${NC}"
        if ! cfg="$(curl -sf "${CURL_LIMITS[@]}" -H "X-Bifrost-Setup-Token: $SETUP_TOKEN" "$base_url/api/config?from_db=true")" ||
            ! jq --argjson v "$ORIG_DECISION_EMULATION" '{client_config: (.client_config | .compat = ((.compat // {}) | .convert_decision_to_responses = $v) | if (.log_retention_days // 0) < 1 then .log_retention_days = 30 else . end)}' <<<"$cfg" |
            curl -sf "${CURL_LIMITS[@]}" -X PUT -H "X-Bifrost-Setup-Token: $SETUP_TOKEN" -H "Content-Type: application/json" --data-binary @- "$base_url/api/config" >/dev/null; then
            echo -e "${RED}Could not restore convert_decision_to_responses; set it back to $ORIG_DECISION_EMULATION by hand${NC}"
        fi
    }
    trap restore_decision_emulation EXIT
    trap 'exit 130' INT TERM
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
