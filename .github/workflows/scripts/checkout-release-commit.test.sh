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
# RC-03: without a resolved commit the job builds the branch tip and says so;
# a value that is not a commit SHA is refused.
# ---------------------------------------------------------------------------
case_start "RC-03 unresolved and malformed commits"
job fallback "$TRIGGER"
run_job fallback ""
[[ "$RC" -eq 0 && "$(git -C "$WORK/fallback" rev-parse HEAD)" == "$(git -C "$WORK/dev" rev-parse HEAD)" ]] || fail "RC-03 without a release commit the branch tip was not built (exit $RC)"
grep -q '^::warning.*Release commit unknown' "$WORK/fallback.log" || fail "RC-03 no warning for the unresolved release commit"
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
    if "bifrost-http-release" not in (rc.get("needs") or []):
        problems.append("release-commit does not wait for the release jobs that push commits")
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

finish checkout-release-commit.test.sh
