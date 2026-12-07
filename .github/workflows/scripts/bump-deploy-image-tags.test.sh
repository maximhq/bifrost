#!/usr/bin/env bash
set -euo pipefail

# Exercise bump-deploy-image-tags.sh against a throwaway git repository with a
# bare origin holding all three pinned templates: prerelease skip, already pinned, a pinned prerelease that must be
# replaced, a file without a pin, a real bump that lands on origin, and a push
# race where origin moved underneath the job.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }

# fresh_repo <pinned-tag>: a clone of a bare origin whose three templates pin the
# tag: render.yaml (image reference), .do/deploy.template.yaml (DigitalOcean's
# `tag:` field) and deploy/heroku/Dockerfile (FROM line).
fresh_repo() {
  rm -rf "$WORK/origin.git" "$WORK/repo" "$WORK/other"
  git init -q --bare -b main "$WORK/origin.git"
  git clone -q "$WORK/origin.git" "$WORK/repo" 2>/dev/null
  (
    cd "$WORK/repo"
    git config user.name test; git config user.email test@example.com
    git checkout -q -b main
    mkdir -p .do deploy/heroku
    printf 'services:\n  - type: web\n    image:\n      url: docker.io/maximhq/bifrost:%s\n' "$1" > render.yaml
    printf 'spec:\n  services:\n    - name: bifrost\n      image:\n        registry_type: DOCKER_HUB\n        registry: maximhq\n        repository: bifrost\n        tag: %s\n      http_port: 8080\n' "$1" > .do/deploy.template.yaml
    printf 'FROM maximhq/bifrost:%s\n' "$1" > deploy/heroku/Dockerfile
    git add -A; git commit -q -m "seed"; git push -q origin main
  )
}

run_bump() {
  (cd "$WORK/repo" && GITHUB_REF_NAME=main bash "$SCRIPT_DIR/bump-deploy-image-tags.sh" "$1") > "$WORK/log" 2>&1
}

# pinned: the tag each template carries, as "render do heroku".
pinned() {
  printf '%s %s %s' \
    "$(sed -n 's/.*maximhq\/bifrost:\(v[^ ]*\).*/\1/p' "$WORK/repo/render.yaml")" \
    "$(sed -n 's/^ *tag: \(v[^ ]*\).*/\1/p' "$WORK/repo/.do/deploy.template.yaml")" \
    "$(sed -n 's/^FROM maximhq\/bifrost:\(v[^ ]*\).*/\1/p' "$WORK/repo/deploy/heroku/Dockerfile")"
}
all_pinned() { [[ "$(pinned)" == "$1 $1 $1" ]]; }
origin_subject() { git --git-dir="$WORK/origin.git" log -1 --format=%s main; }

# 1. Prereleases never move the pin.
fresh_repo v2.5.0
run_bump 2.6.0-rc1 || fail "prerelease: script exited non-zero"
all_pinned v2.5.0 || fail "prerelease: pins changed to $(pinned)"
[[ "$(origin_subject)" == seed ]] || fail "prerelease: a commit was pushed"

# 2. Already pinned: nothing to commit.
fresh_repo v2.6.0
run_bump 2.6.0 || fail "already pinned: script exited non-zero"
grep -q "already pins v2.6.0" "$WORK/log" || fail "already pinned: no skip message"
[[ "$(origin_subject)" == seed ]] || fail "already pinned: a commit was pushed"

# 3. A pinned prerelease of the same version is not "already pinned".
fresh_repo v2.6.0-rc1
run_bump 2.6.0 || fail "pinned prerelease: script exited non-zero"
all_pinned v2.6.0 || fail "pinned prerelease: expected v2.6.0 everywhere, got $(pinned)"

# 4. A file without a pinned tag is skipped with a warning.
fresh_repo v2.5.0
printf 'services: []\n' > "$WORK/repo/render.yaml"
(cd "$WORK/repo" && git commit -q -am "unpin" && git push -q origin main)
run_bump 2.6.0 || fail "no pin: script exited non-zero"
grep -q "::warning::render.yaml has no pinned" "$WORK/log" || fail "no pin: missing warning"
[[ "$(pinned)" == " v2.6.0 v2.6.0" ]] || fail "no pin: the other templates were not bumped, got '$(pinned)'"

# 5. A stable bump replaces the tag and lands on origin with the skip marker.
fresh_repo v2.5.0
run_bump 2.6.0 || fail "bump: script exited non-zero"
all_pinned v2.6.0 || fail "bump: expected v2.6.0 everywhere, got $(pinned)"
[[ "$(origin_subject)" == *"v2.6.0"*"--skip-ci"* ]] || fail "bump: origin subject is '$(origin_subject)'"

# 6. Origin moved after the job checked out: the push must rebase and succeed.
fresh_repo v2.5.0
git clone -q "$WORK/origin.git" "$WORK/other" 2>/dev/null
(cd "$WORK/other" && git config user.name o && git config user.email o@example.com && echo x > other.txt && git add other.txt && git commit -q -m "concurrent" && git push -q origin main)
run_bump 2.6.0 || { cat "$WORK/log" >&2; fail "race: script exited non-zero"; }
all_pinned v2.6.0 || fail "race: expected v2.6.0 everywhere, got $(pinned)"
[[ "$(origin_subject)" == *"v2.6.0"* ]] || fail "race: origin subject is '$(origin_subject)'"
[[ "$(git --git-dir="$WORK/origin.git" rev-list --count main)" == 3 ]] || fail "race: expected a linear history of 3 commits, got $(git --git-dir="$WORK/origin.git" rev-list --count main)"
git --git-dir="$WORK/origin.git" cat-file -e main:other.txt || fail "race: the concurrent commit was lost"

# 7. An older release job must NOT roll back a newer pin.
#    If render.yaml already pins v2.7.0 and bump-deploy-image-tags.sh is called
#    with 2.6.0 (a stale re-run of an older release), the pin must stay at v2.7.0.
fresh_repo v2.7.0
run_bump 2.6.0 || fail "older-than-pinned: script exited non-zero"
[[ "$(pinned)" == v2.7.0 ]] || fail "older-than-pinned: pin rolled back to $(pinned)"
[[ "$(origin_subject)" == seed ]] || fail "older-than-pinned: a commit was pushed"
grep -q "is not newer" "$WORK/log" || fail "older-than-pinned: no skip message explaining the existing pin is newer"

# Ordering guard: pin-deploy-templates pushes to the release branch; if it
# runs concurrently with push-mintlify-changelog (which also pushes to that
# branch), the two jobs can race and one will be rejected.  pin-deploy-templates
# must list push-mintlify-changelog in its needs so it starts only after the
# changelog job has finished.
PIPELINE="$SCRIPT_DIR/../release-pipeline.yml"

# Negative fixture: push-mintlify-changelog appears in if: but not in needs:.
# The assertion below must catch this — it must check the needs list, not the
# whole job block.
python3 -c "
import sys, re
yml = '''  pin-deploy-templates:
    needs: [check-skip, detect-changes, docker-manifest]
    if: \"needs.push-mintlify-changelog.result == 'success'\"
    runs-on: builder-8-32
  next-job:
    runs-on: builder-8-32'''
m = re.search(r'  pin-deploy-templates:\n(.*?)(?=\n  [a-z])', yml, re.DOTALL)
block = m.group(1)
needs_m = re.search(r'needs:\s*\[(.*?)\]', block)
needs_val = needs_m.group(1) if needs_m else ''
if 'push-mintlify-changelog' in needs_val:
    print('FAIL: negative fixture should not contain push-mintlify-changelog in needs')
    sys.exit(1)
print('negative fixture OK: missing from needs correctly detected')
" || FAILED=1

# Check the needs list for pin-deploy-templates contains push-mintlify-changelog.
# Narrow the search to the needs: value, not the whole job block, so an appearance
# only in the if: condition does not falsely satisfy the check.
python3 -c "
import sys, re
yml = open(sys.argv[1]).read()
# Find the pin-deploy-templates job block up to the next top-level job line.
m = re.search(r'  pin-deploy-templates:\n(.*?)(?=\n  [a-z])', yml, re.DOTALL)
if not m:
    print('FAIL: pin-deploy-templates job not found in release-pipeline.yml')
    sys.exit(1)
block = m.group(1)
# Check the needs: value specifically, not the whole block.
needs_m = re.search(r'needs:\s*\[(.*?)\]', block)
if not needs_m:
    print('FAIL: pin-deploy-templates has no inline needs: list')
    sys.exit(1)
needs_val = needs_m.group(1)
if 'push-mintlify-changelog' not in needs_val:
    print('FAIL: pin-deploy-templates must list push-mintlify-changelog in its needs: to prevent concurrent branch pushes from racing')
    sys.exit(1)
" "$PIPELINE" || FAILED=1

if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: bump-deploy-image-tags.sh"
