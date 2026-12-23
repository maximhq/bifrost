#!/usr/bin/env bash
set -euo pipefail

# Tests for the two helpers that chain the release jobs' version-bump commits
# onto the commit the release was approved for, so every later job builds a
# commit that descends from the approved one and nothing pushed to the branch
# after the approval slips in.
#
# Assumed interface (the helpers are new):
#   release-start-commit.sh <candidate>... <approved-sha>
#       prints the first non-empty argument (the latest earlier writer first,
#       the approved commit last); fails when every argument is empty or the
#       chosen one is not a 40-hex commit SHA.
#   release-push-commit.sh <start-sha> <branch>
#       run in the job's checkout, where HEAD is <start-sha> (nothing to
#       release) or a bump commit on top of it. Pushes HEAD to <branch> as a
#       plain fast-forward only when origin's <branch> is <start-sha>; when
#       origin's <branch> is already a commit whose parent is <start-sha> and
#       whose tree equals HEAD's (an earlier attempt of this job pushed it and
#       its output was lost) it pushes nothing and reports that commit; any
#       other branch position fails with nothing pushed. Writes sha=<commit
#       this job's release is at> to GITHUB_OUTPUT.
#
# A bare repository stands in for origin; each job is its own clone detached
# at the commit it starts from, as actions/checkout leaves it.
#
# Needs: git.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
START="$SCRIPT_DIR/release-start-commit.sh"
PUSH="$SCRIPT_DIR/release-push-commit.sh"
TAG="$SCRIPT_DIR/release-tag.sh"
PROMOTE="$SCRIPT_DIR/release-promote-latest.sh"
NEWEST="$SCRIPT_DIR/release-newest-stable.sh"
FINALIZE="$SCRIPT_DIR/release-bifrost-http-finalize.sh"
# The run and job every commit of this test's release carries in its trailer.
export GITHUB_RUN_ID=4242 GITHUB_JOB=plugins-release
# shellcheck source=release-test-lib.sh
source "$SCRIPT_DIR/release-test-lib.sh"

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT
G=(git -c user.name=t -c user.email=t@example.com)

for helper in "$START" "$PUSH" "$TAG" "$PROMOTE"; do
  [[ -f "$helper" ]] || fail "missing $(basename "$helper")"
done
# Without the helpers no case below can say anything more.
[[ "$FAILED" -eq 0 ]] || finish release-commit-helpers.test.sh

git init -q --bare -b main "$WORK/origin.git"
git clone -q "$WORK/origin.git" "$WORK/dev" 2>/dev/null

# push_commit <text>: a commit pushed straight to origin's main (someone else's
# push); prints its SHA.
push_commit() {
  git -C "$WORK/dev" fetch -q origin
  git -C "$WORK/dev" reset -q --hard origin/main 2>/dev/null || true
  echo "$1" > "$WORK/dev/file"
  "${G[@]}" -C "$WORK/dev" add file
  "${G[@]}" -C "$WORK/dev" commit -qm "$1"
  "${G[@]}" -C "$WORK/dev" push -q origin HEAD:main
  git -C "$WORK/dev" rev-parse HEAD
}

# tip: the commit origin's main points at.
tip() { git -C "$WORK/origin.git" rev-parse refs/heads/main; }

# job <name> <sha>: a fresh checkout detached at <sha>.
job() {
  rm -rf "${WORK:?}/$1"
  git clone -q "$WORK/origin.git" "$WORK/$1" 2>/dev/null
  git -C "$WORK/$1" checkout -q --detach "$2"
}

# bump <name> <module>: the job's version-bump commit on top of its checkout.
# The commit date is fixed per call site only by the clock, so a rerun makes a
# commit with the same tree and a different SHA.
bump() {
  echo "$2 version bumped" > "$WORK/$1/$2.version"
  "${G[@]}" -C "$WORK/$1" add "$2.version"
  "${G[@]}" -C "$WORK/$1" commit -qm "chore: release $2"
}

# settle <name>: puts origin's main on the job's HEAD with a plain push when a
# failed case left it elsewhere, so the next case starts from a known state.
settle() {
  [[ "$(tip)" == "$(git -C "$WORK/$1" rev-parse HEAD)" ]] || "${G[@]}" -C "$WORK/$1" push -q -f origin HEAD:main
}

# run_push <name> <start> [--continued]: runs release-push-commit.sh in the job's
# checkout; sets RC and OUTSHA (the sha= it wrote, empty when none).
run_push() {
  : > "$WORK/$1.out"
  set +e
  (cd "$WORK/$1" && GITHUB_OUTPUT="$WORK/$1.out" bash "$PUSH" "$2" main ${3:-}) > "$WORK/$1.log" 2>&1
  RC=$?
  set -e
  OUTSHA="$(sed -n 's/^sha=//p' "$WORK/$1.out" | tail -1)"
}

# run_start <args...>: sets RC and CHOSEN from release-start-commit.sh.
run_start() {
  set +e
  CHOSEN="$(bash "$START" "$@" 2> "$WORK/start.log")"
  RC=$?
  set -e
}

APPROVED="$(push_commit "approved commit")"

# ---------------------------------------------------------------------------
# RH-01: the first writer starts at the approved commit and pushes its bump.
# ---------------------------------------------------------------------------
case_start "RH-01 own bump on the approved commit is pushed"
run_start "" "" "$APPROVED"
[[ "$RC" -eq 0 && "$CHOSEN" == "$APPROVED" ]] || fail "RH-01 start is '$CHOSEN' (exit $RC), want the approved commit"
job core "$APPROVED"; bump core core
CORE="$(git -C "$WORK/core" rev-parse HEAD)"
run_push core "$APPROVED"
[[ "$RC" -eq 0 && "$(tip)" == "$CORE" && "$OUTSHA" == "$CORE" ]] || fail "RH-01 push exit $RC, tip $(tip), sha '$OUTSHA'; want $CORE"
settle core

# ---------------------------------------------------------------------------
# RH-02: the next writer starts at the previous writer's commit and chains.
# ---------------------------------------------------------------------------
case_start "RH-02 a later writer chains onto the previous writer"
run_start "$CORE" "$APPROVED"
[[ "$RC" -eq 0 && "$CHOSEN" == "$CORE" ]] || fail "RH-02 start is '$CHOSEN', want the core commit"
job framework "${CHOSEN:-$CORE}"; bump framework framework
FRAMEWORK="$(git -C "$WORK/framework" rev-parse HEAD)"
run_push framework "$CORE"
[[ "$RC" -eq 0 && "$(tip)" == "$FRAMEWORK" && "$OUTSHA" == "$FRAMEWORK" ]] || fail "RH-02 push exit $RC, tip $(tip); want $FRAMEWORK"
settle framework

# ---------------------------------------------------------------------------
# RH-03: a skipped writer's empty output is passed over.
# ---------------------------------------------------------------------------
case_start "RH-03 skipped writers are passed over"
run_start "" "$FRAMEWORK" "" "$APPROVED"
[[ "$RC" -eq 0 && "$CHOSEN" == "$FRAMEWORK" ]] || fail "RH-03 start is '$CHOSEN', want the framework commit"
run_start "" "" "" "$APPROVED"
[[ "$RC" -eq 0 && "$CHOSEN" == "$APPROVED" ]] || fail "RH-03 with every writer skipped the start is '$CHOSEN', want the approved commit"

# ---------------------------------------------------------------------------
# RH-04: a writer with nothing to release pushes nothing and passes its start on.
# ---------------------------------------------------------------------------
case_start "RH-04 a no-op writer pushes nothing"
job plugins "$FRAMEWORK"
run_push plugins "$FRAMEWORK"
[[ "$RC" -eq 0 && "$(tip)" == "$FRAMEWORK" && "$OUTSHA" == "$FRAMEWORK" ]] || fail "RH-04 exit $RC, tip $(tip), sha '$OUTSHA'; want nothing pushed and sha $FRAMEWORK"

# ---------------------------------------------------------------------------
# RH-05: an empty or malformed start is refused before anything is pushed.
# ---------------------------------------------------------------------------
case_start "RH-05 empty and malformed starts are refused"
run_start "" "" ""
[[ "$RC" -ne 0 && -z "$CHOSEN" ]] || fail "RH-05 all-empty candidates gave '$CHOSEN' (exit $RC)"
run_start "main" "$APPROVED"
[[ "$RC" -ne 0 ]] || fail "RH-05 a branch name was accepted as a start commit"
job empty "$FRAMEWORK"; bump empty http
BEFORE="$(tip)"
run_push empty ""
[[ "$RC" -ne 0 && "$(tip)" == "$BEFORE" && -z "$OUTSHA" ]] || fail "RH-05 an empty start pushed or passed (exit $RC, tip $(tip))"

# ---------------------------------------------------------------------------
# RH-06: a push to the branch after the approval fails the next writer; the
# unrelated commit never gets a release commit on top of it.
# ---------------------------------------------------------------------------
case_start "RH-06 an unrelated push after approval fails the writer"
job http "$FRAMEWORK"; bump http http
UNRELATED="$(push_commit "merged while the release ran")"
run_push http "$FRAMEWORK"
[[ "$RC" -ne 0 && "$(tip)" == "$UNRELATED" && -z "$OUTSHA" ]] || fail "RH-06 exit $RC, tip $(tip), sha '$OUTSHA'; want a failure and the branch left at the unrelated commit"

# ---------------------------------------------------------------------------
# RH-07: a rerun after the job pushed but lost its output reports the commit
# already pushed, and pushes nothing new.
# ---------------------------------------------------------------------------
case_start "RH-07 a rerun after a lost output reuses its own pushed commit"
git -C "$WORK/origin.git" update-ref refs/heads/main "$FRAMEWORK"
job first "$FRAMEWORK"; bump first http
run_push first "$FRAMEWORK"
[[ "$RC" -eq 0 && "$(tip)" == "$(git -C "$WORK/first" rev-parse HEAD)" ]] || fail "RH-07 the first attempt did not push"
settle first
PUSHED="$(tip)"
sleep 1
job rerun "$FRAMEWORK"; bump rerun http
[[ "$(git -C "$WORK/rerun" rev-parse HEAD)" != "$PUSHED" ]] || fail "RH-07 the rerun made an identical commit; the case needs a different SHA"
run_push rerun "$FRAMEWORK"
[[ "$RC" -eq 0 && "$(tip)" == "$PUSHED" && "$OUTSHA" == "$PUSHED" ]] || fail "RH-07 exit $RC, tip $(tip), sha '$OUTSHA'; want the earlier commit $PUSHED reported"

# ---------------------------------------------------------------------------
# RH-08: a rerun whose earlier commit has since been built on by someone else
# fails rather than skipping that push.
# ---------------------------------------------------------------------------
case_start "RH-08 a rerun refuses a branch that moved past its own commit"
push_commit "pushed on top of the release commit" >/dev/null
MOVED="$(tip)"
job rerun2 "$FRAMEWORK"; bump rerun2 http
run_push rerun2 "$FRAMEWORK"
[[ "$RC" -ne 0 && "$(tip)" == "$MOVED" ]] || fail "RH-08 exit $RC; want a failure with the branch untouched"

# ---------------------------------------------------------------------------
# RH-09: a bump whose tree differs from the commit on the branch is not taken
# for an earlier attempt.
# ---------------------------------------------------------------------------
case_start "RH-09 a different bump on the branch is not mistaken for this job's"
git -C "$WORK/origin.git" update-ref refs/heads/main "$PUSHED"
job other "$FRAMEWORK"; bump other plugins
run_push other "$FRAMEWORK"
[[ "$RC" -ne 0 && "$(tip)" == "$PUSHED" ]] || fail "RH-09 exit $RC, tip $(tip); want a failure"

# ---------------------------------------------------------------------------
# RH-10: a commit with the same tree but another message is not this job's.
# ---------------------------------------------------------------------------
case_start "RH-10 a same-tree commit someone else wrote is not taken for this job's"
git -C "$WORK/origin.git" update-ref refs/heads/main "$FRAMEWORK"
job foreign "$FRAMEWORK"
echo "http version bumped" > "$WORK/foreign/http.version"
"${G[@]}" -C "$WORK/foreign" add http.version
"${G[@]}" -C "$WORK/foreign" commit -qm "unrelated change with the same content"
"${G[@]}" -C "$WORK/foreign" push -q origin HEAD:main
FOREIGN="$(tip)"
job mine "$FRAMEWORK"; bump mine http
run_push mine "$FRAMEWORK"
[[ "$RC" -ne 0 && "$(tip)" == "$FOREIGN" ]] || fail "RH-10 exit $RC, sha '$OUTSHA'; want a failure"

# plugin_bump <name> <plugin>: a plugin's release commit as release-single-plugin.sh
# makes it, with the job's trailer.
plugin_bump() {
  echo "$2 bumped" > "$WORK/$1/$2.version"
  "${G[@]}" -C "$WORK/$1" add "$2.version"
  "${G[@]}" -C "$WORK/$1" commit -qm "plugins/$2: bump" -m "$(bash "$PUSH" --trailer)"
}

# plugin_chain <name> <start> <plugin>...: runs the plugin loop's pushes in one
# checkout, each plugin starting where the previous one left HEAD; sets RC to the
# first failure and CHAIN to the commits reported.
plugin_chain() {
  local name="$1" start="$2" plugin more; shift 2
  RC=0; CHAIN=()
  while [[ $# -gt 0 ]]; do
    plugin="$1"; shift
    # Every plugin but the last says more of this job's commits follow.
    more=""; [[ $# -gt 0 ]] && more="--continued"
    plugin_bump "$name" "$plugin"
    run_push "$name" "$start" "$more"
    [[ "$RC" -eq 0 ]] || return 0
    CHAIN+=("$OUTSHA")
    start="$(git -C "$WORK/$name" rev-parse HEAD)"
  done
}

# ---------------------------------------------------------------------------
# RH-11: a rerun of the plugin loop after two plugin commits were pushed picks
# each of them up again and continues with the third.
# ---------------------------------------------------------------------------
case_start "RH-11 plugin rerun after two pushed plugin commits"
git -C "$WORK/origin.git" update-ref refs/heads/main "$FRAMEWORK"
job p1 "$FRAMEWORK"
plugin_chain p1 "$FRAMEWORK" alpha beta
[[ "$RC" -eq 0 && "${#CHAIN[@]}" -eq 2 ]] || fail "RH-11 first attempt did not push two plugins (exit $RC)"
TWO="$(tip)"
sleep 1
job p2 "$FRAMEWORK"
plugin_chain p2 "$FRAMEWORK" alpha beta gamma
[[ "$RC" -eq 0 ]] || fail "RH-11 the rerun failed (exit $RC): $(cat "$WORK/p2.log")"
[[ "${CHAIN[1]:-}" == "$TWO" ]] || fail "RH-11 the rerun did not reuse the pushed beta commit"
[[ "$(git -C "$WORK/origin.git" rev-parse refs/heads/main~1)" == "$TWO" ]] || fail "RH-11 gamma is not on top of the pushed chain"

# ---------------------------------------------------------------------------
# RH-12: a rerun after three plugin commits were pushed pushes nothing new; a
# plugin with nothing to release in the middle passes on.
# ---------------------------------------------------------------------------
case_start "RH-12 plugin rerun after three pushed plugin commits"
THREE="$(tip)"
sleep 1
job p3 "$FRAMEWORK"
plugin_chain p3 "$FRAMEWORK" alpha beta gamma
[[ "$RC" -eq 0 && "$(tip)" == "$THREE" && "${CHAIN[2]:-}" == "$THREE" ]] || fail "RH-12 exit $RC, tip $(tip); want the pushed chain reused"
run_push p3 "$THREE"
[[ "$RC" -eq 0 && "$OUTSHA" == "$THREE" ]] || fail "RH-12 a no-op after the chain did not pass on (exit $RC)"
job p4 "$FRAMEWORK"
run_push p4 "$FRAMEWORK" --continued
[[ "$RC" -eq 0 && "$OUTSHA" == "$FRAMEWORK" ]] || fail "RH-12 a no-op plugin below this job's pushed chain did not pass on (exit $RC)"
# Without later commits of this job to identify them, the chain above is not its own.
job p4b "$FRAMEWORK"
run_push p4b "$FRAMEWORK"
[[ "$RC" -ne 0 ]] || fail "RH-12 a last no-op writer accepted commits above its start it cannot identify"

# ---------------------------------------------------------------------------
# RH-13: a foreign commit above this job's chain still fails the rerun.
# ---------------------------------------------------------------------------
case_start "RH-13 a foreign commit above the pushed chain fails the rerun"
push_commit "merged on top of the plugin chain" >/dev/null
MOVED="$(tip)"
job p5 "$FRAMEWORK"
plugin_chain p5 "$FRAMEWORK" alpha
[[ "$RC" -ne 0 && "$(tip)" == "$MOVED" ]] || fail "RH-13 exit $RC; want a failure with the branch untouched"

# ---------------------------------------------------------------------------
# RH-14: a writer that succeeded must have a release commit; only a skipped
# writer is passed over.
# ---------------------------------------------------------------------------
case_start "RH-14 a successful writer without an output is an error"
run_start "skipped:" "success:$FRAMEWORK" "$APPROVED"
[[ "$RC" -eq 0 && "$CHOSEN" == "$FRAMEWORK" ]] || fail "RH-14 skipped then successful writer chose '$CHOSEN' (exit $RC)"
run_start "success:" "success:$FRAMEWORK" "$APPROVED"
[[ "$RC" -ne 0 ]] || fail "RH-14 a successful writer with no output was passed over (chose '$CHOSEN')"
run_start "failure:" "$APPROVED"
[[ "$RC" -ne 0 ]] || fail "RH-14 a failed writer was passed over"
run_start "success:$FRAMEWORK" "success:" "$APPROVED"
[[ "$RC" -ne 0 ]] || fail "RH-14 a successful writer without an output after a usable one was not checked (chose '$CHOSEN')"

# ---------------------------------------------------------------------------
# RH-15: a module tag is created once on the release commit; a rerun finds it on
# the same commit and goes on, and a tag on another commit fails.
# ---------------------------------------------------------------------------
case_start "RH-15 module tags are reconciled on rerun"
job tagger "$FRAMEWORK"
(cd "$WORK/tagger" && "${G[@]}" -c tag.gpgSign=false config user.name t && git config user.email t@example.com \
  && bash "$TAG" framework/v9.9.9 "Release framework v9.9.9" "notes") > "$WORK/tag.log" 2>&1 \
  || fail "RH-15 first tag failed: $(cat "$WORK/tag.log")"
[[ "$(git -C "$WORK/origin.git" rev-parse 'refs/tags/framework/v9.9.9^{commit}' 2>/dev/null)" == "$FRAMEWORK" ]] || fail "RH-15 the tag was not pushed on the release commit"
job tagger2 "$FRAMEWORK"
(cd "$WORK/tagger2" && git config user.name t && git config user.email t@example.com \
  && bash "$TAG" framework/v9.9.9 "Release framework v9.9.9" "notes") > "$WORK/tag.log" 2>&1 \
  || fail "RH-15 a rerun with the tag on the same commit failed: $(cat "$WORK/tag.log")"
job tagger3 "$APPROVED"
set +e
(cd "$WORK/tagger3" && git config user.name t && git config user.email t@example.com \
  && bash "$TAG" framework/v9.9.9 "Release framework v9.9.9" "notes") > "$WORK/tag.log" 2>&1
TRC=$?
set -e
[[ "$TRC" -ne 0 ]] && grep -q "$FRAMEWORK" "$WORK/tag.log" || fail "RH-15 a tag on another commit was accepted (exit $TRC)"

# ---------------------------------------------------------------------------
# RH-16: the plugin loop stops at the first plugin that fails.
# ---------------------------------------------------------------------------
case_start "RH-16 the plugin loop stops at the first failure"
LOOP="$WORK/loop"
mkdir -p "$LOOP/.github/workflows/scripts"
cp "$SCRIPT_DIR/release-all-plugins.sh" "$SCRIPT_DIR/release-push-commit.sh" "$LOOP/.github/workflows/scripts/"
cat > "$LOOP/.github/workflows/scripts/release-single-plugin.sh" <<'STUB'
#!/usr/bin/env bash
echo "$1" >> "$CALLS"
[[ "$1" != beta ]]
STUB
chmod +x "$LOOP/.github/workflows/scripts/"*.sh
git -C "$LOOP" init -q && "${G[@]}" -C "$LOOP" commit -q --allow-empty -m base
set +e
(cd "$LOOP" && CALLS="$WORK/loop-calls" GITHUB_OUTPUT="$WORK/loop.out" RELEASE_START_SHA="$(git rev-parse HEAD)" \
  bash .github/workflows/scripts/release-all-plugins.sh '["alpha","beta","gamma"]') > "$WORK/loop.log" 2>&1
LRC=$?
set -e
[[ "$LRC" -ne 0 ]] || fail "RH-16 the loop succeeded with a failed plugin"
[[ "$(cat "$WORK/loop-calls" 2>/dev/null | tr '\n' ' ')" == "alpha beta " ]] || fail "RH-16 plugins released after the failure: $(cat "$WORK/loop-calls" | tr '\n' ' ')"

# ---------------------------------------------------------------------------
# RH-17: a plugins job with nothing to release still records its commit.
# ---------------------------------------------------------------------------
case_start "RH-17 an empty plugin list records the start commit"
git -C "$WORK/origin.git" update-ref refs/heads/main "$FRAMEWORK"
job empty-list "$FRAMEWORK"
: > "$WORK/empty-list.out"
set +e
(cd "$WORK/empty-list" && GITHUB_OUTPUT="$WORK/empty-list.out" GITHUB_REF_NAME=main RELEASE_START_SHA="$FRAMEWORK" \
  bash "$SCRIPT_DIR/release-all-plugins.sh" '[]') > "$WORK/empty-list.log" 2>&1
ERC=$?
set -e
[[ "$ERC" -eq 0 && "$(sed -n 's/^sha=//p' "$WORK/empty-list.out" | tail -1)" == "$FRAMEWORK" ]] \
  || fail "RH-17 exit $ERC, output '$(cat "$WORK/empty-list.out" | tr '\n' ' ')'; want sha=$FRAMEWORK"

# ---------------------------------------------------------------------------
# RH-23: an empty plugin list releases nothing: no plugin release runs, the job
# reports success and the branch stays where it was.
# ---------------------------------------------------------------------------
case_start "RH-23 an empty plugin list releases nothing and leaves the branch"
NONE="$WORK/none"
rm -rf "$NONE"
git clone -q "$WORK/origin.git" "$NONE" 2>/dev/null
git -C "$NONE" checkout -q --detach "$(tip)"
mkdir -p "$NONE/.github/workflows/scripts"
cp "$SCRIPT_DIR/release-all-plugins.sh" "$SCRIPT_DIR/release-push-commit.sh" "$NONE/.github/workflows/scripts/"
cat > "$NONE/.github/workflows/scripts/release-single-plugin.sh" <<'STUB'
#!/usr/bin/env bash
echo "$1" >> "$CALLS"
STUB
chmod +x "$NONE/.github/workflows/scripts/"*.sh
BEFORE="$(tip)"
: > "$WORK/none.out"
set +e
(cd "$NONE" && CALLS="$WORK/none-calls" GITHUB_OUTPUT="$WORK/none.out" GITHUB_REF_NAME=main RELEASE_START_SHA="$BEFORE" \
  bash .github/workflows/scripts/release-all-plugins.sh '[]') > "$WORK/none.log" 2>&1
NRC=$?
set -e
[[ "$NRC" -eq 0 ]] || fail "RH-23 an empty plugin list failed the job (exit $NRC): $(tr '\n' ' ' < "$WORK/none.log")"
[[ ! -s "$WORK/none-calls" ]] || fail "RH-23 a plugin release ran for an empty list: $(tr '\n' ' ' < "$WORK/none-calls")"
grep -qx 'success=true' "$WORK/none.out" || fail "RH-23 the job did not report success=true"
[[ "$(tip)" == "$BEFORE" ]] || fail "RH-23 the branch moved from $BEFORE to $(tip)"

# ---------------------------------------------------------------------------
# RH-18: a commit carrying this job's trailer that this job did not make is not
# taken for its own: the whole chain above the start must be identified.
# ---------------------------------------------------------------------------
case_start "RH-18 a forged trailer above the pushed chain fails"
git -C "$WORK/origin.git" update-ref refs/heads/main "$THREE"
git -C "$WORK/dev" fetch -q origin && git -C "$WORK/dev" reset -q --hard origin/main
echo forged > "$WORK/dev/forged.txt"
"${G[@]}" -C "$WORK/dev" add forged.txt
"${G[@]}" -C "$WORK/dev" commit -qm "looks like a plugin release" -m "$(bash "$PUSH" --trailer)"
"${G[@]}" -C "$WORK/dev" push -q origin HEAD:main
FORGED="$(tip)"
job p7 "$FRAMEWORK"
plugin_chain p7 "$FRAMEWORK" alpha beta gamma
[[ "$RC" -ne 0 && "$(tip)" == "$FORGED" ]] || fail "RH-18 exit $RC; want a failure with the branch untouched"
job p8 "$THREE"
run_push p8 "$THREE"
[[ "$RC" -ne 0 ]] || fail "RH-18 a no-op writer accepted a branch ahead by a forged commit"

# ---------------------------------------------------------------------------
# RH-25: a writer rerun after a later writer of the same run pushed on top of
# its chain (the plugin job rerun after bifrost-http-prep pushed) finds its own
# commits and reports them; the later writer's commit stays for that writer's
# own rerun to identify. A commit from another run above the chain still fails.
# ---------------------------------------------------------------------------
case_start "RH-25 a writer rerun accepts a later writer's commit from the same run"
git -C "$WORK/origin.git" update-ref refs/heads/main "$FRAMEWORK"
job q1 "$FRAMEWORK"
plugin_chain q1 "$FRAMEWORK" alpha
[[ "$RC" -eq 0 ]] || fail "RH-25 the first plugin attempt did not push (exit $RC)"
PLUGINS_AT="$(tip)"
# later_writer <name> <run>/<job> <text>: a later writer's release commit on origin's main.
later_writer() {
  job "$1" "$(tip)"
  echo "$3" > "$WORK/$1/http.version"
  "${G[@]}" -C "$WORK/$1" add http.version
  "${G[@]}" -C "$WORK/$1" commit -qm "chore: release http" -m "Release-Run: $2"
  "${G[@]}" -C "$WORK/$1" push -q origin HEAD:main
}
later_writer h1 "$GITHUB_RUN_ID/bifrost-http-prep" "http bumped"
HTTP_AT="$(tip)"
sleep 1
job q2 "$FRAMEWORK"
plugin_chain q2 "$FRAMEWORK" alpha
[[ "$RC" -eq 0 && "${CHAIN[0]:-}" == "$PLUGINS_AT" && "$(tip)" == "$HTTP_AT" ]] \
  || fail "RH-25 the plugin rerun did not report its own commit under the later writer's (exit $RC, sha '${CHAIN[0]:-}'): $(cat "$WORK/q2.log")"
git -C "$WORK/origin.git" update-ref refs/heads/main "$PLUGINS_AT"
later_writer h2 "999/bifrost-http-prep" "http bumped by another run"
OTHER_RUN="$(tip)"
job q3 "$FRAMEWORK"
plugin_chain q3 "$FRAMEWORK" alpha
[[ "$RC" -ne 0 && "$(tip)" == "$OTHER_RUN" ]] || fail "RH-25 a commit from another run above the chain was accepted (exit $RC)"

# ---------------------------------------------------------------------------
# RH-19: latest/ is promoted only for the newest stable release.
# ---------------------------------------------------------------------------
case_start "RH-19 an older release never overwrites latest"
job promoter "$FRAMEWORK"
for t in transports/v1.2.0 transports/v1.3.0 transports/v1.4.0-rc1; do
  git -C "$WORK/promoter" tag "$t"
done
git -C "$WORK/promoter" push -q origin --tags
mkdir -p "$WORK/stub-bin"
printf '#!/bin/sh\necho "aws $*" >> "%s"\n' "$WORK/aws.calls" > "$WORK/stub-bin/aws"
chmod +x "$WORK/stub-bin/aws"
promote() {
  : > "$WORK/aws.calls"
  set +e
  (cd "$WORK/promoter" && PATH="$WORK/stub-bin:$PATH" R2_ENDPOINT=https://r2.invalid R2_BUCKET=bucket bash "$PROMOTE" "$1") > "$WORK/promote.log" 2>&1
  PRC=$?
  set -e
}
promote 1.2.0
[[ "$PRC" -eq 0 && ! -s "$WORK/aws.calls" ]] || fail "RH-19 an older release touched latest (exit $PRC): $(cat "$WORK/aws.calls")"
promote 1.3.0
[[ "$PRC" -eq 0 ]] && grep -q 's3 sync s3://bucket/bifrost/v1.3.0/ s3://bucket/bifrost/latest/' "$WORK/aws.calls" \
  || fail "RH-19 the newest stable release did not promote latest (exit $PRC): $(cat "$WORK/aws.calls")"
promote 1.4.0-rc1
[[ "$PRC" -eq 0 && ! -s "$WORK/aws.calls" ]] || fail "RH-19 a prerelease touched latest"

# ---------------------------------------------------------------------------
# RH-20: a tag lookup that fails, or finds no stable release, stops the promotion
# instead of reading as "nothing newer".
# ---------------------------------------------------------------------------
case_start "RH-20 an unreadable or empty tag lookup fails the promotion"
git -C "$WORK/promoter" remote set-url origin "$WORK/no-such-remote.git"
promote 1.2.0
[[ "$PRC" -ne 0 && ! -s "$WORK/aws.calls" ]] || fail "RH-20 a failed tag lookup promoted latest (exit $PRC): $(cat "$WORK/aws.calls")"
git init -q --bare "$WORK/empty-remote.git"
git -C "$WORK/promoter" remote set-url origin "$WORK/empty-remote.git"
promote 1.2.0
[[ "$PRC" -ne 0 && ! -s "$WORK/aws.calls" ]] || fail "RH-20 an empty tag lookup promoted latest (exit $PRC): $(cat "$WORK/aws.calls")"
git -C "$WORK/promoter" remote set-url origin "$WORK/origin.git"

# ---------------------------------------------------------------------------
# RH-21: the newest-stable check answers newest, older or prerelease, and fails
# when the lookup does.
# ---------------------------------------------------------------------------
case_start "RH-21 the newest-stable check"
newest() {
  set +e
  NOUT="$(cd "$WORK/promoter" && bash "$NEWEST" "$1" 2>"$WORK/newest.err")"
  NRC=$?
  set -e
}
newest 1.3.0; [[ "$NRC" -eq 0 && "$NOUT" == newest ]] || fail "RH-21 1.3.0 is the newest stable (exit $NRC, said '$NOUT')"
newest 1.2.0; [[ "$NRC" -eq 0 && "$NOUT" == older ]] || fail "RH-21 1.2.0 is older (exit $NRC, said '$NOUT')"
newest v1.4.0-rc1; [[ "$NRC" -eq 0 && "$NOUT" == prerelease ]] || fail "RH-21 1.4.0-rc1 is a prerelease (exit $NRC, said '$NOUT')"
git -C "$WORK/promoter" remote set-url origin "$WORK/no-such-remote.git"
newest 1.3.0; [[ "$NRC" -ne 0 && -z "$NOUT" ]] || fail "RH-21 a failed lookup answered '$NOUT' (exit $NRC)"
git -C "$WORK/promoter" remote set-url origin "$WORK/origin.git"

# ---------------------------------------------------------------------------
# RH-22: the GitHub release is marked latest only when the newest-stable check says
# so, an older stable release is created with --latest=false, and a failed check
# stops the job before the release is created.
# ---------------------------------------------------------------------------
case_start "RH-22 the GitHub release's latest flag follows the newest-stable check"
fin="$(cat "$FINALIZE")"
check_at="$(grep -n "release-newest-stable.sh" <<<"$fin" | head -1 | cut -d: -f1 || true)"
create_at="$(grep -n "gh release create" <<<"$fin" | head -1 | cut -d: -f1 || true)"
[[ -n "$check_at" && -n "$create_at" && "$check_at" -lt "$create_at" ]] \
  || fail "RH-22 the finalize script creates the release without the newest-stable check (check ${check_at:-none}, create ${create_at:-none})"
grep -q -- '--latest=false' <<<"$fin" || fail "RH-22 an older stable release is not created with --latest=false"
if grep -qE '^\s*if \[\[ "\$VERSION" != \*-\* \]\]; then' <<<"$fin" && grep -qE '^\s*LATEST_FLAG="--latest"$' <<<"$fin"; then
  fail "RH-22 every stable release is still marked latest"
fi
# The flag decision itself, run with the check's three answers and its failure.
decide="$(awk '/^# release-latest-flag:begin/{on=1;next} /^# release-latest-flag:end/{on=0} on' <<<"$fin" || true)"
[[ -n "$decide" ]] || fail "RH-22 the latest-flag decision is not marked in the finalize script"
flag_for() {
  set +e
  FLAG_OUT="$(cd "$WORK" && VERSION="$1" FAKE_ANSWER="$2" bash -c 'set -euo pipefail
release-newest-stable-stub() { [[ "$FAKE_ANSWER" == fail ]] && return 1; echo "$FAKE_ANSWER"; }
NEWEST_STABLE=release-newest-stable-stub
'"$decide"'
echo "flag=$LATEST_FLAG"' 2>&1)"
  FLAG_RC=$?
  set -e
}
flag_for 1.3.0 newest; [[ "$FLAG_RC" -eq 0 && "$FLAG_OUT" == *"flag=--latest" ]] || fail "RH-22 the newest stable release is not latest: $FLAG_OUT"
flag_for 1.2.0 older; [[ "$FLAG_RC" -eq 0 && "$FLAG_OUT" == *"flag=--latest=false" ]] || fail "RH-22 an older stable release is latest: $FLAG_OUT"
flag_for 1.4.0-rc1 prerelease; [[ "$FLAG_RC" -eq 0 && "$FLAG_OUT" == *"flag=" && "$FLAG_OUT" != *"flag=--latest"* ]] || fail "RH-22 a prerelease got a latest flag: $FLAG_OUT"
flag_for 1.3.0 fail; [[ "$FLAG_RC" -ne 0 ]] || fail "RH-22 a failed check went on to create the release: $FLAG_OUT"

# ---------------------------------------------------------------------------
# RH-24: build metadata (+build.1) is not a prerelease and does not take part in
# precedence; the full version still names the R2 source path.
# ---------------------------------------------------------------------------
case_start "RH-24 build metadata is neither a prerelease nor a precedence"
git -C "$WORK/promoter" tag transports/v1.3.1+build.1
git -C "$WORK/promoter" push -q origin transports/v1.3.1+build.1
newest 1.3.1+build.1; [[ "$NRC" -eq 0 && "$NOUT" == newest ]] || fail "RH-24 1.3.1+build.1 is the newest stable (exit $NRC, said '$NOUT')"
newest 1.3.1+build.2; [[ "$NRC" -eq 0 && "$NOUT" == newest ]] || fail "RH-24 1.3.1+build.2 has the same precedence as 1.3.1+build.1 (exit $NRC, said '$NOUT')"
newest 1.3.0; [[ "$NRC" -eq 0 && "$NOUT" == older ]] || fail "RH-24 1.3.0 is older than 1.3.1+build.1 (exit $NRC, said '$NOUT')"
newest 1.4.0-rc1+build.1; [[ "$NRC" -eq 0 && "$NOUT" == prerelease ]] || fail "RH-24 1.4.0-rc1+build.1 is a prerelease (exit $NRC, said '$NOUT')"
newest 1.3.1+build-1; [[ "$NRC" -eq 0 && "$NOUT" == newest ]] || fail "RH-24 a hyphen inside build metadata is not a prerelease (exit $NRC, said '$NOUT')"
promote 1.3.1+build.1
[[ "$PRC" -eq 0 ]] && grep -q 's3 sync s3://bucket/bifrost/v1.3.1+build.1/ s3://bucket/bifrost/latest/' "$WORK/aws.calls" \
  || fail "RH-24 the newest stable release with build metadata did not promote latest from its own path (exit $PRC): $(cat "$WORK/aws.calls")"
promote 1.3.0
[[ "$PRC" -eq 0 && ! -s "$WORK/aws.calls" ]] || fail "RH-24 1.3.0 moved latest back from 1.3.1+build.1: $(cat "$WORK/aws.calls")"

finish release-commit-helpers.test.sh
