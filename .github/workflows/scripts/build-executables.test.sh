#!/usr/bin/env bash
set -euo pipefail

# Regression tests for the x86-64-v1 ISA pin in build-executables.sh and the
# transports Dockerfiles (#11816): an inherited -mbmi2/-mavx2 in the caller's
# CGO_CFLAGS/CGO_CXXFLAGS survives an appended -march=x86-64, so every pin
# must also append the -mno-* disables that clear post-v1 extensions.
#
# Usage: ./build-executables.test.sh

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"

PIN="-march=x86-64 -mtune=generic -mno-sse3 -mno-ssse3 -mno-sse4.1 -mno-sse4.2 -mno-popcnt -mno-avx -mno-avx2 -mno-bmi -mno-bmi2 -mno-fma -mno-f16c -mno-lzcnt -mno-movbe -mno-sha -mno-gfni -mno-aes -mno-pclmul -mno-adx -mno-rdrnd"

fail=0
check_pin() {
  local file="$1" want="$2" got
  got="$(grep -c -- "$PIN" "$file" || true)"
  if [ "$got" -ne "$want" ]; then
    echo "FAIL: $file has $got full v1 pin(s), want $want" >&2
    fail=1
  fi
  # No bare -march pin without the -mno-* disables may remain.
  if grep -- "-march=x86-64" "$file" | grep -qv -- "-mno-bmi2"; then
    echo "FAIL: $file still has a -march=x86-64 pin without -mno-* disables" >&2
    fail=1
  fi
}

check_pin "${SCRIPT_DIR}/build-executables.sh" 2
check_pin "${REPO_ROOT}/transports/Dockerfile" 2
check_pin "${REPO_ROOT}/transports/Dockerfile.local" 2
check_pin "${REPO_ROOT}/transports/Dockerfile.redhat" 2

# Probe: with inherited post-v1 flags, the pin must clear the ISA macros a
# post-v1 CPU would otherwise get code for. Skipped when no C compiler.
CC_BIN="${CC:-cc}"
if command -v "$CC_BIN" >/dev/null 2>&1; then
  probe_err="$(mktemp)"
  # shellcheck disable=SC2086
  if macros="$("$CC_BIN" -mbmi2 -mavx2 -msha -mgfni -maes -mpclmul -madx -mrdrnd $PIN -dM -E - </dev/null 2>"$probe_err")"; then
    for macro in __BMI2__ __AVX2__ __AVX__ __SSE3__ __SSSE3__ __SSE4_1__ __SSE4_2__ __POPCNT__ __BMI__ __FMA__ __F16C__ __LZCNT__ __MOVBE__ __SHA__ __GFNI__ __AES__ __PCLMUL__ __ADX__ __RDRND__; do
      if printf '%s\n' "$macros" | grep -q "^#define ${macro} "; then
        echo "FAIL: pin leaves ${macro} defined under inherited post-v1 flags" >&2
        fail=1
      fi
    done
  else
    echo "FAIL: ISA macro probe compiler failed: $CC_BIN" >&2
    cat "$probe_err" >&2
    fail=1
  fi
  rm -f "$probe_err"
else
  echo "SKIP: no C compiler for ISA macro probe"
fi

if [ "$fail" -ne 0 ]; then
  exit 1
fi
echo "PASS: x86-64-v1 pin clears inherited post-v1 ISA flags in all build files"
