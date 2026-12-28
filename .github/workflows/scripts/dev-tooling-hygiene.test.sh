#!/usr/bin/env bash
set -uo pipefail

# Structure checks for the local developer tooling: the Makefile recipes, the
# compose files the tests start, and the end-to-end fixtures. They pin that a
# debugger or a test store is reachable from this machine only, that a secret
# given to make never lands in a recipe's command line or a shared file, and
# that a fixture does not depend on a third-party host or a CI secret.
# Reads files only; runs no recipe, starts nothing, needs no network.
#
# Usage: ./dev-tooling-hygiene.test.sh

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
MAKEFILE="${MAKEFILE_UNDER_TEST:-$ROOT/Makefile}"

passed=0
failed=0

ok() { echo "  ok - $1"; passed=$((passed + 1)); }
fail() { echo "FAIL: $1" >&2; failed=$((failed + 1)); }

# recipe <target>: prints the rule line and recipe of every definition of target.
recipe() {
  awk -v t="$1" '
    $0 ~ "^"t":" { on = 1; print; next }
    on && /^[^\t#[:space:]][^=]*:/ { on = 0 }
    on { print }
  ' "$MAKEFILE"
}

# --- debugger listeners -----------------------------------------------------------
listens="$(grep -n -- '--listen=' "$MAKEFILE" || true)"
if [[ -z "$listens" ]]; then
  fail "no dlv --listen left in the Makefile (DEBUG=1 support must stay)"
else
  ok "DEBUG=1 still starts a headless debugger"
  wide="$(grep -- '--listen=' "$MAKEFILE" | grep -v -- '--listen=127\.0\.0\.1:' || true)"
  if [[ -z "$wide" ]]; then
    ok "every dlv --listen binds 127.0.0.1"
  else
    fail "dlv listens beyond loopback on $(printf '%s\n' "$wide" | wc -l | tr -d ' ') line(s): $(printf '%s' "$wide" | head -1 | sed 's/^[[:space:]]*//' | cut -c1-120)"
  fi
fi

# --- secrets given on the make command line ---------------------------------------
# A make variable expanded into a recipe is part of the command line make hands
# the shell, readable by any local user from the process table. The shell reads
# the value from its environment instead.
for var in API_KEY POSTGRES_URL; do
  hits="$(grep -n "\$($var)" "$MAKEFILE" || true)"
  if [[ -z "$hits" ]]; then
    ok "\$($var) is never expanded into a recipe"
  else
    fail "\$($var) is expanded into a recipe at line(s) $(printf '%s\n' "$hits" | cut -d: -f1 | tr '\n' ' ')"
  fi
done

if recipe run-cli-harness-test | grep -q 'BIFROST_API_KEY="\$\${API_KEY'; then
  ok "the CLI harness still reads API_KEY from the environment"
else
  fail "the CLI harness no longer passes API_KEY through as BIFROST_API_KEY"
fi

defs="$(grep -c '^run-log-store-matrix:' "$MAKEFILE")"
if [[ "$defs" == 1 ]]; then
  ok "run-log-store-matrix is defined once"
else
  fail "run-log-store-matrix is defined $defs times"
fi
if recipe run-log-store-matrix | grep -q 'BIFROST_E2E_POSTGRES_URL='; then
  ok "the log store matrix still hands the Postgres URL to its runner"
else
  fail "the log store matrix no longer passes BIFROST_E2E_POSTGRES_URL"
fi

# Newman takes credentials from an environment file, never from --env-var.
cred_args="$(grep -n -- '--env-var' "$MAKEFILE" \
  | grep -E '\$\$\{?(OPENAI_API_KEY|ANTHROPIC_API_KEY|GEMINI_API_KEY|CHATGPT_ACCESS_TOKEN|AWS_ACCESS_KEY_ID|AWS_SECRET_ACCESS_KEY|AWS_SESSION_TOKEN|VERTEX_ACCESS_TOKEN_VAL|AZURE_API_KEY)\b' || true)"
if [[ -z "$cred_args" ]]; then
  ok "no newman --env-var carries a credential"
else
  fail "newman gets a credential on its command line at line(s) $(printf '%s\n' "$cred_args" | cut -d: -f1 | tr '\n' ' ')"
fi
if grep -q -- '--env-var "baseUrl=' "$MAKEFILE"; then
  ok "newman still gets its non-secret settings"
else
  fail "newman no longer gets baseUrl"
fi

# --- integration test logs ----------------------------------------------------------
# A fixed name in a shared temp dir lets another user read the gateway log or
# plant a link there, and two runs at once write into one file.
fixed="$(grep -n '/tmp/bifrost-test\.log' "$MAKEFILE" || true)"
if [[ -z "$fixed" ]]; then
  ok "no recipe writes the fixed /tmp/bifrost-test.log"
else
  fail "the fixed /tmp/bifrost-test.log is used at line(s) $(printf '%s\n' "$fixed" | cut -d: -f1 | tr '\n' ' ')"
fi
for target in test-integrations-py test-integrations-ts; do
  body="$(recipe "$target")"
  if grep -q 'mktemp' <<<"$body" && grep -q 'umask 077' <<<"$body"; then
    ok "$target logs to a private file made for its run"
  else
    fail "$target does not make a private log file for its run (mktemp under umask 077)"
  fi
  if grep -q -- '-app-dir tests/integrations/' <<<"$body"; then
    ok "$target still starts the gateway with its integration config"
  else
    fail "$target no longer starts the gateway with its integration config"
  fi
done

# line_of <text> <body>: the first line number of text in body, or 0.
line_of() { grep -nF -- "$1" <<<"$2" | head -1 | cut -d: -f1 | grep . || echo 0; }

# A trap that removes a path variable runs on every exit, so the variable is set
# to empty before the trap exists: an inherited value is never removed.
harness="$(recipe run-provider-harness-test)"
init="$(line_of 'NEWMAN_ENV_DIR=""' "$harness")"
trapline="$(line_of 'trap cleanup EXIT' "$harness")"
if [[ "$init" -gt 0 && "$trapline" -gt 0 && "$init" -lt "$trapline" ]]; then
  ok "the harness empties NEWMAN_ENV_DIR before its cleanup trap"
else
  fail "the harness can remove an inherited NEWMAN_ENV_DIR (set at line $init, trap at line $trapline)"
fi
# Every report the harness writes is private, and one that cannot be cleaned is
# deleted and fails the run instead of being kept with a warning.
umask_line="$(grep -nE '^[[:space:]]*umask 077; \\$' <<<"$harness" | head -1 | cut -d: -f1 | grep . || echo 0)"
first_newman="$(line_of 'newman run' "$harness")"
if [[ "$umask_line" -gt 0 && "$umask_line" -lt "$first_newman" ]]; then
  ok "the harness writes every file under umask 077 before newman runs"
else
  fail "the harness writes reports under the regular umask"
fi
harness_code="$(grep -v '^[[:space:]]*: "' <<<"$harness")"
if grep -q 'strip_report.*|| say' <<<"$harness_code" || grep -qE 'strip_report [^|]*; \\$' <<<"$harness_code"; then
  fail "a failed report clean-up does not fail the harness"
else
  ok "a failed report clean-up fails the harness"
fi
# Only a cleaned report is slimmed: the slim step keeps the head and tail of large
# bodies, so it runs after the cleaner, and only when the cleaner succeeded.
strip_fn="$(awk '/strip_report\(\) \{/ {on=1} on {print} on && /^[[:space:]]*\}; \\$/ {exit}' <<<"$harness_code")"
clean_at="$(grep -n 'newman-env.mjs strip' <<<"$strip_fn" | head -1 | cut -d: -f1 | grep . || echo 0)"
slim_at="$(grep -n 'slim_report "' <<<"$strip_fn" | head -1 | cut -d: -f1 | grep . || echo 0)"
if [[ "$clean_at" -gt 0 && "$slim_at" -gt "$clean_at" ]] && grep -q 'if node tests/e2e/api/runners/lib/newman-env.mjs strip' <<<"$strip_fn"; then
  ok "the harness cleans a report before anything slims it"
else
  fail "the harness slims a report before cleaning it (clean at $clean_at, slim at $slim_at)"
fi
# A signal handler exits with the signal's status; cleanup runs once, from EXIT, so the
# recipe never resumes after removing its private directory.
if grep -q "trap cleanup EXIT INT" <<<"$harness" || ! grep -q "trap 'exit 130' INT" <<<"$harness"; then
  fail "the harness runs its cleanup as a signal handler that returns into the recipe"
else
  ok "the harness exits on a signal and cleans up once, from EXIT"
fi
for target in test-integrations-py test-integrations-ts; do
  body="$(recipe "$target")"
  # The processes the trap signals are waited for before the log goes.
  stopper="$(awk '/stop_test_processes\(\) \{/{on=1} on{print} on&&/return 0;/{exit}' <<<"$body")"
  if grep -qF 'wait $$BIFROST_PID' <<<"$stopper" && grep -qF 'wait $$TAIL_PID' <<<"$stopper"; then
    ok "$target waits for the gateway and the log reader before removing the log"
  else
    fail "$target removes its log without waiting for the processes it signalled"
  fi
  init="$(line_of 'BIFROST_TEST_LOG=""' "$body")"
  trapline="$(line_of 'trap on_test_exit EXIT' "$body")"
  made="$(line_of 'mktemp' "$body")"
  if [[ "$init" -gt 0 && "$trapline" -gt "$init" && "$made" -gt "$trapline" ]] \
    && grep -q "trap 'exit 130' INT" <<<"$body" && grep -q "trap 'exit 143' TERM" <<<"$body"; then
    ok "$target removes its log through a trap on every exit, signals included"
  else
    fail "$target has no exit trap for its log set up before the log (init $init, trap $trapline, mktemp $made)"
  fi
done

# --- docs preview ---------------------------------------------------------------------
docs="$(recipe docs | grep -o 'mintlify@[^ ]*' || true)"
if [[ "$docs" =~ ^mintlify@[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  ok "make docs runs an exact Mintlify version ($docs)"
else
  fail "make docs runs '${docs:-no mintlify}', not an exact version"
fi

# --- compose files ----------------------------------------------------------------------
# compose_ports <file>: prints the number of published ports, then the entries
# that publish on an address other than 127.0.0.1. A long-form entry without
# host_ip publishes on every interface, with or without "published" (without it,
# on a random host port), so every long-form entry must name 127.0.0.1.
compose_ports() {
  python3 - "$1" <<'PY'
import sys, yaml
doc = yaml.safe_load(open(sys.argv[1]))
bad, total = [], 0
for name, svc in (doc.get("services") or {}).items():
    for p in svc.get("ports") or []:
        total += 1
        if isinstance(p, dict):
            if p.get("host_ip") != "127.0.0.1":
                bad.append(f"{name}:{p}")
            continue
        s = str(p)
        # "container" alone publishes on a random host port of every interface too.
        if not s.startswith("127.0.0.1:"):
            bad.append(f"{name}:{s}")
print(total)
print(" ".join(bad))
PY
}

# The check itself: long-form entries without host_ip are reported, with or
# without "published"; a loopback long-form entry passes.
probe_dir="$(mktemp -d)"
trap 'rm -f "$probe_dir"/compose.yml; rmdir "$probe_dir" 2>/dev/null' EXIT
printf '%s\n' 'services:' '  a:' '    ports:' '      - target: 6379' \
  '      - target: 6380' '        published: 6380' \
  '      - target: 6381' '        published: 6381' '        host_ip: 127.0.0.1' > "$probe_dir/compose.yml"
probe_bad="$(compose_ports "$probe_dir/compose.yml" | sed -n 2p)"
if [[ "$probe_bad" == *"'target': 6379"* && "$probe_bad" == *"'target': 6380"* && "$probe_bad" != *"'target': 6381"* ]]; then
  ok "the compose check reports long-form ports without host_ip and keeps loopback ones"
else
  fail "the compose check does not report every long-form port without host_ip: '$probe_bad'"
fi

for compose in .github/workflows/configs/docker-compose.yml tests/docker-compose.yml framework/docker-compose.yml; do
  out="$(compose_ports "$ROOT/$compose")"
  total="$(sed -n 1p <<<"$out")"
  bad="$(sed -n 2p <<<"$out")"
  if [[ "$total" -gt 0 && -z "$bad" ]]; then
    ok "$compose publishes every port on 127.0.0.1 only"
  elif [[ "$total" -eq 0 ]]; then
    fail "$compose publishes no port (the tests reach the stores through localhost)"
  else
    fail "$compose publishes on every interface: $bad"
  fi
done

# --- SSE registry fixture -------------------------------------------------------------
fixture="$ROOT/tests/e2e/features/mcp-registry/mcp-registry.data.ts"
# Only the SSE client factory dials its URL; the other factories' placeholder hosts
# are never reached (those specs intercept the create call).
sse_fn="$(awk '/^export function createSSEClientData/{on=1} on{print} on&&/^}/{exit}' "$fixture")"
# external_urls: the lines of stdin with a URL whose host is not exactly
# localhost or 127.0.0.1 (a port, or a ${...} port, may follow; localhost.example
# is external).
external_urls() {
  grep -nE 'https?://' | grep -vE 'https?://(localhost|127\.0\.0\.1)(:([0-9]+|[$][{][^}]*[}]))?([/"'"'"'`?#[:space:]]|$)' || true
}
probe_urls="$(printf '%s\n' 'url: "http://localhost.example/sse",' 'url: "http://127.0.0.1.example/sse",' \
  'url: "http://localhost:3000/sse",' 'url: `http://127.0.0.1:${port}/sse`,' | external_urls)"
if [[ "$(grep -c . <<<"$probe_urls")" -eq 2 && "$probe_urls" == *localhost.example* && "$probe_urls" == *127.0.0.1.example* ]]; then
  ok "the fixture host check compares the whole host name"
else
  fail "the fixture host check matches a host name prefix: '$probe_urls'"
fi
external="$(external_urls <<<"$sse_fn")"
if [[ -z "$sse_fn" ]]; then
  fail "createSSEClientData not found in the SSE registry fixture"
fi
if [[ -z "$external" ]]; then
  ok "the SSE registry fixture names no external host"
else
  fail "the SSE registry fixture names an external host: $(printf '%s' "$external" | head -1 | sed 's/^[[:space:]]*//' | cut -c1-120)"
fi
secret_refs="$(grep -n 'MCP_SSE_HEADERS' "$ROOT/.github/workflows/e2e-tests.yml" "$ROOT/.github/workflows/scripts/test-e2e-ui.sh" || true)"
if [[ -z "$secret_refs" ]]; then
  ok "the e2e workflow hands no MCP_SSE_HEADERS secret to the tests"
else
  fail "MCP_SSE_HEADERS still reaches the e2e run: $(printf '%s\n' "$secret_refs" | sed "s|$ROOT/||" | cut -d: -f1,2 | tr '\n' ' ')"
fi
if grep -q "connectionType: 'sse'" "$fixture"; then
  ok "the SSE registry fixture still builds an SSE client"
else
  fail "the SSE registry fixture no longer builds an SSE client"
fi

# --- transcription round-trip audio ----------------------------------------------------
# The round-trip helpers hold the generated speech in memory; writing it under a
# predictable name in the shared temp dir lets another user swap the file.
for f in core/internal/llmtests/transcription.go core/internal/llmtests/transcription_stream.go; do
  temp="$(grep -nE 'os\.(WriteFile|TempDir|CreateTemp|Create)\(' "$ROOT/$f" || true)"
  if [[ -z "$temp" ]]; then
    ok "$f writes no temp file"
  else
    fail "$f writes a temp file at line(s) $(printf '%s\n' "$temp" | cut -d: -f1 | tr '\n' ' ')"
  fi
  if grep -q 'Audio' "$ROOT/$f"; then
    ok "$f still uses the generated audio"
  else
    fail "$f no longer uses the generated audio"
  fi
done

# The other audio helpers write only into the test's private temporary directory.
for f in core/internal/llmtests/audio_validation.go core/internal/llmtests/speech_synthesis.go; do
  shared="$(grep -nE 'os\.TempDir\(\)|0644' "$ROOT/$f" || true)"
  if [[ -z "$shared" ]]; then
    ok "$f writes no file into the shared temp dir"
  else
    fail "$f writes into the shared temp dir at line(s) $(printf '%s\n' "$shared" | cut -d: -f1 | tr '\n' ' ')"
  fi
done

echo
echo "$passed passed, $failed failed"
[[ "$failed" -eq 0 ]]
