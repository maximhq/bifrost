#!/usr/bin/env bash

# Bifrost Model Catalog Wiring Test Runner
# Drives the model-catalog wiring collection against a running Bifrost instance.
# Each scenario stands up an isolated, run-namespaced custom provider backed by a
# real upstream, mutates its providers/keys, and asserts the catalog read
# endpoints reflect every mutation. With --binary the runner boots a clean server
# for the run (CI does this); without it, it runs against BIFROST_BASE_URL, else
# the environment file's base_url, and skips the vLLM fixture scenario.
#
# Usage: run-newman-model-catalog-wiring-tests.sh [--binary <bifrost-http> [--port <port>]]
# SILENT_UPSTREAM_URL overrides the loopback upstream the runner otherwise serves for the
# list-models-timeout scenario (one that accepts connections and never answers).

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

COLLECTION="collections/bifrost-model-catalog-wiring.postman_collection.json"
ENVIRONMENT="bifrost-v1.postman_environment.json"
REPORT_DIR="newman-reports/model-catalog-wiring"

GREEN='\033[0;32m'
YELLOW='\033[1;33m'
RED='\033[0;31m'
NC='\033[0m'

BIFROST_BINARY=""
PORT="8095"
while [ $# -gt 0 ]; do
    case "$1" in
        --binary) BIFROST_BINARY="$2"; shift 2 ;;
        --port) PORT="$2"; shift 2 ;;
        -h|--help)
            echo "Usage: $0 [--binary <bifrost-http> [--port <port>]]"
            echo "  --binary <path>   Boot a clean server from this binary for the run"
            echo "  --port <port>     Port for that server (default: 8095)"
            exit 0 ;;
        *) echo -e "${RED}Unknown option: $1${NC}" >&2; exit 1 ;;
    esac
done
# A relative --binary names a path from where the runner was started, not from tests/e2e/api.
if [ -n "$BIFROST_BINARY" ] && [[ "$BIFROST_BINARY" != /* ]]; then
    BIFROST_BINARY="$CALLER_DIR/$BIFROST_BINARY"
fi

echo -e "${GREEN}========================================${NC}"
echo -e "${GREEN}Bifrost Model Catalog Wiring Tests${NC}"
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

VLLM_FIXTURE_LOG=""
VLLM_FIXTURE_PID=""
SILENT_UPSTREAM_PID=""
source "$SCRIPT_DIR/../lib/clean-bifrost.sh"
# shellcheck disable=SC2317 # Invoked by the EXIT trap.
cleanup() {
    stop_clean_bifrost "$API_DIR/$REPORT_DIR" || true
    if [ -n "$VLLM_FIXTURE_PID" ]; then
        kill "$VLLM_FIXTURE_PID" 2>/dev/null || true
        wait "$VLLM_FIXTURE_PID" 2>/dev/null || true
    fi
    if [ -n "$VLLM_FIXTURE_LOG" ]; then
        rm -f "$VLLM_FIXTURE_LOG"
    fi
    if [ -n "$SILENT_UPSTREAM_PID" ]; then
        kill "$SILENT_UPSTREAM_PID" 2>/dev/null || true
        wait "$SILENT_UPSTREAM_PID" 2>/dev/null || true
    fi
}
trap 'cleanup' EXIT

# shellcheck disable=SC2054 # Newman expects one comma-separated reporter argument.
# Credentials reach newman through ../lib/newman-env.mjs exec, which reads them on
# stdin and hands them over in a private environment file (merged over any -e
# file), never on a command line any local user can read, and cleans every report
# newman exports before publishing it 0600.
private_pairs=()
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
        private_pairs+=("$name=$value")
    fi
}

# Forward the run-id prefix only. Provider credentials are NOT injected here:
# the collection's keys use Bifrost's `env.<NAME>` resolution, so each key reads
# its credential from the Bifrost process env at request time (the Bifrost server
# must have the provider env vars, e.g. OPENAI_API_KEY/ANTHROPIC_API_KEY/...).
# shellcheck disable=SC2043 # The seed variable allowlist currently has one entry.
for v in e2e_seed_prefix; do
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

# The list-models-timeout scenario needs an upstream that accepts and never answers. Serve
# one on loopback (Bifrost must share this host's loopback, as with --binary or a local
# server), unless SILENT_UPSTREAM_URL already names one.
if [ -z "${SILENT_UPSTREAM_URL:-}" ]; then
    SILENT_UPSTREAM_OUT="$(mktemp)"
    node "$API_DIR/runners/lib/silent-upstream.mjs" > "$SILENT_UPSTREAM_OUT" &
    SILENT_UPSTREAM_PID=$!
    for _ in $(seq 1 50); do
        SILENT_UPSTREAM_URL="$(head -n 1 "$SILENT_UPSTREAM_OUT")"
        [ -n "$SILENT_UPSTREAM_URL" ] && break
        sleep 0.1
    done
    rm -f "$SILENT_UPSTREAM_OUT"
    if [ -z "$SILENT_UPSTREAM_URL" ]; then
        echo -e "${RED}Error: the silent upstream fixture did not start${NC}"
        exit 1
    fi
fi
cmd+=(--env-var "silent_upstream_url=$SILENT_UPSTREAM_URL")

VLLM_FIXTURE_URL=""
if [ -n "$BIFROST_BINARY" ]; then
    # The singleton vLLM provider can be managed safely in this clean gateway.
    VLLM_FIXTURE_LOG="$(mktemp)"
    node "$SCRIPT_DIR/../vllm-model-names-fixture.mjs" > "$VLLM_FIXTURE_LOG" &
    VLLM_FIXTURE_PID=$!
    for ((attempt = 0; attempt < 50; attempt++)); do
        [ -s "$VLLM_FIXTURE_LOG" ] && break
        kill -0 "$VLLM_FIXTURE_PID" 2>/dev/null || break
        sleep 0.1
    done
    VLLM_FIXTURE_URL="$(cat "$VLLM_FIXTURE_LOG")"
    if [ -z "$VLLM_FIXTURE_URL" ]; then
        echo "Error: vLLM model-list fixture did not start" >&2
        exit 1
    fi
    boot_clean_bifrost "$BIFROST_BINARY" "$PORT" || exit 1
    BIFROST_BASE_URL="http://localhost:$PORT"
    # Only a server booted clean holds no other providers that could delay the
    # aggregate listing, so the list-models-timeout upper bound applies only here.
    cmd+=(--env-var "clean_server=true")
fi
cmd+=(--env-var "vllm_fixture_url=$VLLM_FIXTURE_URL")
if [ -n "${BIFROST_BASE_URL:-}" ]; then
    cmd+=(--env-var "base_url=$BIFROST_BASE_URL")
fi
# The collection sends the setup token on /api calls; its default matches CI's, so
# forward the server's own only when one is set.
if [ -n "${BIFROST_SETUP_TOKEN:-}" ]; then
    private_pairs+=("secret:setup_token=$BIFROST_SETUP_TOKEN")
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
printf '%s\0' "${private_pairs[@]}" | node "$SCRIPT_DIR/../lib/newman-env.mjs" exec -- "${cmd[@]}" --reporter-htmlextra-export "$REPORT_DIR/report.html" --reporter-htmlextra-title "Bifrost Model Catalog Wiring"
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
