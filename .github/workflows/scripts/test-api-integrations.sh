#!/usr/bin/env bash
set -euo pipefail

# API integrations test: compiles bifrost-http, runs it against PostgreSQL using
# tests/config.json (with a runtime config_store/logs_store overlay), then runs
# the api-management newman collection via tests/e2e/api/runners/run-newman-api-tests.sh.
# The Warp (unless SKIP_WARP=1), routing-wiring, model-catalog-wiring, model-router-wiring and relay harness collections
# follow, each on a server of its own.

if command -v readlink >/dev/null 2>&1 && readlink -f "$0" >/dev/null 2>&1; then
  SCRIPT_DIR="$(dirname "$(readlink -f "$0")")"
else
  SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd -P)"
fi
REPO_ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd -P)"

CONFIGS_DIR="$REPO_ROOT/.github/workflows/configs"
COMPOSE_FILE="$CONFIGS_DIR/docker-compose.yml"
SOURCE_CONFIG="$REPO_ROOT/tests/config.json"
RUNNER="$REPO_ROOT/tests/e2e/api/runners/run-newman-api-tests.sh"
BIN_DIR="$REPO_ROOT/tmp"
BIFROST_BINARY="$BIN_DIR/bifrost-http"

PORT="${PORT:-8080}"
POSTGRES_HOST="${POSTGRES_HOST:-localhost}"
POSTGRES_PORT="${POSTGRES_PORT:-5432}"
POSTGRES_USER="${POSTGRES_USER:-bifrost}"
POSTGRES_PASSWORD="${POSTGRES_PASSWORD:-bifrost_password}"
POSTGRES_DB="${POSTGRES_DB:-bifrost}"
POSTGRES_SSLMODE="${POSTGRES_SSLMODE:-disable}"
export POSTGRES_HOST POSTGRES_PORT POSTGRES_USER POSTGRES_PASSWORD POSTGRES_DB POSTGRES_SSLMODE

if [ ! -f "$SOURCE_CONFIG" ]; then
  echo "❌ Config not found: $SOURCE_CONFIG" >&2
  exit 1
fi
if [ ! -f "$RUNNER" ]; then
  echo "❌ Runner not found: $RUNNER" >&2
  exit 1
fi
if [ ! -f "$COMPOSE_FILE" ]; then
  echo "❌ docker-compose file not found: $COMPOSE_FILE" >&2
  exit 1
fi

if ! command -v jq >/dev/null 2>&1; then
  echo "❌ jq is required" >&2
  exit 1
fi

# The content-logging matrix reads each request's raw logs row to prove disabled content never
# reached the database. The server's logs_store is the Postgres overlay below, so hand the runner the
# same database explicitly (the default config.json it would otherwise read uses sqlite).
if [ -z "${BIFROST_LOGS_DB_URL:-}" ]; then
  BIFROST_LOGS_DB_URL="postgresql://$(jq -rn --arg v "$POSTGRES_USER" '$v|@uri'):$(jq -rn --arg v "$POSTGRES_PASSWORD" '$v|@uri')@${POSTGRES_HOST}:${POSTGRES_PORT}/$(jq -rn --arg v "$POSTGRES_DB" '$v|@uri')?sslmode=${POSTGRES_SSLMODE}"
fi
export BIFROST_LOGS_DB_URL
if ! command -v newman >/dev/null 2>&1; then
  echo "❌ newman is required (npm install -g newman newman-reporter-htmlextra)" >&2
  exit 1
fi

# Pin collection assertion behavior and provider/secret-field coverage before
# spending time building the gateway or starting backing services.
node "$REPO_ROOT/tests/e2e/api/collections/collection-scripts.test.mjs"
# The model router collection is what its generator writes, and every router it creates is scoped to its scenario.
node --test "$REPO_ROOT/tests/e2e/api/runners/build-model-router-wiring.test.mjs"

source "$SCRIPT_DIR/setup-go-workspace.sh"

TEMP_DIR=$(mktemp -d)
MERGED_CONFIG="$TEMP_DIR/config.json"
SERVER_LOG="$TEMP_DIR/server.log"
BIFROST_PID=""

cleanup() {
  local exit_code=$?
  if [ -n "${BIFROST_PID:-}" ] && kill -0 "$BIFROST_PID" 2>/dev/null; then
    echo "🧹 Stopping bifrost (PID $BIFROST_PID)..."
    kill "$BIFROST_PID" 2>/dev/null || true
    wait "$BIFROST_PID" 2>/dev/null || true
  fi
  echo "🧹 Stopping Docker services..."
  docker compose -f "$COMPOSE_FILE" down 2>/dev/null || true
  rm -rf "$TEMP_DIR"
  exit $exit_code
}
trap cleanup EXIT

# CI's build-gateway job supplies the binary as an artifact; only build it here
# when running locally (or if CI ever drops that job).
if [ "${SKIP_GATEWAY_BUILD:-0}" = "1" ]; then
  if [ ! -x "$BIFROST_BINARY" ]; then
    echo "❌ SKIP_GATEWAY_BUILD=1 but no executable binary at $BIFROST_BINARY" >&2
    exit 1
  fi
  echo "⏭️  Using prebuilt bifrost-http binary at $BIFROST_BINARY"
else
  echo "🎨 Building UI..."
  (cd "$REPO_ROOT" && make build-ui)

  echo "🔨 Building bifrost-http binary..."
  mkdir -p "$BIN_DIR"
  (cd "$REPO_ROOT/transports/bifrost-http" && go build -o "$BIFROST_BINARY" .)
fi

echo "🐳 Starting Docker services (PostgreSQL + dependencies)..."
docker compose -f "$COMPOSE_FILE" up -d

echo "⏳ Waiting for Docker services to become healthy..."
MAX_WAIT=300
ELAPSED=0
EXPECTED_SERVICES=$(docker compose -f "$COMPOSE_FILE" config --services 2>/dev/null | wc -l | tr -d ' ')
while [ $ELAPSED -lt $MAX_WAIT ]; do
  RUNNING_COUNT=$(docker compose -f "$COMPOSE_FILE" ps --status running -q 2>/dev/null | wc -l | tr -d ' ')
  HEALTH_OUTPUT=$(docker compose -f "$COMPOSE_FILE" ps --format "{{.Name}}:{{.Health}}" 2>/dev/null)
  UNHEALTHY_COUNT=$(echo "$HEALTH_OUTPUT" | grep -cE ":(starting|unhealthy)" || true)
  if [ "$RUNNING_COUNT" -eq "$EXPECTED_SERVICES" ] && [ "$UNHEALTHY_COUNT" -eq "0" ]; then
    echo "✅ Docker services ready (${ELAPSED}s)"
    break
  fi
  sleep 2
  ELAPSED=$((ELAPSED + 2))
done
if [ $ELAPSED -ge $MAX_WAIT ]; then
  echo "❌ Docker services failed to become healthy within ${MAX_WAIT}s"
  docker compose -f "$COMPOSE_FILE" ps
  exit 1
fi

echo "⏳ Waiting for Weaviate readiness via host..."
WEAVIATE_WAIT=60
WEAVIATE_ELAPSED=0
WEAVIATE_READY=false
while [ $WEAVIATE_ELAPSED -lt $WEAVIATE_WAIT ]; do
  if curl -fsS -o /dev/null "http://localhost:9000/v1/.well-known/ready"; then
    WEAVIATE_READY=true
    echo "✅ Weaviate ready (${WEAVIATE_ELAPSED}s)"
    break
  fi
  sleep 2
  WEAVIATE_ELAPSED=$((WEAVIATE_ELAPSED + 2))
done
if [ "$WEAVIATE_READY" = false ]; then
  echo "❌ Weaviate failed readiness check within ${WEAVIATE_WAIT}s"
  exit 1
fi

echo "🔄 Resetting PostgreSQL database..."
POSTGRES_CONTAINER=$(docker compose -f "$COMPOSE_FILE" ps -q postgres)
if [ -n "$POSTGRES_CONTAINER" ]; then
  ESCAPED_DB_NAME="${POSTGRES_DB//\"/\"\"}"
  docker exec "$POSTGRES_CONTAINER" psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d postgres \
    -c "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '$POSTGRES_DB' AND pid <> pg_backend_pid();" >/dev/null 2>&1 || true
  docker exec "$POSTGRES_CONTAINER" psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d postgres \
    -c "DROP DATABASE IF EXISTS \"$ESCAPED_DB_NAME\";"
  docker exec "$POSTGRES_CONTAINER" psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d postgres \
    -c "CREATE DATABASE \"$ESCAPED_DB_NAME\";"
fi

echo "📝 Building merged config (tests/config.json + postgres overlay)..."
# Marketplace manifests require an explicit serving URL, including in tests.
jq --arg host "$POSTGRES_HOST" --arg port "$POSTGRES_PORT" --arg user "$POSTGRES_USER" \
   --arg pass "$POSTGRES_PASSWORD" --arg db "$POSTGRES_DB" --arg ssl "$POSTGRES_SSLMODE" \
   --arg skills_url "http://localhost:$PORT" \
   '. + {
     "config_store": {"enabled": true, "type": "postgres", "config": {"host": $host, "port": $port, "user": $user, "password": $pass, "db_name": $db, "ssl_mode": $ssl}},
     "logs_store":   {"enabled": true, "type": "postgres", "config": {"host": $host, "port": $port, "user": $user, "password": $pass, "db_name": $db, "ssl_mode": $ssl}}
   } | .client.skills_external_client_url = $skills_url' "$SOURCE_CONFIG" > "$MERGED_CONFIG"

# The authenticated newman pass needs a first admin account. Creating it is the one
# config write the server accepts unauthenticated, and it demands a bootstrap token
# the server resolves at boot from BIFROST_SETUP_TOKEN. Export it here so both the
# server process and the runner (which reads BIFROST_E2E_SETUP_TOKEN) share it;
# without it set-auth-config skips the auth pass and the MCP/vMCP tests run nowhere.
export BIFROST_SETUP_TOKEN="${BIFROST_SETUP_TOKEN:-bifrost-e2e-setup-token}"
export BIFROST_E2E_SETUP_TOKEN="$BIFROST_SETUP_TOKEN"

# Match the API management collection's synthetic canary, including local runs.
# It must be exported before starting the gateway so env-backed fields resolve.
export BIFROST_SECRET_REDACTION_CANARY="${BIFROST_SECRET_REDACTION_CANARY:-synthetic-secretvar-harness-canary-0123456789}"
# Key server URLs (ollama/sgl/vllm) must resolve to http(s), so they use a URL canary.
export BIFROST_SECRET_REDACTION_URL_CANARY="${BIFROST_SECRET_REDACTION_URL_CANARY:-http://127.0.0.1/synthetic-secretvar-harness-canary-0123456789}"

source "$REPO_ROOT/tests/e2e/api/runners/lib/clean-bifrost.sh"
BOOT_ATTEMPT=1
MAX_WAIT=180
while :; do
  echo "🚀 Starting bifrost-http on port $PORT..."
  "$BIFROST_BINARY" --app-dir "$TEMP_DIR" --port "$PORT" --log-level debug > "$SERVER_LOG" 2>&1 &
  BIFROST_PID=$!
  ELAPSED=0
  while [ $ELAPSED -lt $MAX_WAIT ]; do
    if grep -q "successfully started bifrost" "$SERVER_LOG" 2>/dev/null; then
      echo "✅ Bifrost started (PID $BIFROST_PID)"
      break 2
    fi
    if ! kill -0 "$BIFROST_PID" 2>/dev/null; then
      if datasheet_fetch_failed "$SERVER_LOG" && [ "$BOOT_ATTEMPT" -lt "$BIFROST_BOOT_ATTEMPTS" ]; then
        echo "⚠️ Datasheet download failed during startup (attempt $BOOT_ATTEMPT of $BIFROST_BOOT_ATTEMPTS); retrying in $((BIFROST_BOOT_RETRY_DELAY * BOOT_ATTEMPT))s"
        sleep $((BIFROST_BOOT_RETRY_DELAY * BOOT_ATTEMPT))
        BOOT_ATTEMPT=$((BOOT_ATTEMPT + 1))
        continue 2
      fi
      echo "❌ Bifrost process exited during startup"
      cat "$SERVER_LOG"
      exit 1
    fi
    sleep 1
    ELAPSED=$((ELAPSED + 1))
  done
  break
done
if [ $ELAPSED -ge $MAX_WAIT ]; then
  echo "❌ Bifrost did not start within ${MAX_WAIT}s"
  cat "$SERVER_LOG"
  exit 1
fi

export BIFROST_BASE_URL="http://localhost:$PORT"

REPORT_ARGS=""
if [ "${GITHUB_ACTIONS:-}" = "true" ] || [ "${CI:-0}" = "1" ]; then
  REPORT_ARGS="--html"
fi

echo ""
echo "🧪 Running api-management newman collection..."
"$RUNNER" $REPORT_ARGS

# Warp boots its own server on its own database (bifrost_warp_e2e on the same
# Postgres), because its answers cover every row in the logs table and the
# api-management run above has just written to this server's. It reuses the
# compose stack's Weaviate and the job's OPENAI_API_KEY. CI sets SKIP_WARP=1
# and runs it as the parallel test-warp job instead (test-warp.sh).
if [ "${SKIP_WARP:-0}" != "1" ]; then
  echo ""
  echo "🧪 Running Warp newman collection..."
  "$REPO_ROOT/tests/e2e/api/runners/individual/run-newman-warp-tests.sh" --binary "$BIFROST_BINARY" --port "$((PORT + 8))" $REPORT_ARGS
fi

# The wiring collections each boot a clean server (no providers, sqlite stores):
# routing-wiring creates the global standard providers (openai, azure, bedrock,
# vertex), which the server above already configures from tests/config.json.
# Both call real providers through the job's keys, and send BIFROST_SETUP_TOKEN
# on /api calls, since their servers inherit it and have no admin.
echo ""
echo "🧪 Running routing-wiring newman collection..."
"$REPO_ROOT/tests/e2e/api/runners/individual/run-newman-routing-wiring-tests.sh" --binary "$BIFROST_BINARY" --port "$((PORT + 9))" --fixture-port "$((PORT + 14))"

echo ""
echo "🧪 Running model-catalog-wiring newman collection..."
"$REPO_ROOT/tests/e2e/api/runners/individual/run-newman-model-catalog-wiring-tests.sh" --binary "$BIFROST_BINARY" --port "$((PORT + 10))"

# The model router suite routes through the provider error fixture, which it starts, classifiers
# included: no keys and no paid calls. It also checks how the gateway boots from a config.json that
# declares routing rules (refused, with the migration command) and one that declares model routers
# (loaded and routing).
echo ""
echo "🧪 Running model-router-wiring newman collection..."
"$REPO_ROOT/tests/e2e/api/runners/individual/run-newman-model-router-wiring-tests.sh" --binary "$BIFROST_BINARY" --port "$((PORT + 12))" --fixture-port "$((PORT + 13))"

# The semantic cache suite boots two clean servers of its own, one on the compose
# stack's Redis and one on its Weaviate, and runs the collection against both at once.
# Its native expiry check uses the Redis container's redis-cli, so the host needs none.
echo ""
echo "🧪 Running semantic cache wiring newman collection (Redis and Weaviate)..."
REDIS_CLI="docker exec $(docker compose -f "$COMPOSE_FILE" ps -q redis-stack) redis-cli" \
  "$REPO_ROOT/tests/e2e/api/runners/individual/run-newman-semantic-cache-wiring-tests.sh" --binary "$BIFROST_BINARY" --port "$((PORT + 11))" --store both $REPORT_ARGS

# The relay harness boots a clean server on the python profile's harness-relay-* relays and the
# local relay upstream fixture, so it calls nothing outside this machine.
echo ""
echo "🧪 Running relay harness newman collection..."
"$REPO_ROOT/tests/e2e/api/runners/individual/run-newman-relay-harness-tests.sh" --binary "$BIFROST_BINARY" --port "$((PORT + 12))" $REPORT_ARGS
# The log-store matrix boots a clean server per log-store configuration (sqlite, postgres, and
# the hybrid store over a local fake S3, with and without offload exclusions), because the store
# is read at boot only, and runs the content-logging matrix (LLM and relay rows) and the relay
# permutation matrix against each. Everything it calls is local: no keys, no paid calls. Its
# Postgres cells each get a fresh database on the compose stack's server.
echo ""
echo "🧪 Running the relay and LLM log-store matrix..."
LOG_STORE_MATRIX_PG="postgresql://$(jq -rn --arg v "$POSTGRES_USER" '$v|@uri'):$(jq -rn --arg v "$POSTGRES_PASSWORD" '$v|@uri')@${POSTGRES_HOST}:${POSTGRES_PORT}/postgres?sslmode=${POSTGRES_SSLMODE}"
BIFROST_E2E_POSTGRES_URL="$LOG_STORE_MATRIX_PG" node "$REPO_ROOT/tests/e2e/api/runners/run-log-store-matrix.mjs" --binary "$BIFROST_BINARY" --parallel 3