#!/bin/bash
#
# Runs provider-harness folder 447 (rate limits that leave cached read tokens out) against a
# gateway this script starts on a fresh app dir, fed by the synthetic Anthropic and Bedrock
# fixture (runners/cached-read-rate-limit-fixture.mjs). The fixture also serves the pricing and
# model-parameters datasheets the gateway downloads at boot, so the run needs no provider
# credentials and no outbound access. `make run-cached-read-rate-limit-harness` calls it.
#
# Usage: run-cached-read-rate-limit-harness.sh --binary <path/to/bifrost-http>
#          [--fixture-port 8801] [--port 8802]
# The fixture listens on the fixture port, Bedrock over TLS on fixture port + 3 and its control
# port on fixture port + 4; the gateway listens on --port.
#
# Before anything starts, every tool the run uses must be on PATH and every port must be free.
# Before any request is sent, the gateway process this script started must own the gateway's
# listening socket; otherwise the collection does not run. A relative --binary is resolved
# against the directory the script is called from.
#
# The fixture, the gateway and Newman run as children of this script. On every exit, an INT or a
# TERM to this script alone included, cleanup stops them, waits for them and removes the app dir.
# The fixture's temporary files (the CA and keys it mints for its TLS endpoint) live inside the
# app dir, so they go with it. INT and TERM are ignored while cleanup runs, so a second signal
# cannot cut it short.

set -euo pipefail

FOLDER="447. Rate limits that leave cached read tokens out (cached read rate limit) [SERIAL]"
SETUP_TOKEN="cached-read-local-token"
BINARY=""
FIXTURE_PORT=8801
HARNESS_PORT=8802

# fail prints a message to stderr and exits non-zero.
fail() {
	echo "Error: $*" >&2
	exit 1
}

while [ $# -gt 0 ]; do
	case "$1" in
	--binary) BINARY="${2:-}"; shift 2 ;;
	--fixture-port) FIXTURE_PORT="${2:-}"; shift 2 ;;
	--port) HARNESS_PORT="${2:-}"; shift 2 ;;
	*) fail "unknown argument $1" ;;
	esac
done

[ -n "$BINARY" ] || fail "--binary is required"
case "$BINARY" in
/*) ;;
*) BINARY="$PWD/$BINARY" ;;
esac
for port in "$FIXTURE_PORT" "$HARNESS_PORT"; do
	case "$port" in
	'' | *[!0-9]*) fail "port must be a number, got '$port'" ;;
	esac
done

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd)"
cd "$REPO_ROOT"

[ -x "$BINARY" ] || fail "bifrost-http binary not found or not executable: $BINARY"

# Every tool is checked up front, so a missing one fails here by name instead of skipping a
# check later. The fixture mints its TLS certificates with openssl. ss or lsof proves which
# process owns the gateway's listening socket.
for tool in node newman openssl curl nc mktemp seq; do
	command -v "$tool" >/dev/null 2>&1 || fail "missing prerequisite: $tool is not on PATH"
done
# The fixture imports crc32 from node:zlib to frame AWS event streams, which older Node.js
# releases lack; check the Node on PATH has it, so an old one fails here instead of at fixture start.
node -e 'process.exit(typeof require("node:zlib").crc32 === "function" ? 0 : 1)' >/dev/null 2>&1 ||
	fail "node $(node --version 2>/dev/null) cannot run the fixture (no crc32 in node:zlib); use the Node.js version in .nvmrc ($(cat .nvmrc 2>/dev/null || echo 'see .nvmrc')), for example with 'nvm use'"
if command -v ss >/dev/null 2>&1; then
	OWNER_TOOL=ss
elif command -v lsof >/dev/null 2>&1; then
	OWNER_TOOL=lsof
else
	fail "missing prerequisite: ss or lsof is needed to confirm the gateway this run starts owns its port"
fi

# Every port this run binds must be free, so the readiness checks below can only be answered by
# the fixture and gateway this script starts, never by a server already listening there.
for port in "$FIXTURE_PORT" "$((FIXTURE_PORT + 3))" "$((FIXTURE_PORT + 4))" "$HARNESS_PORT"; do
	if nc -z 127.0.0.1 "$port" 2>/dev/null; then
		fail "port $port is already in use; free it or pick other ports with FIXTURE_PORT / HARNESS_PORT"
	fi
done

mkdir -p tmp
APP_DIR=""
FIXTURE_PID=""
GATEWAY_PID=""
NEWMAN_PID=""

# cleanup stops whichever of Newman, the fixture and the gateway were started, waits for each to
# exit (up to ten seconds of graceful shutdown, then a forced kill), and only then removes the app
# dir, so a gateway still closing its stores never loses the directory under it. INT and TERM are
# ignored from its first line on, so a signal that arrives while it runs cannot interrupt it.
cleanup() {
	trap '' INT TERM
	for pid in $NEWMAN_PID $FIXTURE_PID $GATEWAY_PID; do
		kill "$pid" 2>/dev/null || true
	done
	for pid in $NEWMAN_PID $FIXTURE_PID $GATEWAY_PID; do
		for _ in $(seq 1 50); do
			kill -0 "$pid" 2>/dev/null || break
			sleep 0.2
		done
		kill -9 "$pid" 2>/dev/null || true
		wait "$pid" 2>/dev/null || true
	done
	if [ -n "$APP_DIR" ]; then
		rm -rf "$APP_DIR"
	fi
}
trap cleanup EXIT
trap 'trap "" INT TERM; exit 130' INT
trap 'trap "" INT TERM; exit 143' TERM

# pause sleeps for the given seconds in a way a signal interrupts at once: the shell runs a trap
# only between foreground commands, but a wait on a background child returns as soon as one arrives.
pause() {
	sleep "$1" &
	wait $! || true
}

APP_DIR="$(mktemp -d)"
mkdir "$APP_DIR/fixture-tmp"

# TMPDIR points the fixture at the app dir, so the CA and keys it generates are removed with it.
TMPDIR="$APP_DIR/fixture-tmp" CACHED_READ_RATE_LIMIT_FIXTURE_PORT="$FIXTURE_PORT" node tests/e2e/api/runners/cached-read-rate-limit-fixture.mjs \
	--config-in tests/e2e/api/provider_config/cached-read-rate-limit.config.json \
	--config-out "$APP_DIR/config.json" >tmp/cached-read-fixture.log 2>&1 &
FIXTURE_PID=$!
for _ in $(seq 1 60); do
	[ -s "$APP_DIR/config.json" ] && break
	kill -0 "$FIXTURE_PID" 2>/dev/null || break
	pause 0.5
done
[ -s "$APP_DIR/config.json" ] || fail "the fixture did not write the gateway config; see tmp/cached-read-fixture.log"

BIFROST_SETUP_TOKEN="$SETUP_TOKEN" "$BINARY" -app-dir "$APP_DIR" -host 127.0.0.1 -port "$HARNESS_PORT" >tmp/cached-read-gateway.log 2>&1 &
GATEWAY_PID=$!
for _ in $(seq 1 120); do
	kill -0 "$GATEWAY_PID" 2>/dev/null || break
	curl -fsS --max-time 2 "http://127.0.0.1:$HARNESS_PORT/health" >/dev/null 2>&1 && break
	pause 0.5
done
if ! kill -0 "$GATEWAY_PID" 2>/dev/null || ! kill -0 "$FIXTURE_PID" 2>/dev/null ||
	! curl -fsS --max-time 2 "http://127.0.0.1:$HARNESS_PORT/health" >/dev/null 2>&1; then
	fail "the gateway this run started is not serving /health on $HARNESS_PORT (or the fixture exited); see tmp/cached-read-gateway.log and tmp/cached-read-fixture.log"
fi

# The listener on the gateway port must be the process this run started, or nothing is sent.
owned=0
if [ "$OWNER_TOOL" = ss ]; then
	if ss -Hltnp "sport = :$HARNESS_PORT" 2>/dev/null | grep -q "pid=$GATEWAY_PID,"; then owned=1; fi
else
	if lsof -nP -a -p "$GATEWAY_PID" -iTCP:"$HARNESS_PORT" -sTCP:LISTEN >/dev/null 2>&1; then owned=1; fi
fi
if [ "$owned" != 1 ] || ! kill -0 "$GATEWAY_PID" 2>/dev/null; then
	fail "port $HARNESS_PORT is not held by the gateway this run started (pid $GATEWAY_PID); refusing to run the collection against it"
fi

# Newman runs as a child and is waited for, so a signal reaches the trap while it runs. The
# setup token reaches it on stdin through newman-env.mjs exec, never on its command line; the
# helper passes a signal on to newman.
node tests/e2e/api/runners/lib/newman-env.mjs exec -- newman run tests/e2e/api/collections/provider-harness.json \
	--folder "$FOLDER" \
	--env-var "baseUrl=http://127.0.0.1:$HARNESS_PORT" \
	--env-var cachedReadRateLimitFixture=1 \
	--env-var "cachedReadBedrockControl=http://127.0.0.1:$((FIXTURE_PORT + 4))" \
	< <(printf 'secret:setup_token=%s\0' "$SETUP_TOKEN") &
NEWMAN_PID=$!
status=0
wait "$NEWMAN_PID" || status=$?
NEWMAN_PID=""
exit "$status"
