#!/usr/bin/env bash
set -euo pipefail

# Publishes a tag that already exists in the local clone to GitHub through the
# REST API instead of `git push`.
#
# Pushing a ref with a token that lacks the Workflows permission makes GitHub
# scan the pushed history for workflow file changes. On this repository that
# scan can time out, and GitHub then rejects the push even though the tagged
# commit is already on a branch:
#   Unable to determine if workflow can be created or updated due to timeout;
#   `workflows` scope may be required.
# See https://github.com/actions/checkout/issues/2287.
#
# The tagged commit must already be on GitHub. Annotated tags keep their
# message and tagger. If the tag is already on GitHub at the same commit this is
# a no-op; at any other commit it fails and leaves the tag alone.
#
# Usage: ./publish-tag.sh <tag>
# Needs GH_TOKEN with Contents: write.

if [[ $# -ne 1 || -z "$1" ]]; then
  echo "Usage: $0 <tag>" >&2
  exit 1
fi

TAG="$1"
REF="refs/tags/$TAG"
API="repos/{owner}/{repo}"
if [[ -n "${GITHUB_REPOSITORY:-}" ]]; then
  API="repos/$GITHUB_REPOSITORY"
fi

if ! COMMIT="$(git rev-parse -q --verify "$REF^{commit}")"; then
  echo "❌ Tag $TAG does not exist locally" >&2
  exit 1
fi

# matching-refs matches by prefix and answers [] when nothing matches, so a
# missing tag is not confused with a failed request.
MATCHES="$(gh api "$API/git/matching-refs/tags/$TAG")"
EXISTING="$(jq -r --arg ref "$REF" '.[] | select(.ref == $ref) | "\(.object.type) \(.object.sha)"' <<< "$MATCHES")"
if [[ -n "$EXISTING" ]]; then
  read -r REMOTE_TYPE REMOTE_SHA <<< "$EXISTING"
  if [[ "$REMOTE_TYPE" == "tag" ]]; then
    REMOTE_SHA="$(gh api "$API/git/tags/$REMOTE_SHA" --jq '.object.sha')"
  fi
  if [[ "$REMOTE_SHA" != "$COMMIT" ]]; then
    echo "❌ Tag $TAG already exists on GitHub at $REMOTE_SHA, not $COMMIT" >&2
    exit 1
  fi
  echo "ℹ️ Tag $TAG is already on GitHub at $COMMIT"
  exit 0
fi

TARGET="$COMMIT"
if [[ "$(git cat-file -t "$REF")" == "tag" ]]; then
  TARGET="$(jq -n \
    --arg tag "$TAG" \
    --arg message "$(git for-each-ref --format='%(contents)' "$REF")" \
    --arg object "$COMMIT" \
    --arg name "$(git for-each-ref --format='%(taggername)' "$REF")" \
    --arg email "$(git for-each-ref --format='%(taggeremail:trim)' "$REF")" \
    --arg date "$(git for-each-ref --format='%(taggerdate:iso-strict)' "$REF")" \
    '{tag: $tag, message: $message, object: $object, type: "commit", tagger: {name: $name, email: $email, date: $date}}' |
    gh api --method POST "$API/git/tags" --input - --jq '.sha')"
fi

gh api --method POST "$API/git/refs" -f ref="$REF" -f sha="$TARGET" --silent
echo "✅ Published tag $TAG at $COMMIT"
