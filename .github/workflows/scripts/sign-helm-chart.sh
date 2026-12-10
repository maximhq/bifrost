#!/usr/bin/env bash
# Signs a released Helm chart with cosign: a Sigstore bundle of the release
# archive, attached to the release as <name>-<version>.tgz.sigstore.json, and a
# signature of the chart's OCI manifest digest. The archive bytes always come
# from the release asset and must have the SHA-256 the release job published
# (CHART_SHA256); an asset that changed since is refused, whatever signatures
# exist, and the OCI manifest is signed only when its chart
# layer is that archive. A signature that already exists and verifies is not
# made again, so a rerun only adds what is missing; a bundle that was read and
# does not verify is replaced, and one that cannot be read is left alone. Every GitHub and registry call has its own deadline.
#
# A missing signature is reported (a ::error annotation and signature=missing)
# and never fails the step, unless REQUIRE_SIGNATURES is "true".
#
# Environment: CHART_VERSION (required), CHART_SHA256 (the published archive's
# SHA-256, required to sign), CHART_NAME (bifrost), OCI_REPO
# (oci://ghcr.io/maximhq/helm-charts), SIGNING_CUTOFF (first version that must
# be signed), COSIGN_KEY and COSIGN_PASSWORD (key signing for tests; unset means
# keyless), PLAIN_HTTP_REGISTRY=1 (tests), REQUIRE_SIGNATURES, SKIP_SIGNING
# (non-empty: skip with that reason), GITHUB_OUTPUT (receives
# signature=signed|missing|skipped|not-required).
set -euo pipefail

VERSION="${CHART_VERSION:?CHART_VERSION is required}"
NAME="${CHART_NAME:-bifrost}"
OCI_REPO="${OCI_REPO:-oci://ghcr.io/maximhq/helm-charts}"
OUTPUT="${GITHUB_OUTPUT:-/dev/null}"
TAG="helm-chart-v${VERSION}"
ASSET="${NAME}-${VERSION}.tgz"
BUNDLE="${ASSET}.sigstore.json"
REF="${OCI_REPO#oci://}/${NAME}"
ISSUER="https://token.actions.githubusercontent.com"
IDENTITY="https://github.com/maximhq/bifrost/.github/workflows/helm-release.yml@refs/heads/main"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT

REGISTRY_FLAGS=()
[[ "${PLAIN_HTTP_REGISTRY:-}" == "1" ]] && REGISTRY_FLAGS=(--allow-http-registry)
KEY_FLAGS=()
[[ -n "${COSIGN_KEY:-}" ]] && KEY_FLAGS=(--key "$COSIGN_KEY" --tlog-upload=false)

# missing reports a signature that could not be made and ends the script.
missing() {
  echo "::error title=Helm chart signature missing::${NAME} ${VERSION}: $1. The chart release is not affected; rerun the signing job to add the signature." >&2
  echo "signature=missing" >> "$OUTPUT"
  [[ "${REQUIRE_SIGNATURES:-}" == "true" ]] && exit 1
  exit 0
}

if [[ -n "${SKIP_SIGNING:-}" ]]; then
  echo "signing skipped: ${SKIP_SIGNING}"
  echo "signature=skipped" >> "$OUTPUT"
  [[ "${REQUIRE_SIGNATURES:-}" != "true" ]] || { echo "::error title=Signing skipped in strict mode::SKIP_SIGNING is set while REQUIRE_SIGNATURES is true: nothing is signed, so this fails. Unset one of the two." >&2; exit 1; }
  exit 0
fi

if [[ -n "${SIGNING_CUTOFF:-}" && "$VERSION" != "$SIGNING_CUTOFF" \
  && "$(printf '%s\n%s\n' "$VERSION" "$SIGNING_CUTOFF" | sort -V | head -1)" == "$VERSION" ]]; then
  echo "::notice::${NAME} ${VERSION} predates the signing cutoff ${SIGNING_CUTOFF}; not signed"
  echo "signature=not-required" >> "$OUTPUT"
  exit 0
fi

timeout 300 gh release view "$TAG" --json assets > "$WORK/release.json" 2> "$WORK/gh.err" \
  || missing "cannot read release ${TAG}: $(tr '\n' ' ' < "$WORK/gh.err")"
timeout 300 gh release download "$TAG" --pattern "$ASSET" --dir "$WORK" 2> "$WORK/gh.err" \
  || missing "cannot download ${ASSET}: $(tr '\n' ' ' < "$WORK/gh.err")"
ASSET_SHA256="$(sha256sum "$WORK/$ASSET" | cut -d' ' -f1)"
[[ "${CHART_SHA256:-}" =~ ^[0-9a-f]{64}$ ]] || missing "the release job gave no archive digest (CHART_SHA256), so the asset cannot be tied to what it published"
[[ "$ASSET_SHA256" == "$CHART_SHA256" ]] \
  || missing "${ASSET} on ${TAG} has SHA-256 ${ASSET_SHA256}, the release job published ${CHART_SHA256}; the asset changed after the release and is not signed"

# A signature counts only when it verifies for the release bytes and this
# workflow's identity (the test key when COSIGN_KEY is set).
VERIFY=(--certificate-oidc-issuer "$ISSUER" --certificate-identity "$IDENTITY")
BUNDLE_TRUST=()
if [[ -n "${COSIGN_KEY:-}" ]]; then
  cosign public-key --key "$COSIGN_KEY" > "$WORK/cosign.pub" 2> "$WORK/cosign.err" \
    || missing "cannot read the signing key: $(tail -1 "$WORK/cosign.err")"
  VERIFY=(--key "$WORK/cosign.pub" --insecure-ignore-tlog=true)
  # The key is the trust anchor; an empty trusted root keeps cosign from
  # fetching the Sigstore one, so key verification needs no network.
  echo '{"mediaType":"application/vnd.dev.sigstore.trustedroot+json;version=0.1","tlogs":[],"certificateAuthorities":[],"ctlogs":[],"timestampAuthorities":[]}' > "$WORK/trusted-root.json"
  BUNDLE_TRUST=(--trusted-root "$WORK/trusted-root.json")
fi
blob_verifies() { cosign verify-blob "${VERIFY[@]}" "${BUNDLE_TRUST[@]}" --bundle "$1" "$WORK/$ASSET" > /dev/null 2>&1; }

has_bundle="$(python3 -c 'import json, sys; print(str(any(a.get("name") == sys.argv[2] for a in json.load(open(sys.argv[1])).get("assets") or [])).lower())' \
  "$WORK/release.json" "$BUNDLE")"
if [[ "$has_bundle" == "true" ]]; then
  timeout 300 gh release download "$TAG" --pattern "$BUNDLE" --dir "$WORK/attached" 2> "$WORK/gh.err" \
    || missing "cannot download the existing ${BUNDLE} ($(tr '\n' ' ' < "$WORK/gh.err")); it is left as it is"
fi
if [[ "$has_bundle" == "true" ]] && blob_verifies "$WORK/attached/$BUNDLE"; then
  echo "release ${TAG} already carries a valid ${BUNDLE}"
else
  [[ "$has_bundle" != "true" ]] || echo "::warning title=Helm chart bundle replaced::${BUNDLE} on ${TAG} does not verify for the release archive; replacing it" >&2
  cosign sign-blob --yes "${KEY_FLAGS[@]}" --new-bundle-format --bundle "$WORK/$BUNDLE" "$WORK/$ASSET" > /dev/null 2> "$WORK/cosign.err" \
    || missing "cosign sign-blob failed: $(tail -3 "$WORK/cosign.err" | tr '\n' ' ')"
  blob_verifies "$WORK/$BUNDLE" || missing "the new bundle does not verify for ${ASSET}"
  timeout 300 gh release upload "$TAG" "$WORK/$BUNDLE" --clobber 2> "$WORK/gh.err" \
    || missing "cannot attach ${BUNDLE} to ${TAG}: $(tr '\n' ' ' < "$WORK/gh.err")"
  echo "attached ${BUNDLE} to ${TAG}"
fi

# The version tag is resolved to its manifest digest once (cosign triangulate
# names the signature tag <repo>:sha256-<hex>.sig); the manifest read by that
# digest must hold the release archive as its chart layer before it is signed.
sig_ref="$(cosign triangulate --type signature "${REGISTRY_FLAGS[@]}" "${REF}:${VERSION}" 2> "$WORK/cosign.err")" \
  || missing "cannot resolve ${REF}:${VERSION}: $(tail -3 "$WORK/cosign.err" | tr '\n' ' ')"
hex="${sig_ref##*:sha256-}"
hex="${hex%.sig}"
[[ "$hex" =~ ^[0-9a-f]{64}$ ]] || missing "cannot read the digest of ${REF}:${VERSION} from ${sig_ref}"
DIGEST="sha256:${hex}"
timeout 300 docker buildx imagetools inspect --raw "${REF}@${DIGEST}" > "$WORK/manifest.json" 2> "$WORK/oci.err" \
  || missing "cannot read the manifest ${REF}@${DIGEST}: $(tail -1 "$WORK/oci.err")"
layer="$(python3 -c 'import json, sys; print(" ".join(l.get("digest", "") for l in json.load(open(sys.argv[1])).get("layers") or [] if "helm.chart.content" in l.get("mediaType", "")))' "$WORK/manifest.json")" \
  || missing "${REF}@${DIGEST} is not an OCI manifest"
[[ "$layer" == "sha256:${ASSET_SHA256}" ]] \
  || missing "${REF}:${VERSION} (${DIGEST}) holds chart layer '${layer}', not the release archive; it is not signed"
oci_verifies() { cosign verify "${VERIFY[@]}" "${REGISTRY_FLAGS[@]}" "${REF}@${DIGEST}" > /dev/null 2>&1; }
if oci_verifies; then
  echo "${REF}@${DIGEST} already carries a valid signature"
else
  cosign sign --yes "${KEY_FLAGS[@]}" "${REGISTRY_FLAGS[@]}" "${REF}@${DIGEST}" > /dev/null 2> "$WORK/cosign.err" \
    || missing "cosign sign of ${REF}@${DIGEST} failed: $(tail -3 "$WORK/cosign.err" | tr '\n' ' ')"
  oci_verifies || missing "the new signature of ${REF}@${DIGEST} does not verify"
  echo "signed ${REF}@${DIGEST}"
fi

echo "signature=signed" >> "$OUTPUT"
