#!/usr/bin/env bash
set -euo pipefail

# Cross-compiles the CLI for every platform in cli-platforms.txt (the list
# build-cli-executables.sh releases) with the module graph read-only, so a go.sum
# entry that only one platform needs (a Windows-only dependency, for example) fails
# here instead of during a release.
# Needs Go and access to the module proxy. Builds go to /dev/null.
#
# Usage: ./cli-cross-build.test.sh

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"
PLATFORMS_FILE="${SCRIPT_DIR}/cli-platforms.txt"

# Read the release platforms from the data file build-cli-executables.sh also reads,
# one <os>/<arch> per line (# comments and blank lines ignored). Each line is data:
# it is checked against <os>/<arch> and never evaluated.
if [ ! -f "$PLATFORMS_FILE" ]; then
  echo "FAIL: CLI-XBUILD-00 ${PLATFORMS_FILE} not found" >&2
  exit 1
fi
# The read loop works on Bash 3.2 (macOS) and reads a last line without a newline.
skip_line='^[[:space:]]*(#|$)'
platform_entry='^[a-z0-9]+/[a-z0-9]+$'
platforms=()
while IFS= read -r line || [ -n "$line" ]; do
  [[ "$line" =~ $skip_line ]] && continue
  platforms+=("$line")
done < "$PLATFORMS_FILE"
if [ "${#platforms[@]}" -eq 0 ]; then
  echo "FAIL: CLI-XBUILD-00 no platforms found in ${PLATFORMS_FILE}" >&2
  exit 1
fi
for platform in "${platforms[@]}"; do
  if [[ ! "$platform" =~ $platform_entry ]]; then
    echo "FAIL: CLI-XBUILD-00 platform '${platform}' in ${PLATFORMS_FILE} is not <os>/<arch>" >&2
    exit 1
  fi
done
echo "platforms: ${platforms[*]}"

passed=0
failed=0
cd "${REPO_ROOT}/cli"
for platform in "${platforms[@]}"; do
  goos="${platform%/*}"
  goarch="${platform#*/}"
  if out="$(env GOWORK=off GOFLAGS=-mod=readonly CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" \
      go build -trimpath -o /dev/null . 2>&1)"; then
    echo "  ok - CLI-XBUILD ${platform}"
    passed=$((passed + 1))
  else
    echo "FAIL: CLI-XBUILD ${platform}:" >&2
    echo "$out" >&2
    failed=$((failed + 1))
  fi
done

echo
echo "${passed} passed, ${failed} failed"
[ "$failed" -eq 0 ]
