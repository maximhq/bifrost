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
# reset_main <sha>: moves origin's main back to that commit.
reset_main() {
  git -C "$WORK/dev" reset -q --hard "$1"
  git -C "$WORK/dev" push -q -f origin HEAD:main
}
# push_file <path> <text>: a new commit on origin's main changing one file;
# prints its SHA.
push_file() {
  mkdir -p "$(dirname "$WORK/dev/$1")"
  echo "$2" > "$WORK/dev/$1"
  "${G[@]}" -C "$WORK/dev" add "$1"
  "${G[@]}" -C "$WORK/dev" commit -qm "change $1"
  "${G[@]}" -C "$WORK/dev" push -q origin HEAD:main
  git -C "$WORK/dev" rev-parse HEAD
}
# run_job <name> <commit> [<scanned>]: runs the script in that job's checkout.
run_job() {
  set +e
  OUT="$(cd "$WORK/$1" && bash "$SUT" "$2" main "${@:3}" 2> "$WORK/$1.log")"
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
# RC-03: an empty release commit and a value that is not a commit SHA are
# refused, and the checkout stays where it was; nothing builds the branch tip.
# ---------------------------------------------------------------------------
case_start "RC-03 unresolved and malformed commits"
job fallback "$TRIGGER"
run_job fallback ""
[[ "$RC" -eq 1 && "$(git -C "$WORK/fallback" rev-parse HEAD)" == "$TRIGGER" ]] || fail "RC-03 an empty release commit was accepted (exit $RC)"
grep -q '^::error::.*start a new run' "$WORK/fallback.log" || fail "RC-03 no error for the empty release commit"
job bad "$TRIGGER"
run_job bad "main"
[[ "$RC" -eq 1 && "$(git -C "$WORK/bad" rev-parse HEAD)" == "$TRIGGER" ]] || fail "RC-03 a branch name was accepted as the release commit"

# ---------------------------------------------------------------------------
# RC-05: with the scanned commit, the release commit builds only when what the
# image build reads equals the scanned commit's: a change to the changelog,
# the version file or the UI directory passes; a Go source, go.mod, go.sum,
# Dockerfile, C or assembly file, new embedded directory, .dockerignore or
# other markdown file change stops it.
# ---------------------------------------------------------------------------
case_start "RC-05 the release commit must hold the scanned image build input"
SCANNED="$(push_file transports/bifrost-http/main.go "package main")"
push_file transports/go.mod "module example.com/transports" >/dev/null
SCANNED="$(push_file transports/bifrost-http/lib/go.sum "h1 one")"
i=0
for change in "transports/changelog.md|- fix: notes" "transports/version|2.0.1" "transports/bifrost-http/ui/app.js|ui"; do
  i=$((i + 1))
  reset_main "$SCANNED"
  DOCS="$(push_file "${change%%|*}" "${change#*|}")"
  job "docs$i" "$TRIGGER"
  run_job "docs$i" "$DOCS" "$SCANNED"
  [[ "$RC" -eq 0 && "$OUT" == "$DOCS" ]] || fail "RC-05 a change to ${change%%|*} alone stopped the build (exit $RC): $(cat "$WORK/docs$i.log")"
done
for change in "transports/bifrost-http/main.go|package main // changed" "transports/go.mod|module example.com/other" \
  "transports/bifrost-http/lib/go.sum|h1 two" "transports/bifrost-http/new.go|package main" \
  "transports/Dockerfile|FROM golang:1.27.5" "transports/Dockerfile.redhat|RUN go build -tags extra ./bifrost-http" \
  "transports/bifrost-http/lib/native.c|int f(void);" "transports/bifrost-http/lib/asm_amd64.s|TEXT f(SB),0,\$0" \
  "transports/bifrost-http/static/index.html|embedded" ".dockerignore|transports/bifrost-http" \
  "transports/README.md|notes"; do
  i=$((i + 1))
  reset_main "$SCANNED"
  RELEASE_GO="$(push_file "${change%%|*}" "${change#*|}")"
  job "go$i" "$TRIGGER"
  run_job "go$i" "$RELEASE_GO" "$SCANNED"
  [[ "$RC" -eq 1 ]] || fail "RC-05 a change to ${change%%|*} between the scanned and release commits built (exit $RC)"
  grep -q '^::error::.*differs between the scanned commit.*start a new run' "$WORK/go$i.log" \
    || fail "RC-05 no error naming the scanned commit for ${change%%|*}: $(cat "$WORK/go$i.log")"
done
job badscan "$TRIGGER"
run_job badscan "$DOCS" "main"
[[ "$RC" -eq 1 && "$(git -C "$WORK/badscan" rev-parse HEAD)" == "$TRIGGER" ]] || fail "RC-05 a branch name was accepted as the scanned commit"
job emptyscan "$TRIGGER"
run_job emptyscan "$DOCS" ""
[[ "$RC" -eq 1 ]] || fail "RC-05 an empty scanned commit was accepted"

# RC-06: a checkout of the release commit that git refuses (an untracked file
# the commit would overwrite) stops the build on the commit it started from.
case_start "RC-06 a refused checkout stops the build"
job blocked "$TRIGGER"
mkdir -p "$WORK/blocked/transports/bifrost-http" && echo "local" > "$WORK/blocked/transports/bifrost-http/main.go"
run_job blocked "$DOCS"
[[ "$RC" -ne 0 && "$(git -C "$WORK/blocked" rev-parse HEAD)" == "$TRIGGER" ]] \
  || fail "RC-06 a refused checkout of the release commit went on (exit $RC, output '$OUT')"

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
    r = runs(j)
    # The one step that runs the helper passes it the resolved commit as its
    # first argument, written out or through that step's env. When the job
    # runs is the vulnerability gate guard's to check.
    helper = [st for st in j.get("steps", []) if "checkout-release-commit.sh" in (st.get("run") or "")]
    first = re.search(r'checkout-release-commit\.sh "([^"]*)"', helper[0]["run"]) if len(helper) == 1 else None
    commit = first.group(1) if first else ""
    if commit.startswith("$") and not commit.startswith("${{"):
        commit = str((helper[0].get("env") or {}).get(commit.strip("${}"), ""))
    if commit != "${{ needs.release-commit.outputs.sha }}":
        problems.append(f"{n} does not check out the release commit in one helper step")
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
