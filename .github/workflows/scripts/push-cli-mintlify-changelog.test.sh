#!/usr/bin/env bash
set -euo pipefail

# Tests push-cli-mintlify-changelog.sh against a bare repository standing in for
# origin: the page goes on top of the branch tip, which is merged before anything
# is generated or cleared; a rerun after the push changes nothing; a rejected push
# fails the script; and a delayed job publishes the notes and uses the helpers of
# the commit it started on, leaving newer notes on the tip in place.
#
# Needs: git, node.
#
# Usage: ./push-cli-mintlify-changelog.test.sh [script]

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SUT="${1:-$SCRIPT_DIR/push-cli-mintlify-changelog.sh}"
# shellcheck source=release-test-lib.sh
source "$SCRIPT_DIR/release-test-lib.sh"

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT
G=(git -c user.name=t -c user.email=t@example.com)

git init -q --bare -b main "$WORK/origin.git"
git clone -q "$WORK/origin.git" "$WORK/seed" 2>/dev/null
mkdir -p "$WORK/seed/docs/changelogs" "$WORK/seed/cli" "$WORK/seed/.github/workflows/scripts"
printf '%s\n' '{"navigation":{"tabs":[{"tab":"Changelogs","menu":[{"item":"Bifrost CLI","pages":[]}]}]}}' > "$WORK/seed/docs/docs.json"
printf '%s\n' '- feat: something new in the CLI' > "$WORK/seed/cli/changelog.md"
cp "$SUT" "$WORK/seed/.github/workflows/scripts/push-cli-mintlify-changelog.sh"
cp "$SCRIPT_DIR/changelog-utils.sh" "$WORK/seed/.github/workflows/scripts/"
"${G[@]}" -C "$WORK/seed" add -A
"${G[@]}" -C "$WORK/seed" commit -qm "release commit"
"${G[@]}" -C "$WORK/seed" push -q origin HEAD:main
RELEASE="$(git -C "$WORK/seed" rev-parse HEAD)"

# job <name>: the job's checkout of the release commit, on the branch as
# actions/checkout leaves it for a push event.
job() {
  git clone -q "$WORK/origin.git" "$WORK/$1" 2>/dev/null
  git -C "$WORK/$1" checkout -q -B main "$RELEASE"
  "${G[@]}" -C "$WORK/$1" config user.name t
  git -C "$WORK/$1" config user.email t@example.com
}

# run <name>: runs the script in the job's checkout; sets RC.
run() {
  set +e
  (cd "$WORK/$1" && GITHUB_REF_NAME=main bash .github/workflows/scripts/push-cli-mintlify-changelog.sh 1.2.3) > "$WORK/$1.log" 2>&1
  RC=$?
  set -e
}

tip_file() { git -C "$WORK/origin.git" show "main:$1" 2>/dev/null; }

case_start "CC-01 the page goes on top of a commit pushed after the release"
job first
echo "someone else" > "$WORK/seed/other.txt"
"${G[@]}" -C "$WORK/seed" add other.txt
"${G[@]}" -C "$WORK/seed" commit -qm "pushed after the release"
"${G[@]}" -C "$WORK/seed" push -q origin HEAD:main
MOVED="$(git -C "$WORK/seed" rev-parse HEAD)"
run first
[[ "$RC" -eq 0 ]] || fail "CC-01 exit $RC: $(cat "$WORK/first.log")"
[[ "$(git -C "$WORK/origin.git" rev-parse main~1)" == "$MOVED" ]] || fail "CC-01 the page commit is not on top of the moved tip"
tip_file docs/changelogs/cli-v1.2.3.mdx | grep -q "something new in the CLI" || fail "CC-01 the page does not hold the CLI changelog"
[[ -z "$(tip_file cli/changelog.md)" ]] || fail "CC-01 the published CLI changelog was not cleared"

case_start "CC-02 a rerun after the push changes nothing"
PUBLISHED="$(git -C "$WORK/origin.git" rev-parse main)"
job rerun
run rerun
[[ "$RC" -eq 0 ]] || fail "CC-02 exit $RC: $(cat "$WORK/rerun.log")"
[[ "$(git -C "$WORK/origin.git" rev-parse main)" == "$PUBLISHED" ]] || fail "CC-02 the rerun pushed again"

case_start "CC-03 a rejected push fails the script"
git -C "$WORK/origin.git" update-ref refs/heads/main "$MOVED"
job rejected
cat > "$WORK/origin.git/hooks/pre-receive" <<'HOOK'
#!/bin/sh
echo "push refused by the test" >&2
exit 1
HOOK
chmod +x "$WORK/origin.git/hooks/pre-receive"
run rejected
rm -f "$WORK/origin.git/hooks/pre-receive"
[[ "$RC" -ne 0 ]] || fail "CC-03 the script succeeded after its push was refused: $(tail -3 "$WORK/rejected.log")"

case_start "CC-04 a delayed job publishes its own notes with its own helpers and keeps newer notes"
job delayed
printf '%s\n' '- feat: notes of the next CLI release' > "$WORK/seed/cli/changelog.md"
# The tip's helper and script differ from the release's: a newer helper writes a
# marker, and the newer script is longer, so a run that read either from the tip
# would show it.
printf 'get_file_content() { echo "HELPER FROM THE TIP"; }\n' > "$WORK/seed/.github/workflows/scripts/changelog-utils.sh"
{ for i in $(seq 1 200); do echo "# padding line $i of a newer script"; done; echo 'echo "TIP SCRIPT RAN"; exit 0'; } \
  > "$WORK/seed/.github/workflows/scripts/push-cli-mintlify-changelog.sh"
"${G[@]}" -C "$WORK/seed" add -A
"${G[@]}" -C "$WORK/seed" commit -qm "next release notes and newer helpers"
"${G[@]}" -C "$WORK/seed" push -q origin HEAD:main
run delayed
[[ "$RC" -eq 0 ]] || fail "CC-04 exit $RC: $(cat "$WORK/delayed.log")"
! grep -q "TIP SCRIPT RAN" "$WORK/delayed.log" || fail "CC-04 the job ran the tip's version of the script"
page="$(tip_file docs/changelogs/cli-v1.2.3.mdx || true)"
grep -q "something new in the CLI" <<<"$page" || fail "CC-04 the page does not hold the release's own notes: $page"
! grep -q "next CLI release" <<<"$page" || fail "CC-04 the page holds the next release's notes"
! grep -q "HELPER FROM THE TIP" <<<"$page" || fail "CC-04 the page was built with the tip's helper"
[[ "$(tip_file cli/changelog.md)" == "- feat: notes of the next CLI release" ]] || fail "CC-04 the next release's notes were cleared: '$(tip_file cli/changelog.md)'"

finish push-cli-mintlify-changelog.test.sh
