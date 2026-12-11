#!/usr/bin/env bash
# Installs cosign v2.6.6 for linux/amd64, checked against its pinned SHA-256,
# into $RUNNER_TEMP/cosign-bin and puts that directory on the job's PATH.
set -euo pipefail

COSIGN_URL="https://github.com/sigstore/cosign/releases/download/v2.6.6/cosign-linux-amd64"
COSIGN_SHA256="5fa3aa8eb78b8bdb29f129ee080a7581b411fa2240e270174f8b0ce18ef78905"
dir="${RUNNER_TEMP:?RUNNER_TEMP is required}/cosign-bin"
mkdir -p "$dir"
curl -fsSL -o "$dir/cosign" "$COSIGN_URL"
echo "${COSIGN_SHA256}  $dir/cosign" | sha256sum -c -
chmod 0755 "$dir/cosign"
echo "$dir" >> "${GITHUB_PATH:?GITHUB_PATH is required}"
