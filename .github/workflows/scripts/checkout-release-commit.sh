#!/usr/bin/env bash
# Puts the checkout on the commit a release is built from, so every image of
# the release (each flavor, each architecture, a rerun of one job) comes from
# the same source whatever the branch has received since.
#
# Usage: checkout-release-commit.sh <commit> <branch>
#
# An empty <commit> (the release commit could not be resolved) fails the job:
# building whatever the branch holds now would include commits nobody approved.
# Prints the commit now checked out.
set -euo pipefail

COMMIT="${1:-}"
BRANCH="${2:?branch is required}"
if [[ -z "$COMMIT" ]]; then
  echo "::error title=Release commit unknown::the release commit was not resolved; refusing to build the tip of ${BRANCH}" >&2
  exit 1
elif [[ ! "$COMMIT" =~ ^[0-9a-f]{40}$ ]]; then
  echo "::error::release commit '${COMMIT}' is not a full commit SHA" >&2
  exit 1
else
  git fetch origin "$BRANCH" >&2
  git cat-file -e "${COMMIT}^{commit}" 2>/dev/null || git fetch origin "$COMMIT" >&2
  git checkout --detach "$COMMIT" >&2
fi
git rev-parse HEAD
