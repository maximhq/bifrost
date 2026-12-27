#!/usr/bin/env bash
# Signs a release's multi-arch image index with cosign on Docker Hub and GHCR,
# and verifies each signature. MODE=repair does the same for an index pushed
# by an earlier release, and first restores a missing GHCR copy by digest.
#
# Before anything is signed or copied, the digest is bound to the release: the
# flavor's version tag on Docker Hub resolves to INDEX_DIGEST, the index holds
# linux/amd64 and linux/arm64, and each image's provenance names COMMIT. A
# digest that fails the binding, or a GHCR tag that points at another digest,
# is refused with exit 4. An existing valid signature is not made again.
#
# Each registry is reported on its own (signature-dockerhub, signature-ghcr);
# signature=signed means every configured registry holds a verified signature.
# A GHCR copy is written (repair only) after a definite "not found" for its
# tag; a lookup that fails any other way leaves GHCR alone. A signature that
# cannot be made or verified is reported (a ::error annotation and
# signature=missing) and the script exits 0, unless REQUIRE_SIGNATURES is
# "true" or MODE is repair. The release itself is never changed here. Every
# registry call has its own deadline; cosign applies its own.
#
# Environment: FLAVOR (alpine|ubi9), VERSION (without the leading v),
# INDEX_DIGEST, COMMIT (default GITHUB_SHA), MODE (sign|repair), IMAGE
# (docker.io/maximhq/bifrost), GHCR_IMAGE (default ghcr.io/<lower-case
# GITHUB_REPOSITORY>; empty: Docker Hub only), COSIGN_KEY, COSIGN_PASSWORD and
# COSIGN_PUB (key signing for tests; unset: keyless, verified against this
# repository's release workflows on refs/heads/main), PLAIN_HTTP_REGISTRY=1
# (tests), REQUIRE_SIGNATURES, SKIP_SIGNING (a reason), GITHUB_OUTPUT (receives
# signature=signed|missing|skipped, signature-dockerhub and signature-ghcr
# =signed|missing, and ghcr=ok|mirrored|degraded|skipped).
set -euo pipefail

FLAVOR="${FLAVOR:?FLAVOR is required}"
VERSION="${VERSION:?VERSION is required}"
DIGEST="${INDEX_DIGEST:?INDEX_DIGEST is required}"
COMMIT="${COMMIT:-${GITHUB_SHA:-}}"
MODE="${MODE:-sign}"
IMAGE="${IMAGE:-docker.io/maximhq/bifrost}"
if [[ -z "${GHCR_IMAGE+set}" && -n "${GITHUB_REPOSITORY:-}" ]]; then
  GHCR_IMAGE="ghcr.io/$(echo "$GITHUB_REPOSITORY" | tr '[:upper:]' '[:lower:]')"
fi
GHCR_IMAGE="${GHCR_IMAGE:-}"
OUTPUT="${GITHUB_OUTPUT:-/dev/null}"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT

case "$FLAVOR" in
  alpine) SUFFIX="" ;;
  ubi9) SUFFIX="-ubi9" ;;
  *) echo "::error::FLAVOR must be alpine or ubi9, got ${FLAVOR}" >&2; exit 1 ;;
esac
[[ "$MODE" == "sign" || "$MODE" == "repair" ]] || { echo "::error::MODE must be sign or repair" >&2; exit 1; }
[[ "$DIGEST" =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "::error::INDEX_DIGEST '${DIGEST}' is not a sha256 digest" >&2; exit 4; }
TAG="v${VERSION}${SUFFIX}"

REGISTRY_FLAGS=()
[[ "${PLAIN_HTTP_REGISTRY:-}" == "1" ]] && REGISTRY_FLAGS=(--allow-http-registry)
if [[ -n "${COSIGN_KEY:-}" ]]; then
  SIGN_FLAGS=(--key "$COSIGN_KEY" --tlog-upload=false)
  VERIFY_FLAGS=(--key "${COSIGN_PUB:?COSIGN_PUB is required with COSIGN_KEY}" --insecure-ignore-tlog=true)
else
  SIGN_FLAGS=()
  repo="${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required for keyless signing}"
  VERIFY_FLAGS=(--certificate-oidc-issuer https://token.actions.githubusercontent.com
    --certificate-identity-regexp "^https://github\\.com/${repo}/\\.github/workflows/(release-pipeline|docker-image-repair)\\.yml@refs/heads/main$")
fi

if [[ -n "${SKIP_SIGNING:-}" ]]; then
  echo "signing skipped: ${SKIP_SIGNING}"
  echo "signature=skipped" >> "$OUTPUT"
  [[ "${REQUIRE_SIGNATURES:-}" != "true" ]] || { echo "::error title=Signing skipped in strict mode::SKIP_SIGNING is set while REQUIRE_SIGNATURES is true: nothing is signed, so this fails. Unset one of the two." >&2; exit 1; }
  exit 0
fi

refuse() { echo "::error title=Image digest refused::$1" >&2; exit 4; }

# tag_digest prints the digest a tag resolves to, "absent" after a definite
# registry "not found", and "unknown" for any other failure (authentication,
# network, server, unreadable answer).
tag_digest() {
  if timeout 300 docker buildx imagetools inspect "$1" --format '{{json .Manifest}}' > "$WORK/tag.json" 2> "$WORK/tag.err"; then
    python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))["digest"])' "$WORK/tag.json" 2>/dev/null || echo unknown
  elif grep -qiE 'not found|manifest unknown|name unknown' "$WORK/tag.err"; then
    echo absent
  else
    echo unknown
  fi
}

[[ "$(tag_digest "${IMAGE}:${TAG}")" == "$DIGEST" ]] || refuse "${IMAGE}:${TAG} does not resolve to ${DIGEST}"
timeout 300 docker buildx imagetools inspect "${IMAGE}@${DIGEST}" --format '{{json .Provenance}}' > "$WORK/provenance.json" 2>/dev/null \
  || refuse "cannot read the provenance of ${IMAGE}@${DIGEST}"
python3 - "$WORK/provenance.json" "$COMMIT" <<'PY' || refuse "${IMAGE}@${DIGEST} is not the linux/amd64 + linux/arm64 index built from ${COMMIT}"
import json, sys
provenance = json.load(open(sys.argv[1])) or {}
if sorted(provenance) != ["linux/amd64", "linux/arm64"]:
    sys.exit(f"platforms are {sorted(provenance)}")
for platform, p in provenance.items():
    slsa = p.get("SLSA") or {}
    # SLSA v1 keeps BuildKit's metadata under runDetails, v0.2 under metadata.
    v1 = ((slsa.get("runDetails") or {}).get("metadata") or {}).get("buildkit_metadata")
    v02 = (slsa.get("metadata") or {}).get("https://mobyproject.org/buildkit@v1#metadata")
    revision = ((v1 or v02 or {}).get("vcs") or {}).get("revision")
    if revision != sys.argv[2]:
        sys.exit(f"{platform} was built from {revision} (provenance layout: {'v1' if v1 else 'v0.2' if v02 else 'unknown'})")
PY

ghcr=skipped
# The one command that restores a missing GHCR copy without moving any other
# tag. It is given only once the tag is known to be absent; after a lookup that
# failed, the advice is to read the tag first, since it may hold another digest.
COPY_HINT="docker buildx imagetools create --tag ${GHCR_IMAGE}:${TAG} ${IMAGE}@${DIGEST}"
GHCR_ADVICE="Copy the released index by digest: ${COPY_HINT}"
if [[ -n "$GHCR_IMAGE" ]]; then
  ghcr_digest="$(tag_digest "${GHCR_IMAGE}:${TAG}")"
  if [[ "$ghcr_digest" == "$DIGEST" ]]; then
    ghcr=ok
  elif [[ "$ghcr_digest" == "unknown" ]]; then
    echo "::warning title=GHCR copy not checked::cannot read ${GHCR_IMAGE}:${TAG} ($(tail -1 "$WORK/tag.err")); GHCR is left as it is" >&2
    ghcr=degraded
    GHCR_ADVICE="Read the tag first (docker buildx imagetools inspect ${GHCR_IMAGE}:${TAG}); copy by digest only if it does not exist (${COPY_HINT})"
  elif [[ "$ghcr_digest" != "absent" ]]; then
    refuse "${GHCR_IMAGE}:${TAG} points at ${ghcr_digest}, not ${DIGEST}; GHCR is left as it is"
  elif [[ "$MODE" == "repair" ]] && timeout 300 docker buildx imagetools create --tag "${GHCR_IMAGE}:${TAG}" "${IMAGE}@${DIGEST}"; then
    ghcr=mirrored
  else
    echo "::warning title=GHCR copy missing::${GHCR_IMAGE}:${TAG} does not exist, and signing alone does not copy it. Copy the released index by digest: ${COPY_HINT}; then re-run the signing job." >&2
    ghcr=degraded
  fi
fi
echo "ghcr=${ghcr}" >> "$OUTPUT"

# sign_registry <name> <repository> signs and verifies the index in one registry.
sign_registry() {
  local ref="$2@${DIGEST}"
  if cosign verify "${VERIFY_FLAGS[@]}" "${REGISTRY_FLAGS[@]}" "$ref" > /dev/null 2>&1; then
    echo "${ref} is already signed"
  elif cosign sign --yes "${SIGN_FLAGS[@]}" "${REGISTRY_FLAGS[@]}" "$ref" > /dev/null 2> "$WORK/cosign.err" \
    && cosign verify "${VERIFY_FLAGS[@]}" "${REGISTRY_FLAGS[@]}" "$ref" > /dev/null 2>> "$WORK/cosign.err"; then
    echo "signed and verified ${ref}"
  else
    echo "::error title=Image signature missing::${ref}: $(tail -3 "$WORK/cosign.err" | tr '\n' ' '). The release is not affected; re-run the signing job to sign the same digest." >&2
    return 1
  fi
}
signature=signed
sign_registry dockerhub "$IMAGE" && hub=signed || hub=missing
echo "signature-dockerhub=${hub}" >> "$OUTPUT"
[[ "$hub" == "signed" ]] || signature=missing
if [[ -n "$GHCR_IMAGE" ]]; then
  if [[ "$ghcr" == "degraded" ]]; then
    echo "::error title=Image signature missing::${GHCR_IMAGE}@${DIGEST} has no copy this job could sign. ${GHCR_ADVICE}; then re-run the signing job." >&2
    ghcr_sig=missing
  else
    sign_registry ghcr "$GHCR_IMAGE" && ghcr_sig=signed || ghcr_sig=missing
  fi
  echo "signature-ghcr=${ghcr_sig}" >> "$OUTPUT"
  [[ "$ghcr_sig" == "signed" ]] || signature=missing
fi
echo "signature=${signature}" >> "$OUTPUT"
[[ "$signature" == "signed" || ( "${REQUIRE_SIGNATURES:-}" != "true" && "$MODE" != "repair" ) ]] || exit 1
