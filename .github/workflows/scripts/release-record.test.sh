#!/usr/bin/env bash
set -euo pipefail

# Tests for release-record.sh (the record a release run keeps of the image
# index it published, and the lookup the repair workflow uses) and for the
# wiring around it: the signing jobs keep the record, and the repair workflow
# signs only what the record of a release-workflow run on main names.
#
# `gh api` is the stub of release-test-lib.sh, fed with artifact and run
# listings in the shape of the GitHub REST API.
#
# Needs: python3 + PyYAML.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
SUT="$SCRIPT_DIR/release-record.sh"
# shellcheck source=release-test-lib.sh
source "$SCRIPT_DIR/release-test-lib.sh"

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT
make_gh_stub "$WORK/gh"
mkdir -p "$GH_STUB_ROOT/api"
D1="sha256:$(printf 'a%.0s' $(seq 64))"; C1="$(printf 'b%.0s' $(seq 40))"
NAME="image-release-record-alpine-v1.2.3"

# rr <name> [VAR=value ...] -- <args>: runs the script; output in $WORK/<name>.log,
# GITHUB_OUTPUT in $WORK/<name>.out, exit code in RC.
rr() {
  local name="$1"; shift
  local env=()
  while [[ "$1" != "--" ]]; do env+=("$1"); shift; done
  shift
  : > "$WORK/$name.out"
  set +e
  env PATH="$GH_STUB_ROOT/bin:$PATH" GITHUB_REPOSITORY=maximhq/bifrost GITHUB_OUTPUT="$WORK/$name.out" "${env[@]}" \
    bash "$SUT" "$@" > "$WORK/$name.log" 2>&1
  RC=$?
  set -e
}
out() { sed -n "s/^$1=//p" "$WORK/$2.out" 2>/dev/null | tail -1; }

# ---------------------------------------------------------------------------
# RR-01: a record written by the release run is read back for the same
# version and flavor. RR-02: values that are not a digest and a commit are
# never recorded.
# ---------------------------------------------------------------------------
case_start "RR-01 write and load"
rr rr01w VERSION=1.2.3 FLAVOR=alpine INDEX_DIGEST="$D1" COMMIT="$C1" -- write "$WORK/record.json"
[[ "$RC" -eq 0 ]] || fail "RR-01 write exited $RC: $(tail -2 "$WORK/rr01w.log")"
rr rr01l VERSION=1.2.3 FLAVOR=alpine -- load "$WORK/record.json"
[[ "$RC" -eq 0 && "$(out index-digest rr01l)" == "$D1" && "$(out commit rr01l)" == "$C1" ]] \
  || fail "RR-01 load: exit $RC, digest '$(out index-digest rr01l)', commit '$(out commit rr01l)'"

case_start "RR-02 malformed values are not recorded"
for bad in "INDEX_DIGEST=sha256:abc COMMIT=$C1" "INDEX_DIGEST=$D1 COMMIT=main" "INDEX_DIGEST= COMMIT=$C1"; do
  # shellcheck disable=SC2086
  rr rr02 VERSION=1.2.3 FLAVOR=alpine $bad -- write "$WORK/bad.json"
  [[ "$RC" -ne 0 && ! -e "$WORK/bad.json" ]] || fail "RR-02 recorded '$bad' (exit $RC)"
done

# ---------------------------------------------------------------------------
# RR-03: a record of another version, flavor or repository, or one that names
# no digest, is refused with exit 4 and gives no outputs.
# ---------------------------------------------------------------------------
case_start "RR-03 a record that is not this release's is refused"
rr rr03a VERSION=1.2.4 FLAVOR=alpine -- load "$WORK/record.json"
[[ "$RC" -eq 4 && -z "$(out index-digest rr03a)" ]] || fail "RR-03a another version: exit $RC, digest '$(out index-digest rr03a)'"
rr rr03b VERSION=1.2.3 FLAVOR=ubi9 -- load "$WORK/record.json"
[[ "$RC" -eq 4 ]] || fail "RR-03b another flavor: expected exit 4, got $RC"
rr rr03c VERSION=1.2.3 FLAVOR=alpine GITHUB_REPOSITORY=someone/fork -- load "$WORK/record.json"
[[ "$RC" -eq 4 ]] || fail "RR-03c another repository: expected exit 4, got $RC"
sed 's/sha256:a/sha256:Z/' "$WORK/record.json" > "$WORK/nodigest.json"
rr rr03d VERSION=1.2.3 FLAVOR=alpine -- load "$WORK/nodigest.json"
[[ "$RC" -eq 4 ]] || fail "RR-03d malformed digest in the record: expected exit 4, got $RC"

# ---------------------------------------------------------------------------
# RR-04: only a run of the release workflow on main of this repository counts.
# The newest artifacts here come from a fork, another branch, another workflow
# and a pull request; an expired one is skipped.
# ---------------------------------------------------------------------------
case_start "RR-04 the record is taken from a trusted release run only"
api() { printf '%s' "$2" > "$GH_STUB_ROOT/api/$(printf '%s' "$1" | tr -c 'A-Za-z0-9' '_')"; }
art() { printf '{"id":%s,"name":"%s","expired":%s,"created_at":"%s","workflow_run":{"id":%s,"head_branch":"%s","repository_id":1,"head_repository_id":%s}}' "$1" "$NAME" "$2" "$3" "$4" "$5" "$6"; }
MAIN_TIP="$(printf 'c%.0s' $(seq 40))"; ON_MAIN="$(printf 'd%.0s' $(seq 40))"; OFF_MAIN="$(printf 'e%.0s' $(seq 40))"
# run <id> <path> <head_branch> <event> <head repository> [head_sha, on main by default]
run() { printf '{"id":%s,"path":"%s","head_branch":"%s","event":"%s","repository":{"full_name":"maximhq/bifrost"},"head_repository":{"full_name":"%s"},"head_sha":"%s"}' "$1" "$2" "$3" "$4" "$5" "${6:-$ON_MAIN}"; }
# The repository as the lookup reads it: refs/heads/main, no tag named main,
# one commit on main and one that is not.
api repos/maximhq/bifrost/git/ref/heads/main "{\"ref\":\"refs/heads/main\",\"object\":{\"sha\":\"$MAIN_TIP\"}}"
api "repos/maximhq/bifrost/compare/${ON_MAIN}...${MAIN_TIP}" '{"status":"ahead"}'
api "repos/maximhq/bifrost/compare/${MAIN_TIP}...${MAIN_TIP}" '{"status":"identical"}'
api "repos/maximhq/bifrost/compare/${OFF_MAIN}...${MAIN_TIP}" '{"status":"diverged"}'
LIST="repos/maximhq/bifrost/actions/artifacts?name=${NAME}&per_page=100"
api "$LIST" "{\"artifacts\":[$(art 1 false 2026-12-05T00:00:00Z 105 main 2),$(art 2 false 2026-12-04T00:00:00Z 104 feature/x 1),$(art 3 false 2026-12-03T00:00:00Z 103 main 1),$(art 4 false 2026-12-02T00:00:00Z 102 main 1),$(art 5 true 2026-12-06T00:00:00Z 106 main 1),$(art 6 false 2026-12-01T00:00:00Z 101 main 1)]}"
api repos/maximhq/bifrost/actions/runs/103 "$(run 103 .github/workflows/other.yml main push maximhq/bifrost)"
api repos/maximhq/bifrost/actions/runs/102 "$(run 102 .github/workflows/release-pipeline.yml main pull_request_target maximhq/bifrost)"
api repos/maximhq/bifrost/actions/runs/101 "$(run 101 .github/workflows/release-pipeline.yml main push maximhq/bifrost)"
api repos/maximhq/bifrost/actions/runs/106 "$(run 106 .github/workflows/release-pipeline.yml main push maximhq/bifrost)"
rr rr04 -- find "$NAME"
[[ "$RC" -eq 0 && "$(out run-id rr04)" == 101 ]] || fail "RR-04 picked run '$(out run-id rr04)' (exit $RC), want 101: $(tail -2 "$WORK/rr04.log")"
api "$LIST" "{\"artifacts\":[$(art 1 false 2026-12-05T00:00:00Z 105 main 2),$(art 3 false 2026-12-03T00:00:00Z 103 main 1)]}"
rr rr04b -- find "$NAME"
[[ "$RC" -eq 3 && -z "$(out run-id rr04b)" ]] || fail "RR-04b no trusted run: expected exit 3 and no run id, got $RC '$(out run-id rr04b)'"
api "$LIST" '{"artifacts":[]}'
rr rr04c -- find "$NAME"
[[ "$RC" -eq 3 ]] || fail "RR-04c no artifact: expected exit 3, got $RC"
rr rr04d -- find 'x&name=other'
[[ "$RC" -eq 1 ]] || fail "RR-04d an artifact name that is not a name: expected exit 1, got $RC"

# ---------------------------------------------------------------------------
# RR-06: a run reports its ref by short name only, and a tag may be named
# main. The run's commit must be on refs/heads/main as the repository holds
# it; a run on a tag named main, a commit that is not on main, and a branch
# that cannot be confirmed are all refused.
# ---------------------------------------------------------------------------
case_start "RR-06 the run's commit must be on the main branch"
one() { api "$LIST" "{\"artifacts\":[$(art 9 false 2026-12-07T00:00:00Z "$1" main 1)]}"; }
# A run dispatched on a tag named main: same fields as a branch run, commit off main.
api repos/maximhq/bifrost/actions/runs/201 "$(run 201 .github/workflows/release-pipeline.yml main workflow_dispatch maximhq/bifrost "$OFF_MAIN")"
one 201
rr rr06a -- find "$NAME"
[[ "$RC" -eq 3 && -z "$(out run-id rr06a)" ]] || fail "RR-06a a run whose commit is not on main was accepted (exit $RC, run '$(out run-id rr06a)')"
# The tag exists: nothing is accepted, not even a commit that is on main.
api repos/maximhq/bifrost/actions/runs/202 "$(run 202 .github/workflows/release-pipeline.yml main push maximhq/bifrost "$ON_MAIN")"
one 202
api repos/maximhq/bifrost/git/ref/tags/main '{"ref":"refs/tags/main","object":{"sha":"x"}}'
rr rr06b -- find "$NAME"
[[ "$RC" -eq 3 && -z "$(out run-id rr06b)" ]] && grep -q 'a tag named main exists' "$WORK/rr06b.log" || fail "RR-06b a run was accepted while a tag named main exists (exit $RC)"
# The tag lookup fails without a clear answer: refused.
api repos/maximhq/bifrost/git/ref/tags/main FAIL
rr rr06c -- find "$NAME"
[[ "$RC" -eq 3 && -z "$(out run-id rr06c)" ]] || fail "RR-06c accepted a run although the tag lookup failed (exit $RC)"
rm -f "$GH_STUB_ROOT/api/repos_maximhq_bifrost_git_ref_tags_main"
# The genuine main run: accepted, also when it is the branch tip itself.
rr rr06d -- find "$NAME"
[[ "$RC" -eq 0 && "$(out run-id rr06d)" == 202 ]] || fail "RR-06d a genuine main run was refused (exit $RC): $(tail -2 "$WORK/rr06d.log")"
api repos/maximhq/bifrost/actions/runs/203 "$(run 203 .github/workflows/release-pipeline.yml main push maximhq/bifrost "$MAIN_TIP")"
one 203
rr rr06e -- find "$NAME"
[[ "$RC" -eq 0 && "$(out run-id rr06e)" == 203 ]] || fail "RR-06e a run on the branch tip was refused (exit $RC)"
# The branch cannot be read, the comparison fails, or the run has no commit: refused.
mv "$GH_STUB_ROOT/api/repos_maximhq_bifrost_git_ref_heads_main" "$WORK/heads-main"
rr rr06f -- find "$NAME"
[[ "$RC" -eq 3 ]] || fail "RR-06f accepted a run although refs/heads/main could not be read (exit $RC)"
mv "$WORK/heads-main" "$GH_STUB_ROOT/api/repos_maximhq_bifrost_git_ref_heads_main"
api "repos/maximhq/bifrost/compare/${MAIN_TIP}...${MAIN_TIP}" FAIL
rr rr06g -- find "$NAME"
[[ "$RC" -eq 3 ]] || fail "RR-06g accepted a run although the comparison failed (exit $RC)"
api "repos/maximhq/bifrost/compare/${MAIN_TIP}...${MAIN_TIP}" '{"status":"identical"}'
api repos/maximhq/bifrost/actions/runs/204 '{"id":204,"path":".github/workflows/release-pipeline.yml","head_branch":"main","event":"push","repository":{"full_name":"maximhq/bifrost"},"head_repository":{"full_name":"maximhq/bifrost"}}'
one 204
rr rr06h -- find "$NAME"
[[ "$RC" -eq 3 ]] || fail "RR-06h accepted a run that names no commit (exit $RC)"

# ---------------------------------------------------------------------------
# RR-07: the listing has more than one page. The first page holds a hundred
# newer artifacts of that name that do not qualify; the record of the release
# run is on the second page and is still found.
# ---------------------------------------------------------------------------
case_start "RR-07 a record on a later page of the listing is found"
PAGE1="$(for i in $(seq 1 100); do printf '%s,' "$(art $((1000 + i)) false 2026-12-07T00:00:00Z $((3000 + i)) feature/x 1)"; done)"
api "$LIST" "{\"total_count\":101,\"artifacts\":[${PAGE1%,}]}"
printf '%s' "{\"total_count\":101,\"artifacts\":[$(art 9 false 2026-12-01T00:00:00Z 202 main 1)]}" > "$GH_STUB_ROOT/api/$(printf '%s' "$LIST" | tr -c 'A-Za-z0-9' '_').page2"
rr rr07 -- find "$NAME"
[[ "$RC" -eq 0 && "$(out run-id rr07)" == 202 ]] || fail "RR-07 the record on page 2 was not found (exit $RC, run '$(out run-id rr07)')"
rm -f "$GH_STUB_ROOT/api/"*.page2

# ---------------------------------------------------------------------------
# RR-05: the signing jobs keep the record; the repair workflow takes version
# and flavor from the form and everything it signs from the record.
# ---------------------------------------------------------------------------
case_start "RR-05 release and repair wiring"
python3 - "$REPO_ROOT" > "$WORK/rr05.log" 2>&1 <<'PY' || fail "RR-05 $(cat "$WORK/rr05.log")"
import os, sys, yaml
root = sys.argv[1]
problems = []
jobs = yaml.safe_load(open(os.path.join(root, ".github/workflows/release-pipeline.yml")))["jobs"]
for n, flavor in (("docker-sign", "alpine"), ("docker-sign-ubi9", "ubi9")):
    steps = jobs[n].get("steps", [])
    if not any("release-record.sh write" in (s.get("run") or "") and s.get("continue-on-error") for s in steps):
        problems.append(f"{n} does not write the release record as a best-effort step")
    up = [s for s in steps if "upload-artifact" in (s.get("uses") or "")]
    if not up or f"image-release-record-{flavor}-v" not in str((up[0].get("with") or {}).get("name")) or (up[0].get("with") or {}).get("retention-days") != 90 \
            or not up[0].get("continue-on-error"):
        problems.append(f"{n} does not keep image-release-record-{flavor}-v<version> for 90 days as a best-effort step")
rw = yaml.safe_load(open(os.path.join(root, ".github/workflows/docker-image-repair.yml")))
inputs = ((rw.get(True) or rw.get("on"))["workflow_dispatch"]).get("inputs") or {}
if set(inputs) != {"version", "flavor"}:
    problems.append(f"the repair form takes {sorted(inputs)}; it may select the version and flavor only")
job = rw["jobs"]["repair"]
if (job.get("permissions") or {}).get("actions") != "read":
    problems.append("the repair job cannot read the release run's artifacts (actions: read)")
steps = job.get("steps", [])
text = "\n".join((s.get("run") or "") for s in steps)
if "release-record.sh find" not in text or "release-record.sh load" not in text:
    problems.append("the repair job does not find and load the release record")
dl = [s for s in steps if "download-artifact" in (s.get("uses") or "")]
if not dl or "steps.record.outputs.run-id" not in str((dl[0].get("with") or {}).get("run-id")):
    problems.append("the record is not downloaded from the run release-record.sh found")
sign = next((s for s in steps if "sign-docker-image.sh" in (s.get("run") or "")), {})
env = sign.get("env") or {}
if env.get("MODE") != "repair":
    problems.append("the repair job does not run sign-docker-image.sh in repair mode")
for k in ("INDEX_DIGEST", "COMMIT"):
    if "steps.release.outputs." not in str(env.get(k)) or "inputs." in str(env.get(k)):
        problems.append(f"{k} of the repair does not come from the release record: {env.get(k)}")
wl = yaml.safe_load(open(os.path.join(root, ".github/workflows/workflow-lint.yml")))
body = "\n".join(s.get("run") or "" for s in (wl["jobs"].get("release-script-tests") or {}).get("steps", []))
if "release-record.test.sh" not in body:
    problems.append("release-script-tests does not run release-record.test.sh")
if "90 days" not in open(os.path.join(root, "docs/deployment-guides/verify-a-release.mdx")).read():
    problems.append("the docs do not state how long a release can be repaired")
if "does not copy a missing GHCR index" not in open(os.path.join(root, "docs/deployment-guides/verify-a-release.mdx")).read():
    problems.append("the docs do not say that a signing re-run leaves a missing GHCR copy missing, nor what restores it")
if "re-run for 30 days" not in open(os.path.join(root, "docs/deployment-guides/verify-a-release.mdx")).read():
    problems.append("the docs do not state the 30-day re-run limit of the missing-record recovery")
if "never kept a record" not in open(os.path.join(root, "docs/deployment-guides/verify-a-release.mdx")).read():
    problems.append("the docs do not say how to recover when no release record exists")
if problems:
    print("\n".join(problems)); sys.exit(1)
PY

finish release-record.test.sh
