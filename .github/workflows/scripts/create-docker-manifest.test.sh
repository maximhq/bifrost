#!/usr/bin/env bash
set -euo pipefail

# Tests for create-docker-manifest.sh and create-docker-manifest-ubi9.sh, which
# assemble the multi-arch index of a release from the two per-arch builds.
#
# Runs against a local registry:2 with tiny FROM-scratch images built by Buildx
# with an SBOM and provenance, as the release build jobs push them. One
# registry plays both Docker Hub (<reg>/maximhq/bifrost) and GHCR
# (<reg>/ghcr/maximhq/bifrost).
#
# Needs: docker with buildx (docker-container driver), curl, python3.
#
# Interface under test:
#   create-docker-manifest.sh      <version> <amd64-digest> <arm64-digest>
#   create-docker-manifest-ubi9.sh <version> <amd64-digest> <arm64-digest>
#     The digests are the build jobs' `digest` outputs (what the per-arch tags
#     point at). The index is made with `docker buildx imagetools create`, so
#     attestation manifests stay attached.
#   Env:
#     IMAGE       default docker.io/maximhq/bifrost
#     GHCR_IMAGE  default ghcr.io/<lower-case GITHUB_REPOSITORY>; no GHCR copy
#                 when neither is set (as today)
#     HOLD_LATEST "true": do not move latest / latest-ubi9 (used by image signing)
#     GITHUB_OUTPUT receives index-digest=<sha256:...> and ghcr=ok|degraded|skipped
#   Tags: v<V> and, for stable versions, latest (alpine); v<V>-ubi9 and
#   latest-ubi9 (ubi9). The GHCR tags are copies of the Docker Hub index by
#   digest. A GHCR failure leaves exit 0, ghcr=degraded and a ::warning:: line;
#   a Docker Hub failure fails the script. A missing or malformed digest, or a
#   digest whose image is not the expected architecture, fails with exit 1
#   before any tag is written.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
# shellcheck source=release-test-lib.sh
source "$SCRIPT_DIR/release-test-lib.sh"
# shellcheck source=release-image-fixtures.sh
source "$SCRIPT_DIR/release-image-fixtures.sh"

WORK="$(mktemp -d)"
trap 'stop_builder; stop_registry; rm -rf "${WORK:?}"' EXIT
command -v docker >/dev/null || { echo "FAIL: docker not found" >&2; exit 1; }
docker buildx version >/dev/null 2>&1 || { echo "FAIL: docker buildx not available" >&2; exit 1; }

start_registry
start_builder
HUB_REPO="maximhq/bifrost"; GHCR_REPO="ghcr/maximhq/bifrost"
HUB="${REGISTRY}/${HUB_REPO}"; GHCR="${REGISTRY}/${GHCR_REPO}"

# Guard: the scripts must take their registries from the environment, or this
# test would point them at the real Docker Hub and GHCR.
for s in create-docker-manifest.sh create-docker-manifest-ubi9.sh; do
  grep -q 'IMAGE:-' "$SCRIPT_DIR/$s" || fail "$s does not read IMAGE from the environment; not running it"
done
SAFE=$FAILED

# run_manifest <script> <name> <args...> with env from MANIFEST_ENV.
run_manifest() {
  local script="$1" name="$2"; shift 2
  : > "$WORK/$name.out"
  set +e
  if [[ "$SAFE" -eq 0 ]]; then
    env -u GITHUB_REPOSITORY IMAGE="$HUB" GHCR_IMAGE="$GHCR" GITHUB_OUTPUT="$WORK/$name.out" "${MANIFEST_ENV[@]}" \
      bash "$SCRIPT_DIR/$script" "$@" > "$WORK/$name.log" 2>&1
    RC=$?
  else
    RC=99
  fi
  set -e
}
out() { sed -n "s/^$1=//p" "$WORK/$2.out" 2>/dev/null | tail -1; }
MANIFEST_ENV=()

# Per-arch builds, as the four build jobs push them.
A_AMD="$(build_fixture "$HUB" v9.9.9-amd64 linux/amd64 alpine)"
A_ARM="$(build_fixture "$HUB" v9.9.9-arm64 linux/arm64 alpine)"
U_AMD="$(build_fixture "$HUB" v9.9.9-ubi9-amd64 linux/amd64 ubi9)"
U_ARM="$(build_fixture "$HUB" v9.9.9-ubi9-arm64 linux/arm64 ubi9)"

# ---------------------------------------------------------------------------
# IM-01 / IM-02: the index of each flavor holds both platforms, each with its
# SBOM and provenance bound to the right image. Today the script assembles the
# index from the runnable child digests with `docker manifest create`, which
# drops the attestation manifests.
# ---------------------------------------------------------------------------
case_start "IM-01 alpine index keeps SBOM and provenance per platform"
run_manifest create-docker-manifest.sh im01 9.9.9 "$A_AMD" "$A_ARM"
[[ "$RC" -eq 0 ]] || fail "IM-01 exited $RC: $(tail -3 "$WORK/im01.log")"
P="$(check_index "$HUB_REPO" v9.9.9 "$FIXTURE_COMMIT")"
[[ -z "$P" ]] || fail "IM-01 $(echo "$P" | paste -sd ';')"
[[ "$(out index-digest im01)" == "$(ref_digest "$HUB_REPO" v9.9.9)" ]] || fail "IM-01 index-digest output '$(out index-digest im01)' is not the v9.9.9 digest"
[[ "$(raw_manifest "$HUB_REPO" v9.9.9 | python3 -c 'import json, sys; print((json.load(sys.stdin).get("annotations") or {}).get("org.opencontainers.image.version", ""))')" == 9.9.9 ]] \
  || fail "IM-01 the index does not name its release version"

case_start "IM-02 ubi9 index keeps SBOM and provenance per platform"
run_manifest create-docker-manifest-ubi9.sh im02 9.9.9 "$U_AMD" "$U_ARM"
[[ "$RC" -eq 0 ]] || fail "IM-02 exited $RC: $(tail -3 "$WORK/im02.log")"
P="$(check_index "$HUB_REPO" v9.9.9-ubi9 "$FIXTURE_COMMIT")"
[[ -z "$P" ]] || fail "IM-02 $(echo "$P" | paste -sd ';')"

# ---------------------------------------------------------------------------
# IM-03 (regression): latest and latest-ubi9 follow stable versions only.
# ---------------------------------------------------------------------------
case_start "IM-03 latest follows stable releases only"
[[ -n "$(ref_digest "$HUB_REPO" latest)" && "$(ref_digest "$HUB_REPO" latest)" == "$(ref_digest "$HUB_REPO" v9.9.9)" ]] || fail "IM-03 latest is not v9.9.9"
[[ -n "$(ref_digest "$HUB_REPO" latest-ubi9)" && "$(ref_digest "$HUB_REPO" latest-ubi9)" == "$(ref_digest "$HUB_REPO" v9.9.9-ubi9)" ]] || fail "IM-03 latest-ubi9 is not v9.9.9-ubi9"
R_AMD="$(build_fixture "$HUB" v9.9.10-rc1-amd64 linux/amd64 alpine)"
R_ARM="$(build_fixture "$HUB" v9.9.10-rc1-arm64 linux/arm64 alpine)"
BEFORE="$(ref_digest "$HUB_REPO" latest)"
run_manifest create-docker-manifest.sh im03 9.9.10-rc1 "$R_AMD" "$R_ARM"
[[ "$RC" -eq 0 ]] || fail "IM-03 prerelease exited $RC"
[[ -n "$(ref_digest "$HUB_REPO" v9.9.10-rc1)" ]] || fail "IM-03 prerelease tag missing"
[[ "$(ref_digest "$HUB_REPO" latest)" == "$BEFORE" ]] || fail "IM-03 a prerelease moved latest"

# ---------------------------------------------------------------------------
# IM-04: GHCR holds the same index, by digest, for every tag.
# ---------------------------------------------------------------------------
case_start "IM-04 GHCR index digest equals the Docker Hub index digest"
for t in v9.9.9 latest v9.9.9-ubi9 latest-ubi9; do
  h="$(ref_digest "$HUB_REPO" "$t")"; g="$(ref_digest "$GHCR_REPO" "$t")"
  [[ -n "$g" && "$g" == "$h" ]] || fail "IM-04 $t: GHCR '$g' differs from Docker Hub '$h'"
done
[[ "$(out ghcr im01)" == ok ]] || fail "IM-04 ghcr output is '$(out ghcr im01)'"

# ---------------------------------------------------------------------------
# IM-05: a GHCR failure is a visible degraded result, not a hidden one and not
# a failed release.
# ---------------------------------------------------------------------------
case_start "IM-05 GHCR failure is reported as degraded"
D_AMD="$(build_fixture "$HUB" v9.9.11-amd64 linux/amd64 alpine)"
D_ARM="$(build_fixture "$HUB" v9.9.11-arm64 linux/arm64 alpine)"
set +e
env -u GITHUB_REPOSITORY IMAGE="$HUB" GHCR_IMAGE="127.0.0.1:1/ghcr/maximhq/bifrost" GITHUB_OUTPUT="$WORK/im05.out" \
  bash "$SCRIPT_DIR/create-docker-manifest.sh" 9.9.11 "$D_AMD" "$D_ARM" > "$WORK/im05.log" 2>&1
RC=$?; set -e
[[ "$SAFE" -eq 0 ]] || RC=99
[[ "$RC" -eq 0 ]] || fail "IM-05 GHCR failure failed the release (exit $RC)"
[[ -n "$(ref_digest "$HUB_REPO" v9.9.11)" ]] || fail "IM-05 Docker Hub tag missing"
[[ "$(out ghcr im05)" == degraded ]] || fail "IM-05 ghcr output is '$(out ghcr im05)'"
grep -q '^::warning' "$WORK/im05.log" || fail "IM-05 no ::warning:: line"

# ---------------------------------------------------------------------------
# IM-06: digests are checked before any tag is written.
# ---------------------------------------------------------------------------
case_start "IM-06 swapped, missing and malformed digests are refused"
X_AMD="$(build_fixture "$HUB" v9.9.12-amd64 linux/amd64 alpine)"
X_ARM="$(build_fixture "$HUB" v9.9.12-arm64 linux/arm64 alpine)"
run_manifest create-docker-manifest.sh im06a 9.9.12 "$X_ARM" "$X_AMD"
[[ "$RC" -eq 1 ]] || fail "IM-06a swapped digests: expected exit 1, got $RC"
[[ -z "$(ref_digest "$HUB_REPO" v9.9.12)" ]] || fail "IM-06a a tag was written from swapped digests"
run_manifest create-docker-manifest.sh im06b 9.9.12
[[ "$RC" -eq 1 ]] || fail "IM-06b version only: expected exit 1, got $RC"
run_manifest create-docker-manifest.sh im06c 9.9.12 "sha256:abc" "$X_ARM"
[[ "$RC" -eq 1 ]] || fail "IM-06c malformed digest: expected exit 1, got $RC"
run_manifest create-docker-manifest-ubi9.sh im06d 9.9.12 "$X_AMD"
[[ "$RC" -eq 1 ]] || fail "IM-06d ubi9 with one digest: expected exit 1, got $RC"
[[ -z "$(ref_digest "$HUB_REPO" v9.9.12-ubi9)" ]] || fail "IM-06d a ubi9 tag was written"
# An empty version with two valid digests: no bare "v" tag, latest stays.
LATEST_BEFORE="$(ref_digest "$HUB_REPO" latest)"
run_manifest create-docker-manifest.sh im06e "" "$X_AMD" "$X_ARM"
[[ "$RC" -eq 1 ]] || fail "IM-06e empty version: expected exit 1, got $RC"
[[ -z "$(ref_digest "$HUB_REPO" v)" && "$(ref_digest "$HUB_REPO" latest)" == "$LATEST_BEFORE" ]] || fail "IM-06e an empty version wrote the tag 'v' or moved latest"
run_manifest create-docker-manifest-ubi9.sh im06f "../x" "$X_AMD" "$X_ARM"
[[ "$RC" -eq 1 ]] || fail "IM-06f a version that is not a version: expected exit 1, got $RC"

# ---------------------------------------------------------------------------
# IM-08 (regression): re-running the manifest job of a release gives the same
# index digest and version tags on both registries and, for a stable version,
# points latest at that release again, as every stable run does.
# HOLD_LATEST=false, the value the release workflow passes unless signatures
# are required, moves latest as an unset HOLD_LATEST does.
# ---------------------------------------------------------------------------
case_start "IM-08 manifest rerun and HOLD_LATEST=false"
BEFORE_V="$(ref_digest "$HUB_REPO" v9.9.9)"; BEFORE_G="$(ref_digest "$GHCR_REPO" v9.9.9)"
MANIFEST_ENV=(HOLD_LATEST=false)
run_manifest create-docker-manifest.sh im08a 9.9.9 "$A_AMD" "$A_ARM"
MANIFEST_ENV=()
[[ "$RC" -eq 0 ]] || fail "IM-08a rerun exited $RC: $(tail -3 "$WORK/im08a.log")"
[[ -n "$BEFORE_V" && "$(ref_digest "$HUB_REPO" v9.9.9)" == "$BEFORE_V" ]] || fail "IM-08a rerun changed the v9.9.9 index"
[[ "$(ref_digest "$GHCR_REPO" v9.9.9)" == "$BEFORE_G" ]] || fail "IM-08a rerun changed the GHCR v9.9.9 index"
[[ "$(out index-digest im08a)" == "$BEFORE_V" ]] || fail "IM-08a rerun reported index-digest '$(out index-digest im08a)'"
[[ "$(ref_digest "$HUB_REPO" latest)" == "$BEFORE_V" && "$(ref_digest "$GHCR_REPO" latest)" == "$BEFORE_V" ]] || fail "IM-08a a stable rerun did not point latest at its release"
N_AMD="$(build_fixture "$HUB" v9.9.13-amd64 linux/amd64 alpine)"
N_ARM="$(build_fixture "$HUB" v9.9.13-arm64 linux/arm64 alpine)"
MANIFEST_ENV=(HOLD_LATEST=false)
run_manifest create-docker-manifest.sh im08b 9.9.13 "$N_AMD" "$N_ARM"
MANIFEST_ENV=()
[[ "$RC" -eq 0 ]] || fail "IM-08b exited $RC"
[[ -n "$(ref_digest "$HUB_REPO" v9.9.13)" && "$(ref_digest "$HUB_REPO" latest)" == "$(ref_digest "$HUB_REPO" v9.9.13)" ]] || fail "IM-08b HOLD_LATEST=false did not move latest"
[[ "$(ref_digest "$GHCR_REPO" latest)" == "$(ref_digest "$HUB_REPO" v9.9.13)" ]] || fail "IM-08b HOLD_LATEST=false did not move GHCR latest"

# ---------------------------------------------------------------------------
# IM-09: an empty build digest is resolved from the per-arch tag, with a
# warning, so a build action that reports no digest still gets its index.
# ---------------------------------------------------------------------------
case_start "IM-09 empty build digest falls back to the per-arch tag"
E_AMD="$(build_fixture "$HUB" v9.9.14-amd64 linux/amd64 alpine)"
E_ARM="$(build_fixture "$HUB" v9.9.14-arm64 linux/arm64 alpine)"
run_manifest create-docker-manifest.sh im09 9.9.14 "" "$E_ARM"
[[ "$RC" -eq 0 ]] || fail "IM-09 exited $RC: $(tail -3 "$WORK/im09.log")"
grep -q '^::warning.*amd64 build job gave no digest' "$WORK/im09.log" || fail "IM-09 no warning naming the build job"
P="$(check_index "$HUB_REPO" v9.9.14 "$FIXTURE_COMMIT")"
[[ -z "$P" ]] || fail "IM-09 $(echo "$P" | paste -sd ';')"
run_manifest create-docker-manifest.sh im09b 9.9.15 "" ""
[[ "$RC" -ne 0 && -z "$(ref_digest "$HUB_REPO" v9.9.15)" ]] || fail "IM-09b empty digests with no per-arch tags: expected a failure and no tag (exit $RC)"

# ---------------------------------------------------------------------------
# IM-10: another writer moves the version tag right after this run creates its
# index. The script reports no index digest, copies nothing to GHCR, leaves
# latest where it was and fails.
# The docker wrapper performs that second write after the script's own create.
# ---------------------------------------------------------------------------
case_start "IM-10 a version tag moved by another writer is refused"
M_AMD="$(build_fixture "$HUB" v9.9.16-amd64 linux/amd64 alpine)"
M_ARM="$(build_fixture "$HUB" v9.9.16-arm64 linux/arm64 alpine)"
REAL_DOCKER="$(command -v docker)"
mkdir -p "$WORK/race"
cat > "$WORK/race/docker" <<WRAP
#!/usr/bin/env bash
"$REAL_DOCKER" "\$@" || exit \$?
if [[ "\$*" == *"imagetools create"*"${HUB}:v9.9.16"*"@${M_AMD}"* ]]; then
  "$REAL_DOCKER" buildx imagetools create --tag "${HUB}:v9.9.16" "${HUB}@${A_AMD}" >/dev/null 2>&1
fi
WRAP
chmod +x "$WORK/race/docker"
LATEST_HUB="$(ref_digest "$HUB_REPO" latest)"; LATEST_GHCR="$(ref_digest "$GHCR_REPO" latest)"
MANIFEST_ENV=(PATH="$WORK/race:$PATH")
run_manifest create-docker-manifest.sh im10 9.9.16 "$M_AMD" "$M_ARM"
MANIFEST_ENV=()
[[ "$RC" -eq 1 ]] || fail "IM-10 expected exit 1, got $RC: $(tail -2 "$WORK/im10.log")"
grep -q '^::error.*another writer moved the tag' "$WORK/im10.log" || fail "IM-10 the refusal does not say the tag moved"
[[ -z "$(out index-digest im10)" ]] || fail "IM-10 reported index-digest '$(out index-digest im10)' for a tag it does not own"
[[ -z "$(ref_digest "$GHCR_REPO" v9.9.16)" ]] || fail "IM-10 copied the moved tag to GHCR"
[[ -n "$LATEST_HUB" && "$(ref_digest "$HUB_REPO" latest)" == "$LATEST_HUB" ]] || fail "IM-10 latest moved to '$(ref_digest "$HUB_REPO" latest)' although the version tag check failed"
[[ "$(ref_digest "$GHCR_REPO" latest)" == "$LATEST_GHCR" ]] || fail "IM-10 GHCR latest moved although the version tag check failed"

# ---------------------------------------------------------------------------
# IM-07: release-pipeline.yml wiring.
# ---------------------------------------------------------------------------
case_start "IM-07 release pipeline wiring"
python3 - "$REPO_ROOT" > "$WORK/im07.log" 2>&1 <<'PY' || fail "IM-07 $(cat "$WORK/im07.log")"
import os, re, sys, yaml
root = sys.argv[1]
wf = yaml.safe_load(open(os.path.join(root, ".github/workflows/release-pipeline.yml")))
jobs = wf["jobs"]
problems = []
builds = {"docker-build-amd64": "amd64", "docker-build-arm64": "arm64",
          "docker-build-ubi9-amd64": "ubi9-amd64", "docker-build-ubi9-arm64": "ubi9-arm64"}
for name, suffix in builds.items():
    j = jobs[name]
    steps = j["steps"]
    build = next((s for s in steps if "docker-build-push-action" in (s.get("uses") or "")), None)
    if build is None:
        problems.append(f"{name}: no build step"); continue
    w = build.get("with") or {}
    if str(w.get("sbom")).lower() != "true":
        problems.append(f"{name}: sbom is not true")
    if str(w.get("provenance", "")).lower() == "false":
        problems.append(f"{name}: provenance turned off")
    sid = build.get("id")
    want = f"steps.{sid}.outputs.digest" if sid else None
    if not sid or want not in str((j.get("outputs") or {}).get("digest", "")):
        problems.append(f"{name}: job output 'digest' is not the build step's digest")
    # Regression: per-arch tags and their GHCR copies are still published.
    text = yaml.safe_dump(steps)
    if f"v${{VERSION}}-{suffix}" not in text:
        problems.append(f"{name}: per-arch tag v${{VERSION}}-{suffix} changed")
    if not any("Mirror" in (s.get("name") or "") and "imagetools create" in (s.get("run") or "") for s in steps):
        problems.append(f"{name}: per-arch GHCR mirror step removed")
for name, script, a, b in (("docker-manifest", "create-docker-manifest.sh", "docker-build-amd64", "docker-build-arm64"),
                           ("docker-manifest-ubi9", "create-docker-manifest-ubi9.sh", "docker-build-ubi9-amd64", "docker-build-ubi9-arm64")):
    steps = jobs[name]["steps"]
    if not any("setup-buildx-action" in (s.get("uses") or "") for s in steps):
        problems.append(f"{name}: Buildx is not set up")
    run = "\n".join(s.get("run") or "" for s in steps)
    if script not in run or f"needs.{a}.outputs.digest" not in run or f"needs.{b}.outputs.digest" not in run:
        problems.append(f"{name}: {script} is not called with both build digests")
    for s in steps:
        u = s.get("uses") or ""
        if u and not re.match(r"^[^@]+@[0-9a-f]{40}$", u.split()[0]):
            problems.append(f"{name}: action not pinned by SHA: {u}")
for script in ("create-docker-manifest.sh", "create-docker-manifest-ubi9.sh"):
    t = open(os.path.join(root, ".github/workflows/scripts", script)).read()
    if "docker manifest create" in t:
        problems.append(f"{script}: still uses docker manifest create")
    if re.search(r"\)\s*\|\|\s*echo", t):
        problems.append(f"{script}: GHCR block still hides failures in a subshell left of ||")
wl = yaml.safe_load(open(os.path.join(root, ".github/workflows/workflow-lint.yml")))
job = wl["jobs"].get("release-script-tests") or {}
body = "\n".join(s.get("run") or "" for s in job.get("steps", []))
if "create-docker-manifest.test.sh" not in body:
    problems.append("release-script-tests does not run create-docker-manifest.test.sh")
harden = next((s for s in job.get("steps", []) if "harden-runner" in (s.get("uses") or "")), {})
allowed = set((harden.get("with") or {}).get("allowed-endpoints", "").split())
for host in ("registry-1.docker.io:443", "auth.docker.io:443", "production.cloudflare.docker.com:443"):
    if host not in allowed:
        problems.append(f"release-script-tests does not allow {host} (registry:2 and BuildKit images)")
if problems:
    print("\n".join(problems)); sys.exit(1)
PY

finish create-docker-manifest.test.sh
