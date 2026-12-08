#!/usr/bin/env bash
set -euo pipefail

# Tests for release-manifest.sh, which builds, signs, uploads and verifies the
# signed manifest of a release's binaries, and for the gateway release wiring
# around it (release-bifrost-http-finalize.sh and revert-latest.sh keep the
# manifest and its bundle in step with the binaries on `latest`).
#
# Throwaway cosign key pair (no Fulcio, no Rekor), an `aws` stub over a local
# directory, a `gh` stub, fake binaries with real executable headers.
#
# Needs: cosign (COSIGN_BIN), git, python3 + PyYAML.
#
# Interface under test (release-manifest.sh):
#   build  --product <bifrost-http|bifrost|bifrost-migration-cli> --version <V>
#          --out <manifest.json> [--platforms "<os/arch ...>"] [--verify-binaries]
#          <dist dir>...
#     Reads every <os>/<arch>/<name>.sha256 under the dist dirs (the build
#     jobs' artifacts). Default platform set for every product:
#     darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 windows/amd64.
#     Binary name: the product name, plus .exe on windows.
#     Exit 2, naming the platform, when a platform is missing, outside the set,
#     present twice, or its checksum file names another binary; with
#     --verify-binaries also when a binary's bytes differ from its .sha256 or
#     its executable header is for another OS or architecture. Nothing is
#     written on exit 2.
#     Output, byte-stable for the same input (indent 2, sorted keys, final
#     newline): {"schema": 1, "product": .., "version": .., "files": [{"os",
#     "arch", "name", "path": "<os>/<arch>/<name>", "sha256"}, ...]} sorted by path.
#   sign   <manifest.json>
#     Writes <manifest.json>.sigstore.json. COSIGN_KEY/COSIGN_PASSWORD: key
#     signing with --tlog-upload=false (tests); unset: keyless. SKIP_SIGNING,
#     REQUIRE_SIGNATURES and GITHUB_OUTPUT (signature=signed|missing|skipped)
#     as for the other signers: a failure prints a ::error:: line and exits 0
#     unless REQUIRE_SIGNATURES is true.
#   upload --manifest <manifest.json> --dest <s3 prefix/> [--also <s3 prefix/>]
#     Uploads the manifest as release-manifest.json and its bundle, when
#     present, as release-manifest.json.sigstore.json to each prefix with
#     `aws s3 cp` (R2_ENDPOINT, R2_AWS_PROFILE as the other R2 scripts). A
#     missing or failed bundle upload is a missing signature (reported, exit 0
#     unless REQUIRE_SIGNATURES is true); a failed manifest upload likewise.
#   verify --manifest <manifest.json> --bundle <bundle> [--dist <dir>]
#     COSIGN_PUB: key verification (tests); unset: keyless identity of the
#     release workflow. With --dist, every listed file's SHA-256 must match.
#     Exit 0 when everything verifies, 1 otherwise.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
SUT="$SCRIPT_DIR/release-manifest.sh"
# shellcheck source=release-test-lib.sh
source "$SCRIPT_DIR/release-test-lib.sh"
# shellcheck source=release-binary-fixtures.sh
source "$SCRIPT_DIR/release-binary-fixtures.sh"

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT
require_tool COSIGN cosign COSIGN_BIN
cosign_offline
mkdir -p "$WORK/keys/good" "$WORK/keys/other"
(cd "$WORK/keys/good" && COSIGN_PASSWORD=test "$COSIGN" generate-key-pair >/dev/null 2>&1)
(cd "$WORK/keys/other" && COSIGN_PASSWORD=test "$COSIGN" generate-key-pair >/dev/null 2>&1)
KEY="$WORK/keys/good/cosign.key"; PUB="$WORK/keys/good/cosign.pub"; OTHER_PUB="$WORK/keys/other/cosign.pub"
make_aws_stub "$WORK/aws"
S3="$AWS_STUB_ROOT/s3/bucket"

[[ -f "$SUT" ]] || fail "release-manifest.sh does not exist at $SUT"

# rm_run <name> <args...>: runs the script with the stubs and test keys.
rm_run() {
  local name="$1"; shift
  : > "$WORK/$name.out"
  set +e
  env PATH="$AWS_STUB_ROOT/bin:$(dirname "$COSIGN"):$PATH" COSIGN_KEY="$KEY" COSIGN_PASSWORD=test COSIGN_PUB="$PUB" \
    R2_ENDPOINT=https://r2.invalid R2_BUCKET=bucket GITHUB_OUTPUT="$WORK/$name.out" "${RM_ENV[@]}" \
    bash "$SUT" "$@" > "$WORK/$name.log" 2>&1
  RC=$?
  set -e
}
RM_ENV=()
out() { sed -n "s/^$1=//p" "$WORK/$2.out" 2>/dev/null | tail -1; }

# Gateway artifacts as the two build jobs produce them.
X86="$WORK/x86"; ARM="$WORK/arm"
make_dist "$X86" bifrost-http darwin/amd64 darwin/arm64 linux/amd64 windows/amd64
make_dist "$ARM" bifrost-http linux/arm64

# ---------------------------------------------------------------------------
# RM-01: the manifest holds the full platform set from both artifacts, with
# the .sha256 values, and is byte-stable.
# ---------------------------------------------------------------------------
case_start "RM-01 manifest from both build artifacts"
rm_run rm01 build --product bifrost-http --version 1.2.3 --out "$WORK/m.json" --verify-binaries "$X86" "$ARM"
[[ "$RC" -eq 0 ]] || fail "RM-01 exited $RC: $(tail -3 "$WORK/rm01.log")"
if [[ -f "$WORK/m.json" ]]; then
  python3 - "$WORK/m.json" "$X86" "$ARM" > "$WORK/rm01.check" 2>&1 <<'PY' || fail "RM-01 $(cat "$WORK/rm01.check")"
import json, os, sys
m = json.load(open(sys.argv[1]))
problems = []
if m.get("schema") != 1 or m.get("product") != "bifrost-http" or m.get("version") != "1.2.3":
    problems.append(f"header is {dict((k, m.get(k)) for k in ('schema', 'product', 'version'))}")
want = []
for d in sys.argv[2:]:
    for root, _, files in os.walk(d):
        for f in files:
            if f.endswith(".sha256"):
                hexd, name = open(os.path.join(root, f)).read().split()
                rel = os.path.relpath(os.path.join(root, name), d)
                o, a, _ = rel.split("/")
                want.append({"os": o, "arch": a, "name": name, "path": rel, "sha256": hexd})
want.sort(key=lambda e: e["path"])
if m.get("files") != want:
    problems.append(f"files are {m.get('files')}, want {want}")
raw = open(sys.argv[1]).read()
if raw != json.dumps(m, indent=2, sort_keys=True) + "\n":
    problems.append("not written with indent 2, sorted keys and a final newline")
print("\n".join(problems)); sys.exit(1 if problems else 0)
PY
  cp "$WORK/m.json" "$WORK/m.first"
  rm_run rm01b build --product bifrost-http --version 1.2.3 --out "$WORK/m.json" "$ARM" "$X86"
  cmp -s "$WORK/m.json" "$WORK/m.first" || fail "RM-01 manifest bytes depend on input order"
fi

# ---------------------------------------------------------------------------
# RM-02..05: incomplete or inconsistent inputs are refused, naming the problem.
# ---------------------------------------------------------------------------
case_start "RM-02 missing ARM artifact"
rm -f "$WORK/m2.json"
rm_run rm02 build --product bifrost-http --version 1.2.3 --out "$WORK/m2.json" "$X86"
[[ "$RC" -eq 2 ]] || fail "RM-02 expected exit 2, got $RC"
grep -q 'linux/arm64' "$WORK/rm02.log" || fail "RM-02 message does not name linux/arm64"
[[ ! -e "$WORK/m2.json" ]] || fail "RM-02 wrote a manifest"

case_start "RM-03 wrong architecture"
W1="$WORK/w1"; make_dist "$W1" bifrost-http linux/386
rm_run rm03a build --product bifrost-http --version 1.2.3 --out "$WORK/m3.json" "$X86" "$ARM" "$W1"
[[ "$RC" -eq 2 ]] || fail "RM-03a platform outside the set: expected exit 2, got $RC"
grep -q 'linux/386' "$WORK/rm03a.log" || fail "RM-03a message does not name linux/386"
W2="$WORK/w2"; make_dist "$W2" bifrost-http linux/arm64
fake_bin "$W2/linux/arm64/bifrost-http" linux amd64
(cd "$W2/linux/arm64" && sha256sum bifrost-http > bifrost-http.sha256)
rm_run rm03b build --product bifrost-http --version 1.2.3 --out "$WORK/m3.json" --verify-binaries "$X86" "$W2"
[[ "$RC" -eq 2 ]] || fail "RM-03b amd64 binary in the arm64 slot: expected exit 2, got $RC"
grep -q 'linux/arm64' "$WORK/rm03b.log" || fail "RM-03b message does not name linux/arm64"
W3="$WORK/w3"; make_dist "$W3" bifrost-http linux/arm64
(cd "$W3/linux/arm64" && mv bifrost-http bifrost && sha256sum bifrost > bifrost-http.sha256 && rm -f bifrost)
rm_run rm03c build --product bifrost-http --version 1.2.3 --out "$WORK/m3.json" "$X86" "$W3"
[[ "$RC" -eq 2 ]] || fail "RM-03c checksum file names another binary: expected exit 2, got $RC"

case_start "RM-04 duplicate entry"
D1="$WORK/d1"; make_dist "$D1" bifrost-http linux/amd64
rm_run rm04 build --product bifrost-http --version 1.2.3 --out "$WORK/m4.json" "$X86" "$ARM" "$D1"
[[ "$RC" -eq 2 ]] || fail "RM-04 expected exit 2, got $RC"
grep -q 'linux/amd64' "$WORK/rm04.log" || fail "RM-04 message does not name linux/amd64"

case_start "RM-05 tampered binary"
T1="$WORK/t1"; cp -r "$ARM" "$T1"; printf 'x' >> "$T1/linux/arm64/bifrost-http"
rm_run rm05 build --product bifrost-http --version 1.2.3 --out "$WORK/m5.json" --verify-binaries "$X86" "$T1"
[[ "$RC" -eq 2 ]] || fail "RM-05 expected exit 2, got $RC"

# ---------------------------------------------------------------------------
# RM-06: sign and verify; a tampered manifest, a tampered binary and another
# identity are rejected.
# ---------------------------------------------------------------------------
case_start "RM-06 sign and verify"
if [[ ! -f "$WORK/m.first" ]]; then
  fail "RM-06 no manifest from RM-01; continuing with a placeholder"
  printf '{}\n' > "$WORK/m.first"
fi
ALL="$WORK/all"; mkdir -p "$ALL"; cp -r "$X86/." "$ALL/"; cp -r "$ARM/." "$ALL/"
rm_run rm06 sign "$WORK/m.first"
[[ "$RC" -eq 0 ]] || fail "RM-06 sign exited $RC: $(tail -3 "$WORK/rm06.log")"
[[ "$(out signature rm06)" == signed ]] || fail "RM-06 signature output '$(out signature rm06)'"
BUNDLE="$WORK/m.first.sigstore.json"
[[ -f "$BUNDLE" ]] || fail "RM-06 no bundle written next to the manifest"
rm_run rm06v verify --manifest "$WORK/m.first" --bundle "$BUNDLE" --dist "$ALL"
[[ "$RC" -eq 0 ]] || fail "RM-06 verify of an untouched release exited $RC: $(tail -3 "$WORK/rm06v.log")"
sed 's/1\.2\.3/1.2.4/' "$WORK/m.first" > "$WORK/m.tampered"
rm_run rm06t verify --manifest "$WORK/m.tampered" --bundle "$BUNDLE" --dist "$ALL"
[[ "$RC" -eq 1 ]] || fail "RM-06 tampered manifest: expected exit 1, got $RC"
cp -r "$ALL" "$WORK/all2"; printf 'x' >> "$WORK/all2/windows/amd64/bifrost-http.exe"
rm_run rm06b verify --manifest "$WORK/m.first" --bundle "$BUNDLE" --dist "$WORK/all2"
[[ "$RC" -eq 1 ]] || fail "RM-06 tampered binary: expected exit 1, got $RC"
RM_ENV=(COSIGN_PUB="$OTHER_PUB")
rm_run rm06i verify --manifest "$WORK/m.first" --bundle "$BUNDLE" --dist "$ALL"
RM_ENV=()
[[ "$RC" -eq 1 ]] || fail "RM-06 another identity: expected exit 1, got $RC"

# ---------------------------------------------------------------------------
# RM-07: upload places the manifest and bundle with the version; a failed
# bundle upload is a reported missing signature, fatal only in strict mode.
# RM-08: a signing failure and the skip switch behave like the other signers.
# ---------------------------------------------------------------------------
case_start "RM-07 upload"
rm_run rm07 upload --manifest "$WORK/m.first" --dest s3://bucket/bifrost/v1.2.3/
[[ "$RC" -eq 0 ]] || fail "RM-07 exited $RC: $(tail -3 "$WORK/rm07.log")"
cmp -s "$S3/bifrost/v1.2.3/release-manifest.json" "$WORK/m.first" || fail "RM-07 manifest not uploaded as release-manifest.json"
cmp -s "$S3/bifrost/v1.2.3/release-manifest.json.sigstore.json" "$BUNDLE" || fail "RM-07 bundle not uploaded as release-manifest.json.sigstore.json"
[[ ! -e "$S3/bifrost/latest/release-manifest.json" ]] || fail "RM-07 the gateway upload touched latest/"
echo 's3://bucket/bifrost/v1.2.5/release-manifest.json.sigstore.json' > "$AWS_STUB_ROOT/fail-keys"
rm_run rm07b upload --manifest "$WORK/m.first" --dest s3://bucket/bifrost/v1.2.5/
[[ "$RC" -eq 0 ]] || fail "RM-07b bundle upload failure exited $RC"
[[ "$(out signature rm07b)" == missing ]] || fail "RM-07b output '$(out signature rm07b)'"
grep -qiE '^::error.*signature' "$WORK/rm07b.log" || fail "RM-07b no ::error:: line"
RM_ENV=(REQUIRE_SIGNATURES=true)
rm_run rm07c upload --manifest "$WORK/m.first" --dest s3://bucket/bifrost/v1.2.5/
RM_ENV=()
[[ "$RC" -eq 1 ]] || fail "RM-07c strict bundle upload failure: expected exit 1, got $RC"
rm -f "$AWS_STUB_ROOT/fail-keys"

case_start "RM-08 signing failure and skip switch"
cp "$WORK/m.first" "$WORK/m8.json"
RM_ENV=(COSIGN_KEY="$WORK/keys/missing.key")
rm_run rm08a sign "$WORK/m8.json"
[[ "$RC" -eq 0 ]] || fail "RM-08a default mode exited $RC"
[[ "$(out signature rm08a)" == missing ]] || fail "RM-08a output '$(out signature rm08a)'"
[[ ! -e "$WORK/m8.json.sigstore.json" ]] || fail "RM-08a left a bundle after a failed signing"
RM_ENV=(COSIGN_KEY="$WORK/keys/missing.key" REQUIRE_SIGNATURES=true)
rm_run rm08b sign "$WORK/m8.json"
[[ "$RC" -eq 1 ]] || fail "RM-08b strict mode: expected exit 1, got $RC"
RM_ENV=(SKIP_SIGNING="planned rollback")
rm_run rm08c sign "$WORK/m8.json"
RM_ENV=()
[[ "$RC" -eq 0 ]] || fail "RM-08c skip exited $RC"
grep -q 'signing skipped: planned rollback' "$WORK/rm08c.log" || fail "RM-08c reason not logged"
[[ "$(out signature rm08c)" == skipped ]] || fail "RM-08c output '$(out signature rm08c)'"
rm_run rm08d upload --manifest "$WORK/m8.json" --dest s3://bucket/bifrost/v1.2.6/
[[ "$RC" -eq 0 ]] || fail "RM-08d upload without a bundle exited $RC"
[[ -f "$S3/bifrost/v1.2.6/release-manifest.json" ]] || fail "RM-08d unsigned manifest not uploaded"
[[ "$(out signature rm08d)" == missing ]] || fail "RM-08d upload without a bundle not reported"

# ---------------------------------------------------------------------------
# RM-09 (regression): release-bifrost-http-finalize.sh copies the version's
# files to latest/ with --delete, so the manifest and bundle move with the
# binaries; revert-latest.sh to a version without a manifest leaves none on
# latest/. Binary names and .sha256 files are unchanged.
# ---------------------------------------------------------------------------
case_start "RM-09 finalize and revert keep latest in step"
make_gh_stub "$WORK/gh"
FX="$WORK/fixture-repo"; mkdir -p "$FX/core" "$FX/framework" "$FX/plugins/logging" "$FX/transports"
echo 1.0.0 > "$FX/core/version"; echo 1.0.0 > "$FX/framework/version"; echo 1.0.0 > "$FX/plugins/logging/version"
printf 'module x\n\nrequire github.com/maximhq/bifrost/plugins/logging v1.0.0\n' > "$FX/transports/go.mod"
echo "- old change" > "$FX/transports/changelog.md"
git init -q --bare -b main "$WORK/origin.git"
git -C "$FX" init -q -b main
git -C "$FX" remote add origin "$WORK/origin.git"
git -C "$FX" -c user.name=t -c user.email=t@example.com add -A
git -C "$FX" -c user.name=t -c user.email=t@example.com commit -qm seed
git -C "$FX" -c user.name=t -c user.email=t@example.com tag transports/v1.2.2 -m "Release transports v1.2.2" -m "- old change"
echo "- new change" > "$FX/transports/changelog.md"
git -C "$FX" -c user.name=t -c user.email=t@example.com commit -qam next
# R2 before finalize: v1.2.2 (no manifest) is latest; v1.2.3 holds binaries,
# manifest and bundle, as the signing job leaves it.
mkdir -p "$S3/bifrost/v1.2.2" "$S3/bifrost/v1.2.3"
make_dist "$S3/bifrost/v1.2.2" bifrost-http "${ALL_PLATFORMS[@]}"
cp -r "$S3/bifrost/v1.2.2/." "$S3/bifrost/latest/"
cp -r "$ALL/." "$S3/bifrost/v1.2.3/"
cp "$WORK/m.first" "$S3/bifrost/v1.2.3/release-manifest.json"
cp "$BUNDLE" "$S3/bifrost/v1.2.3/release-manifest.json.sigstore.json" 2>/dev/null || echo '{}' > "$S3/bifrost/v1.2.3/release-manifest.json.sigstore.json"
set +e
(cd "$FX" && env PATH="$GH_STUB_ROOT/bin:$AWS_STUB_ROOT/bin:$PATH" GH_TOKEN=x R2_ENDPOINT=https://r2.invalid R2_BUCKET=bucket \
  GITHUB_OUTPUT="$WORK/fin.out" bash "$SCRIPT_DIR/release-bifrost-http-finalize.sh" 1.2.3) > "$WORK/fin.log" 2>&1
RC=$?; set -e
[[ "$RC" -eq 0 ]] || fail "RM-09 finalize exited $RC: $(tail -5 "$WORK/fin.log")"
diff -r "$S3/bifrost/v1.2.3" "$S3/bifrost/latest" > "$WORK/rm09.diff" 2>&1 || fail "RM-09 latest/ differs from v1.2.3/ after finalize: $(head -3 "$WORK/rm09.diff")"
for p in "${ALL_PLATFORMS[@]}"; do
  n=bifrost-http; [[ "$p" == windows/* ]] && n+=.exe
  [[ -f "$S3/bifrost/latest/$p/$n" && -f "$S3/bifrost/latest/$p/$n.sha256" ]] || fail "RM-09 latest/$p/$n or its .sha256 missing"
done
set +e
env PATH="$AWS_STUB_ROOT/bin:$PATH" R2_ENDPOINT=https://r2.invalid R2_BUCKET=bucket bash "$SCRIPT_DIR/revert-latest.sh" v1.2.2 > "$WORK/rev.log" 2>&1
RC=$?; set -e
[[ "$RC" -eq 0 ]] || fail "RM-09 revert exited $RC"
diff -r "$S3/bifrost/v1.2.2" "$S3/bifrost/latest" >/dev/null 2>&1 || fail "RM-09 latest/ differs from v1.2.2/ after revert"
[[ ! -e "$S3/bifrost/latest/release-manifest.json" ]] || fail "RM-09 revert left the newer manifest on latest/"

# ---------------------------------------------------------------------------
# RM-11 (regression): a release whose signing job never uploaded anything
# still finalizes as before: latest/ equals the version's binaries, with no
# manifest, and the GitHub release and tag are created.
# RM-12 (regression): a prerelease never moves latest/, with or without a
# manifest next to its binaries, and its GitHub release is a prerelease.
# RM-13: re-running the signing steps of a published release signs the same
# manifest bytes again and the re-uploaded pair verifies.
# ---------------------------------------------------------------------------
# finalize <version> <changelog line>: runs the real finalize script in the fixture repository.
finalize() {
  echo "$2" > "$FX/transports/changelog.md"
  git -C "$FX" -c user.name=t -c user.email=t@example.com commit -qam "changelog $1"
  set +e
  (cd "$FX" && env PATH="$GH_STUB_ROOT/bin:$AWS_STUB_ROOT/bin:$PATH" GH_TOKEN=x R2_ENDPOINT=https://r2.invalid R2_BUCKET=bucket \
    GITHUB_OUTPUT="$WORK/fin.out" bash "$SCRIPT_DIR/release-bifrost-http-finalize.sh" "$1") > "$WORK/fin-$1.log" 2>&1
  RC=$?; set -e
}
# create_flags <tag>: the flags of the `gh release create` call for a tag.
create_flags() { awk -v t="gh release create $1 " 'index($0, t) == 1 {f = 1} f' "$GH_STUB_ROOT/calls" | tail -1; }

case_start "RM-11 finalize without a manifest"
mkdir -p "$S3/bifrost/v1.2.4"
make_dist "$S3/bifrost/v1.2.4" bifrost-http "${ALL_PLATFORMS[@]}"
finalize 1.2.4 "- change without a signature"
[[ "$RC" -eq 0 ]] || fail "RM-11 finalize exited $RC: $(tail -5 "$WORK/fin-1.2.4.log")"
diff -r "$S3/bifrost/v1.2.4" "$S3/bifrost/latest" >/dev/null 2>&1 || fail "RM-11 latest/ differs from v1.2.4/"
[[ ! -e "$S3/bifrost/latest/release-manifest.json" && ! -e "$S3/bifrost/latest/release-manifest.json.sigstore.json" ]] || fail "RM-11 latest/ carries a manifest the release never had"
[[ -d "$GH_STUB_ROOT/releases/transports/v1.2.4" ]] || fail "RM-11 no GitHub release was created"
[[ "$(create_flags transports/v1.2.4)" == *"--latest"* ]] || fail "RM-11 the stable release is not marked latest: '$(create_flags transports/v1.2.4)'"
git --git-dir="$WORK/origin.git" rev-parse -q --verify refs/tags/transports/v1.2.4 >/dev/null || fail "RM-11 the tag was not pushed"

case_start "RM-12 prerelease leaves latest alone"
mkdir -p "$S3/bifrost/v1.2.5-rc1"
make_dist "$S3/bifrost/v1.2.5-rc1" bifrost-http "${ALL_PLATFORMS[@]}"
printf '{}\n' > "$S3/bifrost/v1.2.5-rc1/release-manifest.json"; printf '{}\n' > "$S3/bifrost/v1.2.5-rc1/release-manifest.json.sigstore.json"
finalize 1.2.5-rc1 "- prerelease change"
[[ "$RC" -eq 0 ]] || fail "RM-12 finalize exited $RC: $(tail -5 "$WORK/fin-1.2.5-rc1.log")"
diff -r "$S3/bifrost/v1.2.4" "$S3/bifrost/latest" >/dev/null 2>&1 || fail "RM-12 a prerelease changed latest/"
flags="$(create_flags transports/v1.2.5-rc1)"
[[ "$flags" == *"--prerelease"* && "$flags" != *"--latest"* ]] || fail "RM-12 prerelease flags are '$flags'"

case_start "RM-13 signing rerun"
if [[ -f "$WORK/m.first.sigstore.json" ]]; then
  cp "$WORK/m.first" "$WORK/m13.json"
  rm_run rm13a sign "$WORK/m13.json"
  rm_run rm13b upload --manifest "$WORK/m13.json" --dest s3://bucket/bifrost/v1.2.3/
  [[ "$RC" -eq 0 && "$(out signature rm13b)" == signed ]] || fail "RM-13 rerun upload: exit $RC, output '$(out signature rm13b)'"
  cmp -s "$S3/bifrost/v1.2.3/release-manifest.json" "$WORK/m.first" || fail "RM-13 the rerun changed the manifest bytes"
  rm_run rm13v verify --manifest "$S3/bifrost/v1.2.3/release-manifest.json" --bundle "$S3/bifrost/v1.2.3/release-manifest.json.sigstore.json" --dist "$ALL"
  [[ "$RC" -eq 0 ]] || fail "RM-13 the re-uploaded manifest and bundle do not verify (exit $RC)"
else
  fail "RM-13 no signed manifest from RM-06"
fi

# ---------------------------------------------------------------------------
# RM-10: release-pipeline.yml wiring for the gateway binaries.
# ---------------------------------------------------------------------------
case_start "RM-10 gateway release wiring"
python3 - "$REPO_ROOT" > "$WORK/rm10.log" 2>&1 <<'PY' || fail "RM-10 $(cat "$WORK/rm10.log")"
import os, re, sys, yaml
root = sys.argv[1]
jobs = yaml.safe_load(open(os.path.join(root, ".github/workflows/release-pipeline.yml")))["jobs"]
problems = []
def runs(j): return "\n".join(s.get("run") or "" for s in j.get("steps", []))
signers = [n for n, j in jobs.items() if "release-manifest.sh" in runs(j) and "bifrost-http" in runs(j)]
if len(signers) != 1:
    problems.append(f"expected one gateway binary signing job, found {signers}")
for n in signers:
    j = jobs[n]
    if (j.get("permissions") or {}).get("id-token") != "write":
        problems.append(f"{n}: no id-token: write")
    needs = set(j.get("needs") or [])
    if not {"build-binaries-x86", "build-binaries-arm64"} <= needs:
        problems.append(f"{n}: does not wait for both build jobs")
    harden = next((s for s in j.get("steps", []) if "harden-runner" in (s.get("uses") or "")), {})
    w = harden.get("with") or {}
    allowed = set(w.get("allowed-endpoints", "").split())
    if w.get("egress-policy") != "block":
        problems.append(f"{n}: egress is not block")
    for host in ("fulcio.sigstore.dev:443", "rekor.sigstore.dev:443", "tuf-repo-cdn.sigstore.dev:443",
                 "7defe2860d5ee49a1e667e1eeea34b25.r2.cloudflarestorage.com:443"):
        if host not in allowed:
            problems.append(f"{n}: does not allow {host}")
    t = yaml.safe_dump(j)
    if "REQUIRE_SIGNATURES" not in t or "SKIP_SIGNING" not in t:
        problems.append(f"{n}: does not pass REQUIRE_SIGNATURES and the skip variable")
    if not any("download-artifact" in (s.get("uses") or "") for s in j.get("steps", [])):
        problems.append(f"{n}: does not take the checksums as run artifacts")
    for s in j.get("steps", []):
        u = s.get("uses") or ""
        if u and not re.match(r"^[^@]+@[0-9a-f]{40}$", u.split()[0]):
            problems.append(f"{n}: action not pinned by SHA: {u}")
for b in ("build-binaries-x86", "build-binaries-arm64"):
    if not any("upload-artifact" in (s.get("uses") or "") for s in jobs[b].get("steps", [])):
        problems.append(f"{b}: does not upload its checksums as a run artifact")
    if (jobs[b].get("permissions") or {}).get("id-token"):
        problems.append(f"{b}: gained id-token")
fin = jobs["bifrost-http-release"]
if (fin.get("permissions") or {}) != {"contents": "write"}:
    problems.append(f"bifrost-http-release permissions changed: {fin.get('permissions')}")
for n in signers:
    if n in (fin.get("needs") or []):
        cond = str(fin.get("if", ""))
        if "always()" not in cond or "REQUIRE_SIGNATURES" not in cond:
            problems.append("bifrost-http-release waits on signing without always() and REQUIRE_SIGNATURES")
    else:
        problems.append("bifrost-http-release does not run after the signing job (latest must move after signing)")
if problems:
    print("\n".join(problems)); sys.exit(1)
PY
python3 - "$REPO_ROOT" > "$WORK/rm10d.log" 2>&1 <<'PY' || fail "RM-10 $(cat "$WORK/rm10d.log")"
import os, sys, yaml
root = sys.argv[1]
problems = []
docs = os.path.join(root, "docs/deployment-guides/verify-a-release.mdx")
t = open(docs).read() if os.path.exists(docs) else ""
for want in ("release-manifest.json", "release-manifest.json.sigstore.json", "cosign verify-blob", "sha256"):
    if want not in t:
        problems.append(f"verify-a-release docs lack the binaries section item: {want}")
wl = yaml.safe_load(open(os.path.join(root, ".github/workflows/workflow-lint.yml")))
body = "\n".join(s.get("run") or "" for s in (wl["jobs"].get("release-script-tests") or {}).get("steps", []))
if "release-manifest.test.sh" not in body:
    problems.append("release-script-tests does not run release-manifest.test.sh")
if problems:
    print("\n".join(problems)); sys.exit(1)
PY

finish release-manifest.test.sh
