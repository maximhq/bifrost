#!/usr/bin/env bash
set -euo pipefail

# Tests for sign-docker-image.sh (signs and verifies a release's image index on
# Docker Hub and GHCR, and repairs a release later) and promote-docker-latest.sh
# (moves latest / latest-ubi9 once the index is signed, used only when
# REQUIRE_SIGNATURES is on).
#
# Local registry:2 (Docker Hub at <reg>/maximhq/bifrost, GHCR at
# <reg>/ghcr/maximhq/bifrost), tiny Buildx fixture images, a throwaway cosign
# key pair, no Fulcio or Rekor.
#
# Needs: docker with buildx, cosign (COSIGN_BIN), curl, python3 + PyYAML.
#
# Interface under test, all through the environment:
#   sign-docker-image.sh
#     FLAVOR        alpine | ubi9 (required); the version tag is v<V> or v<V>-ubi9
#     VERSION       release version without the leading v (required)
#     INDEX_DIGEST  index digest from the manifest job (required)
#     COMMIT        commit the index must be built from (default GITHUB_SHA)
#     MODE          sign (default) | repair
#     IMAGE         default docker.io/maximhq/bifrost
#     GHCR_IMAGE    default ghcr.io/<lower-case GITHUB_REPOSITORY>; empty: Docker Hub only
#     COSIGN_KEY, COSIGN_PASSWORD  key signing with --tlog-upload=false (tests);
#                   unset: keyless in GitHub Actions
#     COSIGN_PUB    key for the verify-after-sign step (tests); unset: keyless
#                   identity of release-pipeline.yml on refs/heads/main
#     PLAIN_HTTP_REGISTRY=1  cosign --allow-http-registry
#     REQUIRE_SIGNATURES "true": a missing signature exits 1
#     SKIP_SIGNING  non-empty reason: logged as "signing skipped: <reason>", exit 0
#     GITHUB_OUTPUT signature=signed|missing|skipped, ghcr=ok|mirrored|degraded|skipped
#   Before signing anything (both modes) the digest is bound to the release:
#   the version tag of the flavor resolves to INDEX_DIGEST on Docker Hub, the
#   index holds linux/amd64 and linux/arm64, and each image's provenance names
#   COMMIT. A digest that fails the binding is refused with exit 4 and nothing
#   is signed or copied. MODE=repair also copies the index to GHCR by digest
#   when GHCR lacks the tag, and refuses (exit 4) when GHCR's tag points at a
#   different digest. An existing valid signature is not made again.
#   Signing or verification failure: signature=missing, a ::error:: line,
#   exit 0; exit 1 when REQUIRE_SIGNATURES is true.
#   promote-docker-latest.sh
#     FLAVOR, VERSION, INDEX_DIGEST, IMAGE, GHCR_IMAGE as above; moves latest
#     (alpine) or latest-ubi9 (ubi9) to INDEX_DIGEST on both registries for a
#     stable version; does nothing for a prerelease.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
SUT="$SCRIPT_DIR/sign-docker-image.sh"
PROMOTE="$SCRIPT_DIR/promote-docker-latest.sh"
# shellcheck source=release-test-lib.sh
source "$SCRIPT_DIR/release-test-lib.sh"
# shellcheck source=release-image-fixtures.sh
source "$SCRIPT_DIR/release-image-fixtures.sh"

WORK="$(mktemp -d)"
trap 'stop_builder; stop_registry; rm -rf "${WORK:?}"' EXIT
require_tool COSIGN cosign COSIGN_BIN
cosign_offline
start_registry
start_builder
HUB_REPO="maximhq/bifrost"; GHCR_REPO="ghcr/maximhq/bifrost"
HUB="${REGISTRY}/${HUB_REPO}"; GHCR="${REGISTRY}/${GHCR_REPO}"

mkdir -p "$WORK/keys/good" "$WORK/keys/other"
(cd "$WORK/keys/good" && COSIGN_PASSWORD=test "$COSIGN" generate-key-pair >/dev/null 2>&1)
(cd "$WORK/keys/other" && COSIGN_PASSWORD=test "$COSIGN" generate-key-pair >/dev/null 2>&1)
KEY="$WORK/keys/good/cosign.key"; PUB="$WORK/keys/good/cosign.pub"; OTHER_PUB="$WORK/keys/other/cosign.pub"

for s in "$SUT" "$PROMOTE"; do [[ -f "$s" ]] || fail "$(basename "$s") does not exist"; done
for s in create-docker-manifest.sh create-docker-manifest-ubi9.sh; do
  grep -q 'IMAGE:-' "$SCRIPT_DIR/$s" || { fail "$s does not read IMAGE from the environment; cannot build release indexes locally"; finish sign-docker-image.test.sh; }
done

# release <version> <flavor> [hold]: builds both per-arch images and the index
# with the manifest script, as a release run does; prints the index digest.
release() {
  local v="$1" flavor="$2" hold="${3:-}" sfx="" script=create-docker-manifest.sh
  [[ "$flavor" == ubi9 ]] && { sfx="-ubi9"; script=create-docker-manifest-ubi9.sh; }
  local a b
  a="$(build_fixture "$HUB" "v${v}${sfx}-amd64" linux/amd64 "$flavor")"
  b="$(build_fixture "$HUB" "v${v}${sfx}-arm64" linux/arm64 "$flavor")"
  env -u GITHUB_REPOSITORY IMAGE="$HUB" GHCR_IMAGE="$GHCR" HOLD_LATEST="$hold" GITHUB_OUTPUT=/dev/null \
    bash "$SCRIPT_DIR/$script" "$v" "$a" "$b" >/dev/null 2>&1
  ref_digest "$HUB_REPO" "v${v}${sfx}"
}

run_sign() {
  local name="$1"; shift
  : > "$WORK/$name.out"
  set +e
  env PATH="$(dirname "$COSIGN"):$PATH" IMAGE="$HUB" GHCR_IMAGE="$GHCR" PLAIN_HTTP_REGISTRY=1 \
    COSIGN_KEY="$KEY" COSIGN_PASSWORD=test COSIGN_PUB="$PUB" COMMIT="$FIXTURE_COMMIT" \
    GITHUB_OUTPUT="$WORK/$name.out" "$@" bash "$SUT" > "$WORK/$name.log" 2>&1
  RC=$?
  set -e
}
out() { sed -n "s/^$1=//p" "$WORK/$2.out" 2>/dev/null | tail -1; }

verifies() { # <repo> <digest> <pub>
  "$COSIGN" verify --key "$3" --insecure-ignore-tlog=true --allow-http-registry "${REGISTRY}/$1@$2" >/dev/null 2>&1
}
sig_count() { # <repo> <digest>
  raw_manifest "$1" "sha256-${2#sha256:}.sig" 2>/dev/null | python3 -c 'import json,sys; print(len(json.load(sys.stdin)["layers"]))' 2>/dev/null || echo 0
}

# ---------------------------------------------------------------------------
# IS-01: the index is signed and verified on both registries.
# IS-07: a rerun adds no second signature.
# ---------------------------------------------------------------------------
case_start "IS-01 sign and verify both registries"
A1="$(release 9.9.9 alpine)"
[[ -n "$A1" ]] || fail "IS-01 fixture: no v9.9.9 index"
run_sign is01 FLAVOR=alpine VERSION=9.9.9 INDEX_DIGEST="$A1"
[[ "$RC" -eq 0 ]] || fail "IS-01 exited $RC: $(tail -3 "$WORK/is01.log")"
verifies "$HUB_REPO" "$A1" "$PUB" || fail "IS-01 Docker Hub index not signed"
verifies "$GHCR_REPO" "$A1" "$PUB" || fail "IS-01 GHCR index not signed"
[[ "$(out signature is01)" == signed ]] || fail "IS-01 signature output '$(out signature is01)'"

case_start "IS-07 rerun adds no signature"
run_sign is07 FLAVOR=alpine VERSION=9.9.9 INDEX_DIGEST="$A1"
[[ "$RC" -eq 0 ]] || fail "IS-07 exited $RC"
[[ "$(sig_count "$HUB_REPO" "$A1")" == 1 ]] || fail "IS-07 Docker Hub has $(sig_count "$HUB_REPO" "$A1") signatures"

# ---------------------------------------------------------------------------
# IS-02: a wrong key, a moved signature and an unsigned subject are rejected.
# ---------------------------------------------------------------------------
case_start "IS-02 wrong identity and wrong subject are rejected"
verifies "$HUB_REPO" "$A1" "$OTHER_PUB" && fail "IS-02 verified under another identity"
U1="$(release 9.9.9 ubi9)"
verifies "$HUB_REPO" "$U1" "$PUB" && fail "IS-02 an index nobody signed verified"
# Move the alpine signature onto the ubi9 digest: its payload names another subject.
if raw_manifest "$HUB_REPO" "sha256-${A1#sha256:}.sig" > "$WORK/sig.json" 2>/dev/null; then
  ct="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("mediaType","application/vnd.oci.image.manifest.v1+json"))' "$WORK/sig.json")"
  curl -fsS -X PUT -H "Content-Type: $ct" --data-binary @"$WORK/sig.json" \
    "http://${REGISTRY}/v2/${HUB_REPO}/manifests/sha256-${U1#sha256:}.sig" >/dev/null
  verifies "$HUB_REPO" "$U1" "$PUB" && fail "IS-02 a signature moved from another digest verified"
  curl -fsS -X DELETE "http://${REGISTRY}/v2/${HUB_REPO}/manifests/$(ref_digest "$HUB_REPO" "sha256-${U1#sha256:}.sig")" >/dev/null 2>&1 || true
  docker exec "$REGISTRY_CONTAINER" rm -r "/var/lib/registry/docker/registry/v2/repositories/${HUB_REPO}/_manifests/tags/sha256-${U1#sha256:}.sig" >/dev/null
else
  fail "IS-02 no signature to move"
fi

# ---------------------------------------------------------------------------
# IS-03: with the default setting a failed signing still lets the release
# move latest and reports the missing signature.
# ---------------------------------------------------------------------------
case_start "IS-03 failed signing, default setting"
A2="$(release 9.9.20 alpine)"
run_sign is03 FLAVOR=alpine VERSION=9.9.20 INDEX_DIGEST="$A2" COSIGN_KEY="$WORK/keys/missing.key"
[[ "$RC" -eq 0 ]] || fail "IS-03 exited $RC"
[[ "$(out signature is03)" == missing ]] || fail "IS-03 signature output '$(out signature is03)'"
grep -qiE '^::error.*signature' "$WORK/is03.log" || fail "IS-03 no ::error:: line for the missing signature"
[[ "$(ref_digest "$HUB_REPO" latest)" == "$A2" ]] || fail "IS-03 latest did not move to the release"
[[ "$(ref_digest "$GHCR_REPO" latest)" == "$A2" ]] || fail "IS-03 GHCR latest did not move to the release"

# ---------------------------------------------------------------------------
# IS-04: REQUIRE_SIGNATURES on: latest holds until the index is signed, then
# promote-docker-latest.sh moves it.
# ---------------------------------------------------------------------------
case_start "IS-04 strict mode holds latest"
A3="$(release 9.9.21 alpine true)"
[[ "$(ref_digest "$HUB_REPO" latest)" == "$A2" ]] || fail "IS-04 HOLD_LATEST=true still moved latest"
run_sign is04a FLAVOR=alpine VERSION=9.9.21 INDEX_DIGEST="$A3" COSIGN_KEY="$WORK/keys/missing.key" REQUIRE_SIGNATURES=true
[[ "$RC" -eq 1 ]] || fail "IS-04a strict failed signing: expected exit 1, got $RC"
[[ "$(ref_digest "$HUB_REPO" latest)" == "$A2" ]] || fail "IS-04a latest moved without a signature"
run_sign is04b FLAVOR=alpine VERSION=9.9.21 INDEX_DIGEST="$A3" REQUIRE_SIGNATURES=true
[[ "$RC" -eq 0 ]] || fail "IS-04b strict signing exited $RC"
set +e
env IMAGE="$HUB" GHCR_IMAGE="$GHCR" FLAVOR=alpine VERSION=9.9.21 INDEX_DIGEST="$A3" bash "$PROMOTE" > "$WORK/is04c.log" 2>&1
RC=$?; set -e
[[ "$RC" -eq 0 ]] || fail "IS-04c promote exited $RC"
[[ "$(ref_digest "$HUB_REPO" latest)" == "$A3" ]] || fail "IS-04c latest not moved after signing"
[[ "$(ref_digest "$GHCR_REPO" latest)" == "$A3" ]] || fail "IS-04c GHCR latest not moved after signing"
set +e
env IMAGE="$HUB" GHCR_IMAGE="$GHCR" FLAVOR=ubi9 VERSION=9.9.9 INDEX_DIGEST="$U1" bash "$PROMOTE" > "$WORK/is04d.log" 2>&1
RC=$?; set -e
[[ "$RC" -eq 0 && "$(ref_digest "$HUB_REPO" latest-ubi9)" == "$U1" ]] || fail "IS-04d ubi9 promote did not move latest-ubi9"
PRE="$(release 9.9.22-rc1 alpine true)"
set +e
env IMAGE="$HUB" GHCR_IMAGE="$GHCR" FLAVOR=alpine VERSION=9.9.22-rc1 INDEX_DIGEST="$PRE" bash "$PROMOTE" > "$WORK/is04e.log" 2>&1
set -e
[[ "$(ref_digest "$HUB_REPO" latest)" == "$A3" ]] || fail "IS-04e a prerelease promote moved latest"

# ---------------------------------------------------------------------------
# IS-17: a promotion that runs late never moves latest back. latest serves
# 9.9.21; the recovery of the older 9.9.20 (repaired, then promoted) leaves it
# on both registries. A tag whose index names no version is moved as before.
# ---------------------------------------------------------------------------
case_start "IS-17 a late promotion of an older release leaves latest alone"
set +e
env IMAGE="$HUB" GHCR_IMAGE="$GHCR" FLAVOR=alpine VERSION=9.9.20 INDEX_DIGEST="$A2" bash "$PROMOTE" > "$WORK/is17a.log" 2>&1
RC=$?; set -e
[[ "$RC" -eq 0 ]] || fail "IS-17a exited $RC: $(tail -2 "$WORK/is17a.log")"
[[ "$(ref_digest "$HUB_REPO" latest)" == "$A3" && "$(ref_digest "$GHCR_REPO" latest)" == "$A3" ]] || fail "IS-17a the recovery of 9.9.20 moved latest back from 9.9.21"
grep -q '^::notice.*newer than 9.9.20' "$WORK/is17a.log" || fail "IS-17a the skipped promotion was not reported"
docker buildx imagetools create -t "$HUB:latest" "$HUB:v9.9.20-amd64" >/dev/null 2>&1
UNVERSIONED="$(ref_digest "$HUB_REPO" latest)"
set +e
env IMAGE="$HUB" GHCR_IMAGE="$GHCR" FLAVOR=alpine VERSION=9.9.21 INDEX_DIGEST="$A3" bash "$PROMOTE" > "$WORK/is17b.log" 2>&1
RC=$?; set -e
[[ "$RC" -eq 0 && "$UNVERSIONED" != "$A3" && "$(ref_digest "$HUB_REPO" latest)" == "$A3" ]] || fail "IS-17b latest on an index without a version was not moved (exit $RC)"

# ---------------------------------------------------------------------------
# IS-19: the guard fails closed. When the current latest cannot be read (a
# registry error, or an answer that is not a manifest) the tag is held and the
# script fails with the recovery step; a tag that does not exist yet is moved.
# ---------------------------------------------------------------------------
case_start "IS-19 latest is held when its current release cannot be read"
REAL_DOCKER="$(command -v docker)"
mkdir -p "$WORK/noread" "$WORK/garbage"
printf '#!/usr/bin/env bash\nif [[ "$*" == *"imagetools inspect --raw"*":latest"* ]]; then echo "ERROR: unexpected status from HEAD request: 500 Internal Server Error" >&2; exit 1; fi\nexec %s "$@"\n' "$REAL_DOCKER" > "$WORK/noread/docker"
printf '#!/usr/bin/env bash\nif [[ "$*" == *"imagetools inspect --raw"*":latest"* ]]; then echo "<html>bad gateway</html>"; exit 0; fi\nexec %s "$@"\n' "$REAL_DOCKER" > "$WORK/garbage/docker"
chmod +x "$WORK/noread/docker" "$WORK/garbage/docker"
docker buildx imagetools create -t "$HUB:latest" "$HUB@$A2" >/dev/null 2>&1
for kind in noread garbage; do
  set +e
  env PATH="$WORK/$kind:$PATH" IMAGE="$HUB" GHCR_IMAGE="$GHCR" FLAVOR=alpine VERSION=9.9.21 INDEX_DIGEST="$A3" bash "$PROMOTE" > "$WORK/is19-$kind.log" 2>&1
  RC=$?; set -e
  [[ "$RC" -ne 0 && "$(ref_digest "$HUB_REPO" latest)" == "$A2" ]] || fail "IS-19 ($kind) latest was moved although its current release could not be read (exit $RC)"
  grep -q '^::error.*held.*Re-run this job' "$WORK/is19-$kind.log" || fail "IS-19 ($kind) the held tag was not reported with its recovery step"
done
docker exec "$REGISTRY_CONTAINER" rm -r "/var/lib/registry/docker/registry/v2/repositories/${HUB_REPO}/_manifests/tags/latest" >/dev/null
set +e
env IMAGE="$HUB" GHCR_IMAGE="$GHCR" FLAVOR=alpine VERSION=9.9.21 INDEX_DIGEST="$A3" bash "$PROMOTE" > "$WORK/is19-absent.log" 2>&1
RC=$?; set -e
[[ "$RC" -eq 0 && "$(ref_digest "$HUB_REPO" latest)" == "$A3" ]] || fail "IS-19 a latest tag that does not exist yet was not created (exit $RC): $(tail -2 "$WORK/is19-absent.log")"

# ---------------------------------------------------------------------------
# IS-18: the strict-mode pin job decides from the branch as it is now. Its
# steps are run, as written in the workflow, in a checkout of the commit that
# started the release run. After a newer release pinned the templates, a late
# run for the older release changes nothing and succeeds; without a newer pin
# it pins its version.
# ---------------------------------------------------------------------------
case_start "IS-18 the strict pin job on a stale checkout"
python3 - "$REPO_ROOT" > "$WORK/pin-steps.sh" <<'PY'
import os, sys, yaml
job = yaml.safe_load(open(os.path.join(sys.argv[1], ".github/workflows/release-pipeline.yml")))["jobs"].get("pin-deploy-templates-signed") or {}
print("set -euo pipefail")
for s in job.get("steps", []):
    if s.get("run"):
        print(s["run"].replace("${{ needs.detect-changes.outputs.transport-version }}", "$PIN_VERSION"))
PY
G=(git -c user.name=t -c user.email=t@example.com)
# pin_fixture <name> <pinned tag>: origin whose templates pin a tag, and the commit of that state.
pin_fixture() {
  local d="$WORK/$1"
  git init -q --bare -b main "$d-origin.git"
  git clone -q "$d-origin.git" "$d-seed" 2>/dev/null
  mkdir -p "$d-seed/.do" "$d-seed/deploy/heroku" "$d-seed/.github/workflows/scripts"
  cp "$SCRIPT_DIR/bump-deploy-image-tags.sh" "$d-seed/.github/workflows/scripts/"
  printf 'services:\n  - image: maximhq/bifrost:%s\n' "$2" > "$d-seed/render.yaml"
  printf 'image:\n  repository: bifrost\n  tag: %s\n' "$2" > "$d-seed/.do/deploy.template.yaml"
  printf 'FROM maximhq/bifrost:%s\n' "$2" > "$d-seed/deploy/heroku/Dockerfile"
  "${G[@]}" -C "$d-seed" add -A; "${G[@]}" -C "$d-seed" commit -qm seed; "${G[@]}" -C "$d-seed" push -q origin HEAD:main
}
# run_pin <name> <version>: the job's steps in a clone that sits on the fixture's first commit.
run_pin() {
  local d="$WORK/$1"
  git clone -q "$d-origin.git" "$d-job" 2>/dev/null
  git -C "$d-job" reset -q --hard "$(git -C "$d-seed" rev-list --max-parents=0 HEAD)"
  set +e
  (cd "$d-job" && env BRANCH=main GITHUB_REF_NAME=main PIN_VERSION="$2" GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com bash "$WORK/pin-steps.sh") > "$WORK/$1.log" 2>&1
  RC=$?; set -e
}
pin_fixture stale v2.8.0
sed -i 's/v2.8.0/v2.9.1/' "$WORK/stale-seed/render.yaml" "$WORK/stale-seed/.do/deploy.template.yaml" "$WORK/stale-seed/deploy/heroku/Dockerfile"
"${G[@]}" -C "$WORK/stale-seed" commit -qam "pins v2.9.1"; "${G[@]}" -C "$WORK/stale-seed" push -q origin HEAD:main
NEWER="$(git -C "$WORK/stale-seed" rev-parse HEAD)"
run_pin stale 2.9.0
[[ "$RC" -eq 0 ]] || fail "IS-18a a late pin run after a newer release exited $RC: $(tail -2 "$WORK/stale.log")"
[[ "$(git --git-dir="$WORK/stale-origin.git" rev-parse main)" == "$NEWER" ]] || fail "IS-18a a late pin run for 2.9.0 pushed over the v2.9.1 pins"
pin_fixture fresh v2.8.0
run_pin fresh 2.9.0
[[ "$RC" -eq 0 ]] && git --git-dir="$WORK/fresh-origin.git" show main:render.yaml | grep -q 'maximhq/bifrost:v2.9.0' || fail "IS-18b a normal strict pin run did not pin v2.9.0 (exit $RC)"

# ---------------------------------------------------------------------------
# IS-20: the two flavors' latest promotions are independent. The promote step
# runs as written in the workflow, under the runner's bash -eo pipefail, with
# a stub promote script. When the Alpine promotion fails, the UBI9 promotion
# still runs and the step fails; when only UBI9 fails, Alpine has moved and
# the step fails; when both succeed, the step succeeds.
# ---------------------------------------------------------------------------
case_start "IS-20 one flavor's failed promotion does not hold the other"
python3 - "$REPO_ROOT" > "$WORK/promote-step.sh" <<'PY'
import os, sys, yaml
jobs = yaml.safe_load(open(os.path.join(sys.argv[1], ".github/workflows/release-pipeline.yml")))["jobs"]
steps = [s["run"] for j in jobs.values() for s in j.get("steps", []) if "promote-docker-latest.sh" in (s.get("run") or "")]
print("\n".join(steps))
PY
mkdir -p "$WORK/promote-stub/.github/workflows/scripts"
printf '#!/usr/bin/env bash\necho "$FLAVOR $INDEX_DIGEST" >> "$PROMOTE_CALLS"\n[[ ",$PROMOTE_FAIL," != *",$FLAVOR,"* ]]\n' > "$WORK/promote-stub/.github/workflows/scripts/promote-docker-latest.sh"
chmod +x "$WORK/promote-stub/.github/workflows/scripts/promote-docker-latest.sh"
# run_promote <name> <failing flavors>: the step with both indexes signed.
run_promote() {
  : > "$WORK/$1.calls"
  set +e
  (cd "$WORK/promote-stub" && env PROMOTE_CALLS="$WORK/$1.calls" PROMOTE_FAIL="$2" VERSION=9.9.40 \
    ALPINE_SIGNATURE=signed ALPINE_DIGEST=sha256:aaaa UBI9_SIGNATURE=signed UBI9_DIGEST=sha256:bbbb \
    bash --noprofile --norc -eo pipefail "$WORK/promote-step.sh") > "$WORK/$1.log" 2>&1
  RC=$?; set -e
}
[[ -s "$WORK/promote-step.sh" ]] || fail "IS-20 no workflow step runs promote-docker-latest.sh"
run_promote is20a alpine
grep -qx 'ubi9 sha256:bbbb' "$WORK/is20a.calls" || fail "IS-20a a failed Alpine promotion kept the UBI9 promotion from running"
[[ "$RC" -ne 0 ]] || fail "IS-20a a failed Alpine promotion was not reported as a failed step"
run_promote is20b ubi9
grep -qx 'alpine sha256:aaaa' "$WORK/is20b.calls" && [[ "$RC" -ne 0 ]] || fail "IS-20b a failed UBI9 promotion was not reported as a failed step (exit $RC)"
run_promote is20c ""
[[ "$RC" -eq 0 && "$(wc -l < "$WORK/is20c.calls")" -eq 2 ]] || fail "IS-20c both promotions succeeding did not give a passing step (exit $RC)"

# ---------------------------------------------------------------------------
# IS-05: repair signs an existing digest and mirrors a missing GHCR copy, and
# refuses a digest that does not belong to the version, flavor or commit.
# ---------------------------------------------------------------------------
case_start "IS-05 repair entry point"
# A release whose GHCR copy and signatures never happened.
A4="$(release 9.9.30 alpine)"
docker exec "$REGISTRY_CONTAINER" rm -r "/var/lib/registry/docker/registry/v2/repositories/${GHCR_REPO}/_manifests/tags/v9.9.30" >/dev/null
run_sign is05a MODE=repair FLAVOR=alpine VERSION=9.9.30 INDEX_DIGEST="$A4"
[[ "$RC" -eq 0 ]] || fail "IS-05a repair exited $RC: $(tail -3 "$WORK/is05a.log")"
[[ "$(ref_digest "$GHCR_REPO" v9.9.30)" == "$A4" ]] || fail "IS-05a GHCR copy not restored by digest"
verifies "$HUB_REPO" "$A4" "$PUB" || fail "IS-05a Docker Hub not signed by repair"
verifies "$GHCR_REPO" "$A4" "$PUB" || fail "IS-05a GHCR not signed by repair"
[[ "$(out ghcr is05a)" == mirrored ]] || fail "IS-05a ghcr output '$(out ghcr is05a)'"
# Wrong version: the 9.9.9 index offered as 9.9.30.
run_sign is05b MODE=repair FLAVOR=alpine VERSION=9.9.30 INDEX_DIGEST="$U1"
[[ "$RC" -eq 4 ]] || fail "IS-05b digest of another release: expected exit 4, got $RC"
verifies "$HUB_REPO" "$U1" "$PUB" && fail "IS-05b signed a digest that is not the version's"
# Wrong flavor: the ubi9 index offered as alpine 9.9.9.
run_sign is05c MODE=repair FLAVOR=alpine VERSION=9.9.9 INDEX_DIGEST="$U1"
[[ "$RC" -eq 4 ]] || fail "IS-05c wrong flavor: expected exit 4, got $RC"
# Wrong commit.
run_sign is05d MODE=repair FLAVOR=ubi9 VERSION=9.9.9 INDEX_DIGEST="$U1" COMMIT=0000000000000000000000000000000000000000
[[ "$RC" -eq 4 ]] || fail "IS-05d wrong commit: expected exit 4, got $RC"
verifies "$HUB_REPO" "$U1" "$PUB" && fail "IS-05d signed a digest built from another commit"
# Sign mode applies the same binding.
run_sign is05e FLAVOR=alpine VERSION=9.9.30 INDEX_DIGEST="$U1"
[[ "$RC" -eq 4 ]] || fail "IS-05e sign mode, digest of another release: expected exit 4, got $RC"
# GHCR tag points elsewhere: conflict, nothing changed.
A5="$(release 9.9.31 alpine)"
docker buildx imagetools create -t "$GHCR:v9.9.31" "$HUB@$A1" >/dev/null 2>&1
run_sign is05f MODE=repair FLAVOR=alpine VERSION=9.9.31 INDEX_DIGEST="$A5"
[[ "$RC" -eq 4 ]] || fail "IS-05f GHCR digest conflict: expected exit 4, got $RC"
[[ "$(ref_digest "$GHCR_REPO" v9.9.31)" == "$A1" ]] || fail "IS-05f GHCR tag was overwritten"

# ---------------------------------------------------------------------------
# IS-12: each registry is reported on its own. With GHCR unreachable while
# signing, Docker Hub is signed, GHCR is reported missing and the overall
# result is missing; strict mode and a repair fail. Once GHCR answers again a
# repair copies and signs it, and only then is the release reported signed.
# ---------------------------------------------------------------------------
case_start "IS-12 per-registry status, GHCR down then back"
A6="$(release 9.9.40 alpine)"
docker exec "$REGISTRY_CONTAINER" rm -r "/var/lib/registry/docker/registry/v2/repositories/${GHCR_REPO}/_manifests/tags/v9.9.40" >/dev/null
DOWN="127.0.0.1:1/ghcr/maximhq/bifrost"
run_sign is12a FLAVOR=alpine VERSION=9.9.40 INDEX_DIGEST="$A6" GHCR_IMAGE="$DOWN"
[[ "$RC" -eq 0 ]] || fail "IS-12a default mode exited $RC"
[[ "$(out signature-dockerhub is12a)" == signed && "$(out signature-ghcr is12a)" == missing && "$(out signature is12a)" == missing ]] \
  || fail "IS-12a outputs: dockerhub '$(out signature-dockerhub is12a)', ghcr '$(out signature-ghcr is12a)', overall '$(out signature is12a)'"
verifies "$HUB_REPO" "$A6" "$PUB" || fail "IS-12a Docker Hub was not signed while GHCR was down"
# The recovery the messages give exists: the copy command, with this release's values, and no entry point that is not there.
grep -qF "docker buildx imagetools create --tag ${DOWN}:v9.9.40 ${HUB}@${A6}" "$WORK/is12a.log" || fail "IS-12a the missing GHCR copy is reported without the command that restores it"
if [[ ! -f "$REPO_ROOT/.github/workflows/docker-image-repair.yml" ]]; then
  grep -rq 'repair entry point' "$SUT" "$WORK/is12a.log" && fail "IS-12a a message names a repair entry point that no workflow provides"
fi
run_sign is12b FLAVOR=alpine VERSION=9.9.40 INDEX_DIGEST="$A6" GHCR_IMAGE="$DOWN" REQUIRE_SIGNATURES=true
[[ "$RC" -eq 1 ]] || fail "IS-12b strict mode with GHCR unsigned: expected exit 1, got $RC"
run_sign is12c MODE=repair FLAVOR=alpine VERSION=9.9.40 INDEX_DIGEST="$A6" GHCR_IMAGE="$DOWN"
[[ "$RC" -eq 1 ]] || fail "IS-12c a repair that left GHCR unsigned: expected exit 1, got $RC"
run_sign is12d MODE=repair FLAVOR=alpine VERSION=9.9.40 INDEX_DIGEST="$A6"
[[ "$RC" -eq 0 && "$(out signature is12d)" == signed && "$(out signature-ghcr is12d)" == signed ]] \
  || fail "IS-12d repair after GHCR came back: exit $RC, overall '$(out signature is12d)', ghcr '$(out signature-ghcr is12d)'"
verifies "$GHCR_REPO" "$A6" "$PUB" || fail "IS-12d GHCR holds no verified signature of its own"

# ---------------------------------------------------------------------------
# IS-13: a GHCR lookup that fails without a definite "not found" is not read
# as an absent tag. The tag here holds another release; the docker wrapper
# makes its lookup fail with a server error. Repair must leave the tag alone.
# ---------------------------------------------------------------------------
case_start "IS-13 indeterminate GHCR lookup leaves the tag alone"
A7="$(release 9.9.41 alpine)"
docker buildx imagetools create -t "$GHCR:v9.9.41" "$HUB@$A1" >/dev/null 2>&1
REAL_DOCKER="$(command -v docker)"
mkdir -p "$WORK/flaky"
cat > "$WORK/flaky/docker" <<WRAP
#!/usr/bin/env bash
if [[ "\$*" == *"imagetools inspect ${GHCR}:v9.9.41"* ]]; then
  echo "ERROR: unexpected status from HEAD request: 500 Internal Server Error" >&2; exit 1
fi
exec "$REAL_DOCKER" "\$@"
WRAP
chmod +x "$WORK/flaky/docker"
run_sign is13 MODE=repair FLAVOR=alpine VERSION=9.9.41 INDEX_DIGEST="$A7" PATH="$WORK/flaky:$(dirname "$COSIGN"):$PATH"
[[ "$(ref_digest "$GHCR_REPO" v9.9.41)" == "$A1" ]] || fail "IS-13 a GHCR tag whose lookup failed was overwritten"
[[ "$RC" -eq 1 && "$(out ghcr is13)" == degraded && "$(out signature-ghcr is13)" == missing ]] \
  || fail "IS-13 exit $RC, ghcr '$(out ghcr is13)', signature-ghcr '$(out signature-ghcr is13)'"
grep -q '^::warning.*cannot read' "$WORK/is13.log" || fail "IS-13 the failed lookup was not reported"
grep -E '^::(error|warning)' "$WORK/is13.log" | grep -v 'only if it does not exist' | grep -q 'imagetools create --tag' && fail "IS-13 a copy is recommended although the GHCR tag could not be read and may hold another digest"
grep -qF "docker buildx imagetools inspect ${GHCR}:v9.9.41" "$WORK/is13.log" || fail "IS-13 the message does not say to read the GHCR tag first"

# ---------------------------------------------------------------------------
# IS-14: the commit is read from the SLSA v0.2 provenance layout too. The
# docker wrapper rewrites the provenance answer into that layout.
# ---------------------------------------------------------------------------
case_start "IS-14 provenance in the SLSA v0.2 layout"
A8="$(release 9.9.42 alpine)"
mkdir -p "$WORK/v02"
cat > "$WORK/v02/docker" <<WRAP
#!/usr/bin/env bash
if [[ "\$*" == *"{{json .Provenance}}"* ]]; then
  "$REAL_DOCKER" "\$@" | python3 -c '
import json, sys
p = json.load(sys.stdin)
for v in p.values():
    meta = v["SLSA"].pop("runDetails")["metadata"]["buildkit_metadata"]
    v["SLSA"]["metadata"] = {"https://mobyproject.org/buildkit@v1#metadata": meta}
print(json.dumps(p))'
  exit
fi
exec "$REAL_DOCKER" "\$@"
WRAP
chmod +x "$WORK/v02/docker"
run_sign is14 FLAVOR=alpine VERSION=9.9.42 INDEX_DIGEST="$A8" PATH="$WORK/v02:$(dirname "$COSIGN"):$PATH"
[[ "$RC" -eq 0 && "$(out signature is14)" == signed ]] || fail "IS-14 exit $RC, signature '$(out signature is14)': $(tail -2 "$WORK/is14.log")"
run_sign is14b FLAVOR=alpine VERSION=9.9.42 INDEX_DIGEST="$A8" PATH="$WORK/v02:$(dirname "$COSIGN"):$PATH" COMMIT=0000000000000000000000000000000000000000
[[ "$RC" -eq 4 ]] || fail "IS-14b v0.2 layout, another commit: expected exit 4, got $RC"

# ---------------------------------------------------------------------------
# IS-16: a registry call that never answers ends at its deadline instead of
# holding the job; the digest cannot be bound, so nothing is signed.
# ---------------------------------------------------------------------------
case_start "IS-16 a hanging registry call ends at its deadline"
mkdir -p "$WORK/hang" "$WORK/fasttimeout"
printf '#!/usr/bin/env bash\nif [[ "$*" == *"imagetools inspect"* ]]; then sleep 90; fi\nexec %s "$@"\n' "$(command -v docker)" > "$WORK/hang/docker"
printf '#!/usr/bin/env bash\nshift\nexec %s 2 "$@"\n' "$(command -v timeout)" > "$WORK/fasttimeout/timeout"
chmod +x "$WORK/hang/docker" "$WORK/fasttimeout/timeout"
SECONDS=0
run_sign is16 FLAVOR=alpine VERSION=9.9.9 INDEX_DIGEST="$A1" PATH="$WORK/fasttimeout:$WORK/hang:$(dirname "$COSIGN"):$PATH"
[[ "$RC" -eq 4 && "$SECONDS" -lt 60 ]] || fail "IS-16 exit $RC after ${SECONDS}s; a hanging registry call was not cut off"

# ---------------------------------------------------------------------------
# IS-15: repair signs what the release run recorded, not what the tag holds
# now. An index put under the version tag after the release is refused, and
# neither it nor anything else is signed.
# ---------------------------------------------------------------------------
case_start "IS-15 an index replaced under the release tag is refused"
A9="$(release 9.9.50 alpine)"
env GITHUB_REPOSITORY=maximhq/bifrost VERSION=9.9.50 FLAVOR=alpine INDEX_DIGEST="$A9" COMMIT="$FIXTURE_COMMIT" \
  bash "$SCRIPT_DIR/release-record.sh" write "$WORK/record-9.9.50.json" >/dev/null
OTHER="$(release 9.9.51 alpine)"
docker buildx imagetools create -t "$HUB:v9.9.50" "$HUB@$OTHER" >/dev/null 2>&1
REPLACED="$(ref_digest "$HUB_REPO" v9.9.50)"
[[ -n "$REPLACED" && "$REPLACED" != "$A9" ]] || fail "IS-15 fixture: the tag was not replaced"
env GITHUB_REPOSITORY=maximhq/bifrost VERSION=9.9.50 FLAVOR=alpine GITHUB_OUTPUT="$WORK/record.out" \
  bash "$SCRIPT_DIR/release-record.sh" load "$WORK/record-9.9.50.json" >/dev/null
RD="$(sed -n 's/^index-digest=//p' "$WORK/record.out")"; RCOMMIT="$(sed -n 's/^commit=//p' "$WORK/record.out")"
run_sign is15 MODE=repair FLAVOR=alpine VERSION=9.9.50 INDEX_DIGEST="$RD" COMMIT="$RCOMMIT"
[[ "$RD" == "$A9" && "$RC" -eq 4 ]] || fail "IS-15 expected the recorded digest and exit 4, got '$RD' and exit $RC"
verifies "$HUB_REPO" "$A9" "$PUB" && fail "IS-15 signed the recorded index although the tag no longer holds it"
verifies "$HUB_REPO" "$REPLACED" "$PUB" && fail "IS-15 signed the index that replaced the release under its tag"

# ---------------------------------------------------------------------------
# IS-06: the skip switch logs its reason and signs nothing.
# ---------------------------------------------------------------------------
case_start "IS-06 skip switch"
A6="$(release 9.9.40 alpine)"
run_sign is06 FLAVOR=alpine VERSION=9.9.40 INDEX_DIGEST="$A6" SKIP_SIGNING="sigstore outage"
[[ "$RC" -eq 0 ]] || fail "IS-06 exited $RC"
grep -q 'signing skipped: sigstore outage' "$WORK/is06.log" || fail "IS-06 reason not logged"
[[ "$(out signature is06)" == skipped ]] || fail "IS-06 output '$(out signature is06)'"
verifies "$HUB_REPO" "$A6" "$PUB" && fail "IS-06 signed despite the skip switch"

# Skipping while signatures are required is a policy conflict: reported, and fatal.
run_sign is06s FLAVOR=alpine VERSION=9.9.9 INDEX_DIGEST="$A1" SKIP_SIGNING="planned rollback" REQUIRE_SIGNATURES=true
[[ "$RC" -eq 1 && "$(out signature is06s)" == skipped ]] || fail "IS-06 skipped signing in strict mode: expected exit 1 and 'skipped', got $RC and '$(out signature is06s)'"
grep -q '^::error.*SKIP_SIGNING is set while REQUIRE_SIGNATURES' "$WORK/is06s.log" || fail "IS-06 the policy conflict was not reported"

# ---------------------------------------------------------------------------
# IS-09 (regression): repair on a release that is already mirrored and signed
# changes nothing: no new signature, same tags, exit 0.
# IS-10 (regression): with signing unavailable (every cosign call fails) and
# the default setting, the release stays as published: the version tag and
# latest hold the release on both registries and the script exits 0.
# IS-11 (regression): a prerelease is signed like a stable release and
# latest stays where it was.
# ---------------------------------------------------------------------------
case_start "IS-09 repair of an already signed release"
R9="$(release 9.9.50 alpine)"
run_sign is09-first FLAVOR=alpine VERSION=9.9.50 INDEX_DIGEST="$R9"
run_sign is09 MODE=repair FLAVOR=alpine VERSION=9.9.50 INDEX_DIGEST="$R9"
[[ "$RC" -eq 0 ]] || fail "IS-09 repair of a signed release exited $RC: $(tail -3 "$WORK/is09.log")"
[[ "$(out signature is09)" == signed ]] || fail "IS-09 signature output '$(out signature is09)'"
[[ "$(sig_count "$HUB_REPO" "$R9")" == 1 ]] || fail "IS-09 Docker Hub has $(sig_count "$HUB_REPO" "$R9") signatures after repair"
[[ "$(sig_count "$GHCR_REPO" "$R9")" == 1 ]] || fail "IS-09 GHCR has $(sig_count "$GHCR_REPO" "$R9") signatures after repair"
[[ "$(ref_digest "$HUB_REPO" v9.9.50)" == "$R9" && "$(ref_digest "$GHCR_REPO" v9.9.50)" == "$R9" ]] || fail "IS-09 repair moved a tag"
[[ "$(out ghcr is09)" == ok ]] || fail "IS-09 ghcr output '$(out ghcr is09)'"

case_start "IS-10 signing unavailable, default setting"
R10="$(release 9.9.51 alpine)"
mkdir -p "$WORK/nocosign"
printf '#!/usr/bin/env bash\necho "cosign: service unavailable" >&2\nexit 1\n' > "$WORK/nocosign/cosign"; chmod +x "$WORK/nocosign/cosign"
run_sign is10 FLAVOR=alpine VERSION=9.9.51 INDEX_DIGEST="$R10" PATH="$WORK/nocosign:$PATH"
[[ "$RC" -eq 0 ]] || fail "IS-10 exited $RC with signing unavailable"
[[ "$(out signature is10)" == missing ]] || fail "IS-10 signature output '$(out signature is10)'"
for repo in "$HUB_REPO" "$GHCR_REPO"; do
  [[ "$(ref_digest "$repo" v9.9.51)" == "$R10" ]] || fail "IS-10 $repo v9.9.51 is not the release"
  [[ "$(ref_digest "$repo" latest)" == "$R10" ]] || fail "IS-10 $repo latest is not the release"
done

case_start "IS-11 prerelease"
L_BEFORE="$(ref_digest "$HUB_REPO" latest)"
P11="$(release 9.9.52-rc1 alpine)"
run_sign is11 FLAVOR=alpine VERSION=9.9.52-rc1 INDEX_DIGEST="$P11"
[[ "$RC" -eq 0 && "$(out signature is11)" == signed ]] || fail "IS-11 prerelease signing: exit $RC, output '$(out signature is11)'"
verifies "$HUB_REPO" "$P11" "$PUB" || fail "IS-11 prerelease index not signed"
[[ "$(ref_digest "$HUB_REPO" latest)" == "$L_BEFORE" ]] || fail "IS-11 a prerelease moved latest"

# ---------------------------------------------------------------------------
# IS-08: workflow and docs wiring.
# ---------------------------------------------------------------------------
case_start "IS-08 workflow and docs wiring"
python3 - "$REPO_ROOT" > "$WORK/is08.log" 2>&1 <<'PY' || fail "IS-08 $(cat "$WORK/is08.log")"
import glob, os, re, sys, yaml
root = sys.argv[1]
wf = yaml.safe_load(open(os.path.join(root, ".github/workflows/release-pipeline.yml")))
jobs = wf["jobs"]
problems = []
def runs(j): return "\n".join(s.get("run") or "" for s in j.get("steps", []))
signers = {n: j for n, j in jobs.items() if "sign-docker-image.sh" in runs(j)}
flavors = set()
for n, j in signers.items():
    if (j.get("permissions") or {}).get("id-token") != "write":
        problems.append(f"{n}: runs sign-docker-image.sh without id-token: write")
    t = yaml.safe_dump(j)
    flavors |= {f for f in ("alpine", "ubi9") if f in t}
    harden = next((s for s in j.get("steps", []) if "harden-runner" in (s.get("uses") or "")), {})
    allowed = set((harden.get("with") or {}).get("allowed-endpoints", "").split())
    for host in ("fulcio.sigstore.dev:443", "rekor.sigstore.dev:443", "tuf-repo-cdn.sigstore.dev:443"):
        if host not in allowed:
            problems.append(f"{n} does not allow {host}")
    if "REQUIRE_SIGNATURES" not in t or "SKIP_SIGNING" not in t:
        problems.append(f"{n} does not pass REQUIRE_SIGNATURES and the skip variable")
    for s in j.get("steps", []):
        u = s.get("uses") or ""
        if u and not re.match(r"^[^@]+@[0-9a-f]{40}$", u.split()[0]):
            problems.append(f"{n}: action not pinned by SHA: {u}")
if flavors != {"alpine", "ubi9"}:
    problems.append(f"signing jobs cover flavors {sorted(flavors)}, need alpine and ubi9")
for n in ("docker-manifest", "docker-manifest-ubi9", "docker-build-amd64", "docker-build-arm64",
          "docker-build-ubi9-amd64", "docker-build-ubi9-arm64", "pin-deploy-templates"):
    if (jobs[n].get("permissions") or {}).get("id-token"):
        problems.append(f"{n} gained id-token")
for n in signers:
    if not isinstance(jobs[n].get("timeout-minutes"), int):
        problems.append(f"{n}: no timeout-minutes")
    for st in jobs[n].get("steps", []):
        if "${{" in (st.get("run") or ""):
            problems.append(f"{n}: step '{st.get('name')}' pastes an expression into its script instead of passing it through env")
for n in ("docker-manifest", "docker-manifest-ubi9"):
    t = yaml.safe_dump(jobs[n])
    if "HOLD_LATEST" not in t or "REQUIRE_SIGNATURES" not in t:
        problems.append(f"{n}: HOLD_LATEST is not set from vars.REQUIRE_SIGNATURES")
promoters = [n for n, j in jobs.items() if "promote-docker-latest.sh" in runs(j)]
if not promoters:
    problems.append("no job runs promote-docker-latest.sh")
for n in promoters:
    cond = str(jobs[n].get("if", ""))
    if "REQUIRE_SIGNATURES" not in cond:
        problems.append(f"{n}: promote runs without checking REQUIRE_SIGNATURES")
# The deploy pins never wait on a signing job in the default mode; strict mode
# has its own job that does. Both conditions are evaluated for a signer that
# timed out (no outputs) and for one that signed.
pin, strict = jobs["pin-deploy-templates"], jobs.get("pin-deploy-templates-signed") or {}
if set(signers) & set(pin.get("needs") or []):
    problems.append("pin-deploy-templates waits on a signing job, so a stuck signer delays the pins in the default mode")
if "docker-sign" not in (strict.get("needs") or []):
    problems.append("no pin-deploy-templates-signed job waits on docker-sign for strict mode")
elif [s.get("run") for s in strict["steps"] if s.get("run")][-1:] != [s.get("run") for s in pin["steps"] if s.get("run")][-1:] \
        or not any("git pull --ff-only origin" in (s.get("run") or "") for s in strict["steps"][:-1]):
    problems.append("pin-deploy-templates-signed does not move to the branch tip and then run the same pin step")
def holds(cond, strict_mode, signature):
    ctx = {"vars.REQUIRE_SIGNATURES": "true" if strict_mode else "", "needs.docker-sign.outputs.signature": signature,
           "needs.docker-sign.result": "success" if signature else "failure",
           "needs.check-skip.outputs.should-skip": "false", "needs.detect-changes.outputs.docker-needs-release": "true"}
    expr = re.sub(r"(needs|vars)\.[\w.-]+", lambda m: repr(ctx.get(m.group(0), "success")), str(cond))
    return not eval(expr.replace("always()", "True").replace("&&", " and ").replace("||", " or "))
for strict_mode, signature, want_pin, want_strict in ((False, "", True, False), (False, "signed", True, False),
                                                      (True, "", False, False), (True, "skipped", False, False), (True, "signed", False, True)):
    got = (not holds(pin.get("if"), strict_mode, signature), bool(strict) and not holds(strict.get("if"), strict_mode, signature))
    if got != (want_pin, want_strict):
        problems.append(f"REQUIRE_SIGNATURES={strict_mode}, docker-sign signature '{signature}': pin jobs run {got}, want {(want_pin, want_strict)}")
for n in promoters + ["pin-deploy-templates-signed"]:
    if not isinstance((jobs.get(n) or {}).get("timeout-minutes"), int):
        problems.append(f"{n}: no timeout-minutes")
rtext = open(os.path.join(root, ".github/workflows/docker-image-repair.yml")).read()
if "sign-docker-image.sh" not in rtext or "MODE: repair" not in rtext:
    problems.append("docker-image-repair.yml does not run sign-docker-image.sh in repair mode")
rw = yaml.safe_load(open(os.path.join(root, ".github/workflows/docker-image-repair.yml")))
if any(not isinstance(j.get("timeout-minutes"), int) for j in rw["jobs"].values()):
    problems.append("docker-image-repair.yml: a job has no timeout-minutes")
doc_text = open(os.path.join(root, "docs/deployment-guides/verify-a-release.mdx")).read()
for want in ("REQUIRE_SIGNATURES", "SKIP_SIGNING", "does not move `latest`", "re-run the failed `docker-sign` job"):
    if want not in doc_text:
        problems.append(f"the docs do not explain strict mode and its recovery: missing '{want}'")
docs = os.path.join(root, "docs/deployment-guides/verify-a-release.mdx")
if not os.path.exists(docs):
    problems.append("docs/deployment-guides/verify-a-release.mdx does not exist")
elif "Only releases run from `main` are signed" not in open(docs).read():
    problems.append("the docs do not say that a release dispatched from another branch is unsigned")
elif ".sig" not in open(docs).read() or "first signed release" not in open(docs).read():
    problems.append("the docs do not name the first signed release or the sha256-<digest>.sig tags")
else:
    t = open(docs).read()
    for want in ("cosign verify", "--certificate-oidc-issuer https://token.actions.githubusercontent.com",
                 "https://github.com/maximhq/bifrost/.github/workflows/release-pipeline.yml@refs/heads/main",
                 "maximhq/bifrost", "ubi9"):
        if want not in t:
            problems.append(f"verify-a-release docs lack: {want}")
if "deployment-guides/verify-a-release" not in open(os.path.join(root, "docs/docs.json")).read():
    problems.append("docs/docs.json has no deployment-guides/verify-a-release entry")
wl = yaml.safe_load(open(os.path.join(root, ".github/workflows/workflow-lint.yml")))
body = "\n".join(s.get("run") or "" for s in (wl["jobs"].get("release-script-tests") or {}).get("steps", []))
if "sign-docker-image.test.sh" not in body:
    problems.append("release-script-tests does not run sign-docker-image.test.sh")
if problems:
    print("\n".join(problems)); sys.exit(1)
PY

finish sign-docker-image.test.sh
