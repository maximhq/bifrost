#!/usr/bin/env bash
set -euo pipefail

# Tests for checkout-release-commit.sh and its wiring in release-pipeline.yml:
# every image build of a release checks out the one commit resolved for the
# run, whatever the branch received between the jobs.
#
# A bare repository stands in for origin; each "job" is its own clone at the
# commit that started the run, as actions/checkout leaves it.
#
# Needs: git, python3 + PyYAML.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
SUT="$SCRIPT_DIR/checkout-release-commit.sh"
# shellcheck source=release-test-lib.sh
source "$SCRIPT_DIR/release-test-lib.sh"

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT
G=(git -c user.name=t -c user.email=t@example.com)

git init -q --bare -b main "$WORK/origin.git"
git clone -q "$WORK/origin.git" "$WORK/dev" 2>/dev/null
# push_commit <text>: a new commit on origin's main; prints its SHA.
push_commit() {
  echo "$1" > "$WORK/dev/file"
  "${G[@]}" -C "$WORK/dev" add file
  "${G[@]}" -C "$WORK/dev" commit -qm "$1"
  "${G[@]}" -C "$WORK/dev" push -q origin HEAD:main
  git -C "$WORK/dev" rev-parse HEAD
}
# job <name> <sha>: a job's checkout, at the commit that triggered the run.
job() {
  git clone -q "$WORK/origin.git" "$WORK/$1" 2>/dev/null
  git -C "$WORK/$1" checkout -q --detach "$2"
}
# run_job <name> <commit> : runs the script in that job's checkout.
run_job() {
  set +e
  OUT="$(cd "$WORK/$1" && bash "$SUT" "$2" main 2> "$WORK/$1.log")"
  RC=$?
  set -e
}

TRIGGER="$(push_commit trigger)"
RELEASE="$(push_commit "version bump pushed by the release jobs")"

# ---------------------------------------------------------------------------
# RC-01: the branch moves between the two architecture jobs; both build the
# release commit.
# ---------------------------------------------------------------------------
case_start "RC-01 both architectures build the release commit"
job amd64 "$TRIGGER"; job arm64 "$TRIGGER"
run_job amd64 "$RELEASE"
[[ "$RC" -eq 0 && "$OUT" == "$RELEASE" && "$(git -C "$WORK/amd64" rev-parse HEAD)" == "$RELEASE" ]] || fail "RC-01 amd64 is on '$OUT' (exit $RC), want $RELEASE"
LATER="$(push_commit "changelog pushed while the builds run")"
run_job arm64 "$RELEASE"
[[ "$RC" -eq 0 && "$(git -C "$WORK/arm64" rev-parse HEAD)" == "$RELEASE" ]] || fail "RC-01 arm64 built $(git -C "$WORK/arm64" rev-parse HEAD) after the branch moved, want $RELEASE"

# ---------------------------------------------------------------------------
# RC-02: a rerun of one job after the branch moved again builds the same commit.
# ---------------------------------------------------------------------------
case_start "RC-02 a rerun builds the same commit"
push_commit "next change on the branch" >/dev/null
job rerun "$TRIGGER"
run_job rerun "$RELEASE"
[[ "$RC" -eq 0 && "$(git -C "$WORK/rerun" rev-parse HEAD)" == "$RELEASE" ]] || fail "RC-02 the rerun built another commit"

# ---------------------------------------------------------------------------
# RC-03: without a resolved commit the job fails instead of building whatever
# the branch holds now; a value that is not a commit SHA is refused.
# ---------------------------------------------------------------------------
case_start "RC-03 unresolved and malformed commits"
job fallback "$TRIGGER"
run_job fallback ""
[[ "$RC" -ne 0 && "$(git -C "$WORK/fallback" rev-parse HEAD)" == "$TRIGGER" ]] || fail "RC-03 an empty release commit was accepted (exit $RC, HEAD $(git -C "$WORK/fallback" rev-parse HEAD))"
grep -q '^::error' "$WORK/fallback.log" || fail "RC-03 no error for the unresolved release commit"
job bad "$TRIGGER"
run_job bad "main"
[[ "$RC" -eq 1 && "$(git -C "$WORK/bad" rev-parse HEAD)" == "$TRIGGER" ]] || fail "RC-03 a branch name was accepted as the release commit"

# ---------------------------------------------------------------------------
# RC-04: release-pipeline.yml resolves the commit once and every image build
# and both signers use it.
# ---------------------------------------------------------------------------
case_start "RC-04 release pipeline wiring"
python3 - "$REPO_ROOT" > "$WORK/rc04.log" 2>&1 <<'PY' || fail "RC-04 $(cat "$WORK/rc04.log")"
import os, re, sys, yaml
root = sys.argv[1]
jobs = yaml.safe_load(open(os.path.join(root, ".github/workflows/release-pipeline.yml")))["jobs"]
problems = []
def runs(j): return "\n".join(s.get("run") or "" for s in j.get("steps", []))
rc = jobs.get("release-commit")
if rc is None:
    problems.append("no release-commit job")
else:
    if "always()" not in str(rc.get("if", "")) or not isinstance(rc.get("timeout-minutes"), int):
        problems.append("release-commit needs always() in its if and a timeout")
    if (rc.get("permissions") or {}) != {"contents": "read"}:
        problems.append(f"release-commit permissions are {rc.get('permissions')}")
    # It waits for every job that pushes a release commit, and for no job that
    # builds from its output (bifrost-http-release tags the commit it builds).
    rc_needs = rc.get("needs") or []
    for writer in ("core-release", "framework-release", "plugins-release", "bifrost-http-prep"):
        if writer not in rc_needs:
            problems.append(f"release-commit does not wait for {writer}, which pushes a release commit")
    if "bifrost-http-release" in rc_needs:
        problems.append("release-commit waits for bifrost-http-release, which builds from its output")
for n in ("docker-build-amd64", "docker-build-arm64", "docker-build-ubi9-amd64", "docker-build-ubi9-arm64"):
    j = jobs[n]
    if "release-commit" not in (j.get("needs") or []):
        problems.append(f"{n} does not need release-commit")
    if "needs.release-commit.result" in str(j.get("if", "")) or "always()" not in str(j.get("if", "")):
        problems.append(f"{n} must run whatever release-commit did")
    r = runs(j)
    if "checkout-release-commit.sh" not in r or "needs.release-commit.outputs.sha" not in r:
        problems.append(f"{n} does not check out the release commit")
    if "git pull origin" in r:
        problems.append(f"{n} still pulls the moving branch")
for n, j in jobs.items():
    if "sign-docker-image.sh" in runs(j) and "needs.release-commit.outputs.sha" not in yaml.safe_dump(j):
        problems.append(f"{n} does not bind the index to the release commit")
    # The commit a signer checks is the one the build checked out; the resolved
    # commit is only the fallback, since a re-run of release-commit can change it
    # after the images were built.
    for st in j.get("steps", []):
        commit = str((st.get("env") or {}).get("COMMIT", ""))
        if commit and not re.match(r"\$\{\{ needs\.docker-build-[a-z0-9-]+\.outputs\.commit \|\| ", commit):
            problems.append(f"{n}: step '{st.get('name')}' does not take the built commit first: {commit}")
wl = yaml.safe_load(open(os.path.join(root, ".github/workflows/workflow-lint.yml")))
body = "\n".join(s.get("run") or "" for s in (wl["jobs"].get("release-script-tests") or {}).get("steps", []))
if "checkout-release-commit.test.sh" not in body:
    problems.append("release-script-tests does not run checkout-release-commit.test.sh")
if problems:
    print("\n".join(problems)); sys.exit(1)
PY

# ---------------------------------------------------------------------------
# RC-05: the build commit comes from the release writers, never from a pull.
# approve-run records the approved commit, every writer outputs its own release
# commit, one job resolves the build commit from them whatever they did, and
# every job that builds, finalizes or tags the gateway checks that commit out.
# No job and no script a job runs pulls the moving branch.
# ---------------------------------------------------------------------------
case_start "RC-05 release writers chain onto the approved commit"
python3 - "$REPO_ROOT" > "$WORK/rc05.log" 2>&1 <<'PY' || fail "RC-05 $(cat "$WORK/rc05.log")"
import os, re, sys, yaml
root = sys.argv[1]
wf = os.path.join(root, ".github/workflows/release-pipeline.yml")
jobs = yaml.safe_load(open(wf))["jobs"]
problems = []
def text(j): return yaml.safe_dump(j)
def runs(j): return "\n".join(s.get("run") or "" for s in j.get("steps", []))
def needs(j):
    n = j.get("needs") or []
    return [n] if isinstance(n, str) else n

for n, j in jobs.items():
    if re.search(r"\bgit pull\b", runs(j)):
        problems.append(f"{n} runs git pull")
sdir = os.path.join(root, ".github/workflows/scripts")
def script_closure(body):
    # Every script in the scripts directory that body runs, and the ones they run.
    seen, todo = set(), re.findall(r"([A-Za-z0-9_.-]+\.sh)\b", body)
    while todo:
        name = todo.pop()
        path = os.path.join(sdir, name)
        if name in seen or not os.path.isfile(path):
            continue
        seen.add(name)
        todo.extend(re.findall(r"([A-Za-z0-9_.-]+\.sh)\b", open(path).read()))
    return seen
def code(name):
    return "\n".join(l for l in open(os.path.join(sdir, name)).read().splitlines() if not l.lstrip().startswith("#"))
scripts = set()
for j in jobs.values():
    scripts |= script_closure(runs(j))
for name in sorted(scripts):
    if not name.endswith(".test.sh") and re.search(r"\bgit pull\b", code(name)):
        problems.append(f"scripts/{name}, run by the pipeline, runs git pull")

approve = jobs.get("approve-run", {})
if "sha" not in (approve.get("outputs") or {}) or "github.sha" not in str((approve.get("outputs") or {}).get("sha", "")):
    problems.append("approve-run does not output the approved commit (github.sha)")

writers = ["core-release", "framework-release", "plugins-release", "bifrost-http-prep"]
for w in writers:
    if "sha" not in (jobs[w].get("outputs") or {}):
        problems.append(f"{w} does not output its release commit")
    if "release-push-commit.sh" not in script_closure(runs(jobs[w])):
        problems.append(f"{w} does not push through release-push-commit.sh")

resolvers = [n for n, j in jobs.items() if "sha" in (j.get("outputs") or {}) and set(writers) <= set(needs(j))]
if len(resolvers) != 1:
    problems.append(f"want one job that resolves the build commit from every writer, found {resolvers}")
else:
    r = resolvers[0]
    rj = jobs[r]
    if "always()" not in str(rj.get("if", "")):
        problems.append(f"{r} must run whatever the writers did (always())")
    consumers = [n for n in needs(rj) if n not in writers and n not in ("check-skip", "detect-changes", "approve-run")]
    if consumers:
        problems.append(f"{r} waits for jobs that only consume the build commit: {consumers}")
    want = f"needs.{r}.outputs.sha"
    for c in ["build-binaries-x86", "build-binaries-arm64", "bifrost-http-release",
              "docker-build-amd64", "docker-build-arm64", "docker-build-ubi9-amd64", "docker-build-ubi9-arm64",
              "sign-gateway-binaries", "docker-sign", "docker-sign-ubi9"]:
        if want not in text(jobs[c]) or "checkout-release-commit.sh" not in runs(jobs[c]):
            problems.append(f"{c} does not check out {want}")
if problems:
    print("\n".join(problems)); sys.exit(1)
PY

# ---------------------------------------------------------------------------
# RC-06: no run script in the release pipeline or the workflow lint expands a
# github.* or inputs.* value: a branch name or an input is text the caller
# chose, so each step passes it through env: and the script reads the variable.
# ---------------------------------------------------------------------------
case_start "RC-06 caller-chosen values reach run scripts only through env"
python3 - "$REPO_ROOT" > "$WORK/rc06.log" 2>&1 <<'PY' || fail "RC-06 $(cat "$WORK/rc06.log")"
import os, re, sys, yaml
root = sys.argv[1]
def expressions(text):
    # Each ${{ ... }} in text, read to the }} that closes it: a brace or a }} inside
    # a quoted string ('{0}', '}}') does not end it. '' inside a string is a quote.
    i = 0
    while (start := text.find("${{", i)) != -1:
        j, quoted = start + 3, False
        while j < len(text):
            if text[j] == "'":
                quoted = not quoted
            elif not quoted and text.startswith("}}", j):
                break
            j += 1
        yield text[start:j + 2]
        i = j + 2
def caller_chosen(expression):
    # True when the expression reads the github or inputs context, by property,
    # by index or whole; text inside quoted strings is not read.
    code = re.sub(r"'(?:[^']|'')*'", "''", expression)
    return re.search(r"(?<![\w.-])(github|inputs)\b(?!-)", code) is not None
# The rule itself.
def flagged(text):
    return [e for e in expressions(text) if caller_chosen(e)]
for text in ("${{ github.ref_name }}", "${{ inputs.tag }}", "${{ format('{0}', github.ref_name) }}",
             "${{ format('{0}}', inputs.tag) }}", "${{ github['ref_name'] }}", "${{ toJSON(inputs) }}",
             "x ${{ env.A }} y ${{ format('}}', github.ref) }}"):
    assert flagged(text), f"not flagged: {text}"
for text in ("${{ env.TAG }}", "${{ secrets.TOKEN }}", "${{ format('github.ref {0}', env.A) }}",
             "${{ steps.github.outputs.x }}", "$GITHUB_REF_NAME"):
    assert not flagged(text), f"flagged: {text}"
problems = []
for name in ("release-pipeline.yml", "workflow-lint.yml"):
    doc = yaml.safe_load(open(os.path.join(root, ".github/workflows", name)))
    for jn, j in (doc.get("jobs") or {}).items():
        for st in j.get("steps") or []:
            for e in flagged(st.get("run") or ""):
                problems.append(f"{name}: {jn}: step '{st.get('name')}' expands {e} inside run")
if problems:
    print("\n".join(problems)); sys.exit(1)
PY

# ---------------------------------------------------------------------------
# RC-07: every step that checks out the release commit always runs and fails its
# job when it fails: no if: condition and no continue-on-error, so a job never
# goes on from the commit it was started with.
# ---------------------------------------------------------------------------
case_start "RC-07 release checkouts cannot be skipped or allowed to fail"
python3 - "$REPO_ROOT" > "$WORK/rc07.log" 2>&1 <<'PY' || fail "RC-07 $(cat "$WORK/rc07.log")"
import os, sys, yaml
root = sys.argv[1]
def loose(st):
    # Any if: is refused, false included (a step that never runs checks out
    # nothing); continue-on-error may only be false.
    found = [f"if: {st['if']!r}"] if "if" in st else []
    v = st.get("continue-on-error")
    if v is not None and v is not False and str(v).strip().lower() != "false":
        found.append(f"continue-on-error: {v!r}")
    return found
# The rule itself.
assert loose({}) == [] and loose({"continue-on-error": False}) == [] and loose({"continue-on-error": "false"}) == []
assert loose({"if": "${{ false }}"}) and loose({"if": False}) and loose({"continue-on-error": True})
jobs = yaml.safe_load(open(os.path.join(root, ".github/workflows/release-pipeline.yml")))["jobs"]
problems, found = [], 0
for n, j in jobs.items():
    for st in j.get("steps") or []:
        if "checkout-release-commit.sh" in str(st.get("run") or ""):
            found += 1
            if loose(st):
                problems.append(f"{n}: step '{st.get('name')}' has {', '.join(loose(st))}")
if found < 10:
    problems.append(f"only {found} steps check out the release commit")
if problems:
    print("\n".join(problems)); sys.exit(1)
PY

finish checkout-release-commit.test.sh
