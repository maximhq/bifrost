#!/usr/bin/env bash
# Moves latest (alpine) or latest-ubi9 (ubi9) to a signed release index on
# Docker Hub and GHCR. Used only when REQUIRE_SIGNATURES holds latest back
# until the index is signed; a prerelease never moves latest, and neither does
# a release older than the one the tag already serves.
#
# Environment: FLAVOR (alpine|ubi9), VERSION, INDEX_DIGEST, IMAGE
# (docker.io/maximhq/bifrost), GHCR_IMAGE (default ghcr.io/<lower-case
# GITHUB_REPOSITORY>; empty: Docker Hub only). A GHCR failure is reported and
# does not fail the script.
set -euo pipefail

FLAVOR="${FLAVOR:?FLAVOR is required}"
VERSION="${VERSION:?VERSION is required}"
DIGEST="${INDEX_DIGEST:?INDEX_DIGEST is required}"
IMAGE="${IMAGE:-docker.io/maximhq/bifrost}"
if [[ -z "${GHCR_IMAGE+set}" && -n "${GITHUB_REPOSITORY:-}" ]]; then
  GHCR_IMAGE="ghcr.io/$(echo "$GITHUB_REPOSITORY" | tr '[:upper:]' '[:lower:]')"
fi
GHCR_IMAGE="${GHCR_IMAGE:-}"
case "$FLAVOR" in
  alpine) LATEST=latest ;;
  ubi9) LATEST=latest-ubi9 ;;
  *) echo "::error::FLAVOR must be alpine or ubi9, got ${FLAVOR}" >&2; exit 1 ;;
esac
[[ "$DIGEST" =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "::error::INDEX_DIGEST '${DIGEST}' is not a sha256 digest" >&2; exit 1; }

if [[ "$VERSION" == *-* ]]; then
  echo "${VERSION} is a prerelease; ${LATEST} stays where it is"
  exit 0
fi
# A promotion that runs late (a signature repaired after newer releases went
# out) never moves the tag back: the index names its release version, and a
# tag that already serves a newer one stays where it is.
# The tag is moved only when that version could be read: a tag that does not
# exist yet, or an index that names no version, is moved; a read that fails any
# other way, or an answer that is not a manifest, holds the tag.
held() {
  echo "::error title=${LATEST} held::cannot tell which release ${IMAGE}:${LATEST} serves ($1), so it is not moved to ${VERSION}. Re-run this job once the registry answers." >&2
  exit 1
}
current=""
if timeout 120 docker buildx imagetools inspect --raw "${IMAGE}:${LATEST}" > "${TMPDIR:-/tmp}/latest.$$.json" 2> "${TMPDIR:-/tmp}/latest.$$.err"; then
  current="$(python3 -c 'import json, sys; m = json.load(open(sys.argv[1])); assert isinstance(m, dict) and m.get("schemaVersion"); print((m.get("annotations") or {}).get("org.opencontainers.image.version", ""))' "${TMPDIR:-/tmp}/latest.$$.json" 2> /dev/null)" \
    || held "the registry's answer is not a manifest"
elif ! grep -qiE 'not found|manifest unknown|name unknown' "${TMPDIR:-/tmp}/latest.$$.err"; then
  held "$(tail -1 "${TMPDIR:-/tmp}/latest.$$.err")"
fi
rm -f "${TMPDIR:-/tmp}/latest.$$.json" "${TMPDIR:-/tmp}/latest.$$.err"
if [[ -n "$current" && "$current" != "$VERSION" && "$(printf '%s\n%s\n' "$VERSION" "$current" | sort -V | tail -1)" == "$current" ]]; then
  echo "::notice title=${LATEST} not moved::${IMAGE}:${LATEST} serves ${current}, which is newer than ${VERSION}; it stays where it is"
  exit 0
fi
docker buildx imagetools create --tag "${IMAGE}:${LATEST}" "${IMAGE}@${DIGEST}"
echo "moved ${IMAGE}:${LATEST} to ${DIGEST}"
if [[ -n "$GHCR_IMAGE" ]]; then
  if docker buildx imagetools create --tag "${GHCR_IMAGE}:${LATEST}" "${IMAGE}@${DIGEST}"; then
    echo "moved ${GHCR_IMAGE}:${LATEST} to ${DIGEST}"
  else
    echo "::warning title=GHCR latest not moved::${GHCR_IMAGE}:${LATEST} still points at the previous release" >&2
  fi
fi
