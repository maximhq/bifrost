#!/usr/bin/env bash
set -euo pipefail

# Tests push-mintlify-changelog.sh against a bare repository standing in for
# origin: the page is published on top of the branch as it is when the script
# runs (a commit pushed after the release included), and a rerun from the same
# release checkout after the push succeeds without changing anything.
#
# Needs: git, node.
#
# Usage: ./push-mintlify-changelog.test.sh [script]

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SUT="${1:-$SCRIPT_DIR/push-mintlify-changelog.sh}"
# shellcheck source=release-test-lib.sh
source "$SCRIPT_DIR/release-test-lib.sh"

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT
G=(git -c user.name=t -c user.email=t@example.com)

git init -q --bare -b main "$WORK/origin.git"
git clone -q "$WORK/origin.git" "$WORK/seed" 2>/dev/null
mkdir -p "$WORK/seed/docs/changelogs" "$WORK/seed/core" "$WORK/seed/.github/workflows/scripts"
printf '%s\n' '{"navigation":{"tabs":[{"tab":"Changelogs","menu":[{"item":"Open Source","pages":[]}]}]}}' > "$WORK/seed/docs/docs.json"
printf '%s\n' '- feat: something new in core' > "$WORK/seed/core/changelog.md"
printf '1.2.3\n' > "$WORK/seed/core/version"
cp "$SUT" "$WORK/seed/.github/workflows/scripts/push-mintlify-changelog.sh"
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
  (cd "$WORK/$1" && GITHUB_REF_NAME=main bash .github/workflows/scripts/push-mintlify-changelog.sh 1.2.3) > "$WORK/$1.log" 2>&1
  RC=$?
  set -e
}

tip_file() { git -C "$WORK/origin.git" show "main:$1" 2>/dev/null; }

case_start "PC-01 the page goes on top of a commit pushed after the release"
job first
echo "someone else" > "$WORK/seed/other.txt"
"${G[@]}" -C "$WORK/seed" add other.txt
"${G[@]}" -C "$WORK/seed" commit -qm "pushed after the release"
"${G[@]}" -C "$WORK/seed" push -q origin HEAD:main
MOVED="$(git -C "$WORK/seed" rev-parse HEAD)"
run first
[[ "$RC" -eq 0 ]] || fail "PC-01 exit $RC: $(cat "$WORK/first.log")"
[[ "$(git -C "$WORK/origin.git" rev-parse main~1)" == "$MOVED" ]] || fail "PC-01 the page commit is not on top of the moved tip"
tip_file docs/changelogs/v1.2.3.mdx | grep -q "something new in core" || fail "PC-01 the page does not hold the core changelog"
tip_file docs/docs.json | grep -q '"changelogs/v1.2.3"' || fail "PC-01 docs.json does not list the page"
[[ -z "$(tip_file core/changelog.md)" ]] || fail "PC-01 the published core changelog was not cleared"
tip_file other.txt >/dev/null || fail "PC-01 the commit pushed after the release was lost"

case_start "PC-02 a rerun after the push changes nothing"
PUBLISHED="$(git -C "$WORK/origin.git" rev-parse main)"
job rerun
run rerun
[[ "$RC" -eq 0 ]] || fail "PC-02 exit $RC: $(cat "$WORK/rerun.log")"
[[ "$(git -C "$WORK/origin.git" rev-parse main)" == "$PUBLISHED" ]] || fail "PC-02 the rerun pushed again"

case_start "PC-03 a failure stops the script"
job broken
git -C "$WORK/origin.git" update-ref refs/heads/main "$MOVED"
"${G[@]}" -C "$WORK/seed" fetch -q origin
git -C "$WORK/seed" checkout -q --detach "$MOVED"
printf 'not json\n' > "$WORK/seed/docs/docs.json"
"${G[@]}" -C "$WORK/seed" commit -qam "break docs.json"
"${G[@]}" -C "$WORK/seed" push -q origin HEAD:main
BROKEN="$(git -C "$WORK/seed" rev-parse HEAD)"
run broken
[[ "$RC" -ne 0 ]] || fail "PC-03 the script succeeded with a docs.json it cannot read"
[[ "$(git -C "$WORK/origin.git" rev-parse main)" == "$BROKEN" ]] || fail "PC-03 something was pushed after a failure"

finish push-mintlify-changelog.test.sh
