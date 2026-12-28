#!/usr/bin/env bash
set -uo pipefail

# Tests that the release benchmarks run the reviewed commit of
# maximhq/bifrost-benchmarking and nothing newer: both checkouts in
# release-pipeline.yml name one fixed commit, and cost-accuracy-test.sh and
# load-test.sh, when run in CI, refuse a checkout at any other commit and never
# pull or clone that repository.
#
# Assumed interface: the workflow passes the reviewed commit to both scripts as
# BENCHMARK_SHA; in CI (CI or GITHUB_ACTIONS set) a script fails before building
# anything when BENCHMARK_DIR is missing or its HEAD is not BENCHMARK_SHA.
#
# The scripts run from a copy of the scripts directory under a throwaway root,
# with stub docker, go and vegeta on PATH and git wrapped to record every call
# and refuse clone, pull and fetch,
# so nothing is built, started or fetched.
#
# Usage: ./benchmark-pin.test.sh

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
REAL_GIT="$(command -v git)"
G=("$REAL_GIT" -c user.name=t -c user.email=t@example.com)

passed=0
failed=0
ok() { echo "  ok - $1"; passed=$((passed + 1)); }
fail() { echo "FAIL: $1" >&2; failed=$((failed + 1)); }

# --- workflow pin -----------------------------------------------------------------------
# pin_check <workflow>: prints "ok <sha>" when both bifrost-benchmarking checkouts
# and both benchmark script steps resolve to one 40-hex commit, or "bad: <why>".
# ${{ env.X }} is resolved through the step, job and workflow env, so a workflow
# value that is a branch name fails here, not only at run time.
pin_check() {
  python3 - "$1" <<'PY'
import re, sys, yaml
doc = yaml.safe_load(open(sys.argv[1]))
wf_env = doc.get("env") or {}
def resolve(value, *envs):
    value = str(value if value is not None else "")
    for _ in range(5):
        m = re.fullmatch(r"\$\{\{\s*env\.([A-Za-z_][A-Za-z0-9_]*)\s*\}\}", value)
        if not m:
            return value
        # The innermost env that sets the name wins; an entry that names itself
        # (BENCHMARK_SHA: ${{ env.BENCHMARK_SHA }}) is read from the next level out.
        found = None
        for level in reversed([wf_env, *envs]):
            v = (level or {}).get(m.group(1))
            if v is not None and str(v) != value:
                found = v
                break
        value = str(found if found is not None else "")
    return value
refs, envs, loose = [], [], []
# A checkout or script step with an if: condition can be skipped, and one with
# continue-on-error can fail without failing its job. Any if: is refused, false
# included (a step that never runs pins nothing); continue-on-error may only be false.
def note_loose(job_name, st):
    if "if" in st:
        loose.append(f"{job_name} step '{st.get('name')}' has if: {st['if']!r}")
    v = st.get("continue-on-error")
    if v is not None and v is not False and str(v).strip().lower() != "false":
        loose.append(f"{job_name} step '{st.get('name')}' has continue-on-error: {v!r}")
for name, job in (doc.get("jobs") or {}).items():
    steps = job.get("steps") or []
    for st in steps:
        w = st.get("with") or {}
        if w.get("repository") == "maximhq/bifrost-benchmarking":
            refs.append(resolve(w.get("ref"), job.get("env"), st.get("env")))
            note_loose(name, st)
    for st in steps:
        run = str(st.get("run", ""))
        if "cost-accuracy-test.sh" in run or "load-test.sh" in run:
            env = {**(job.get("env") or {}), **(st.get("env") or {})}
            envs.append(resolve(env.get("BENCHMARK_SHA"), job.get("env"), st.get("env")))
            note_loose(name, st)
values = set(refs) | set(envs)
if loose:
    print("bad: " + "; ".join(loose))
elif len(refs) < 2 or len(envs) < 2:
    print(f"bad: found {len(refs)} checkouts and {len(envs)} script steps")
elif len(values) != 1:
    print(f"bad: checkouts {refs} and scripts {envs} do not name one commit")
elif not re.fullmatch(r"[0-9a-f]{40}", next(iter(values))):
    print(f"bad: the commit {next(iter(values))!r} is not a 40-hex SHA")
else:
    print(f"ok {next(iter(values))}")
PY
}
pin="$(pin_check "$ROOT/.github/workflows/release-pipeline.yml")"
if [[ "$pin" == ok\ * ]]; then
  ok "both bifrost-benchmarking checkouts and both benchmark scripts get one fixed commit (${pin#ok })"
else
  fail "the release benchmarks are not pinned to one commit: ${pin}"
fi
# The check itself: a benchmark checkout allowed to fail fails it.
awk '{print} /- name: Checkout bifrost-benchmarking/ && !done {sub(/- name:.*/, "  continue-on-error: true"); print; done=1}' \
  "$ROOT/.github/workflows/release-pipeline.yml" > "$WORK/loose-pin.yml"
if grep -q 'continue-on-error: true' "$WORK/loose-pin.yml" && [[ "$(pin_check "$WORK/loose-pin.yml")" == bad:*continue-on-error* ]]; then
  ok "a benchmark checkout with continue-on-error fails the pin check"
else
  fail "a benchmark checkout with continue-on-error passes the pin check: $(pin_check "$WORK/loose-pin.yml")"
fi
# The check itself: a benchmark checkout or script step with if: false never runs and
# fails it; continue-on-error: false is accepted.
for probe in "Checkout bifrost-benchmarking|checkout" "Run cost accuracy test|script step"; do
  step="${probe%%|*}" what="${probe#*|}"
  awk -v step="- name: $step" '{print} index($0, step) && !done {sub(/- name:.*/, "  if: false"); print; done=1}' \
    "$ROOT/.github/workflows/release-pipeline.yml" > "$WORK/skipped-pin.yml"
  if grep -q '^ *if: false$' "$WORK/skipped-pin.yml" && [[ "$(pin_check "$WORK/skipped-pin.yml")" == bad:*"if: False"* ]]; then
    ok "a benchmark $what with if: false fails the pin check"
  else
    fail "a benchmark $what with if: false passes the pin check: $(pin_check "$WORK/skipped-pin.yml")"
  fi
done
awk '{print} /- name: Checkout bifrost-benchmarking/ && !done {sub(/- name:.*/, "  continue-on-error: false"); print; done=1}' \
  "$ROOT/.github/workflows/release-pipeline.yml" > "$WORK/strict-pin.yml"
if grep -q 'continue-on-error: false' "$WORK/strict-pin.yml" && [[ "$(pin_check "$WORK/strict-pin.yml")" == ok\ * ]]; then
  ok "a benchmark checkout with continue-on-error: false passes the pin check"
else
  fail "a benchmark checkout with continue-on-error: false fails the pin check: $(pin_check "$WORK/strict-pin.yml")"
fi
# The check itself: a workflow whose BENCHMARK_SHA is a branch name fails it.
sed -E 's/^(  BENCHMARK_SHA: ).*/\1main/' "$ROOT/.github/workflows/release-pipeline.yml" > "$WORK/branch-pin.yml"
if grep -q '^  BENCHMARK_SHA: main$' "$WORK/branch-pin.yml" && [[ "$(pin_check "$WORK/branch-pin.yml")" == bad:* ]]; then
  ok "a workflow BENCHMARK_SHA that names a branch fails the pin check"
else
  fail "a workflow BENCHMARK_SHA of 'main' passes the pin check"
fi

# --- sandbox ----------------------------------------------------------------------------
FAKE="$WORK/root"
mkdir -p "$FAKE/.github/workflows" "$FAKE/tmp" "$WORK/bin"
cp -R "$ROOT/.github/workflows/scripts" "$FAKE/.github/workflows/scripts"
cp -R "$ROOT/.github/workflows/configs" "$FAKE/.github/workflows/configs" 2>/dev/null || true
: > "$FAKE/.github/workflows/scripts/setup-go-workspace.sh"
printf '#!/bin/sh\nexit 0\n' > "$FAKE/tmp/bifrost-http"
chmod +x "$FAKE/tmp/bifrost-http"

cat > "$WORK/bin/go" <<EOF
#!/usr/bin/env bash
echo "go \$*" >> "$WORK/calls.log"
exit 97
EOF
cat > "$WORK/bin/docker" <<EOF
#!/usr/bin/env bash
echo "docker \$*" >> "$WORK/calls.log"
[[ "\$*" == *"ps -q"* ]] && echo stub-container
exit 0
EOF
printf '#!/bin/sh\nexit 0\n' > "$WORK/bin/vegeta"
# Network operations are recorded and refused, so a run never reaches GitHub. Each
# refused call is also kept in network.log, which run_script never clears, so a
# pull that a script tolerates (|| true) is still seen after any run.
cat > "$WORK/bin/git" <<EOF
#!/usr/bin/env bash
echo "git \$*" >> "$WORK/calls.log"
for a in "\$@"; do
  case "\$a" in clone|pull|fetch|ls-remote) echo "git \$*" >> "$WORK/network.log"; echo "git \$a refused by the test" >&2; exit 128 ;; esac
done
exec "$REAL_GIT" "\$@"
EOF
chmod +x "$WORK/bin/"*

# A local stand-in for bifrost-benchmarking with two commits.
BENCH="$WORK/bench"
mkdir -p "$BENCH/mocker" "$BENCH/hitter"
"$REAL_GIT" init -q "$BENCH"
echo 'package main' > "$BENCH/mocker/main.go"
echo 'package main' > "$BENCH/hitter/main.go"
"${G[@]}" -C "$BENCH" add -A && "${G[@]}" -C "$BENCH" commit -qm reviewed
REVIEWED="$("$REAL_GIT" -C "$BENCH" rev-parse HEAD)"
echo '// newer' >> "$BENCH/hitter/main.go"
"${G[@]}" -C "$BENCH" commit -qam newer
NEWER="$("$REAL_GIT" -C "$BENCH" rev-parse HEAD)"

# run_script <script> <bench dir> <expected sha>: runs the copy in CI mode;
# sets RC, OUT and CALLS.
run_script() {
  : > "$WORK/calls.log"
  OUT="$(cd "$FAKE" && PATH="$WORK/bin:$PATH" CI=true GITHUB_ACTIONS=true SKIP_GATEWAY_BUILD=1 \
    BENCHMARK_DIR="$2" BENCHMARK_SHA="$3" HOME="$WORK/home" \
    timeout 60 bash "$FAKE/.github/workflows/scripts/$1" 2>&1)"
  RC=$?
  CALLS="$(cat "$WORK/calls.log")"
}

for script in cost-accuracy-test.sh load-test.sh; do
  "$REAL_GIT" -C "$BENCH" checkout -q --detach "$NEWER"
  run_script "$script" "$BENCH" "$REVIEWED"
  if [[ "$RC" -ne 0 ]] && ! grep -q '^go ' <<<"$CALLS" && grep -q "$REVIEWED\|BENCHMARK_SHA" <<<"$OUT"; then
    ok "$script refuses a benchmark checkout at another commit before building"
  else
    fail "$script ran on a benchmark checkout at another commit (exit $RC; go calls: $(grep -c '^go ' <<<"$CALLS"))"
  fi

  # Without a prebuilt gateway a script would build one: the checkout is validated
  # before anything is built or installed.
  mv "$FAKE/tmp/bifrost-http" "$WORK/bifrost-http.saved"
  run_script "$script" "$WORK/missing-bench" "$REVIEWED"
  mv "$WORK/bifrost-http.saved" "$FAKE/tmp/bifrost-http"
  if [[ "$RC" -ne 0 ]] && ! grep -q '^git clone' <<<"$CALLS" && [[ ! -d "$WORK/missing-bench" ]]; then
    ok "$script fails on a missing benchmark checkout instead of cloning one"
  else
    fail "$script cloned or went on without a benchmark checkout (exit $RC)"
  fi
  if grep -q '^go ' <<<"$CALLS"; then
    fail "$script built or installed something before validating the benchmark checkout: $(grep '^go ' <<<"$CALLS" | head -1)"
  else
    ok "$script validates the benchmark checkout before building anything"
  fi

  # Regression: the reviewed commit gets through to the mocker build.
  "$REAL_GIT" -C "$BENCH" checkout -q --detach "$REVIEWED"
  run_script "$script" "$BENCH" "$REVIEWED"
  if grep -q '^go ' <<<"$CALLS"; then
    ok "$script goes on to build with the reviewed commit"
  else
    fail "$script stopped before building with the reviewed commit (exit $RC): $(tail -3 <<<"$OUT")"
  fi

  # Across all three runs (another commit, no checkout, the reviewed commit) the
  # script never tried to pull, clone or fetch, even where it went on afterwards.
  if [[ -s "$WORK/network.log" ]]; then
    fail "$script tried to update the benchmark checkout: $(head -1 "$WORK/network.log")"
  else
    ok "$script never pulls, clones or fetches the benchmark repository in any run"
  fi
  : > "$WORK/network.log"
done

# The load generator the load test installs when the runner has none is one fixed release.
if grep -qE 'vegeta/v12@v12\.[0-9]+\.[0-9]+' "$ROOT/.github/workflows/scripts/load-test.sh" \
  && ! grep -qE 'vegeta/v12@latest' "$ROOT/.github/workflows/scripts/load-test.sh"; then
  ok "load-test.sh installs vegeta at an exact version"
else
  fail "load-test.sh installs vegeta at a moving version"
fi

echo
echo "$passed passed, $failed failed"
[[ "$failed" -eq 0 ]]
