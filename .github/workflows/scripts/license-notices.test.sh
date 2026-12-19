#!/usr/bin/env bash
# license-notices.test.sh: every image ships the project license and the third-party notices.
#
# Checks, without building, that each Dockerfile copies LICENSE, THIRD_PARTY_NOTICES.md and
# third_party/notices/ under /licenses, that .dockerignore lets the notice index into the build
# context, and that every notice file the index names exists. test-docker-image.sh checks the
# same paths in a built image.
set -euo pipefail

root="$(cd "$(dirname "$0")/../../.." && pwd -P)"
fail=0
err() { echo "FAIL: $*" >&2; fail=1; }

for dockerfile in transports/Dockerfile transports/Dockerfile.local transports/Dockerfile.redhat; do
  file="$root/$dockerfile"
  grep -Eq '^\s*COPY\s+.*\bLICENSE\b.*\s/licenses/' "$file" || err "$dockerfile does not copy LICENSE under /licenses"
  grep -Eq '^\s*COPY\s+.*\bTHIRD_PARTY_NOTICES\.md\b.*\s/licenses/' "$file" || err "$dockerfile does not copy THIRD_PARTY_NOTICES.md under /licenses"
  grep -Eq '^\s*COPY\s+third_party/notices/\s+/licenses/third_party/notices/' "$file" || err "$dockerfile does not copy third_party/notices/ under /licenses"
done

grep -qx '!THIRD_PARTY_NOTICES.md' "$root/.dockerignore" || err ".dockerignore keeps THIRD_PARTY_NOTICES.md out of the build context"

named=$(grep -oE 'third_party/notices/[A-Za-z0-9._-]+|go-quickjs-[A-Z_]+\.txt' "$root/THIRD_PARTY_NOTICES.md" | sed 's#^third_party/notices/##' | sort -u)
[ -n "$named" ] || err "THIRD_PARTY_NOTICES.md names no notice file"
for notice in $named; do
  [ -f "$root/third_party/notices/$notice" ] || err "THIRD_PARTY_NOTICES.md names third_party/notices/$notice, which does not exist"
done

if [ "$fail" -ne 0 ]; then
  exit 1
fi
echo "OK: every image ships the license and the third-party notices"
