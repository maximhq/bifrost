#!/usr/bin/env bash
set -euo pipefail

# Exercise bump-deploy-image-tags.sh against a throwaway git repository with a
# bare origin holding all three pinned templates: prerelease skip, already pinned, a pinned prerelease that must be
# replaced, a file without a pin, a real bump that lands on origin, and a push
# race where origin moved underneath the job. Then the full pinned set (pin
# file, Fly.io config, Kubernetes values, nginx compose): bump, prerelease,
# repeated and stale runs, and listed files absent from the branch. Then a
# checkout older than origin, a file whose pins differ, a refused version and
# a push that loses to another push.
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

# run_bump <version>: runs the bump from the job's checkout ($WORK/repo), then
# lays out what origin's main holds in $WORK/view. The checkout itself is never
# changed by the script, so the results are read from the view.
run_bump() {
  local rc=0
  (cd "$WORK/repo" && bash "$SCRIPT_DIR/bump-deploy-image-tags.sh" "$1" main) > "$WORK/log" 2>&1 || rc=$?
  refresh_view
  return "$rc"
}
refresh_view() {
  rm -rf "${WORK:?}/view"; mkdir -p "$WORK/view"
  git --git-dir="$WORK/origin.git" archive main | tar -x -C "$WORK/view"
}

# pinned: the tag each template carries, as "render do heroku".
pinned() {
  printf '%s %s %s' \
    "$(sed -n 's/.*maximhq\/bifrost:\(v[^ ]*\).*/\1/p' "$WORK/view/render.yaml")" \
    "$(sed -n 's/^ *tag: \(v[^ ]*\).*/\1/p' "$WORK/view/.do/deploy.template.yaml")" \
    "$(sed -n 's/^FROM maximhq\/bifrost:\(v[^ ]*\).*/\1/p' "$WORK/view/deploy/heroku/Dockerfile")"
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
[[ "$(origin_subject)" == "Pins deploy templates and examples to v2.6.0 --skip-ci" ]] || fail "bump: origin subject is '$(origin_subject)'"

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
  local r="$WORK/view"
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
grep -q '^    image: nginx:alpine$' "$WORK/view/examples/configs/withnginxreverseproxy/docker-compose.yml" \
  || fail "BUMP-ALL: the nginx image in the compose example was changed"
[[ "$(cat "$WORK/view/deploy/image-tag")" == v2.6.0 ]] \
  || fail "BUMP-ALL: deploy/image-tag must hold exactly one line 'v2.6.0', got '$(cat "$WORK/view/deploy/image-tag")'"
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

# A pinned prerelease with an underscore is replaced whole in every pin form,
# leaving no part of its suffix behind.
fresh_repo_full v2.6.0-rc_1
run_bump 2.6.0 || fail "BUMP-ALL-RC-PIN (v2.6.0-rc_1): script exited non-zero"
all_pinned v2.6.0 || fail "BUMP-ALL-RC-PIN (v2.6.0-rc_1): templates expected v2.6.0, got $(pinned)"
all_extra_pinned v2.6.0 || fail "BUMP-ALL-RC-PIN (v2.6.0-rc_1): expected v2.6.0 everywhere, got '$(extra_pins)'"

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
  [[ -e "$WORK/repo/$f" || -e "$WORK/view/$f" ]] && fail "BUMP-ABSENT: $f was created"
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
tfvars_line() { sed -n '2p' "$WORK/view/$1"; }

# 15. BUMP-TFVARS: a stable bump moves the commented tag of every sample and
# keeps its alignment, its trailing comment and the other lines.
fresh_repo_tfvars v2.5.0
run_bump 2.6.0 || { cat "$WORK/log" >&2; fail "BUMP-TFVARS: script exited non-zero"; }
for f in "${TFVARS_FILES[@]}"; do
  [[ "$(tfvars_line "$f")" == '# image_tag   = "v2.6.0"  # a release tag; unset runs latest' ]] \
    || fail "BUMP-TFVARS: $f line is '$(tfvars_line "$f")'"
  [[ "$(sed -n '1p;3p' "$WORK/view/$f" | tr '\n' '|')" == 'region      = "us-east-1"|name_prefix = "bifrost"|' ]] \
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
  [[ -e "$WORK/repo/$f" || -e "$WORK/view/$f" ]] && fail "BUMP-TFVARS-ABSENT: $f was created"
done

# set_origin_pins <tag> [message]: a second clone moves every pin of the full
# set on origin to <tag>, as another release job would, while $WORK/repo stays
# on the revision it checked out.
set_origin_pins() {
  rm -rf "${WORK:?}/other"
  git clone -q "$WORK/origin.git" "$WORK/other" 2>/dev/null
  (
    cd "$WORK/other"
    git config user.name o; git config user.email o@example.com
    for f in render.yaml .do/deploy.template.yaml deploy/heroku/Dockerfile "${EXTRA_FILES[@]}"; do
      sed -E "s#(maximhq/bifrost:)v[0-9][0-9A-Za-z.+-]*#\1$1#g; s#^( *tag: )v[0-9][0-9A-Za-z.+-]*#\1$1#; s#^v[0-9][0-9A-Za-z.+-]*\$#$1#" "$f" > "$f.tmp" && mv "$f.tmp" "$f"
    done
    git commit -q -am "${2:-release $1}"; git push -q origin main
  )
}
origin_file() { git --git-dir="$WORK/origin.git" show "main:$1"; }
# origin_pins: the tag each of the three templates and each EXTRA_FILES entry
# carries on origin, one per line, sorted and de-duplicated.
origin_pins() {
  for f in render.yaml .do/deploy.template.yaml deploy/heroku/Dockerfile "${EXTRA_FILES[@]}"; do
    origin_file "$f" | sed -n -e 's/.*maximhq\/bifrost:\(v[^ "]*\).*/\1/p' -e 's/^ *tag: \(v[^ ]*\).*/\1/p' -e 's/^\(v[0-9][^ ]*\)$/\1/p'
  done | sort -u | tr '\n' ' ' | sed 's/ $//'
}

# 18. BUMP-RETRY-OLDER: the job of an older release runs again from the
# revision it checked out (v2.8.0) after a newer release (v2.10.0) reached
# origin. It decides from origin's tip: no commit, exit 0, and a notice saying
# origin already pins a newer release.
fresh_repo_full v2.8.0
set_origin_pins v2.10.0
BEFORE="$(origin_commits)"
[[ "$(tr -d '[:space:]' < "$WORK/repo/deploy/image-tag")" == v2.8.0 ]] || fail "BUMP-RETRY-OLDER: the fixture checkout must still hold v2.8.0"
run_bump 2.9.0 || { cat "$WORK/log" >&2; fail "BUMP-RETRY-OLDER: script exited non-zero"; }
[[ "$(origin_commits)" == "$BEFORE" ]] || fail "BUMP-RETRY-OLDER: a commit was pushed: '$(origin_subject)'"
[[ "$(origin_pins)" == v2.10.0 ]] || fail "BUMP-RETRY-OLDER: origin pins are '$(origin_pins)', expected v2.10.0 everywhere"
grep -qE '^::notice::main on origin holds a pin newer than v2\.9\.0; this run changes nothing$' "$WORK/log" \
  || fail "BUMP-RETRY-OLDER: no notice that origin holds a newer pin"
[[ -z "$(cd "$WORK/repo" && git log --format=%s origin/main..HEAD)" ]] || fail "BUMP-RETRY-OLDER: a local commit was left behind"

# 19. BUMP-NEWER-OLD-CHECKOUT: a newer release run from an older checkout
# bumps what origin's tip holds and keeps the commits it did not have.
fresh_repo_full v2.8.0
set_origin_pins v2.9.0
run_bump 2.10.0 || { cat "$WORK/log" >&2; fail "BUMP-NEWER-OLD-CHECKOUT: script exited non-zero"; }
[[ "$(origin_pins)" == v2.10.0 ]] || fail "BUMP-NEWER-OLD-CHECKOUT: origin pins are '$(origin_pins)', expected v2.10.0 everywhere"
[[ "$(origin_subject)" == "Pins deploy templates and examples to v2.10.0 --skip-ci" ]] || fail "BUMP-NEWER-OLD-CHECKOUT: origin subject is '$(origin_subject)'"
[[ "$(git --git-dir="$WORK/origin.git" log --format=%s main | sed -n 2p)" == "release v2.9.0" ]] || fail "BUMP-NEWER-OLD-CHECKOUT: the commit origin already had was lost"

# 20. BUMP-MIXED: every pin of a file is decided on its own. A compose file
# whose services differ gets each older service moved to the release, whatever
# its position, and a service on a newer release stays where it is.
COMPOSE=examples/configs/withnginxreverseproxy/docker-compose.yml
# mixed_compose <tag-1> <tag-2> <tag-3>: the full set on v2.5.0 with the three
# compose services on the given tags, pushed.
mixed_compose() {
  fresh_repo_full v2.5.0
  (
    cd "$WORK/repo"
    {
      printf 'services:\n  nginx:\n    image: nginx:alpine\n'
      n=0; for t in "$@"; do n=$((n + 1)); printf '  bifrost-%s:\n    image: maximhq/bifrost:%s\n' "$n" "$t"; done
    } > "$COMPOSE"
    git commit -q -am "mixed compose"; git push -q origin main
  )
}
compose_pins() { origin_file "$COMPOSE" | sed -n 's/^ *image: maximhq\/bifrost:\(v[^ ]*\).*/\1/p' | tr '\n' ' ' | sed 's/ $//'; }
while read -r before after; do
  # shellcheck disable=SC2086
  mixed_compose ${before//,/ }
  run_bump 2.6.0 || { cat "$WORK/log" >&2; fail "BUMP-MIXED ($before): script exited non-zero"; }
  [[ "$(compose_pins)" == "${after//,/ }" ]] || fail "BUMP-MIXED ($before): compose services are '$(compose_pins)', expected '${after//,/ }'"
  origin_file "$COMPOSE" | grep -q '^    image: nginx:alpine$' || fail "BUMP-MIXED ($before): the nginx image was changed"
  [[ "$(origin_file deploy/image-tag)" == v2.6.0 ]] || fail "BUMP-MIXED ($before): deploy/image-tag is '$(origin_file deploy/image-tag)'"
done <<'CASES'
v2.6.0,v2.5.0,v2.5.0 v2.6.0,v2.6.0,v2.6.0
v2.5.0,v2.5.0,v2.6.0 v2.6.0,v2.6.0,v2.6.0
v2.5.0,v2.7.0,v2.5.0 v2.6.0,v2.7.0,v2.6.0
v2.7.0,v2.5.0,v2.5.0 v2.7.0,v2.6.0,v2.6.0
v2.6.0-rc1,v2.10.0,v2.5.9 v2.6.0,v2.10.0,v2.6.0
v2.6.0-rc_1,v2.6.0,v2.5.0 v2.6.0,v2.6.0,v2.6.0
v2.6.0,v2.6.0-pre_release.2,v2.6.0 v2.6.0,v2.6.0,v2.6.0
CASES

# 21. BUMP-VERSION-SHAPE: a version that is not X.Y.Z is refused with an
# error before anything is written, so deploy/image-tag never holds a value
# the deploy scripts reject.
for bad in 2.6 2.6.0.1 vv2.6.0 V2.6.0 v2.6 v2.6.0- 'v 2.6.0' '2.6.0#x' '2.6.0&' '2.6.0 2.7.0' invalid-value 2.6.0- 2.6.0+ 2.6-rc1 -rc1 '2.6.0-rc 1' '2.6.0-$(id)' '2.6.0-rc;x'; do
  fresh_repo_full v2.5.0
  if run_bump "$bad"; then fail "BUMP-VERSION-SHAPE ($bad): script must exit non-zero"; fi
  grep -q '^::error::' "$WORK/log" || fail "BUMP-VERSION-SHAPE ($bad): no ::error:: line, got: $(cat "$WORK/log")"
  all_pinned v2.5.0 || fail "BUMP-VERSION-SHAPE ($bad): templates changed to $(pinned)"
  all_extra_pinned v2.5.0 || fail "BUMP-VERSION-SHAPE ($bad): pins changed to '$(extra_pins)'"
  [[ -z "$(cd "$WORK/repo" && git status --porcelain)" ]] || fail "BUMP-VERSION-SHAPE ($bad): the working tree was written to"
  [[ "$(origin_subject)" == "seed extra" ]] || fail "BUMP-VERSION-SHAPE ($bad): a commit was pushed"
done

# A well-formed prerelease is skipped and succeeds, whatever its identifiers.
# This is every form validate_version in detect-all-changes.sh accepts after
# X.Y.Z: letters, digits, dots, plus, underscore and hyphen.
for pre in 2.6.0-rc1 2.6.0-rc.1 2.6.0-beta.2 2.6.0-0.3.7 1.5.0-prerelease3-ajhfix-base 2.6.0-rc-1 2.6.0-a-b.c-d 2.6.0-rc_1 2.6.0-pre_release.2 2.6.0-rc..1 2.6.0+build7 2.6.0-rc1+build.7 v2.6.0-rc1 v2.6.0-rc_1 v2.6.0+build7; do
  fresh_repo_full v2.5.0
  run_bump "$pre" || { cat "$WORK/log" >&2; fail "BUMP-VERSION-SHAPE ($pre): a prerelease must exit 0"; }
  grep -q "^Prerelease $pre:" "$WORK/log" || fail "BUMP-VERSION-SHAPE ($pre): no prerelease skip message"
  [[ "$(origin_subject)" == "seed extra" ]] || fail "BUMP-VERSION-SHAPE ($pre): a commit was pushed"
done

# A stable version with a leading v, which the release pipeline accepts too,
# makes the manifest job publish "v" + version (vv2.6.0), not v2.6.0: nothing
# is pinned to a tag the release did not publish, the run warns and succeeds.
fresh_repo_full v2.5.0
run_bump v2.6.0 || { cat "$WORK/log" >&2; fail "BUMP-VERSION-SHAPE (v2.6.0): a v-prefixed stable version must exit 0"; }
grep -q '^::warning::.*vv2\.6\.0' "$WORK/log" || fail "BUMP-VERSION-SHAPE (v2.6.0): no ::warning:: naming the published vv2.6.0, got: $(cat "$WORK/log")"
all_pinned v2.5.0 || fail "BUMP-VERSION-SHAPE (v2.6.0): templates changed to $(pinned)"
all_extra_pinned v2.5.0 || fail "BUMP-VERSION-SHAPE (v2.6.0): pins changed to '$(extra_pins)'"
[[ "$(origin_subject)" == "seed extra" ]] || fail "BUMP-VERSION-SHAPE (v2.6.0): a commit was pushed: '$(origin_subject)'"

# caller_state: everything of the job's checkout the bump must leave alone:
# branch, commit, index, uncommitted and untracked files, stashes, identity
# and the list of worktrees.
caller_state() {
  (
    cd "$WORK/repo"
    git rev-parse --abbrev-ref HEAD; git rev-parse HEAD; git rev-parse main
    git status --porcelain --untracked-files=all; git diff; git diff --cached
    git stash list; git config user.name; git config user.email
    git worktree list | wc -l | tr -d ' '
    find . -path ./.git -prune -o -type f -print | sort | xargs cksum
  )
}
# make_caller_dirty: a tracked file edited, another edit staged, an untracked
# file, a sibling named like a temporary file of a listed file, and one local
# commit origin does not have.
make_caller_dirty() {
  (
    cd "$WORK/repo"
    echo "local commit" > local.txt; git add local.txt; git commit -q -m "local work"
    echo "# edited by hand" >> render.yaml
    echo "# staged by hand" >> deploy/heroku/Dockerfile; git add deploy/heroku/Dockerfile
    echo "untracked" > notes.txt
    echo "mine" > render.yaml.tmp
  )
}

# 22a. BUMP-CALLER: a checkout with uncommitted work and a commit origin does
# not have is the same after a bump as before it, and origin gets the bump on
# top of its own tip, without the local commit.
fresh_repo_full v2.5.0
make_caller_dirty
caller_state > "$WORK/caller.before"
run_bump 2.6.0 || { cat "$WORK/log" >&2; fail "BUMP-CALLER: script exited non-zero"; }
caller_state > "$WORK/caller.after"
cmp -s "$WORK/caller.before" "$WORK/caller.after" || fail "BUMP-CALLER: the checkout changed: $(diff "$WORK/caller.before" "$WORK/caller.after" | head -5 | tr '\n' '|')"
all_pinned v2.6.0 && all_extra_pinned v2.6.0 || fail "BUMP-CALLER: origin pins are '$(pinned) $(extra_pins)'"
[[ "$(git --git-dir="$WORK/origin.git" log --format=%s main | tr '\n' '|')" == "Pins deploy templates and examples to v2.6.0 --skip-ci|seed extra|seed|" ]] \
  || fail "BUMP-CALLER: origin history is '$(git --git-dir="$WORK/origin.git" log --format=%s main | tr '\n' '|')'"
grep -q 'edited by hand\|staged by hand' "$WORK/view/render.yaml" "$WORK/view/deploy/heroku/Dockerfile" && fail "BUMP-CALLER: uncommitted work of the checkout was pushed"
[[ "$(cat "$WORK/repo/render.yaml.tmp")" == mine ]] || fail "BUMP-CALLER: the sibling render.yaml.tmp was changed or removed"

# 22b. BUMP-CALLER-NOOP: the same on the path that finds nothing to change.
fresh_repo_full v2.6.0
make_caller_dirty
caller_state > "$WORK/caller.before"
run_bump 2.6.0 || { cat "$WORK/log" >&2; fail "BUMP-CALLER-NOOP: script exited non-zero"; }
grep -q "Nothing to commit" "$WORK/log" || fail "BUMP-CALLER-NOOP: expected 'Nothing to commit'"
caller_state > "$WORK/caller.after"
cmp -s "$WORK/caller.before" "$WORK/caller.after" || fail "BUMP-CALLER-NOOP: the checkout changed: $(diff "$WORK/caller.before" "$WORK/caller.after" | head -5 | tr '\n' '|')"
# And on a failure: a refused version and a rejected fetch leave no worktree.
run_bump 2.6 && fail "BUMP-CALLER-NOOP: a refused version must exit non-zero"
(cd "$WORK/repo" && git remote set-url origin "$WORK/missing.git" && { bash "$SCRIPT_DIR/bump-deploy-image-tags.sh" 2.8.0 main > "$WORK/log" 2>&1; rc=$?; git remote set-url origin "$WORK/origin.git"; [ "$rc" -ne 0 ]; }) || fail "BUMP-CALLER-NOOP: a failed fetch must exit non-zero"
[[ "$(cd "$WORK/repo" && git worktree list | wc -l | tr -d ' ')" == 1 ]] || fail "BUMP-CALLER-NOOP: a temporary worktree was left behind: $(cd "$WORK/repo" && git worktree list | tr '\n' '|')"

# 22c. BUMP-SIBLING: files next to a listed file that are named like a
# temporary file of it are never written, read or removed, whether they are
# plain files or links, tracked on the branch or not.
fresh_repo_full v2.5.0
mkdir -p "$WORK/outside"
echo "outside v2.5.0" > "$WORK/outside/victim"
(
  cd "$WORK/repo"
  echo "tracked sibling" > render.yaml.tmp
  ln -s "$WORK/outside/victim" deploy/image-tag.tmp
  git add render.yaml.tmp deploy/image-tag.tmp; git commit -q -m "siblings"; git push -q origin main
)
run_bump 2.6.0 || { cat "$WORK/log" >&2; fail "BUMP-SIBLING: script exited non-zero"; }
all_pinned v2.6.0 || fail "BUMP-SIBLING: templates expected v2.6.0, got $(pinned)"
[[ "$(cat "$WORK/view/render.yaml.tmp")" == "tracked sibling" ]] || fail "BUMP-SIBLING: render.yaml.tmp changed on origin"
[[ "$(cat "$WORK/repo/render.yaml.tmp")" == "tracked sibling" ]] || fail "BUMP-SIBLING: render.yaml.tmp changed in the checkout"
[[ "$(cat "$WORK/outside/victim")" == "outside v2.5.0" ]] || fail "BUMP-SIBLING: a write went through the linked sibling to '$(cat "$WORK/outside/victim")'"
[[ -L "$WORK/repo/deploy/image-tag.tmp" ]] || fail "BUMP-SIBLING: the linked sibling was removed from the checkout"
[[ "$(git --git-dir="$WORK/origin.git" diff --name-only main~1 main | grep -c 'tmp$')" == 0 ]] || fail "BUMP-SIBLING: the bump commit touches a sibling"

# 22d. BUMP-LINK: a listed file that is a symlink on the destination branch,
# or that sits under a directory that is one, is refused with an error. Nothing
# is written through the link and nothing is pushed.
for linked in deploy/image-tag deploy/fly; do
  fresh_repo_full v2.5.0
  rm -rf "${WORK:?}/outside"; mkdir -p "$WORK/outside/dir"
  echo "v2.5.0" > "$WORK/outside/victim"
  printf '[build]\n  image = "maximhq/bifrost:v2.5.0"\n' > "$WORK/outside/dir/fly.toml"
  (
    cd "$WORK/repo"
    git rm -q -r "$linked"
    if [ "$linked" = deploy/fly ]; then ln -s "$WORK/outside/dir" deploy/fly; else ln -s "$WORK/outside/victim" "$linked"; fi
    git add "$linked"; git commit -q -m "link $linked"; git push -q origin main
  )
  if run_bump 2.6.0; then fail "BUMP-LINK ($linked): the script must exit non-zero"; fi
  grep -q "^::error::.*$linked" "$WORK/log" || fail "BUMP-LINK ($linked): no ::error:: naming $linked, got: $(tail -2 "$WORK/log")"
  [[ "$(cat "$WORK/outside/victim")" == v2.5.0 ]] || fail "BUMP-LINK ($linked): the link target was rewritten to '$(cat "$WORK/outside/victim")'"
  grep -q 'v2\.5\.0' "$WORK/outside/dir/fly.toml" || fail "BUMP-LINK ($linked): the file under the linked directory was rewritten"
  [[ "$(origin_subject)" == "link $linked" ]] || fail "BUMP-LINK ($linked): a commit was pushed: '$(origin_subject)'"
  all_pinned v2.5.0 || fail "BUMP-LINK ($linked): other pins moved although the run was refused: $(pinned)"
done

# 22e. BUMP-MODE: a rewritten file keeps the mode the branch gives it.
fresh_repo_full v2.5.0
(cd "$WORK/repo" && chmod +x deploy/heroku/Dockerfile && git commit -q -am "executable" && git push -q origin main)
run_bump 2.6.0 || { cat "$WORK/log" >&2; fail "BUMP-MODE: script exited non-zero"; }
[[ "$(git --git-dir="$WORK/origin.git" ls-tree main deploy/heroku/Dockerfile | cut -d' ' -f1)" == 100755 ]] || fail "BUMP-MODE: the executable file lost its mode"
[[ "$(git --git-dir="$WORK/origin.git" ls-tree main render.yaml | cut -d' ' -f1)" == 100644 ]] || fail "BUMP-MODE: render.yaml changed mode"

# 22f. BUMP-FETCH-REF: the tip the bump builds on is the one it fetched for the
# destination, whatever else is fetched into the same repository meanwhile. A
# git wrapper fetches another branch right after each of the bump's fetches.
mkdir -p "$WORK/fetch-bin"
cat > "$WORK/fetch-bin/git" <<'GIT'
#!/usr/bin/env bash
is_fetch=0
for arg in "$@"; do [ "$arg" = fetch ] && is_fetch=1; done
"$REAL_GIT" "$@"; rc=$?
if [ "$is_fetch" = 1 ]; then : > "$FETCH_DIR/interleaved"; "$REAL_GIT" fetch -q origin side >/dev/null 2>&1; fi
exit "$rc"
GIT
chmod +x "$WORK/fetch-bin/git"
fresh_repo_full v2.5.0
rm -rf "${WORK:?}/other"
git clone -q "$WORK/origin.git" "$WORK/other" 2>/dev/null
(cd "$WORK/other" && git config user.name o && git config user.email o@example.com && git checkout -q -b side && echo side > side-only.txt && git add side-only.txt && git commit -q -m "side work" && git push -q origin side)
MAIN_TIP="$(git --git-dir="$WORK/origin.git" rev-parse main)"
rm -f "$WORK/fetch-bin/interleaved"
(cd "$WORK/repo" && FETCH_DIR="$WORK/fetch-bin" REAL_GIT="$(command -v git)" PATH="$WORK/fetch-bin:$PATH" GITHUB_REF_NAME=main \
  bash "$SCRIPT_DIR/bump-deploy-image-tags.sh" 2.6.0 main) > "$WORK/log" 2>&1 || { cat "$WORK/log" >&2; fail "BUMP-FETCH-REF: script exited non-zero"; }
refresh_view
[[ -e "$WORK/fetch-bin/interleaved" ]] || fail "BUMP-FETCH-REF: the other fetch never ran, so the case proves nothing"
[[ "$(git --git-dir="$WORK/origin.git" rev-parse main~1)" == "$MAIN_TIP" ]] \
  || fail "BUMP-FETCH-REF: the bump's parent is $(git --git-dir="$WORK/origin.git" log -1 --format='%h %s' main~1), not the destination tip"
git --git-dir="$WORK/origin.git" cat-file -e main:side-only.txt 2>/dev/null && fail "BUMP-FETCH-REF: the other branch's commit reached main"
all_pinned v2.6.0 || fail "BUMP-FETCH-REF: templates expected v2.6.0, got $(pinned)"
[[ -z "$(cd "$WORK/repo" && git for-each-ref refs/bump)" ]] || fail "BUMP-FETCH-REF: the run left its fetch ref behind: $(cd "$WORK/repo" && git for-each-ref --format='%(refname)' refs/bump)"

# 22g. BUMP-NESTED: called from a directory below the root, the checks still
# read the listed paths from the root: an executable listed file keeps its
# mode, and a listed file under a linked directory is refused.
# run_bump_in <caller-subdirectory> <version>
run_bump_in() {
  local rc=0
  (cd "$WORK/repo/$1" && bash "$SCRIPT_DIR/bump-deploy-image-tags.sh" "$2" main) > "$WORK/log" 2>&1 || rc=$?
  refresh_view
  return "$rc"
}
fresh_repo_full v2.5.0
(cd "$WORK/repo" && chmod +x deploy/image-tag && git commit -q -am "executable pin file" && git push -q origin main)
run_bump_in deploy 2.6.0 || { cat "$WORK/log" >&2; fail "BUMP-NESTED: script exited non-zero"; }
all_pinned v2.6.0 && all_extra_pinned v2.6.0 || fail "BUMP-NESTED: origin pins are '$(pinned) $(extra_pins)'"
[[ "$(git --git-dir="$WORK/origin.git" ls-tree main deploy/image-tag | cut -d' ' -f1)" == 100755 ]] \
  || fail "BUMP-NESTED: deploy/image-tag is $(git --git-dir="$WORK/origin.git" ls-tree main deploy/image-tag | cut -d' ' -f1) on origin, expected 100755"
fresh_repo_full v2.5.0
rm -rf "${WORK:?}/outside"; mkdir -p "$WORK/outside/dir"
printf '[build]\n  image = "maximhq/bifrost:v2.5.0"\n' > "$WORK/outside/dir/fly.toml"
(cd "$WORK/repo" && git rm -q -r deploy/fly && ln -s "$WORK/outside/dir" deploy/fly && git add deploy/fly && git commit -q -m "link deploy/fly" && git push -q origin main)
if run_bump_in deploy/heroku 2.6.0; then fail "BUMP-NESTED (linked directory): the script must exit non-zero"; fi
grep -q '^::error::deploy/fly, above deploy/fly/fly.toml, is not a directory on the destination branch' "$WORK/log" \
  || fail "BUMP-NESTED (linked directory): no ::error:: naming deploy/fly, got: $(tail -2 "$WORK/log")"
grep -q 'v2\.5\.0' "$WORK/outside/dir/fly.toml" || fail "BUMP-NESTED (linked directory): the file under the linked directory was rewritten"
[[ "$(origin_subject)" == "link deploy/fly" ]] || fail "BUMP-NESTED (linked directory): a commit was pushed: '$(origin_subject)'"

# 22h. BUMP-OTHER-WORKTREE: another worktree of the same repository whose
# directory is away for the moment (an unmounted disk) keeps its record: its
# administrative directory and index are there after a bump and after a run
# that changes nothing, and it works again once its directory is back.
fresh_repo_full v2.5.0
(cd "$WORK/repo" && git worktree add -q "$WORK/wt-other" -b other-work 2>/dev/null && echo kept > "$WORK/wt-other/kept.txt" && git -C "$WORK/wt-other" add kept.txt)
ADMIN="$WORK/repo/.git/worktrees/wt-other"
[[ -f "$ADMIN/index" ]] || fail "BUMP-OTHER-WORKTREE: the fixture worktree has no administrative directory"
mv "$WORK/wt-other" "$WORK/wt-other.away"
for step in bump no-op; do
  run_bump 2.6.0 || { cat "$WORK/log" >&2; fail "BUMP-OTHER-WORKTREE ($step): script exited non-zero"; }
  [[ -d "$ADMIN" && -f "$ADMIN/index" && -f "$ADMIN/HEAD" ]] || fail "BUMP-OTHER-WORKTREE ($step): the record of the other worktree was removed"
done
grep -q "Nothing to commit" "$WORK/log" || fail "BUMP-OTHER-WORKTREE: the second run was not the no-op path"
mv "$WORK/wt-other.away" "$WORK/wt-other"
[[ "$(git -C "$WORK/wt-other" status --porcelain 2>&1)" == "A  kept.txt" ]] || fail "BUMP-OTHER-WORKTREE: the other worktree no longer works: $(git -C "$WORK/wt-other" status --porcelain 2>&1 | head -2)"
[[ "$(cd "$WORK/repo" && git worktree list | wc -l | tr -d ' ')" == 2 ]] || fail "BUMP-OTHER-WORKTREE: expected the checkout and the other worktree, got: $(cd "$WORK/repo" && git worktree list | tr '\n' '|')"
(cd "$WORK/repo" && git worktree remove --force "$WORK/wt-other")

# 22i. BUMP-TERM-BACKOFF: a TERM sent to the script while it waits between
# push attempts is handled at once, not when the wait ends: within 2 seconds
# the script is gone and so are its temporary worktree, its directory and its
# fetch ref. Origin refuses the push and the wait is the real one (5 seconds).
fresh_repo_full v2.5.0
printf '#!/bin/sh\necho "main is closed" >&2\nexit 1\n' > "$WORK/origin.git/hooks/update"
chmod +x "$WORK/origin.git/hooks/update"
rm -rf "${WORK:?}/tmpdir"; mkdir -p "$WORK/tmpdir"
(cd "$WORK/repo" && TMPDIR="$WORK/tmpdir" exec bash "$SCRIPT_DIR/bump-deploy-image-tags.sh" 2.6.0 main) > "$WORK/log" 2>&1 &
TERM_PID=$!
for _ in $(seq 1 100); do grep -q 'Push attempt 1 failed' "$WORK/log" && break; sleep 0.1; done
grep -q 'Push attempt 1 failed' "$WORK/log" || fail "BUMP-TERM-BACKOFF: the run never reached the wait between push attempts: $(tail -2 "$WORK/log")"
[[ -n "$(ls -A "$WORK/tmpdir")" ]] || fail "BUMP-TERM-BACKOFF: no temporary directory during the run, so the case proves nothing"
kill -TERM "$TERM_PID"
for _ in $(seq 1 20); do kill -0 "$TERM_PID" 2>/dev/null || break; sleep 0.1; done
if kill -0 "$TERM_PID" 2>/dev/null; then
  fail "BUMP-TERM-BACKOFF: the script is still running 2 seconds after TERM"
  kill -KILL "$TERM_PID" 2>/dev/null || true
fi
TERM_RC=0; wait "$TERM_PID" 2>/dev/null || TERM_RC=$?
rm -f "$WORK/origin.git/hooks/update"
[[ "$TERM_RC" == 143 ]] || fail "BUMP-TERM-BACKOFF: expected exit 143, got $TERM_RC"
[[ -z "$(ls -A "$WORK/tmpdir")" ]] || fail "BUMP-TERM-BACKOFF: the temporary directory was left behind: $(ls -A "$WORK/tmpdir" | tr '\n' ' ')"
[[ "$(cd "$WORK/repo" && git worktree list | wc -l | tr -d ' ')" == 1 ]] || fail "BUMP-TERM-BACKOFF: the temporary worktree is still registered"
[[ ! -d "$WORK/repo/.git/worktrees" || -z "$(ls -A "$WORK/repo/.git/worktrees")" ]] || fail "BUMP-TERM-BACKOFF: the worktree record was left behind"
[[ -z "$(cd "$WORK/repo" && git for-each-ref refs/bump)" ]] || fail "BUMP-TERM-BACKOFF: the fetch ref was left behind"

# 22j. BUMP-DETACHED: the destination is the branch the caller names, not the
# ref of the checkout. A checkout with a detached HEAD, as a release run on a
# tag has, with GITHUB_REF_NAME naming that tag, bumps the branch passed to
# the script. Without a destination the script stops with its usage text.
fresh_repo_full v2.5.0
(cd "$WORK/repo" && git tag transports/v2.6.0 && git checkout -q --detach transports/v2.6.0)
(cd "$WORK/repo" && GITHUB_REF_NAME=transports/v2.6.0 bash "$SCRIPT_DIR/bump-deploy-image-tags.sh" 2.6.0 main) > "$WORK/log" 2>&1 \
  || { cat "$WORK/log" >&2; fail "BUMP-DETACHED: script exited non-zero"; }
refresh_view
all_pinned v2.6.0 && all_extra_pinned v2.6.0 || fail "BUMP-DETACHED: origin main pins are '$(pinned) $(extra_pins)'"
[[ "$(origin_subject)" == "Pins deploy templates and examples to v2.6.0 --skip-ci" ]] || fail "BUMP-DETACHED: origin main subject is '$(origin_subject)'"
[[ "$(cd "$WORK/repo" && git rev-parse --abbrev-ref HEAD)" == HEAD ]] || fail "BUMP-DETACHED: the checkout is no longer detached"
git --git-dir="$WORK/origin.git" rev-parse -q --verify "refs/heads/transports/v2.6.0" >/dev/null && fail "BUMP-DETACHED: a branch named after the tag was created on origin"
fresh_repo_full v2.5.0
if (cd "$WORK/repo" && GITHUB_REF_NAME=main bash "$SCRIPT_DIR/bump-deploy-image-tags.sh" 2.6.0) > "$WORK/log" 2>&1; then
  fail "BUMP-DETACHED: a run without a destination branch must exit non-zero"
fi
grep -q '^Usage: .* <version> <destination-branch>$' "$WORK/log" || fail "BUMP-DETACHED: no usage text for a missing destination: $(head -2 "$WORK/log")"
[[ "$(origin_subject)" == "seed extra" ]] || fail "BUMP-DETACHED: a run without a destination pushed a commit"

# The release job names the destination of its bump.
grep -qE 'bump-deploy-image-tags\.sh "\$\{\{ needs\.detect-changes\.outputs\.transport-version \}\}" main$' "$SCRIPT_DIR/../release-pipeline.yml" \
  || fail "release-pipeline.yml: the pin step must pass the destination branch main to bump-deploy-image-tags.sh"

# 22. BUMP-CONTENTION: another push lands between the fetch and the push, so
# the first push is rejected. The next attempt fetches the new tip and decides
# again from it. A git wrapper makes the other push right before the first
# `git push`; sleep is stubbed so the retry does not wait.
mkdir -p "$WORK/race-bin"
cat > "$WORK/race-bin/git" <<'GIT'
#!/usr/bin/env bash
is_push=0
for arg in "$@"; do [ "$arg" = push ] && is_push=1; done
if [ "$is_push" = 1 ] && [ ! -e "$RACE_DIR/done" ]; then
  : > "$RACE_DIR/done"
  bash "$RACE_DIR/other-push.sh" >/dev/null 2>&1
fi
exec "$REAL_GIT" "$@"
GIT
printf '#!/usr/bin/env bash\nexit 0\n' > "$WORK/race-bin/sleep"
chmod +x "$WORK/race-bin/git" "$WORK/race-bin/sleep"
# run_bump_raced <version> <other-push-script-body>
run_bump_raced() {
  rm -f "$WORK/race-bin/done"
  printf '%s\n' "$2" > "$WORK/race-bin/other-push.sh"
  (cd "$WORK/repo" && RACE_DIR="$WORK/race-bin" REAL_GIT="$(command -v git)" PATH="$WORK/race-bin:$PATH" GITHUB_REF_NAME=main \
    bash "$SCRIPT_DIR/bump-deploy-image-tags.sh" "$1" main) > "$WORK/log" 2>&1
}
# An unrelated commit wins the race: the bump is made again on top of it.
fresh_repo_full v2.5.0
git clone -q "$WORK/origin.git" "$WORK/other" 2>/dev/null
run_bump_raced 2.6.0 "cd '$WORK/other' && git config user.name o && git config user.email o@example.com && echo x > other.txt && git add other.txt && git commit -q -m concurrent && git push -q origin main" \
  || { cat "$WORK/log" >&2; fail "BUMP-CONTENTION (unrelated): script exited non-zero"; }
[[ -e "$WORK/race-bin/done" ]] || fail "BUMP-CONTENTION (unrelated): the other push never ran"
grep -q 'Push attempt 1 failed' "$WORK/log" || fail "BUMP-CONTENTION (unrelated): the first push was not rejected, so the case proves nothing"
[[ "$(origin_pins)" == v2.6.0 ]] || fail "BUMP-CONTENTION (unrelated): origin pins are '$(origin_pins)'"
git --git-dir="$WORK/origin.git" cat-file -e main:other.txt || fail "BUMP-CONTENTION (unrelated): the other commit was lost"
[[ "$(git --git-dir="$WORK/origin.git" log --format=%s main | sed -n 1,2p | tr '\n' '|')" == "Pins deploy templates and examples to v2.6.0 --skip-ci|concurrent|" ]] \
  || fail "BUMP-CONTENTION (unrelated): history is '$(git --git-dir="$WORK/origin.git" log --format=%s main | tr '\n' '|')'"
# A newer release wins the race: the earlier edit is dropped, nothing is
# pushed and the newer pins stay.
fresh_repo_full v2.5.0
git clone -q "$WORK/origin.git" "$WORK/other" 2>/dev/null
run_bump_raced 2.6.0 "cd '$WORK/other' && git config user.name o && git config user.email o@example.com && for f in render.yaml .do/deploy.template.yaml deploy/heroku/Dockerfile ${EXTRA_FILES[*]}; do sed -e 's/v2\\.5\\.0/v2.7.0/' \"\$f\" > \"\$f.tmp\" && mv \"\$f.tmp\" \"\$f\"; done && git commit -q -am 'release v2.7.0' && git push -q origin main" \
  || { cat "$WORK/log" >&2; fail "BUMP-CONTENTION (newer release): script exited non-zero"; }
grep -q 'Push attempt 1 failed' "$WORK/log" || fail "BUMP-CONTENTION (newer release): the first push was not rejected, so the case proves nothing"
[[ "$(origin_pins)" == v2.7.0 ]] || fail "BUMP-CONTENTION (newer release): origin pins are '$(origin_pins)', expected v2.7.0 everywhere"
[[ "$(origin_subject)" == "release v2.7.0" ]] || fail "BUMP-CONTENTION (newer release): origin subject is '$(origin_subject)'"
grep -qE '^::notice::main on origin holds a pin newer than v2\.6\.0; this run changes nothing$' "$WORK/log" \
  || fail "BUMP-CONTENTION (newer release): no notice that origin holds a newer pin"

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

# The step that runs the bump is named for everything it moves.
grep -B3 'bump-deploy-image-tags.sh' "$PIPELINE" | grep -q 'name: Pin deploy templates and examples to this release' \
  || fail "release-pipeline.yml: the step running bump-deploy-image-tags.sh must be named 'Pin deploy templates and examples to this release'"

if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: bump-deploy-image-tags.sh"
