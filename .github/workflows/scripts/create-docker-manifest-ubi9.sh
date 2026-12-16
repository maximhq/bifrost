#!/usr/bin/env bash
# Assembles the UBI9 multi-arch index of a release (v<version>-ubi9 and, for a
# stable version, latest-ubi9) from the two per-arch UBI9 builds. Same contract
# and environment as create-docker-manifest.sh, which does the work.
#
# Usage: create-docker-manifest-ubi9.sh <version> <amd64-digest> <arm64-digest>
set -euo pipefail

IMAGE="${IMAGE:-docker.io/maximhq/bifrost}" MANIFEST_SUFFIX=-ubi9 \
  exec "$(dirname "${BASH_SOURCE[0]}")/create-docker-manifest.sh" "$@"
