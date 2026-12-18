#!/usr/bin/env bash
# Assembles the multi-arch index of a release from the two per-arch builds and
# copies it to GitHub Container Registry.
#
# Usage: create-docker-manifest.sh <version> <amd64-digest> <arm64-digest>
#
# The digests are the build jobs' `digest` outputs: what the per-arch tags
# point at, each an index holding the image and its attestation manifest (SBOM
# and provenance). `docker buildx imagetools create` merges the two, so every
# platform keeps its attestations in the release index. An empty digest is
# resolved from its per-arch tag (v<version><suffix>-<arch>), with a warning.
#
# The create call writes the version tag only. The index digest reported and
# copied to GHCR is the one that call produced; the script fails when the
# version tag does not point at it afterwards, so nothing downstream signs or
# mirrors another writer's index, and latest is not moved. latest is moved
# only after that check, to the checked digest.
#
# Tags: v<version><suffix>, and latest<suffix> for a stable version unless
# HOLD_LATEST is "true". The suffix is MANIFEST_SUFFIX ("" for alpine, "-ubi9"
# from create-docker-manifest-ubi9.sh). The GHCR tags are copies of the Docker
# Hub index by digest; a GHCR failure is reported (ghcr=degraded and a
# ::warning) and does not fail the script, a Docker Hub failure does.
#
# Environment: IMAGE (docker.io/maximhq/bifrost), GHCR_IMAGE (default
# ghcr.io/<lower-case GITHUB_REPOSITORY>; no GHCR copy when neither is set),
# HOLD_LATEST, GITHUB_OUTPUT (receives index-digest= and ghcr=ok|degraded|skipped).
set -euo pipefail

SUFFIX="${MANIFEST_SUFFIX:-}"
if [[ $# -ne 3 ]]; then
  echo "Usage: $0 <version> <amd64-digest> <arm64-digest>" >&2
  exit 1
fi
VERSION="$1"
AMD64_DIGEST="$2"
ARM64_DIGEST="$3"
if [[ ! "$VERSION" =~ ^[0-9A-Za-z][0-9A-Za-z.+-]*$ ]]; then
  echo "::error::'${VERSION}' is not a release version; no tag is written" >&2
  exit 1
fi
IMAGE="${IMAGE:-docker.io/maximhq/bifrost}"
if [[ -z "${GHCR_IMAGE:-}" && -n "${GITHUB_REPOSITORY:-}" ]]; then
  GHCR_IMAGE="ghcr.io/$(echo "$GITHUB_REPOSITORY" | tr '[:upper:]' '[:lower:]')"
fi
GHCR_IMAGE="${GHCR_IMAGE:-}"
OUTPUT="${GITHUB_OUTPUT:-/dev/null}"

# tag_digest prints the digest a reference points at.
tag_digest() {
  docker buildx imagetools inspect "$1" --format '{{json .Manifest}}' \
    | python3 -c 'import json, sys; print(json.load(sys.stdin)["digest"])'
}
for arch in amd64 arm64; do
  var="${arch^^}_DIGEST"
  if [[ -z "${!var}" ]]; then
    echo "::warning title=Build digest missing::the ${arch} build job gave no digest; using ${IMAGE}:v${VERSION}${SUFFIX}-${arch}" >&2
    printf -v "$var" '%s' "$(tag_digest "${IMAGE}:v${VERSION}${SUFFIX}-${arch}")"
  fi
done
for digest in "$AMD64_DIGEST" "$ARM64_DIGEST"; do
  if [[ ! "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]; then
    echo "::error::'${digest}' is not a sha256 digest" >&2
    exit 1
  fi
done

# architecture_of prints the architectures of the runnable images a digest
# names (attestation manifests, platform unknown, are left out).
architecture_of() {
  docker buildx imagetools inspect --raw "${IMAGE}@$1" | python3 -c '
import json, sys
m = json.load(sys.stdin)
archs = [x["platform"]["architecture"] for x in m.get("manifests", []) if x.get("platform", {}).get("architecture") not in (None, "unknown")]
print(" ".join(archs) if "manifests" in m else "single-manifest")'
}
for pair in "amd64 $AMD64_DIGEST" "arm64 $ARM64_DIGEST"; do
  want="${pair%% *}"
  digest="${pair#* }"
  got="$(architecture_of "$digest")"
  if [[ "$got" == "single-manifest" ]]; then
    got="$(docker buildx imagetools inspect "${IMAGE}@${digest}" --format '{{json .Image}}' \
      | python3 -c 'import json, sys; print(json.load(sys.stdin).get("architecture", ""))')"
  fi
  if [[ "$got" != "$want" ]]; then
    echo "::error::${IMAGE}@${digest} is built for '${got}', expected ${want}" >&2
    exit 1
  fi
done

moves_latest=false
[[ "$VERSION" != *-* && "${HOLD_LATEST:-}" != "true" ]] && moves_latest=true

META="$(mktemp)"
# The index names its release version, so a later promotion can tell which
# release a tag such as latest serves.
docker buildx imagetools create --metadata-file "$META" --tag "${IMAGE}:v${VERSION}${SUFFIX}" \
  --annotation "index:org.opencontainers.image.version=${VERSION}" "${IMAGE}@${AMD64_DIGEST}" "${IMAGE}@${ARM64_DIGEST}"
INDEX_DIGEST="$(python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))["containerimage.descriptor"]["digest"])' "$META")"
PUBLISHED="$(tag_digest "${IMAGE}:v${VERSION}${SUFFIX}")"
if [[ ! "$INDEX_DIGEST" =~ ^sha256:[0-9a-f]{64}$ || "$PUBLISHED" != "$INDEX_DIGEST" ]]; then
  echo "::error title=Release index changed::${IMAGE}:v${VERSION}${SUFFIX} points at ${PUBLISHED}, this run created '${INDEX_DIGEST}'; another writer moved the tag. Nothing is mirrored or signed." >&2
  exit 1
fi
echo "index ${IMAGE}:v${VERSION}${SUFFIX} is ${INDEX_DIGEST}"
if [[ "$moves_latest" == "true" ]]; then
  docker buildx imagetools create --tag "${IMAGE}:latest${SUFFIX}" "${IMAGE}@${INDEX_DIGEST}"
fi
echo "index-digest=${INDEX_DIGEST}" >> "$OUTPUT"

# GHCR gets the same index, copied by digest. New GHCR packages are private
# until a maintainer makes the package public once in its settings.
if [[ -z "$GHCR_IMAGE" ]]; then
  echo "ghcr=skipped" >> "$OUTPUT"
  exit 0
fi
ghcr_tags=(--tag "${GHCR_IMAGE}:v${VERSION}${SUFFIX}")
[[ "$moves_latest" == "true" ]] && ghcr_tags+=(--tag "${GHCR_IMAGE}:latest${SUFFIX}")
if docker buildx imagetools create "${ghcr_tags[@]}" "${IMAGE}@${INDEX_DIGEST}"; then
  echo "ghcr=ok" >> "$OUTPUT"
else
  echo "::warning title=GHCR copy failed::${GHCR_IMAGE}:v${VERSION}${SUFFIX} was not published; Docker Hub is unaffected. Rerun the manifest job to copy it." >&2
  echo "ghcr=degraded" >> "$OUTPUT"
fi
