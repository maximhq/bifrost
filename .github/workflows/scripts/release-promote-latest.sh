#!/usr/bin/env bash
# Copies a gateway release's binaries on R2 (bifrost/v<version>/) to the shared
# bifrost/latest/, only when the release is the newest stable one, so a retry of
# an older release never moves latest/ back. "Newest stable" is decided by
# release-newest-stable.sh from the transports/v* tags on origin: a prerelease is
# never promoted, a release with a newer stable tag than its own is skipped, and a
# lookup that fails or finds no stable tag fails the promotion. A rerun of the
# newest release copies the same files again.
#
# Usage: release-promote-latest.sh <version>
# Needs R2_ENDPOINT and R2_BUCKET (nothing is copied without them) and the aws CLI.
set -euo pipefail

VERSION="${1:-}"
VERSION="${VERSION#v}"
[[ -n "$VERSION" ]] || { echo "::error::usage: $0 <version>" >&2; exit 2; }

# Build metadata (+build.1) does not make a prerelease; the full version still
# names the R2 source path.
if [[ "${VERSION%%+*}" == *-* ]]; then
  echo "ℹ️ v$VERSION is a prerelease; latest/ is left as it is"
  exit 0
fi
if [ -z "${R2_ENDPOINT:-}" ] || [ -z "${R2_BUCKET:-}" ]; then
  echo "ℹ️ R2 is not configured; latest/ is left as it is"
  exit 0
fi

if ! standing="$("$(dirname "$0")/release-newest-stable.sh" "$VERSION")"; then
  echo "::error::could not tell whether v$VERSION is the newest stable release; latest/ is left as it is" >&2
  exit 1
fi
if [[ "$standing" != newest ]]; then
  echo "ℹ️ v$VERSION is not the newest stable release ($standing); latest/ is left as it is"
  exit 0
fi

echo "📤 Copying versioned binaries to latest/ on R2..."
R2_ENDPOINT="$(echo "$R2_ENDPOINT" | tr -d '[:space:]')"
aws s3 sync "s3://$R2_BUCKET/bifrost/v$VERSION/" "s3://$R2_BUCKET/bifrost/latest/" \
  --endpoint-url "$R2_ENDPOINT" \
  --profile "${R2_AWS_PROFILE:-R2}" \
  --no-progress \
  --delete
echo "✅ Latest binaries updated on R2"
