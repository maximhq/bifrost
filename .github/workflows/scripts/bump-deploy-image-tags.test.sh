#!/usr/bin/env bash
set -euo pipefail

# Exercise bump-deploy-image-tags.sh against a throwaway git repository with a
# bare origin holding all three pinned templates: prerelease skip, already pinned, a pinned prerelease that must be
# replaced, a file without a pin, a real bump that lands on origin, and a push
# race where origin moved underneath the job. Then the full pinned set (pin
# file, Fly.io config, Kubernetes values, nginx compose): bump, prerelease,
# repeated and stale runs, and listed files absent from the branch.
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
all_pinned v2.7.0 || fail "older-than-pinned: pin rolled back to $(pinned)"
[[ "$(origin_subject)" == seed ]] || fail "older-than-pinned: a commit was pushed"
grep -q "is not newer" "$WORK/log" || fail "older-than-pinned: no skip message explaining the existing pin is newer"

# The full pinned set: the three templates above plus the shipped pin file the
# deploy scripts read for a first deploy (deploy/image-tag), the Fly.io config,
# the two Kubernetes example values files and the nginx compose example (three
# Bifrost services, one nginx image that must stay as it is).
EXTRA_FILES=(deploy/image-tag deploy/fly/fly.toml examples/k8s/examples/values-ingress-named.yaml
  examples/k8s/examples/values-ingress-legacy.yaml examples/configs/withnginxreverseproxy/docker-compose.yml)

# fresh_repo_full <pinned-tag>: fresh_repo plus every file of EXTRA_FILES.
fresh_repo_full() {
  fresh_repo "$1"
  (
    cd "$WORK/repo"
    mkdir -p deploy/fly examples/k8s/examples examples/configs/withnginxreverseproxy
    printf '%s\n' "$1" > deploy/image-tag
    printf 'kill_timeout = "60s"\n\n[build]\n  image = "maximhq/bifrost:%s"\n\n[env]\n  APP_PORT = "8080"\n' "$1" > deploy/fly/fly.toml
    for f in named legacy; do
      printf '# %s ingress example\nimage:\n  repository: maximhq/bifrost\n  tag: %s\n\ningress:\n  enabled: true\n' "$f" "$1" > "examples/k8s/examples/values-ingress-$f.yaml"
    done
    {
      printf 'services:\n  nginx:\n    image: nginx:alpine\n'
      for n in 1 2 3; do printf '  bifrost-%s:\n    image: maximhq/bifrost:%s\n    container_name: bifrost-%s\n' "$n" "$1" "$n"; done
    } > examples/configs/withnginxreverseproxy/docker-compose.yml
    git add -A; git commit -q -m "seed extra"; git push -q origin main
  )
}

# extra_pins: the tag each EXTRA_FILES entry carries, space separated; the
# compose file contributes one entry per Bifrost service.
extra_pins() {
  local r="$WORK/repo"
  printf '%s %s %s %s %s' \
    "$(tr -d '[:space:]' < "$r/deploy/image-tag")" \
    "$(sed -n 's/^ *image = "maximhq\/bifrost:\(v[^"]*\)".*/\1/p' "$r/deploy/fly/fly.toml")" \
    "$(sed -n 's/^ *tag: \(v[^ ]*\).*/\1/p' "$r/examples/k8s/examples/values-ingress-named.yaml")" \
    "$(sed -n 's/^ *tag: \(v[^ ]*\).*/\1/p' "$r/examples/k8s/examples/values-ingress-legacy.yaml")" \
    "$(sed -n 's/^ *image: maximhq\/bifrost:\(v[^ ]*\).*/\1/p' "$r/examples/configs/withnginxreverseproxy/docker-compose.yml" | tr '\n' ' ' | sed 's/ $//')"
}
all_extra_pinned() { [[ "$(extra_pins)" == "$1 $1 $1 $1 $1 $1 $1" ]]; }
origin_commits() { git --git-dir="$WORK/origin.git" rev-list --count main; }

# 8. BUMP-ALL: a stable bump moves every file of the full set, every Bifrost
# service in the compose file, and leaves the nginx image alone.
fresh_repo_full v2.5.0
run_bump 2.6.0 || { cat "$WORK/log" >&2; fail "BUMP-ALL: script exited non-zero"; }
all_pinned v2.6.0 || fail "BUMP-ALL: templates expected v2.6.0, got $(pinned)"
all_extra_pinned v2.6.0 || fail "BUMP-ALL: extra files expected v2.6.0 everywhere, got '$(extra_pins)'"
grep -q '^    image: nginx:alpine$' "$WORK/repo/examples/configs/withnginxreverseproxy/docker-compose.yml" \
  || fail "BUMP-ALL: the nginx image in the compose example was changed"
[[ "$(cat "$WORK/repo/deploy/image-tag")" == v2.6.0 ]] \
  || fail "BUMP-ALL: deploy/image-tag must hold exactly one line 'v2.6.0', got '$(cat "$WORK/repo/deploy/image-tag")'"
for f in "${EXTRA_FILES[@]}"; do
  git --git-dir="$WORK/origin.git" show "main:$f" | grep -q 'v2\.6\.0' || fail "BUMP-ALL: $f was not pushed with v2.6.0"
done

# 9. BUMP-ALL-PRERELEASE: a prerelease moves none of the full set.
fresh_repo_full v2.5.0
run_bump 2.6.0-rc1 || fail "BUMP-ALL-PRERELEASE: script exited non-zero"
all_extra_pinned v2.5.0 || fail "BUMP-ALL-PRERELEASE: pins changed to '$(extra_pins)'"
[[ "$(origin_subject)" == "seed extra" ]] || fail "BUMP-ALL-PRERELEASE: a commit was pushed"

# 10. BUMP-ALL-REPEAT: the same release twice makes one commit; the second run
# finds every file already pinned, the pin file included.
fresh_repo_full v2.5.0
run_bump 2.6.0 || fail "BUMP-ALL-REPEAT: first run exited non-zero"
BEFORE="$(origin_commits)"
run_bump 2.6.0 || fail "BUMP-ALL-REPEAT: second run exited non-zero"
[[ "$(origin_commits)" == "$BEFORE" ]] || fail "BUMP-ALL-REPEAT: the second run pushed another commit"
for f in "${EXTRA_FILES[@]}"; do
  grep -q "$f already pins v2.6.0" "$WORK/log" || fail "BUMP-ALL-REPEAT: no 'already pins' message for $f"
done
all_extra_pinned v2.6.0 || fail "BUMP-ALL-REPEAT: expected v2.6.0 everywhere, got '$(extra_pins)'"

# 11. BUMP-ALL-STALE: a stale re-run of an older release rolls back none of
# the full set.
fresh_repo_full v2.7.0
run_bump 2.6.0 || fail "BUMP-ALL-STALE: script exited non-zero"
all_extra_pinned v2.7.0 || fail "BUMP-ALL-STALE: a pin was rolled back, got '$(extra_pins)'"
[[ "$(origin_subject)" == "seed extra" ]] || fail "BUMP-ALL-STALE: a commit was pushed"

# 12. BUMP-ALL-RC-PIN: a pinned prerelease in the pin file is replaced by the
# stable release.
fresh_repo_full v2.6.0-rc1
run_bump 2.6.0 || fail "BUMP-ALL-RC-PIN: script exited non-zero"
all_extra_pinned v2.6.0 || fail "BUMP-ALL-RC-PIN: expected v2.6.0 everywhere, got '$(extra_pins)'"

# 13. BUMP-ABSENT: a listed file that does not exist on the branch the bump
# runs on (the release branch may not carry deploy/ or examples/) is skipped
# with a notice naming it, the run still succeeds and the files that exist are
# bumped. The script never creates a missing file.
fresh_repo v2.5.0
run_bump 2.6.0 || { cat "$WORK/log" >&2; fail "BUMP-ABSENT: script exited non-zero"; }
all_pinned v2.6.0 || fail "BUMP-ABSENT: present templates expected v2.6.0, got $(pinned)"
for f in "${EXTRA_FILES[@]}"; do
  grep -qE "^::notice::$f does not exist on this branch; skipping\$" "$WORK/log" \
    || fail "BUMP-ABSENT: no '::notice::$f does not exist on this branch; skipping' line"
  grep -q "::warning::$f" "$WORK/log" && fail "BUMP-ABSENT: a missing $f must be a notice, not a 'no pinned tag' warning"
  [[ -e "$WORK/repo/$f" ]] && fail "BUMP-ABSENT: $f was created"
done

# 14. BUMP-ABSENT-ALL: no listed file exists at all: nothing to commit, exit 0.
fresh_repo v2.5.0
(cd "$WORK/repo" && git rm -q -r render.yaml .do deploy && git commit -q -m "bare" && git push -q origin main)
run_bump 2.6.0 || { cat "$WORK/log" >&2; fail "BUMP-ABSENT-ALL: script exited non-zero"; }
grep -q "Nothing to commit" "$WORK/log" || fail "BUMP-ABSENT-ALL: expected 'Nothing to commit'"
[[ "$(origin_subject)" == bare ]] || fail "BUMP-ABSENT-ALL: a commit was pushed"
for f in render.yaml .do/deploy.template.yaml deploy/heroku/Dockerfile; do
  grep -qE "^::notice::$f does not exist on this branch; skipping\$" "$WORK/log" \
    || fail "BUMP-ABSENT-ALL: no '::notice::$f does not exist on this branch; skipping' line"
done

# The Terraform examples' tfvars samples carry the tag only as a commented
# "# image_tag = ..." line, aligned with the lines around it and followed by a
# trailing comment.
TFVARS_FILES=(terraform/examples/aws-ecs/terraform.tfvars.example terraform/examples/aws-ecs-postgres/terraform.tfvars.example
  terraform/examples/aws-eks-postgres/terraform.tfvars.example terraform/examples/azure-aci-postgres/terraform.tfvars.example
  terraform/examples/azure-aks/terraform.tfvars.example terraform/examples/azure-aks-postgres/terraform.tfvars.example
  terraform/examples/gcp-cloud-run-postgres/terraform.tfvars.example terraform/examples/gcp-gke/terraform.tfvars.example
  terraform/examples/gcp-gke-postgres/terraform.tfvars.example terraform/examples/kubernetes/terraform.tfvars.example)
# fresh_repo_tfvars <pinned-tag>: fresh_repo plus every TFVARS_FILES entry.
fresh_repo_tfvars() {
  fresh_repo "$1"
  (
    cd "$WORK/repo"
    for f in "${TFVARS_FILES[@]}"; do
      mkdir -p "$(dirname "$f")"
      printf 'region      = "us-east-1"\n# image_tag   = "%s"  # a release tag; unset runs latest\nname_prefix = "bifrost"\n' "$1" > "$f"
    done
    git add -A; git commit -q -m "seed tfvars"; git push -q origin main
  )
}
tfvars_line() { sed -n '2p' "$WORK/repo/$1"; }

# 15. BUMP-TFVARS: a stable bump moves the commented tag of every sample and
# keeps its alignment, its trailing comment and the other lines.
fresh_repo_tfvars v2.5.0
run_bump 2.6.0 || { cat "$WORK/log" >&2; fail "BUMP-TFVARS: script exited non-zero"; }
for f in "${TFVARS_FILES[@]}"; do
  [[ "$(tfvars_line "$f")" == '# image_tag   = "v2.6.0"  # a release tag; unset runs latest' ]] \
    || fail "BUMP-TFVARS: $f line is '$(tfvars_line "$f")'"
  [[ "$(sed -n '1p;3p' "$WORK/repo/$f" | tr '\n' '|')" == 'region      = "us-east-1"|name_prefix = "bifrost"|' ]] \
    || fail "BUMP-TFVARS: $f other lines changed"
  git --git-dir="$WORK/origin.git" show "main:$f" | grep -q 'v2\.6\.0' || fail "BUMP-TFVARS: $f was not pushed with v2.6.0"
done

# 16. BUMP-TFVARS-REPEAT-STALE: a repeated run finds them pinned, and a stale
# older release does not roll them back.
run_bump 2.6.0 || fail "BUMP-TFVARS-REPEAT-STALE: repeat exited non-zero"
for f in "${TFVARS_FILES[@]}"; do
  grep -q "$f already pins v2.6.0" "$WORK/log" || fail "BUMP-TFVARS-REPEAT-STALE: no 'already pins' message for $f"
done
run_bump 2.5.1 || fail "BUMP-TFVARS-REPEAT-STALE: stale run exited non-zero"
for f in "${TFVARS_FILES[@]}"; do
  [[ "$(tfvars_line "$f")" == *'"v2.6.0"'* ]] || fail "BUMP-TFVARS-REPEAT-STALE: $f rolled back to '$(tfvars_line "$f")'"
done

# 17. BUMP-TFVARS-ABSENT: on a branch without the samples each is skipped
# with a notice and never created.
fresh_repo v2.5.0
run_bump 2.6.0 || fail "BUMP-TFVARS-ABSENT: script exited non-zero"
for f in "${TFVARS_FILES[@]}"; do
  grep -qE "^::notice::$f does not exist on this branch; skipping\$" "$WORK/log" \
    || fail "BUMP-TFVARS-ABSENT: no notice for $f"
  [[ -e "$WORK/repo/$f" ]] && fail "BUMP-TFVARS-ABSENT: $f was created"
done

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
