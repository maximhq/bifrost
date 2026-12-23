#!/usr/bin/env bash
# Says where a gateway version stands among the releases on origin, for the steps
# that move something shared to "the latest release" (the GitHub release's latest
# mark, the R2 latest/ copy). Prints one word and exits 0:
#   prerelease  the version has a prerelease suffix (1.4.0-rc1); it is never the latest
#   newest      no stable transports/v* tag on origin is newer than the version
#   older       a newer stable transports/v* tag exists on origin
# Exits non-zero, printing nothing, when the tags cannot be read or origin holds no
# stable transports/v* tag at all: the release that calls this pushed its own tag
# first, so an empty answer is a failed lookup, never "nothing newer".
# Build metadata (+build.1) is neither a prerelease nor a precedence: versions and
# tags are classified and compared without it, so 1.3.1+build.1 is stable and has
# the same precedence as 1.3.1.
#
# Usage: release-newest-stable.sh <version>
set -euo pipefail

VERSION="${1:-}"
VERSION="${VERSION#v}"
[[ -n "$VERSION" ]] || { echo "::error::usage: $0 <version>" >&2; exit 2; }

CORE="${VERSION%%+*}"
if [[ "$CORE" == *-* ]]; then
  echo prerelease
  exit 0
fi

if ! tags="$(git ls-remote --tags --refs origin 'refs/tags/transports/v*')"; then
  echo "::error::could not read the transports tags on origin" >&2
  exit 1
fi
newest="$(sed -n 's#.*refs/tags/transports/v##p' <<<"$tags" \
  | grep -E '^[0-9]+\.[0-9]+\.[0-9]+(\+[0-9A-Za-z.-]+)?$' \
  | sed 's/+.*//' \
  | sort -V | tail -1 || true)"
if [[ -z "$newest" ]]; then
  echo "::error::origin holds no stable transports tag; the release's own tag is missing" >&2
  exit 1
fi

if [[ "$newest" != "$CORE" && "$(printf '%s\n%s\n' "$newest" "$CORE" | sort -V | tail -1)" == "$newest" ]]; then
  echo older
else
  echo newest
fi
