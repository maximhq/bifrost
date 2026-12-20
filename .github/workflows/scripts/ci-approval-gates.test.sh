#!/usr/bin/env bash
set -uo pipefail

# Checks the workflows that decide what code runs next to secrets, and what a
# scan result means:
#   - pr-tests.yml and run-core-tests.yml resolve the commit to test in a job
#     that holds no secret, before the secret-bearing job starts, and that job
#     checks out exactly that commit (an approval is given for one commit).
#   - ui-i18n.yml asks for the same approval environment as workflow-lint.yml
#     before an outside pull request gets a runner.
#   - every job that runs outside-contributor code checks out with
#     persist-credentials: false, so the job token is not left in .git/config.
#   - the Snyk steps pass only when the scan completed and left a valid SARIF
#     file; the steps' own scripts run here against a stub snyk.
# Reads the workflow files with PyYAML; runs no workflow and needs no network.
#
# Usage: ./ci-approval-gates.test.sh

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WF="$(cd "$SCRIPT_DIR/.." && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

passed=0
failed=0

# --- structure checks ---------------------------------------------------------------
# The Python below prints one "ok - ..." or "FAIL: ..." line per check.
structure="$(python3 - "$WF" <<'PY'
import re, subprocess, sys, yaml

wf = sys.argv[1]

def load(name):
    with open(f"{wf}/{name}") as f:
        return yaml.safe_load(f)

def report(cond, label, detail=""):
    print(f"  ok - {label}" if cond else f"FAIL: {label}{': ' + detail if detail else ''}")

def steps_text(job):
    return "\n".join(yaml.safe_dump(s) for s in job.get("steps") or [])

def job_text(job):
    return yaml.safe_dump(job)

def needs_of(job):
    n = job.get("needs") or []
    return [n] if isinstance(n, str) else list(n)

def checkout_refs(job):
    return [
        (s.get("with") or {}).get("ref")
        for s in job.get("steps") or []
        if str(s.get("uses", "")).startswith("actions/checkout@") and (s.get("with") or {}).get("path") != ".ci-trusted"
    ]

def ref_is_exactly(ref, want):
    # A checkout ref is the one expression ${{ <want> }}, so no other value
    # (a branch input, the event's ref) can be preferred over the approved commit.
    return re.fullmatch(r"\$\{\{\s*" + re.escape(want) + r"\s*\}\}", str(ref or "")) is not None

for ref, expected in [
    ("${{ needs.authorize.outputs.sha }}", True),
    ("${{needs.authorize.outputs.sha}}", True),
    ("${{ inputs.branch || needs.authorize.outputs.sha }}", False),
    ("${{ needs.authorize.outputs.sha || github.ref }}", False),
    ("refs/heads/${{ needs.authorize.outputs.sha }}", False),
    (None, False),
]:
    report(ref_is_exactly(ref, "needs.authorize.outputs.sha") is expected,
           f"the checkout ref check {'accepts' if expected else 'refuses'} {ref!r}")

def failure_stops(step, job=None):
    # A step's failure stops its job only without continue-on-error. Absent or
    # false lets it stop the job; true, "true" or any expression may not. For a
    # scan, a job-level continue-on-error also lets the workflow pass.
    for holder in (step, job or {}):
        v = holder.get("continue-on-error")
        if v is not None and v is not False and str(v).strip().lower() != "false":
            return False
    return True

for fixture, expected in [
    ({}, True),
    ({"continue-on-error": False}, True),
    ({"continue-on-error": "false"}, True),
    ({"continue-on-error": True}, False),
    ({"continue-on-error": "true"}, False),
    ({"continue-on-error": "${{ always() }}"}, False),
]:
    report(failure_stops(fixture) is expected,
           f"the failure check {'accepts' if expected else 'refuses'} continue-on-error {fixture.get('continue-on-error', '(absent)')!r}")
report(failure_stops({}, {"continue-on-error": True}) is False, "the failure check refuses a job-level continue-on-error")

def runs_unconditionally(holder):
    # A step (or job) with an if: condition can be skipped, and a skipped guard or
    # scan neither stops the job nor scans anything, so these must carry none.
    return "if" not in holder

for fixture, expected in [
    ({}, True),
    ({"if": "${{ false }}"}, False),
    ({"if": False}, False),
    ({"if": "github.event_name == 'push'"}, False),
]:
    report(runs_unconditionally(fixture) is expected,
           f"the step condition check {'accepts' if expected else 'refuses'} if {fixture.get('if', '(absent)')!r}")

for value, expected in [
    ("${{ needs.authorize.outputs.sha }}", True),
    ("${{ needs.authorize.outputs.sha || github.sha }}", False),
    ("${{ github.sha }}", False),
]:
    report(ref_is_exactly(value, "needs.authorize.outputs.sha") is expected,
           f"the sha check's env mapping check {'accepts' if expected else 'refuses'} {value!r}")

def check_binding(name, mode, protected_marker):
    doc = load(name)
    jobs = doc["jobs"]
    protected = {k: j for k, j in jobs.items() if protected_marker(j)}
    report(len(protected) == 1, f"{name}: one job holds the test secrets", str(list(protected)))
    if len(protected) != 1:
        return
    pname, pjob = next(iter(protected.items()))
    resolvers = {
        k: j for k, j in jobs.items()
        if k != pname and f"resolve-test-ref.sh {mode}" in steps_text(j)
    }
    report(
        f"resolve-test-ref.sh {mode}" not in steps_text(pjob),
        f"{name}: the secret-bearing job does not resolve the commit itself",
        f"{pname} still runs resolve-test-ref.sh after it starts",
    )
    report(len(resolvers) == 1, f"{name}: a separate job resolves the commit", f"found {list(resolvers)}")
    if len(resolvers) != 1:
        return
    rname, rjob = next(iter(resolvers.items()))
    rtext = job_text(rjob)
    report("secrets." not in rtext, f"{name}: the resolving job references no secret")
    report("environment" not in rjob, f"{name}: the resolving job needs no approval of its own")
    # A job without its own permissions block gets the workflow's.
    perms = rjob.get("permissions") or doc.get("permissions") or {}
    report(
        isinstance(perms, dict) and perms.get("contents") == "read" and all(v in ("read", "none") for v in perms.values()),
        f"{name}: the resolving job has a read-only token", str(perms),
    )
    report("sha" in (rjob.get("outputs") or {}), f"{name}: the resolving job outputs the sha")
    report(rname in needs_of(pjob), f"{name}: the secret-bearing job needs the resolving job", str(needs_of(pjob)))
    want = f"needs.{rname}.outputs.sha"
    refs = checkout_refs(pjob)
    report(bool(refs) and all(ref_is_exactly(r, want) for r in refs), f"{name}: every checkout uses {want} alone", str(refs))
    for st in pjob.get("steps") or []:
        if str(st.get("uses", "")).startswith("actions/checkout@") and (st.get("with") or {}).get("path") != ".ci-trusted":
            report(runs_unconditionally(st), f"{name}: the checkout of {want} always runs (no if: condition)", str(st.get("if")))
    report("steps.pr.outputs" not in steps_text(pjob) and "steps.ref.outputs" not in steps_text(pjob),
           f"{name}: no step reads the old in-job resolver outputs")
    # The checkout must never fall back to the event's own commit: a step before it
    # stops the job when the sha it received is not a full commit SHA.
    steps = pjob.get("steps") or []
    first_checkout = next((i for i, st in enumerate(steps)
                           if str(st.get("uses", "")).startswith("actions/checkout@")
                           and (st.get("with") or {}).get("path") != ".ci-trusted"), None)
    # The guard receives the sha through one env entry that is exactly the
    # expression the checkout uses, so the two cannot be handed different values.
    guards = [st for st in steps[:first_checkout or 0]
              if any(ref_is_exactly(v, want) for v in (st.get("env") or {}).values()) and st.get("run")]
    report(bool(guards), f"{name}: a step checks the received sha, passed exactly as {want}, before the checkout")
    for st in guards[:1]:
        report(failure_stops(st), f"{name}: the sha check stops the job when it fails (no continue-on-error)",
               str(st.get("continue-on-error")))
        report(runs_unconditionally(st), f"{name}: the sha check always runs (no if: condition)", str(st.get("if")))
        var = next(k for k, v in (st.get("env") or {}).items() if ref_is_exactly(v, want))
        def runs_with(value):
            return subprocess.run(["bash", "-eo", "pipefail", "-c", st["run"]], env={"PATH": "/usr/bin:/bin", var: value},
                                  capture_output=True).returncode
        report(runs_with("") != 0, f"{name}: an empty sha stops the job before the checkout")
        report(runs_with("main") != 0, f"{name}: a branch name instead of a sha stops the job")
        report(runs_with("0123456789abcdef0123456789abcdef01234567") == 0, f"{name}: a full sha passes the check")
    return pname, pjob, want

# pr-tests.yml: the approval environment is the gate.
r = check_binding("pr-tests.yml", "pr", lambda j: "environment" in j)
if r:
    pname, pjob, want = r
    env = pjob.get("environment") or {}
    shown = str(pjob.get("name", "")) + " " + str(env.get("url", "") if isinstance(env, dict) else "")
    report(want in shown, "pr-tests.yml: the job name or environment URL shows the commit being approved", shown)
doc = load("pr-tests.yml")
on = doc.get(True) or doc.get("on")
report("pr_number" in ((on.get("workflow_dispatch") or {}).get("inputs") or {}),
       "pr-tests.yml: a PR is still picked by its number")

# run-core-tests.yml: the job that carries the provider secrets.
check_binding("run-core-tests.yml", "branch", lambda j: "secrets.OPENAI_API_KEY" in job_text(j))

# ui-i18n.yml takes the same environment expression as workflow-lint.yml.
lint = load("workflow-lint.yml")
expected = {j.get("environment") for j in lint["jobs"].values() if isinstance(j.get("environment"), str) and "pr-testing" in j["environment"]}
report(len(expected) == 1, "workflow-lint.yml has one approval environment expression", str(expected))
i18n = load("ui-i18n.yml")
for jname, job in i18n["jobs"].items():
    report(job.get("environment") in expected, f"ui-i18n.yml: job {jname} asks for the approval environment",
           f"environment is {job.get('environment')!r}")
i18n_on = i18n.get(True) or i18n.get("on")
report("ui/**" in ((i18n_on.get("pull_request") or {}).get("paths") or []), "ui-i18n.yml: still runs on UI pull requests")

# A job that runs code someone outside maximhq wrote (one gated on the pr-testing
# environment, or one of the secret-bearing test jobs above) checks out without
# leaving the job token in .git/config, where that code could read it.
import glob, os
gated = []
for path in sorted(glob.glob(f"{wf}/*.yml")):
    name = os.path.basename(path)
    doc = load(name) or {}
    for jname, job in (doc.get("jobs") or {}).items():
        env = job.get("environment")
        env = env.get("name") if isinstance(env, dict) else env
        if "pr-testing" in str(env) or (name in ("pr-tests.yml", "run-core-tests.yml") and env is not None) \
                or (name == "run-core-tests.yml" and "secrets.OPENAI_API_KEY" in job_text(job)):
            gated.append((name, jname, job))
report(len(gated) >= 4, "outside-contributor jobs are found", str([(n, j) for n, j, _ in gated]))
for name, jname, job in gated:
    for st in job.get("steps") or []:
        if str(st.get("uses", "")).startswith("actions/checkout@"):
            pc = (st.get("with") or {}).get("persist-credentials")
            report(pc is False, f"{name}: job {jname} checks out without keeping the token ({st.get('name', 'checkout')})",
                   f"persist-credentials is {pc!r}")

# Hand the Snyk step scripts to the shell part below.
snyk = load("snyk.yml")
for jname, job in snyk["jobs"].items():
    steps = job.get("steps") or []
    start = next((i for i, s in enumerate(steps) if re.search(r"\bsnyk (code )?test\b", str(s.get("run", "")))), None)
    if start is None:
        continue
    kind = "code" if "snyk code test" in steps[start]["run"] else "test"
    chunk = []
    for s in steps[start:]:
        if "uses" in s:
            break
        report(failure_stops(s, job), f"snyk.yml: {jname} step '{s.get('name', 'run')}' fails the scan when it fails (no continue-on-error)",
               f"step {s.get('continue-on-error')!r}, job {job.get('continue-on-error')!r}")
        report(runs_unconditionally(s) and runs_unconditionally(job),
               f"snyk.yml: {jname} step '{s.get('name', 'run')}' always runs (no if: on the step or its job)",
               f"step {s.get('if')!r}, job {job.get('if')!r}")
        chunk.append(s["run"])
    for i, body in enumerate(chunk):
        print(f"SNYKBODY {kind} {i} " + body.replace("\\", "\\\\").replace("\n", "\\n"))
PY
)"
while IFS= read -r line; do
  case "$line" in
    "  ok - "*) echo "$line"; passed=$((passed + 1)) ;;
    FAIL:*) echo "$line" >&2; failed=$((failed + 1)) ;;
    "SNYKBODY "*)
      read -r _ kind idx body <<<"$line"
      printf '%b' "$body" > "$WORK/snyk-$kind-$idx.sh"
      ;;
  esac
done <<<"$structure"

# --- snyk exit codes -----------------------------------------------------------------
# The stub exits with SNYK_STUB_EXIT and writes the SARIF named by
# --sarif-file-output according to SNYK_STUB_SARIF: valid, empty, invalid or none.
mkdir -p "$WORK/bin"
cat > "$WORK/bin/snyk" <<'EOF'
#!/usr/bin/env bash
out=""
for a in "$@"; do
  case "$a" in --sarif-file-output=*) out="${a#--sarif-file-output=}" ;; esac
done
if [[ -n "$out" ]]; then
  case "${SNYK_STUB_SARIF:-none}" in
    valid) printf '{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"Snyk"}},"results":[]}]}\n' > "$out" ;;
    empty) : > "$out" ;;
    invalid) printf 'Authentication error\n' > "$out" ;;
  esac
fi
exit "${SNYK_STUB_EXIT:-0}"
EOF
chmod +x "$WORK/bin/snyk"

# run_snyk <kind> <exit> <sarif>: runs the job's snyk steps in order the way the
# runner does (bash -e -o pipefail) in a fresh directory; returns non-zero when a step fails.
run_snyk() {
  local kind="$1" code="$2" sarif="$3" dir
  dir="$(mktemp -d "$WORK/run.XXXXXX")"
  local i=0
  while [[ -f "$WORK/snyk-$kind-$i.sh" ]]; do
    (cd "$dir" && PATH="$WORK/bin:$PATH" SNYK_STUB_EXIT="$code" SNYK_STUB_SARIF="$sarif" SNYK_TOKEN=stub \
      bash --noprofile --norc -eo pipefail "$WORK/snyk-$kind-$i.sh") >/dev/null 2>&1 || return 1
    i=$((i + 1))
  done
  [[ "$i" -gt 0 ]]
}

for kind in test code; do
  if [[ ! -f "$WORK/snyk-$kind-0.sh" ]]; then
    echo "FAIL: snyk.yml has no 'snyk $kind' step" >&2; failed=$((failed + 1)); continue
  fi
  for c in "0 valid" "1 valid"; do
    read -r code sarif <<<"$c"
    if run_snyk "$kind" "$code" "$sarif"; then
      echo "  ok - snyk $kind: exit $code with a valid SARIF passes"; passed=$((passed + 1))
    else
      echo "FAIL: snyk $kind: exit $code with a valid SARIF fails the job" >&2; failed=$((failed + 1))
    fi
  done
  for c in "2 valid" "2 none" "3 none" "0 none" "1 empty" "0 invalid"; do
    read -r code sarif <<<"$c"
    if run_snyk "$kind" "$code" "$sarif"; then
      echo "FAIL: snyk $kind: exit $code with SARIF '$sarif' passes" >&2; failed=$((failed + 1))
    else
      echo "  ok - snyk $kind: exit $code with SARIF '$sarif' fails"; passed=$((passed + 1))
    fi
  done
done

# A runner without jq cannot check the SARIF file; the job says so instead of
# blaming the scan.
mkdir -p "$WORK/nojq"
ln -sf "$WORK/bin/snyk" "$WORK/nojq/snyk"
ln -sf "$(command -v bash)" "$WORK/nojq/bash"
for kind in test code; do
  [[ -f "$WORK/snyk-$kind-0.sh" ]] || continue
  dir="$(mktemp -d "$WORK/run.XXXXXX")"
  out="$(cd "$dir" && PATH="$WORK/nojq" SNYK_STUB_EXIT=0 SNYK_STUB_SARIF=valid SNYK_TOKEN=stub \
    "$WORK/nojq/bash" --noprofile --norc -eo pipefail "$WORK/snyk-$kind-0.sh" 2>&1)"
  rc=$?
  if [[ "$rc" -ne 0 ]] && grep -q 'jq' <<<"$out" && ! grep -qi 'no valid SARIF' <<<"$out"; then
    echo "  ok - snyk $kind: a missing jq is reported as a missing tool"; passed=$((passed + 1))
  else
    echo "FAIL: snyk $kind: a missing jq is not reported as such (exit $rc): $out" >&2; failed=$((failed + 1))
  fi
done

echo
echo "$passed passed, $failed failed"
[[ "$failed" -eq 0 ]]
