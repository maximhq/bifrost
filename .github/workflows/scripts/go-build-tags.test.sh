#!/usr/bin/env bash
# go-build-tags.test.sh: the Go build tags a bifrost-http build passes, for each BUILD_TAGS form.
#
# go build reads a -tags value as a comma list or a space list, not both, so the Makefile reads the
# commas of BUILD_TAGS as spaces before it adds them to the shared gateway tags.
set -euo pipefail

root="$(cd "$(dirname "$0")/../../.." && pwd -P)"
shared="$(tr -s ' \n' ' ' < "$root/transports/go-build-tags" | sed 's/^ //; s/ $//')"
fail=0
check() {
  local tags="$1" want="$2" got
  got="$(make -s -C "$root" print-go-build-tags BUILD_TAGS="$tags")"
  if [ "$got" != "$want" ]; then
    echo "FAIL: BUILD_TAGS='$tags' gives '$got', want '$want'" >&2
    fail=1
  fi
}

check "" "$shared"
check "harness" "$shared harness"
check "harness,netgo" "$shared harness netgo"
check "harness netgo" "$shared harness netgo"
check "harness, netgo" "$shared harness netgo"

if [ "$fail" -ne 0 ]; then
  exit 1
fi
echo "OK: BUILD_TAGS adds its tags beside the shared ones in every list form"
