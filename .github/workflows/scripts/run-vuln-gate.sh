#!/usr/bin/env bash
set -euo pipefail

# Runs the release vulnerability gate for one leg of the release pipeline's
# vuln-gate job: one scan of transports/bifrost-http per build configuration
# the release ships from that leg's runner, in module mode (GOWORK=off), with
# the C compilers the release builds with. The job installs those compilers
# before this script, with the installers the build jobs on the same runner
# use; check-vuln-gate.sh checks that.
#
# Usage: run-vuln-gate.sh <x86|arm64>
#
# The scan table below is the list of configurations. check-vuln-gate.sh reads
# its "scan <leg> <goos>/<goarch> <tags>" lines ("-" for no tags) and checks
# that every tag set the image Dockerfiles build with is scanned.
#
# VULN_GATE_CGO=0 scans with cgo off, for a local run on a machine without
# the release compilers. A release never sets it.

LEG="${1:?usage: run-vuln-gate.sh <x86|arm64>}"
# The scanner and the fork check read the public database, which the tool
# passes to the scanner with -db, and the scans load packages with no flags or
# experiments an earlier step set: no earlier step can change either.
unset GOVULNDB GOFLAGS GOEXPERIMENT
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"
ALLOW="${REPO_ROOT}/transports/vulnallow.txt"
CGO="${VULN_GATE_CGO:-1}"
BIN="$(mktemp -d)"
trap 'rm -rf "${BIN:?}"' EXIT

# The scanner and the tool are built once, for this machine: target settings
# a job may export are dropped so they cannot cross-compile either.
host() {
  env -u GOOS -u GOARCH -u CC -u CXX -u CGO_ENABLED -u GOFLAGS GOWORK=off "$@"
}
SCANNER_VERSION="$(sed -n 's/^const govulncheckVersion = "\(v[0-9.]*\)"$/\1/p' "${SCRIPT_DIR}/vulngate/scan.go")"
[[ -n "$SCANNER_VERSION" ]] || { echo "::error::cannot read the pinned govulncheck version" >&2; exit 1; }
host GOBIN="$BIN" go install "golang.org/x/vuln/cmd/govulncheck@${SCANNER_VERSION}"
(cd "${SCRIPT_DIR}/vulngate" && host go build -o "${BIN}/vulngate" .)

STATUS=0
# The module graph is the same for every scan of a leg, so the first scan
# checks the forked dependencies and the others skip it.
FORKS=true
# scan <leg> <goos>/<goarch> <tags>: one gate run, with the compiler
# build-executables.sh uses for that platform (linux builds are native on each
# leg's runner).
scan() {
  local leg="$1" platform="$2" tags="$3" cc=""
  [[ "$leg" == "$LEG" ]] || { echo "::error::scan row for leg $leg in leg $LEG" >&2; exit 1; }
  case "$platform" in
    linux/*) cc="gcc" ;;
    darwin/amd64) cc="o64-clang" ;;
    darwin/arm64) cc="oa64-clang" ;;
    windows/amd64) cc="x86_64-w64-mingw32-gcc" ;;
    *) echo "::error::no compiler for ${platform}" >&2; exit 1 ;;
  esac
  local args=(-allow "$ALLOW" -scanner "${BIN}/govulncheck" -forks="$FORKS" -goarch "${platform#*/}")
  [[ "$tags" == "-" ]] || args+=(-tags "$tags")
  echo "::group::vulngate ${platform} tags=${tags}"
  if ! (cd "${REPO_ROOT}/transports" && \
    GOOS="${platform%/*}" CGO_ENABLED="$CGO" CC="$cc" "${BIN}/vulngate" "${args[@]}" ./bifrost-http); then
    echo "::error::vulnerability gate failed for ${platform} tags=${tags}"
    STATUS=1
  fi
  FORKS=false
  echo "::endgroup::"
}

case "$LEG" in
  x86)
    scan x86 linux/amd64 netgo,osusergo,sqlite_static
    scan x86 linux/amd64 sqlite_static
    scan x86 darwin/amd64 -
    scan x86 darwin/arm64 -
    scan x86 windows/amd64 -
    ;;
  arm64)
    scan arm64 linux/arm64 netgo,osusergo,sqlite_static
    scan arm64 linux/arm64 sqlite_static
    ;;
  *) echo "usage: run-vuln-gate.sh <x86|arm64>" >&2; exit 2 ;;
esac
exit "$STATUS"
