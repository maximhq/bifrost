#!/usr/bin/env bash
# Prints the commit the vulnerability gate scans and the gateway publishers
# build, and writes it as sha=<commit> to $GITHUB_OUTPUT when that is set.
#
# Usage: resolve-scan-commit.sh <prep result> <prep commit> <gateway release> <repository URL> <branch>
#
# When bifrost-http-prep succeeded, the commit is the one it left (<prep
# commit>). When prep was skipped and no new gateway version is released
# (<gateway release> is the literal "false"), a docker-only release, it is
# the tip of <branch> in <repository URL>. Any other prep result or gateway
# release value, a missing input, or a commit that is not a full SHA is an
# error, and nothing is written.
set -euo pipefail

if [[ $# -ne 5 ]]; then
  echo "usage: $0 <prep result> <prep commit> <gateway release> <repository URL> <branch>" >&2
  exit 2
fi
PREP_RESULT="$1"
PREP_SHA="$2"
GATEWAY_RELEASE="$3"
REPO_URL="$4"
BRANCH="$5"

# error prints an error annotation and stops.
error() {
  echo "::error::cannot resolve the commit to scan: $*" >&2
  exit 1
}

case "$PREP_RESULT" in
  success)
    sha="$PREP_SHA"
    ;;
  skipped)
    [[ "$GATEWAY_RELEASE" != "true" ]] || error "bifrost-http-prep was skipped although a gateway release is due"
    [[ "$GATEWAY_RELEASE" == "false" ]] || error "the gateway release flag is '${GATEWAY_RELEASE}', not true or false"
    [[ -n "$REPO_URL" && -n "$BRANCH" ]] || error "no repository or branch to read the tip of"
    sha="$(git ls-remote "$REPO_URL" "refs/heads/$BRANCH" | cut -f1)" || error "cannot read the tip of $BRANCH"
    ;;
  *)
    error "bifrost-http-prep result is '${PREP_RESULT}'"
    ;;
esac
[[ "$sha" =~ ^[0-9a-f]{40}$ ]] || error "'${sha}' is not a full commit SHA (prep ${PREP_RESULT})"

echo "$sha"
if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
  echo "sha=$sha" >> "$GITHUB_OUTPUT"
fi
