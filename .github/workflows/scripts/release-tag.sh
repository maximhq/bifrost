#!/usr/bin/env bash
# Publishes a module's release tag on the commit the release job is at (HEAD), so
# a rerun of the job finishes a release it started.
#
# Usage: release-tag.sh <tag> <subject> <body>
#
# With no tag of that name on origin, an annotated tag is made on HEAD and pushed.
# When origin already holds the tag and it points at HEAD, nothing changes. When it
# points at any other commit the script fails and changes nothing.
set -euo pipefail

TAG="${1:-}"
SUBJECT="${2:-}"
BODY="${3:-}"

fail() {
  echo "::error::$*" >&2
  exit 1
}

[[ -n "$TAG" && -n "$SUBJECT" ]] || fail "usage: $0 <tag> <subject> <body>"
head="$(git rev-parse HEAD)"

remote_line="$(git ls-remote origin "refs/tags/${TAG}" "refs/tags/${TAG}^{}")" \
  || fail "cannot read tag ${TAG} on origin"
if [[ -n "$remote_line" ]]; then
  # An annotated tag lists its own object and the commit it peels to (^{}).
  peeled="$(awk -v ref="refs/tags/${TAG}^{}" '$2 == ref { print $1 }' <<<"$remote_line")"
  [[ -n "$peeled" ]] || peeled="$(awk '{ print $1; exit }' <<<"$remote_line")"
  if [[ "$peeled" != "$head" ]]; then
    fail "tag ${TAG} already exists on origin at ${peeled}, not at this release's commit ${head}"
  fi
  echo "Tag ${TAG} already exists on ${head}; nothing to do" >&2
  exit 0
fi

if git rev-parse -q --verify "refs/tags/${TAG}" >/dev/null; then
  local_commit="$(git rev-parse "refs/tags/${TAG}^{commit}")"
  [[ "$local_commit" == "$head" ]] \
    || fail "a local tag ${TAG} points at ${local_commit}, not at this release's commit ${head}"
else
  git tag -a "$TAG" -m "$SUBJECT" -m "$BODY"
fi
git push --quiet origin "refs/tags/${TAG}"
echo "Pushed tag ${TAG} on ${head}" >&2
