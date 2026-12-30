#!/usr/bin/env bash
set -euo pipefail

# Runs the dependency advisory gate for the gateway before any test or release
# job starts. The tool and what it checks are described in
# .github/workflows/scripts/vulngate/main.go; accepted advisories live in
# transports/vulnallow.txt.
#
# The scan loads ./bifrost-http through a Go workspace, so it covers the
# core, framework and plugin sources of this commit. Their module versions for
# this release do not exist yet at this point of the pipeline, so the gateway
# module cannot be loaded on its own.
#
# That workspace holds only the modules the gateway links. Go selects one
# version of each dependency across a whole workspace, so the repository
# workspace, which also holds the CLI and the test helpers, could select a
# newer version than the release builds, and the scan would judge that one.
#
# Usage: ./run-vuln-gate.sh
#   GITHUB_TOKEN  read access to public repositories, for the advisory lookup.
#   VULNGATE_SCANNER  optional path of an installed govulncheck to use instead
#                     of installing the pinned version.
#   VULNGATE_PLATFORMS  comma-separated os/arch pairs to scan instead of the
#                       shipped ones.
#
# Every platform a release ships is scanned, because Go selects files, and so
# dependencies and reachable functions, by operating system and architecture.
# The platform of this machine is scanned with cgo on, as it is built. The
# others are scanned with cgo off, which needs no C compiler for them and
# skips the files that need cgo; vulngate/main.go says what that leaves
# unscanned.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"
cd "${REPO_ROOT}"

# shellcheck source=/dev/null
source "${SCRIPT_DIR}/setup-go-workspace.sh"

BIN_DIR="$(mktemp -d)"
trap 'rm -rf "${BIN_DIR}"' EXIT

echo "Testing and building the gate"
(
  cd "${SCRIPT_DIR}/vulngate"
  GOWORK=off go test ./...
  GOWORK=off go build -o "${BIN_DIR}/vulngate" .
)

# The platforms build-executables.sh builds; the images are linux/amd64 and
# linux/arm64.
PLATFORMS="${VULNGATE_PLATFORMS:-linux/amd64,linux/arm64,darwin/amd64,darwin/arm64,windows/amd64}"

ARGS=(-workspace -allow vulnallow.txt -tags sqlite_static -platform "${PLATFORMS}")
if [[ -n "${VULNGATE_SCANNER:-}" ]]; then
  ARGS+=(-scanner "${VULNGATE_SCANNER}")
fi

echo "Checking the gateway's dependencies"
# main.go embeds the built dashboard with go:embed all:ui. The directory is not
# in git, and loading the package only needs it to exist and hold a file.
mkdir -p "${REPO_ROOT}/transports/bifrost-http/ui"
[ -f "${REPO_ROOT}/transports/bifrost-http/ui/.gitkeep" ] || echo "placeholder" > "${REPO_ROOT}/transports/bifrost-http/ui/.gitkeep"

cd "${REPO_ROOT}/transports"

# The repository workspace names the modules; the scan's own workspace keeps
# the ones ./bifrost-http links on any platform. vulngate refuses a workspace
# with any other module.
SCAN_WORKSPACE="${BIN_DIR}/workspace"
mkdir -p "${SCAN_WORKSPACE}"
LINKED_MODULES="${BIN_DIR}/linked-modules.txt"
IFS=',' read -r -a PLATFORM_LIST <<< "${PLATFORMS}"
for platform in "${PLATFORM_LIST[@]}"; do
  GOOS="${platform%/*}" GOARCH="${platform#*/}" CGO_ENABLED=0 go list -deps -tags sqlite_static \
    -f '{{with .Module}}{{if .Main}}{{.Dir}}{{end}}{{end}}' ./bifrost-http >> "${LINKED_MODULES}"
done
(
  cd "${SCAN_WORKSPACE}"
  go work init
  sort -u "${LINKED_MODULES}" | while IFS= read -r module_dir; do
    go work use "${module_dir}"
  done
)
export GOWORK="${SCAN_WORKSPACE}/go.work"
echo "Scanning in a workspace of $(sort -u "${LINKED_MODULES}" | wc -l | tr -d ' ') linked modules"

CGO_ENABLED=1 "${BIN_DIR}/vulngate" "${ARGS[@]}" ./bifrost-http
