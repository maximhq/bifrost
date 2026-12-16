#!/usr/bin/env bash
# Puts the checkout on the commit a release is built from, so every image of
# the release (each flavor, each architecture, a rerun of one job) comes from
# the same source whatever the branch has received since.
#
# Usage: checkout-release-commit.sh <commit> <branch> [<scanned commit>]
#
# <commit> must be a full commit SHA: an empty or malformed one is an error,
# never a build from the branch tip. With <scanned commit>, everything the
# image build reads from the release commit (all of transports/, its
# Dockerfiles included, and the repository .dockerignore) must equal the
# scanned commit's, or the build stops: the vulnerability gate scanned that
# commit, and the image is built from this one. Only the release metadata the
# pipeline commits or reads itself (transports/changelog.md, which the
# changelog push clears, and transports/version) and the UI directory the
# Dockerfiles replace with their UI build stage are not compared. Prints the
# commit now checked out.
set -euo pipefail

COMMIT="${1:-}"
BRANCH="${2:?branch is required}"
SCANNED="${3-}"
for sha in "$COMMIT" ${3+"$SCANNED"}; do
  if [[ ! "$sha" =~ ^[0-9a-f]{40}$ ]]; then
    echo "::error::commit '${sha}' is not a full commit SHA; start a new run of the release" >&2
    exit 1
  fi
done
git fetch origin "$BRANCH" >&2
for sha in "$COMMIT" ${3+"$SCANNED"}; do
  git cat-file -e "${sha}^{commit}" 2>/dev/null || git fetch origin "$sha" >&2
done
git checkout --detach "$COMMIT" >&2
if [[ -n "$SCANNED" ]] && ! git diff --quiet "$SCANNED" HEAD -- transports/ .dockerignore \
  ':(exclude)transports/changelog.md' ':(exclude)transports/version' ':(exclude)transports/bifrost-http/ui'; then
  echo "::error::the image build input under transports/ differs between the scanned commit ${SCANNED} and the release commit ${COMMIT}; start a new run of the release (re-running failed jobs reuses the same two commits)" >&2
  exit 1
fi
git rev-parse HEAD
