#!/usr/bin/env bash
set -euo pipefail

# Tests for sign-helm-chart.sh, the signing step of the Helm release: it signs
# the released chart archive (a Sigstore bundle attached to the GitHub release)
# and the chart's OCI manifest digest. A signing failure is reported and never
# blocks the chart release unless REQUIRE_SIGNATURES is true.
#
# Runs with a throwaway local cosign key pair (no Fulcio, no Rekor), a local
# registry:2 as the OCI registry and a `gh` stub holding the releases.
#
# Needs: helm (HELM_BIN), cosign (COSIGN_BIN), docker, curl, python3 + PyYAML.
#
# Interface under test (sign-helm-chart.sh), all through the environment:
#   CHART_VERSION        version to sign (required)
#   CHART_NAME           default bifrost
#   OCI_REPO             default oci://ghcr.io/maximhq/helm-charts; the signed
#                        reference is ${OCI_REPO#oci://}/<name>@<digest of tag <version>>
#   SIGNING_CUTOFF       first version that must be signed; older versions are
#                        skipped with a notice (signature=not-required)
#   COSIGN_KEY           when set: sign with this key and --tlog-upload=false
#                        (tests); unset: keyless signing in GitHub Actions
#   COSIGN_PASSWORD      key password (tests)
#   PLAIN_HTTP_REGISTRY=1  cosign --allow-http-registry, helm --plain-http
#   REQUIRE_SIGNATURES   "true": a missing signature fails the step (exit 1)
#   SKIP_SIGNING         non-empty: log "signing skipped: <reason>", exit 0
#   GITHUB_OUTPUT        receives signature=signed|missing|skipped|not-required
# Archive bytes always come from the release asset <name>-<version>.tgz; the
# bundle is uploaded to the same release as <name>-<version>.tgz.sigstore.json.
# A signature that already exists is not made again; a missing one is made
# from the same bytes. Exit 0 unless REQUIRE_SIGNATURES is true and a
# signature is missing.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
SUT="$SCRIPT_DIR/sign-helm-chart.sh"
# shellcheck source=release-test-lib.sh
source "$SCRIPT_DIR/release-test-lib.sh"

WORK="$(mktemp -d)"
trap 'stop_registry; rm -rf "${WORK:?}"' EXIT

require_tool HELM helm HELM_BIN
require_tool COSIGN cosign COSIGN_BIN
cosign_offline
export HELM_CONFIG_HOME="$WORK/helm/config" HELM_CACHE_HOME="$WORK/helm/cache" HELM_DATA_HOME="$WORK/helm/data"
export HELM_REGISTRY_CONFIG="$WORK/helm/registry.json"
start_registry
OCI="oci://${REGISTRY}/helm-charts"

# Two key pairs: the signer's, and another one standing in for a wrong identity.
mkdir -p "$WORK/keys/good" "$WORK/keys/other"
(cd "$WORK/keys/good" && COSIGN_PASSWORD=test "$COSIGN" generate-key-pair >/dev/null 2>&1)
(cd "$WORK/keys/other" && COSIGN_PASSWORD=test "$COSIGN" generate-key-pair >/dev/null 2>&1)
KEY="$WORK/keys/good/cosign.key"; PUB="$WORK/keys/good/cosign.pub"; OTHER_PUB="$WORK/keys/other/cosign.pub"

[[ -f "$SUT" ]] || fail "sign-helm-chart.sh does not exist at $SUT"

# release_chart <version>: packages a minimal chart, attaches it to a stub
# release and pushes it to OCI, as the Helm release job does, and keeps the
# archive's SHA-256, the release job's `sha256` output, in $WORK/published-<v>.
release_chart() {
  local v="$1" d="$WORK/chart-$1"
  mkdir -p "$d/bifrost/templates"
  printf 'apiVersion: v2\nname: bifrost\nversion: %s\nappVersion: "1.0.0"\n' "$v" > "$d/bifrost/Chart.yaml"
  printf 'v: %s\n' "$v" > "$d/bifrost/values.yaml"
  "$HELM" package "$d/bifrost" -d "$d" >/dev/null
  mkdir -p "$GH_STUB_ROOT/releases/helm-chart-v$v"
  cp "$d/bifrost-$v.tgz" "$GH_STUB_ROOT/releases/helm-chart-v$v/"
  sha256sum "$d/bifrost-$v.tgz" | cut -d' ' -f1 > "$WORK/published-$v"
  "$HELM" push "$d/bifrost-$v.tgz" "$OCI" --plain-http >/dev/null 2>&1
}

# oci_digest <version>: the manifest digest the registry serves for the tag.
oci_digest() {
  curl -fsSI -H 'Accept: application/vnd.oci.image.manifest.v1+json' \
    "http://${REGISTRY}/v2/helm-charts/bifrost/manifests/$1" | tr -d '\r' | awk -F': ' 'tolower($1)=="docker-content-digest"{print $2}'
}

# sig_layers <version>: number of signatures cosign stored for the digest (0 if none).
sig_layers() {
  local d; d="$(oci_digest "$1")"
  local tag="sha256-${d#sha256:}.sig"
  local manifest
  manifest="$(curl -fsS -H 'Accept: application/vnd.oci.image.manifest.v1+json' \
    "http://${REGISTRY}/v2/helm-charts/bifrost/manifests/$tag" 2>/dev/null)" || { echo 0; return; }
  python3 -c 'import json,sys; print(len(json.load(sys.stdin)["layers"]))' <<< "$manifest" 2>/dev/null || echo 0
}

oci_verifies() {
  "$COSIGN" verify --key "$2" --insecure-ignore-tlog=true --allow-http-registry \
    "${REGISTRY}/helm-charts/bifrost@$(oci_digest "$1")" >/dev/null 2>&1
}

blob_verifies() { # <archive> <bundle> <pub>
  "$COSIGN" verify-blob --key "$3" --insecure-ignore-tlog=true --trusted-root "$TRUSTED_ROOT" --bundle "$2" "$1" >/dev/null 2>&1
}

output_of() { sed -n "s/^$1=//p" "$WORK/$2.out" 2>/dev/null | tail -1; }

# run_sut <name> CHART_VERSION=<v> [VAR=value ...]: runs the signer as the sign
# job does, with the digest the release job published for that version.
run_sut() {
  local name="$1"; shift
  local version="${1#CHART_VERSION=}"
  : > "$WORK/$name.out"
  set +e
  env PATH="$GH_STUB_ROOT/bin:$(dirname "$COSIGN"):$(dirname "$HELM"):$PATH" \
    CHART_NAME=bifrost OCI_REPO="$OCI" PLAIN_HTTP_REGISTRY=1 SIGNING_CUTOFF=2.1.54 \
    CHART_SHA256="$(cat "$WORK/published-$version" 2>/dev/null)" \
    COSIGN_KEY="$KEY" COSIGN_PASSWORD=test GITHUB_OUTPUT="$WORK/$name.out" "$@" \
    bash "$SUT" > "$WORK/$name.log" 2>&1
  RC=$?
  set -e
}

make_gh_stub "$WORK/gh"
REL() { echo "$GH_STUB_ROOT/releases/helm-chart-v$1"; }

# ---------------------------------------------------------------------------
# HS-01: a released version gets both signatures, made from the release bytes.
# ---------------------------------------------------------------------------
case_start "HS-01 signs the release asset and the OCI digest"
release_chart 2.1.60
run_sut hs01 CHART_VERSION=2.1.60
[[ "$RC" -eq 0 ]] || fail "HS-01 exited $RC: $(tail -3 "$WORK/hs01.log")"
B="$(REL 2.1.60)/bifrost-2.1.60.tgz.sigstore.json"
[[ -f "$B" ]] || fail "HS-01 no bundle attached to the release"
[[ -f "$B" ]] && { blob_verifies "$(REL 2.1.60)/bifrost-2.1.60.tgz" "$B" "$PUB" || fail "HS-01 bundle does not verify against the release asset"; }
oci_verifies 2.1.60 "$PUB" || fail "HS-01 OCI digest is not signed"
[[ "$(output_of signature hs01)" == signed ]] || fail "HS-01 signature output is '$(output_of signature hs01)'"
grep -q '"mediaType": *"application/vnd.dev.sigstore.bundle' "$B" 2>/dev/null || fail "HS-01 the .sigstore.json file is not a Sigstore bundle"

# ---------------------------------------------------------------------------
# HS-02: a tampered archive and a wrong identity are rejected.
# ---------------------------------------------------------------------------
case_start "HS-02 tampered archive and wrong identity are rejected"
if [[ -f "$B" ]]; then
  cp "$(REL 2.1.60)/bifrost-2.1.60.tgz" "$WORK/tampered.tgz"; printf 'x' >> "$WORK/tampered.tgz"
  blob_verifies "$WORK/tampered.tgz" "$B" "$PUB" && fail "HS-02 bundle verified a tampered archive"
  blob_verifies "$(REL 2.1.60)/bifrost-2.1.60.tgz" "$B" "$OTHER_PUB" && fail "HS-02 bundle verified under another identity"
else
  fail "HS-02 no bundle to check"
fi
oci_verifies 2.1.60 "$OTHER_PUB" && fail "HS-02 OCI signature verified under another identity"

# ---------------------------------------------------------------------------
# HS-03: a rerun adds nothing; when only one of the two signatures exists the
# other is made from the same bytes.
# ---------------------------------------------------------------------------
case_start "HS-03 rerun and retry after a partial signing"
if [[ -f "$B" ]]; then
  cp "$B" "$WORK/bundle.before"
  run_sut hs03a CHART_VERSION=2.1.60
  [[ "$RC" -eq 0 ]] || fail "HS-03a rerun exited $RC"
  cmp -s "$B" "$WORK/bundle.before" || fail "HS-03a rerun replaced an existing bundle"
  [[ "$(sig_layers 2.1.60)" == 1 ]] || fail "HS-03a rerun signed the OCI digest again ($(sig_layers 2.1.60) signatures)"
fi
# Bundle present, OCI unsigned.
release_chart 2.1.61
run_sut hs03b-first CHART_VERSION=2.1.61
if [[ -f "$(REL 2.1.61)/bifrost-2.1.61.tgz.sigstore.json" ]]; then
  cp "$(REL 2.1.61)/bifrost-2.1.61.tgz.sigstore.json" "$WORK/b61"
  # Drop the OCI signature by re-creating the registry content without it.
  docker exec "$REGISTRY_CONTAINER" find /var/lib/registry/docker/registry/v2/repositories/helm-charts/bifrost/_manifests/tags \
    -mindepth 1 -maxdepth 1 -name 'sha256-*' -exec rm -r {} + >/dev/null
  [[ "$(sig_layers 2.1.61)" == 0 ]] || fail "HS-03b fixture: OCI signature still present"
  run_sut hs03b CHART_VERSION=2.1.61
  [[ "$RC" -eq 0 ]] || fail "HS-03b exited $RC"
  oci_verifies 2.1.61 "$PUB" || fail "HS-03b missing OCI signature was not made"
  cmp -s "$WORK/b61" "$(REL 2.1.61)/bifrost-2.1.61.tgz.sigstore.json" || fail "HS-03b existing bundle was replaced"
else
  fail "HS-03b first run made no bundle"
fi
# OCI signed, bundle missing.
release_chart 2.1.62
run_sut hs03c-first CHART_VERSION=2.1.62
rm -f "$(REL 2.1.62)/bifrost-2.1.62.tgz.sigstore.json"
run_sut hs03c CHART_VERSION=2.1.62
[[ "$RC" -eq 0 ]] || fail "HS-03c exited $RC"
if [[ -f "$(REL 2.1.62)/bifrost-2.1.62.tgz.sigstore.json" ]]; then
  blob_verifies "$(REL 2.1.62)/bifrost-2.1.62.tgz" "$(REL 2.1.62)/bifrost-2.1.62.tgz.sigstore.json" "$PUB" \
    || fail "HS-03c new bundle does not verify against the release bytes"
else
  fail "HS-03c missing bundle was not made"
fi
[[ "$(sig_layers 2.1.62)" == 1 ]] || fail "HS-03c OCI digest was signed again"

# ---------------------------------------------------------------------------
# HS-04: a signing failure is reported and does not fail the step by default;
# with REQUIRE_SIGNATURES=true it does.
# ---------------------------------------------------------------------------
case_start "HS-04 failure is reported, fatal only in strict mode"
release_chart 2.1.63
run_sut hs04a CHART_VERSION=2.1.63 COSIGN_KEY="$WORK/keys/missing.key"
[[ "$RC" -eq 0 ]] || fail "HS-04a default mode: signing failure exited $RC"
[[ "$(output_of signature hs04a)" == missing ]] || fail "HS-04a signature output is '$(output_of signature hs04a)'"
grep -qiE '^::(error|warning).*signature' "$WORK/hs04a.log" || fail "HS-04a no annotation reports the missing signature"
run_sut hs04b CHART_VERSION=2.1.63 COSIGN_KEY="$WORK/keys/missing.key" REQUIRE_SIGNATURES=true
[[ "$RC" -ne 0 ]] || fail "HS-04b strict mode: signing failure exited 0"
# Upload failure of the bundle is a missing signature too.
touch "$GH_STUB_ROOT/fail-upload"
run_sut hs04c CHART_VERSION=2.1.63
rm -f "$GH_STUB_ROOT/fail-upload"
[[ "$RC" -eq 0 ]] || fail "HS-04c bundle upload failure exited $RC"
[[ "$(output_of signature hs04c)" == missing ]] || fail "HS-04c upload failure not reported as missing"
# No release at all: reported, not fatal.
run_sut hs04d CHART_VERSION=2.1.99
[[ "$RC" -eq 0 ]] || fail "HS-04d no release: exited $RC"
[[ "$(output_of signature hs04d)" == missing ]] || fail "HS-04d no release: output '$(output_of signature hs04d)'"

# ---------------------------------------------------------------------------
# HS-05: versions before the cutoff are not signed; SKIP_SIGNING logs a reason.
# ---------------------------------------------------------------------------
case_start "HS-05 cutoff and skip switch"
release_chart 2.1.52
run_sut hs05a CHART_VERSION=2.1.52 SIGNING_CUTOFF=2.1.54
[[ "$RC" -eq 0 ]] || fail "HS-05a exited $RC"
[[ ! -e "$(REL 2.1.52)/bifrost-2.1.52.tgz.sigstore.json" ]] || fail "HS-05a signed a pre-cutoff version"
[[ "$(output_of signature hs05a)" == not-required ]] || fail "HS-05a output '$(output_of signature hs05a)'"
run_sut hs05b CHART_VERSION=2.1.63 SKIP_SIGNING="registry incident"
[[ "$RC" -eq 0 ]] || fail "HS-05b exited $RC"
grep -q 'signing skipped: registry incident' "$WORK/hs05b.log" || fail "HS-05b skip reason not logged"
[[ "$(output_of signature hs05b)" == skipped ]] || fail "HS-05b output '$(output_of signature hs05b)'"
run_sut hs05c CHART_VERSION=2.1.63 SKIP_SIGNING="registry incident" REQUIRE_SIGNATURES=true
[[ "$RC" -eq 1 && "$(output_of signature hs05c)" == skipped ]] || fail "HS-05c skipped signing in strict mode: expected exit 1 and 'skipped', got $RC and '$(output_of signature hs05c)'"
grep -q '^::error.*SKIP_SIGNING is set while REQUIRE_SIGNATURES' "$WORK/hs05c.log" || fail "HS-05c the policy conflict was not reported"

# ---------------------------------------------------------------------------
# HS-07 (regression): with signing unavailable (every cosign call fails, as in
# a Sigstore outage or a broken install) the released chart stays as published:
# the script reports the missing signature and exits 0, and the release asset
# and OCI copy are untouched.
# ---------------------------------------------------------------------------
case_start "HS-07 signing unavailable leaves the release as published"
release_chart 2.1.64
mkdir -p "$WORK/nocosign"
printf '#!/usr/bin/env bash\necho "cosign: service unavailable" >&2\nexit 1\n' > "$WORK/nocosign/cosign"; chmod +x "$WORK/nocosign/cosign"
ASSET_BEFORE="$(sha256_of "$(REL 2.1.64)/bifrost-2.1.64.tgz")"; OCI_BEFORE="$(oci_digest 2.1.64)"
run_sut hs07 CHART_VERSION=2.1.64 PATH="$GH_STUB_ROOT/bin:$WORK/nocosign:$(dirname "$HELM"):$PATH"
[[ "$RC" -eq 0 ]] || fail "HS-07 exited $RC with signing unavailable"
[[ "$(output_of signature hs07)" == missing ]] || fail "HS-07 signature output is '$(output_of signature hs07)'"
[[ "$(sha256_of "$(REL 2.1.64)/bifrost-2.1.64.tgz")" == "$ASSET_BEFORE" ]] || fail "HS-07 the release asset changed"
[[ "$(ls "$(REL 2.1.64)")" == "bifrost-2.1.64.tgz" ]] || fail "HS-07 the release gained assets: $(ls "$(REL 2.1.64)" | paste -sd' ')"
[[ "$(oci_digest 2.1.64)" == "$OCI_BEFORE" ]] || fail "HS-07 the OCI copy changed"
# Signing later, once it is available again, signs the same bytes.
run_sut hs07b CHART_VERSION=2.1.64
[[ "$RC" -eq 0 && "$(output_of signature hs07b)" == signed ]] || fail "HS-07b later signing: exit $RC, output '$(output_of signature hs07b)'"
[[ "$(sha256_of "$(REL 2.1.64)/bifrost-2.1.64.tgz")" == "$ASSET_BEFORE" ]] || fail "HS-07b the release asset changed"

# ---------------------------------------------------------------------------
# HS-08: signatures that exist but do not verify are never counted as signed.
# A bundle from another identity, a bundle of other bytes and an OCI signature
# from another identity are seeded before the signer runs.
# ---------------------------------------------------------------------------
case_start "HS-08 existing invalid signatures are replaced, not trusted"
other_sign() { env COSIGN_PASSWORD=test "$COSIGN" "$@" >/dev/null 2>&1; }
release_chart 2.1.70
A70="$(REL 2.1.70)/bifrost-2.1.70.tgz"; B70="$A70.sigstore.json"
other_sign sign-blob --yes --key "$WORK/keys/other/cosign.key" --tlog-upload=false --new-bundle-format --bundle "$B70" "$A70"
other_sign sign --yes --key "$WORK/keys/other/cosign.key" --tlog-upload=false --allow-http-registry "${REGISTRY}/helm-charts/bifrost@$(oci_digest 2.1.70)"
run_sut hs08a CHART_VERSION=2.1.70 REQUIRE_SIGNATURES=true
[[ "$RC" -eq 0 && "$(output_of signature hs08a)" == signed ]] || fail "HS-08a exit $RC, output '$(output_of signature hs08a)': $(tail -2 "$WORK/hs08a.log")"
blob_verifies "$A70" "$B70" "$PUB" || fail "HS-08a a bundle from another identity was kept and reported as signed"
grep -q '^::warning.*does not verify' "$WORK/hs08a.log" || fail "HS-08a the invalid existing bundle was not reported"
oci_verifies 2.1.70 "$PUB" || fail "HS-08a another identity's OCI signature was counted as this workflow's"
release_chart 2.1.71
A71="$(REL 2.1.71)/bifrost-2.1.71.tgz"
cp "$B70" "$A71.sigstore.json"
run_sut hs08b CHART_VERSION=2.1.71
blob_verifies "$A71" "$A71.sigstore.json" "$PUB" || fail "HS-08b a bundle of other bytes was kept"

# ---------------------------------------------------------------------------
# HS-09: the OCI tag holds other bytes than the release archive when the
# signer runs (a retry after the tag moved): the manifest is not signed and
# the result is a missing signature.
# ---------------------------------------------------------------------------
case_start "HS-09 OCI copy that is not the release archive is not signed"
release_chart 2.1.72
mkdir -p "$WORK/moved/bifrost"; cp -r "$WORK/chart-2.1.72/bifrost/." "$WORK/moved/bifrost/"
echo 'v: moved' > "$WORK/moved/bifrost/values.yaml"
"$HELM" package "$WORK/moved/bifrost" -d "$WORK/moved" >/dev/null
"$HELM" push "$WORK/moved/bifrost-2.1.72.tgz" "$OCI" --plain-http >/dev/null 2>&1
run_sut hs09 CHART_VERSION=2.1.72
[[ "$RC" -eq 0 && "$(output_of signature hs09)" == missing ]] || fail "HS-09 exit $RC, output '$(output_of signature hs09)'"
grep -q 'not the release archive' "$WORK/hs09.log" || fail "HS-09 the refusal does not say why"
[[ "$(sig_layers 2.1.72)" == 0 ]] || fail "HS-09 an OCI manifest that is not the release archive was signed"
run_sut hs09s CHART_VERSION=2.1.72 REQUIRE_SIGNATURES=true
[[ "$RC" -eq 1 ]] || fail "HS-09 strict mode: expected exit 1, got $RC"

# ---------------------------------------------------------------------------
# HS-10: a GitHub call that never answers does not hold the job: it is cut
# off at its deadline and the result is a missing signature.
# ---------------------------------------------------------------------------
case_start "HS-10 a hanging GitHub call ends at its deadline"
release_chart 2.1.73
mkdir -p "$WORK/hang"
printf '#!/usr/bin/env bash\nsleep 90\n' > "$WORK/hang/gh"; chmod +x "$WORK/hang/gh"
mkdir -p "$WORK/fasttimeout"
printf '#!/usr/bin/env bash\nshift\nexec %s 2 "$@"\n' "$(command -v timeout)" > "$WORK/fasttimeout/timeout"; chmod +x "$WORK/fasttimeout/timeout"
SECONDS=0
run_sut hs10 CHART_VERSION=2.1.73 PATH="$WORK/fasttimeout:$WORK/hang:$(dirname "$COSIGN"):$(dirname "$HELM"):$PATH"
[[ "$RC" -eq 0 && "$(output_of signature hs10)" == missing && "$SECONDS" -lt 60 ]] || fail "HS-10 exit $RC, output '$(output_of signature hs10)' after ${SECONDS}s"

# ---------------------------------------------------------------------------
# HS-11: the signature is tied to the archive the release job published. An
# asset swapped on the release afterwards is refused on a re-run of the sign
# job: no new bundle, the old bundle is not replaced, OCI is not signed. An
# OCI copy swapped to the same bytes does not help. Without the published
# digest nothing is signed either.
# ---------------------------------------------------------------------------
case_start "HS-11 an asset swapped after the release is not signed"
release_chart 2.1.74
run_sut hs11-first CHART_VERSION=2.1.74
A74="$(REL 2.1.74)/bifrost-2.1.74.tgz"
[[ "$(output_of signature hs11-first)" == signed ]] || fail "HS-11 fixture: the released chart was not signed"
cp "$A74.sigstore.json" "$WORK/b74"
mkdir -p "$WORK/swap/bifrost"; cp -r "$WORK/chart-2.1.74/bifrost/." "$WORK/swap/bifrost/"
echo 'v: swapped' > "$WORK/swap/bifrost/values.yaml"
"$HELM" package "$WORK/swap/bifrost" -d "$WORK/swap" >/dev/null
cp "$WORK/swap/bifrost-2.1.74.tgz" "$A74"
"$HELM" push "$WORK/swap/bifrost-2.1.74.tgz" "$OCI" --plain-http >/dev/null 2>&1
run_sut hs11 CHART_VERSION=2.1.74
[[ "$RC" -eq 0 && "$(output_of signature hs11)" == missing ]] || fail "HS-11 swapped asset: exit $RC, output '$(output_of signature hs11)'"
grep -q '^::error.*changed after the release' "$WORK/hs11.log" || fail "HS-11 the refusal does not say the asset changed"
cmp -s "$A74.sigstore.json" "$WORK/b74" || fail "HS-11 the bundle was replaced with a signature of the swapped asset"
blob_verifies "$A74" "$A74.sigstore.json" "$PUB" && fail "HS-11 the swapped asset verifies"
[[ "$(sig_layers 2.1.74)" == 0 ]] || fail "HS-11 the swapped OCI copy was signed"
run_sut hs11s CHART_VERSION=2.1.74 REQUIRE_SIGNATURES=true
[[ "$RC" -eq 1 ]] || fail "HS-11 strict mode: expected exit 1, got $RC"
release_chart 2.1.75
run_sut hs11n CHART_VERSION=2.1.75 CHART_SHA256=
[[ "$(output_of signature hs11n)" == missing && ! -e "$(REL 2.1.75)/bifrost-2.1.75.tgz.sigstore.json" ]] || fail "HS-11 signed without the published digest (output '$(output_of signature hs11n)')"

# ---------------------------------------------------------------------------
# HS-12: an existing bundle that cannot be downloaded is unknown, not invalid.
# It is left in place and the result is a missing signature; only a bundle
# that was read and does not verify is replaced.
# ---------------------------------------------------------------------------
case_start "HS-12 an existing bundle that cannot be read is not replaced"
release_chart 2.1.76
run_sut hs12-first CHART_VERSION=2.1.76
B76="$(REL 2.1.76)/bifrost-2.1.76.tgz.sigstore.json"
cp "$B76" "$WORK/b76"
echo "bifrost-2.1.76.tgz.sigstore.json" > "$GH_STUB_ROOT/fail-download-patterns"
: > "$GH_STUB_ROOT/calls"
run_sut hs12 CHART_VERSION=2.1.76
rm -f "$GH_STUB_ROOT/fail-download-patterns"
[[ "$RC" -eq 0 && "$(output_of signature hs12)" == missing ]] || fail "HS-12 exit $RC, output '$(output_of signature hs12)'"
cmp -s "$B76" "$WORK/b76" || fail "HS-12 a valid bundle was replaced after its download failed"
grep -q 'release upload' "$GH_STUB_ROOT/calls" && fail "HS-12 the signer uploaded a bundle although the existing one could not be read"
grep -q '^::error.*cannot download the existing' "$WORK/hs12.log" || fail "HS-12 the failed download was not reported"

# ---------------------------------------------------------------------------
# HS-06: workflow, egress and docs wiring.
# ---------------------------------------------------------------------------
case_start "HS-06 workflow, egress and docs wiring"
python3 - "$REPO_ROOT" > "$WORK/hs06.log" 2>&1 <<'PY' || fail "HS-06 $(cat "$WORK/hs06.log")"
import json, os, re, sys, yaml
root = sys.argv[1]
problems = []
wf = yaml.safe_load(open(os.path.join(root, ".github/workflows/helm-release.yml")))
jobs = wf["jobs"]
signers = [n for n, j in jobs.items() if (j.get("permissions") or {}).get("id-token") == "write"]
if len(signers) != 1:
    problems.append(f"expected exactly one job with id-token: write in helm-release.yml, found {signers}")
if (wf.get("permissions") or {}).get("id-token"):
    problems.append("id-token is granted at workflow level")
release = jobs.get("release") or {}
# The publish is serialized; signing is not part of that lock, so a slow signer
# never delays the next chart publish.
if "concurrency" in wf or (release.get("concurrency") or {}).get("queue") != "max" or any("concurrency" in jobs[n] for n in signers):
    problems.append("the concurrency group must sit on the release job alone (queue: max), not on the workflow or the sign job")
if (release.get("permissions") or {}) != {"contents": "write", "packages": "write"}:
    problems.append(f"release job permissions changed: {release.get('permissions')}")
for n in signers:
    steps = jobs[n].get("steps", [])
    text = "\n".join((s.get("run") or "") + " " + (s.get("uses") or "") for s in steps)
    if "sign-helm-chart.sh" not in text:
        problems.append(f"{n} does not run sign-helm-chart.sh")
    for s in steps:
        u = s.get("uses") or ""
        if u and not re.match(r"^[^@]+@[0-9a-f]{40}$", u.split()[0]):
            problems.append(f"{n}: action not pinned by SHA: {u}")
    harden = next((s for s in steps if "harden-runner" in (s.get("uses") or "")), {})
    allowed = set((harden.get("with") or {}).get("allowed-endpoints", "").split())
    for host in ("fulcio.sigstore.dev:443", "rekor.sigstore.dev:443", "tuf-repo-cdn.sigstore.dev:443"):
        if host not in allowed:
            problems.append(f"{n} does not allow {host}")
    cond = str(jobs[n].get("if", ""))
    if "github.ref == 'refs/heads/main'" not in cond:
        problems.append(f"{n} may sign from a ref other than main, with an identity the docs do not give")
    if not isinstance(jobs[n].get("timeout-minutes"), int):
        problems.append(f"{n} has no timeout-minutes")
    if "install-cosign.sh" not in text:
        problems.append(f"{n} does not install cosign with install-cosign.sh")
    sign_env = next((s.get("env") or {} for s in steps if "sign-helm-chart.sh" in (s.get("run") or "")), {})
    if "needs.release.outputs.sha256" not in str(sign_env.get("CHART_SHA256")) or "steps.publish.outputs.sha256" not in str((release.get("outputs") or {}).get("sha256")):
        problems.append(f"{n} is not given the SHA-256 of the archive the release job published")
    env = json.dumps(steps)
    if "REQUIRE_SIGNATURES" not in env or "SKIP_SIGNING" not in env:
        problems.append(f"{n} does not pass vars.REQUIRE_SIGNATURES and the skip variable to the script")
docs = os.path.join(root, "docs/deployment-guides/helm/verify.mdx")
if not os.path.exists(docs):
    problems.append("docs/deployment-guides/helm/verify.mdx does not exist")
else:
    t = open(docs).read()
    for want in ("cosign verify-blob", "cosign verify ", "--certificate-oidc-issuer https://token.actions.githubusercontent.com",
                 "https://github.com/maximhq/bifrost/.github/workflows/helm-release.yml@refs/heads/main",
                 ".sigstore.json", "maintenance branch", "2.6.6 or newer", "3.1.6 or newer"):
        if want not in t:
            problems.append(f"helm verify docs lack: {want}")
if "deployment-guides/helm/verify" not in open(os.path.join(root, "docs/docs.json")).read():
    problems.append("docs/docs.json has no deployment-guides/helm/verify entry")
wl = yaml.safe_load(open(os.path.join(root, ".github/workflows/workflow-lint.yml")))
job = wl["jobs"].get("release-script-tests") or {}
body = "\n".join(s.get("run") or "" for s in job.get("steps", []))
for t in ("sign-helm-chart.test.sh", "check-egress-allowlist.test.sh"):
    if t not in body:
        problems.append(f"release-script-tests does not run {t}")
installer = open(os.path.join(root, ".github/workflows/scripts/install-cosign.sh")).read()
if "install-cosign.sh" not in body or "5fa3aa8eb78b8bdb29f129ee080a7581b411fa2240e270174f8b0ce18ef78905" not in installer:
    problems.append("release-script-tests does not install cosign v2.6.6 by its checksum through install-cosign.sh")
if sum("cosign/releases/download" in open(os.path.join(root, ".github/workflows", f)).read() for f in os.listdir(os.path.join(root, ".github/workflows")) if f.endswith(".yml")):
    problems.append("a workflow downloads cosign inline instead of using install-cosign.sh")
if problems:
    print("\n".join(problems)); sys.exit(1)
PY

finish sign-helm-chart.test.sh
