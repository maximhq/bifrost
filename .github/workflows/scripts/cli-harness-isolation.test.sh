#!/usr/bin/env bash
set -uo pipefail

# Tests that the CLI harness job keeps provider and cloud secrets away from the
# code it installs from npm:
#   - test-cli-harness.sh installs the CLIs in an environment that holds no
#     secret, with lifecycle scripts off (only the CLIs that cannot start without
#     theirs keep them);
#   - the Go harness starts each CLI with an environment built from the gateway
#     URL and key, not a copy of the runner's whole environment.
# The install runs from a copy of the scripts directory under a throwaway root
# with stub npm and go on PATH, so nothing is downloaded, built or started.
#
# Usage: ./cli-harness-isolation.test.sh

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

passed=0
failed=0
ok() { echo "  ok - $1"; passed=$((passed + 1)); }
fail() { echo "FAIL: $1" >&2; failed=$((failed + 1)); }

FAKE="$WORK/root"
mkdir -p "$FAKE/.github/workflows" "$FAKE/tests/e2e/clis" "$WORK/bin" "$WORK/npm-calls"
cp -R "$ROOT/.github/workflows/scripts" "$FAKE/.github/workflows/scripts"
: > "$FAKE/.github/workflows/scripts/setup-go-workspace.sh"

# npm records argv and environment per call; `npm ci` lays down stub CLIs.
cat > "$WORK/bin/npm" <<EOF
#!/usr/bin/env bash
n=\$(ls "$WORK/npm-calls" | wc -l)
printf '%s\n' "\$@" > "$WORK/npm-calls/\$n.argv"
env > "$WORK/npm-calls/\$n.env"
case " \$* " in
  *" --package-lock-only "*) echo '{"lockfileVersion":3}' > package-lock.json ;;
esac
if [[ "\$1" == ci || "\$1" == install ]]; then
  mkdir -p node_modules/.bin
  for c in claude codex opencode; do printf '#!/bin/sh\necho stub 0.0.0\n' > "node_modules/.bin/\$c"; chmod +x "node_modules/.bin/\$c"; done
fi
exit 0
EOF
printf '#!/bin/sh\nexit 97\n' > "$WORK/bin/go"
chmod +x "$WORK/bin/npm" "$WORK/bin/go"

SECRETS=(
  OPENAI_API_KEY=marker-openai-5501
  ANTHROPIC_API_KEY=marker-anthropic-5502
  AWS_SECRET_ACCESS_KEY=marker-aws-5503
  AZURE_API_KEY=marker-azure-5504
  GEMINI_API_KEY=marker-gemini-5505
  BIFROST_API_KEY=marker-gateway-5506
)
(cd "$FAKE" && env "${SECRETS[@]}" PATH="$WORK/bin:$PATH" HOME="$WORK/home" \
  CLAUDE_CODE_VERSION=9.9.1 CODEX_VERSION=9.9.2 OPENCODE_VERSION=9.9.3 \
  timeout 60 bash "$FAKE/.github/workflows/scripts/test-cli-harness.sh" > "$WORK/run.log" 2>&1)

calls="$(ls "$WORK/npm-calls"/*.argv 2>/dev/null | wc -l | tr -d ' ')"
if [[ "$calls" -gt 0 ]]; then
  ok "the CLIs are installed through npm ($calls calls)"
else
  fail "npm was never called: $(tail -3 "$WORK/run.log")"
fi

leaked=""
for f in "$WORK/npm-calls"/*.env; do
  [[ -f "$f" ]] || continue
  for s in "${SECRETS[@]}"; do
    grep -q "${s#*=}" "$f" && leaked+=" ${s%%=*}"
  done
done
if [[ -z "$leaked" ]]; then
  ok "npm runs with no provider, cloud or gateway secret in its environment"
else
  fail "npm saw secrets in its environment:$(tr ' ' '\n' <<<"$leaked" | sort -u | tr '\n' ' ')"
fi

ci_calls="$(grep -l -x 'ci' "$WORK/npm-calls"/*.argv 2>/dev/null || true)"
if [[ -n "$ci_calls" ]] && grep -q -x -- '--ignore-scripts' $ci_calls; then
  ok "npm ci runs with lifecycle scripts off"
else
  fail "npm ci runs lifecycle scripts of every installed package"
fi

# Regression: the requested versions of all three CLIs are still what is resolved.
argv_all="$(cat "$WORK/npm-calls"/*.argv 2>/dev/null)"
for pkg in "@anthropic-ai/claude-code@9.9.1" "@openai/codex@9.9.2" "opencode-ai@9.9.3"; do
  if grep -q -x -F "$pkg" <<<"$argv_all"; then
    ok "npm resolves $pkg"
  else
    fail "npm no longer resolves $pkg"
  fi
done

# --- how the Go harness starts a CLI ---------------------------------------------------
# Copying os.Environ() hands the CLI every provider and cloud secret of the job.
inherit="$(grep -n 'cmd.Env = append(os.Environ()' "$ROOT/tests/e2e/clis/"*.go 2>/dev/null | sed "s|$ROOT/||" || true)"
if [[ -z "$inherit" ]]; then
  ok "the Go harness never starts a CLI with a copy of the whole environment"
else
  fail "a CLI is started with the job's whole environment at $(cut -d: -f1,2 <<<"$inherit" | tr '\n' ' ')"
fi
if grep -q 'cmd.Env = ' "$ROOT/tests/e2e/clis/runner_test.go"; then
  ok "the Go harness still sets an environment for each CLI"
else
  fail "the Go harness no longer sets the CLI environment"
fi

# --- the workflow installs in a step of its own --------------------------------------
# A step's shell holds every secret of its env, and any process of the same user
# can read a parent's environment, so the install runs in a step with none.
steps="$(python3 - "$ROOT/.github/workflows/release-pipeline.yml" <<'PY'
import sys, yaml
job = yaml.safe_load(open(sys.argv[1]))["jobs"]["test-cli-harness"]
install = run = None
for i, st in enumerate(job.get("steps") or []):
    body = str(st.get("run", ""))
    if "test-cli-harness.sh" not in body:
        continue
    phase = str((st.get("env") or {}).get("CLI_HARNESS_PHASE", ""))
    if phase == "install" and install is None:
        install = (i, st)
    elif phase == "run" and run is None:
        run = (i, st)
if not install or not run:
    print("missing: install step %s, run step %s" % (bool(install), bool(run)))
    sys.exit()
env = install[1].get("env") or {}
secret = [k for k, v in env.items() if "secrets." in str(v)]
print("ok" if install[0] < run[0] and not secret and not any("secrets." in str(v) for v in (job.get("env") or {}).values())
      else "install step %d run step %d secrets %s" % (install[0], run[0], secret))
PY
)"
if [[ "$steps" == ok ]]; then
  ok "the CLIs are installed in a workflow step with no secret, before the step that has them"
else
  fail "the CLI install does not run in its own secret-free step ($steps)"
fi

# The run phase installs nothing: npm is never called again once the install step ran.
rm -f "$WORK/npm-calls"/*
(cd "$FAKE" && env "${SECRETS[@]}" PATH="$WORK/bin:$PATH" HOME="$WORK/home" CLI_HARNESS_PHASE=run \
  timeout 60 bash "$FAKE/.github/workflows/scripts/test-cli-harness.sh" > "$WORK/run2.log" 2>&1)
if ! ls "$WORK/npm-calls"/*.argv >/dev/null 2>&1; then
  ok "the run phase installs nothing"
else
  fail "the run phase called npm again: $(cat "$WORK/npm-calls"/*.argv | tr '\n' ' ')"
fi

echo
echo "$passed passed, $failed failed"
[[ "$failed" -eq 0 ]]
