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
grep -q '"mediaType": *"application/vnd.dev.sigstore.bundle' "$BUNDLE" 2>/dev/null || fail "RM-06 the .sigstore.json file is not a Sigstore bundle"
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
# RM-14: a signature added after the release went out. Signing failed, the
# release finalized unsigned, and the repair signs it later. While latest/
# still serves that release the repair writes its manifest there too; once a
# newer release owns latest/, a repair of the older one leaves latest/ alone.
# ---------------------------------------------------------------------------
# publish <version> <signed|unsigned>: binaries on R2, optionally signed, then finalize.
publish() {
  local v="$1" d="$WORK/dist-$1"
  make_dist "$d" bifrost-http "${ALL_PLATFORMS[@]}"
  mkdir -p "$S3/bifrost/v$v"; cp -r "$d/." "$S3/bifrost/v$v/"
  rm_run "build-$v" build --product bifrost-http --version "$v" --out "$WORK/m-$v.json" --verify-binaries "$d"
  if [[ "$2" == signed ]]; then
    rm_run "sign-$v" sign "$WORK/m-$v.json"
    rm_run "upload-$v" upload --manifest "$WORK/m-$v.json" --dest "s3://bucket/bifrost/v$v/"
  fi
  finalize "$v" "- change $v"
}
case_start "RM-14 repair of a finalized release, before and after a newer one"
publish 1.3.0 unsigned
[[ "$RC" -eq 0 && ! -e "$S3/bifrost/latest/release-manifest.json" ]] || fail "RM-14 fixture: unsigned 1.3.0 not finalized as expected (exit $RC)"
rm_run rm14s sign "$WORK/m-1.3.0.json"
rm_run rm14a upload --manifest "$WORK/m-1.3.0.json" --dest s3://bucket/bifrost/v1.3.0/ --latest s3://bucket/bifrost/latest/
[[ "$RC" -eq 0 && "$(out signature rm14a)" == signed ]] || fail "RM-14a repair upload: exit $RC, output '$(out signature rm14a)'"
for where in v1.3.0 latest; do
  rm_run "rm14v-$where" verify --manifest "$S3/bifrost/$where/release-manifest.json" --bundle "$S3/bifrost/$where/release-manifest.json.sigstore.json" --dist "$S3/bifrost/$where"
  [[ "$RC" -eq 0 ]] || fail "RM-14a $where/ does not verify after the repair (exit $RC)"
done
publish 1.3.1 signed
cp "$S3/bifrost/latest/release-manifest.json" "$WORK/latest-1.3.1.json"
cmp -s "$WORK/latest-1.3.1.json" "$WORK/m-1.3.1.json" || fail "RM-14 fixture: latest/ does not carry the 1.3.1 manifest"
rm_run rm14b upload --manifest "$WORK/m-1.3.0.json" --dest s3://bucket/bifrost/v1.3.0/ --latest s3://bucket/bifrost/latest/
[[ "$RC" -eq 0 ]] || fail "RM-14b repair of the older release exited $RC"
cmp -s "$S3/bifrost/latest/release-manifest.json" "$WORK/m-1.3.1.json" || fail "RM-14b a repair of 1.3.0 put its manifest on latest/, which serves 1.3.1"
grep -q 'holds another release' "$WORK/rm14b.log" || fail "RM-14b the skipped latest/ was not reported"
rm_run rm14c verify --manifest "$S3/bifrost/latest/release-manifest.json" --bundle "$S3/bifrost/latest/release-manifest.json.sigstore.json" --dist "$S3/bifrost/latest"
[[ "$RC" -eq 0 ]] || fail "RM-14b latest/ no longer verifies after the older release was repaired"

# ---------------------------------------------------------------------------
# RM-15: rollback between two signed releases. Their manifests and checksum
# files have equal sizes and the copies on latest/ are newer, so a plain sync
# would keep them. After the revert latest/ is the older release, byte for byte.
# ---------------------------------------------------------------------------
case_start "RM-15 rollback from a signed release to a signed release"
rm_run rm15s upload --manifest "$WORK/m-1.3.0.json" --dest s3://bucket/bifrost/v1.3.0/
[[ "$(stat -c %s "$S3/bifrost/v1.3.0/release-manifest.json")" == "$(stat -c %s "$S3/bifrost/latest/release-manifest.json")" ]] || fail "RM-15 fixture: the two manifests differ in size"
set +e
env PATH="$AWS_STUB_ROOT/bin:$PATH" R2_ENDPOINT=https://r2.invalid R2_BUCKET=bucket bash "$SCRIPT_DIR/revert-latest.sh" v1.3.0 > "$WORK/rev15.log" 2>&1
RC=$?; set -e
[[ "$RC" -eq 0 ]] || fail "RM-15 revert exited $RC: $(tail -3 "$WORK/rev15.log")"
diff -r "$S3/bifrost/v1.3.0" "$S3/bifrost/latest" > "$WORK/rm15.diff" 2>&1 || fail "RM-15 latest/ is not the reverted release: $(head -3 "$WORK/rm15.diff")"
rm_run rm15v verify --manifest "$S3/bifrost/latest/release-manifest.json" --bundle "$S3/bifrost/latest/release-manifest.json.sigstore.json" --dist "$S3/bifrost/latest"
[[ "$RC" -eq 0 ]] || fail "RM-15 latest/ does not verify after the rollback (exit $RC)"

# ---------------------------------------------------------------------------
# RM-16: the signing jobs' AWS CLI is installed from the hash-locked file and
# never with credentials present; the notification names a missing signature.
# ---------------------------------------------------------------------------
case_start "RM-16 pinned AWS CLI and the signature line of the notification"
mkdir -p "$WORK/pip"
printf '#!/usr/bin/env bash\necho "pip $*" >> "%s/pip/calls"\n' "$WORK" > "$WORK/pip/pip"
printf '#!/usr/bin/env bash\necho aws-cli/stub\n' > "$WORK/pip/aws"
chmod +x "$WORK/pip/pip" "$WORK/pip/aws"
set +e
env PATH="$WORK/pip:$PATH" R2_SECRET_ACCESS_KEY=secret bash "$SCRIPT_DIR/install-awscli.sh" > "$WORK/rm16a.log" 2>&1; RC=$?
set -e
[[ "$RC" -eq 1 && ! -e "$WORK/pip/calls" ]] || fail "RM-16 the AWS CLI was installed with a credential in the environment (exit $RC)"
set +e
env -u R2_ACCESS_KEY_ID -u R2_SECRET_ACCESS_KEY -u AWS_ACCESS_KEY_ID -u AWS_SECRET_ACCESS_KEY PATH="$WORK/pip:$PATH" bash "$SCRIPT_DIR/install-awscli.sh" > "$WORK/rm16b.log" 2>&1; RC=$?
set -e
[[ "$RC" -eq 0 ]] && grep -q -- '--no-deps --require-hashes.*requirements/awscli.txt' "$WORK/pip/calls" 2>/dev/null || fail "RM-16 the install does not use --no-deps --require-hashes with requirements/awscli.txt (exit $RC)"
python3 - "$REPO_ROOT/.github/workflows/requirements/awscli.txt" > "$WORK/rm16c.log" 2>&1 <<'PY' || fail "RM-16 $(cat "$WORK/rm16c.log")"
import re, sys
text = re.sub(r"\\\n", " ", open(sys.argv[1]).read())
reqs = [l for l in text.splitlines() if l.strip() and not l.lstrip().startswith("#")]
bad = [l.split()[0] for l in reqs if "==" not in l.split()[0] or "--hash=sha256:" not in l]
if bad or not any(l.startswith("awscli==") for l in reqs):
    print(f"requirements without a pinned version and hash: {bad or 'awscli is missing'}"); sys.exit(1)
PY
SUMMARY="$SCRIPT_DIR/release-signature-summary.sh"
[[ "$(bash "$SUMMARY" "gateway binaries=failure:" "Alpine image=success:signed" "UBI9 image=skipped:")" == *"Missing: gateway binaries" ]] || fail "RM-16 a timed-out signing job is not reported as missing"
[[ "$(bash "$SUMMARY" "gateway binaries=success:missing" "Alpine image=success:missing")" == *"Missing: gateway binaries, Alpine image" ]] || fail "RM-16 two missing signatures are not both named"
[[ "$(bash "$SUMMARY" "gateway binaries=success:signed" "Alpine image=success:signed")" == *"All signed" ]] || fail "RM-16 a fully signed release is not reported as signed"
[[ "$(bash "$SUMMARY" "gateway binaries=success:skipped")" == *"skipped: gateway binaries" ]] || fail "RM-16 skipped signing is not reported"
[[ "$(bash "$SUMMARY" "gateway binaries=skipped:" "Alpine image=:")" == *"Nothing to sign" ]] || fail "RM-16 a run without signing jobs reports a signature state"

# ---------------------------------------------------------------------------
# RM-17: the verification the docs give fails closed. The documented block is
# run as written, with the downloads replaced by local files and the keyless
# cosign call by the test key. It succeeds only for the right binary of the
# right product, version and platform.
# ---------------------------------------------------------------------------
case_start "RM-17 the documented binary check fails closed"
command -v jq >/dev/null || fail "RM-17 jq not found"
python3 - "$REPO_ROOT/docs/deployment-guides/verify-a-release.mdx" "$COSIGN" "$PUB" "$TRUSTED_ROOT" > "$WORK/doc-check.sh" <<'PY'
import re, sys
block = next(b for b in re.findall(r"```bash\n(.*?)```", open(sys.argv[1]).read(), re.S) if 'expected="$(jq' in b)
block = re.sub(r"\n\s*curl [^\n]*", "", block)
block = re.sub(r"cosign verify-blob \\\n(?:[^\n]*\\\n)*[^\n]*\n",
               f'"{sys.argv[2]}" verify-blob --key "{sys.argv[3]}" --insecure-ignore-tlog=true --trusted-root "{sys.argv[4]}" --bundle release-manifest.json.sigstore.json release-manifest.json >/dev/null 2>&1\n', block)
for var in ("VERSION", "PLATFORM", "BINARY", "PRODUCT"):
    block = re.sub(rf"\n(\s*){var}=[^\n]*", rf'\n\1{var}="${{DOC_{var}}}"', block, count=1)
print(block)
PY
grep -q 'verify-blob --key' "$WORK/doc-check.sh" && ! grep -q 'curl' "$WORK/doc-check.sh" || fail "RM-17 could not adapt the documented block"
# doc_check <dir> <product> <version> <platform> <binary>: runs the block in a directory of downloaded files.
doc_check() {
  set +e
  (cd "$1" && DOC_PRODUCT="$2" DOC_VERSION="$3" DOC_PLATFORM="$4" DOC_BINARY="$5" bash "$WORK/doc-check.sh") > "$WORK/doc.log" 2>&1
  RC=$?; set -e
}
DL="$WORK/dl"; mkdir -p "$DL"
cp "$WORK/m-1.3.1.json" "$DL/release-manifest.json"; cp "$WORK/m-1.3.1.json.sigstore.json" "$DL/release-manifest.json.sigstore.json"
cp "$WORK/dist-1.3.1/linux/amd64/bifrost-http" "$DL/bifrost-http"
doc_check "$DL" bifrost-http 1.3.1 linux/amd64 bifrost-http
[[ "$RC" -eq 0 ]] && grep -q 'matches the signed manifest' "$WORK/doc.log" || fail "RM-17 the right binary was refused (exit $RC): $(tail -2 "$WORK/doc.log")"
doc_check "$DL" bifrost-http 1.3.1 linux/arm64 bifrost-http
[[ "$RC" -ne 0 ]] && ! grep -q 'matches' "$WORK/doc.log" || fail "RM-17 a binary of another platform in the same manifest was accepted"
doc_check "$DL" bifrost-http 1.3.0 linux/amd64 bifrost-http
[[ "$RC" -ne 0 ]] && ! grep -q 'matches' "$WORK/doc.log" || fail "RM-17 a signed manifest of another version was accepted"
doc_check "$DL" bifrost 1.3.1 linux/amd64 bifrost-http
[[ "$RC" -ne 0 ]] && ! grep -q 'matches' "$WORK/doc.log" || fail "RM-17 a manifest of another product was accepted"
rm -f "$DL/bifrost-http"
doc_check "$DL" bifrost-http 1.3.1 linux/amd64 bifrost-http
[[ "$RC" -ne 0 ]] && ! grep -q 'matches' "$WORK/doc.log" || fail "RM-17 a missing binary (empty hash) was accepted"
cp "$WORK/dist-1.3.1/linux/amd64/bifrost-http" "$DL/bifrost-http"; printf 'x' >> "$DL/release-manifest.json"
doc_check "$DL" bifrost-http 1.3.1 linux/amd64 bifrost-http
[[ "$RC" -ne 0 ]] && ! grep -q 'matches' "$WORK/doc.log" || fail "RM-17 the success line printed after the signature check failed"

# ---------------------------------------------------------------------------
# RM-18: the gateway repair entry point signs from the release run's checksum
# artifacts and never re-runs a release job. Without the artifacts (expired,
# or never uploaded) the lookup fails and nothing is signed.
# ---------------------------------------------------------------------------
case_start "RM-18 gateway repair entry point"
mkdir -p "$GH_STUB_ROOT/api"
printf '{"artifacts":[]}' > "$GH_STUB_ROOT/api/$(printf '%s' 'repos/maximhq/bifrost/actions/artifacts?name=gateway-checksums-v1.3.0-x86&per_page=100' | tr -c 'A-Za-z0-9' '_')"
set +e
env PATH="$GH_STUB_ROOT/bin:$PATH" GITHUB_REPOSITORY=maximhq/bifrost bash "$SCRIPT_DIR/release-record.sh" find gateway-checksums-v1.3.0-x86 > "$WORK/rm18.log" 2>&1
RC=$?; set -e
[[ "$RC" -eq 3 ]] && grep -q '^::error.*nothing is signed' "$WORK/rm18.log" || fail "RM-18 missing checksum artifacts: expected exit 3 and an error, got $RC"
python3 - "$REPO_ROOT" > "$WORK/rm18w.log" 2>&1 <<'PY' || fail "RM-18 $(cat "$WORK/rm18w.log")"
import os, sys, yaml
root = sys.argv[1]
problems = []
path = os.path.join(root, ".github/workflows/gateway-binary-repair.yml")
if not os.path.exists(path):
    print("gateway-binary-repair.yml does not exist"); sys.exit(1)
wf = yaml.safe_load(open(path))
inputs = ((wf.get(True) or wf.get("on"))["workflow_dispatch"]).get("inputs") or {}
if set(inputs) != {"version"}:
    problems.append(f"the repair form takes {sorted(inputs)}, want the version only")
if len(wf["jobs"]) != 1:
    problems.append("the repair workflow has more than one job; nothing may wait on the signing")
job = next(iter(wf["jobs"].values()))
text = "\n".join(s.get("run") or "" for s in job["steps"])
if (job.get("permissions") or {}).get("id-token") != "write" or (job.get("permissions") or {}).get("actions") != "read" or "contents" in str(job.get("permissions")).replace("'contents': 'read'", ""):
    problems.append(f"repair job permissions are {job.get('permissions')}")
if "refs/heads/main" not in str(job.get("if")) or not isinstance(job.get("timeout-minutes"), int):
    problems.append("the repair job is not limited to main with a timeout")
for want in ("release-record.sh find", "install-awscli.sh", "--verify-binaries", "--exclude '*.sha256'", "release-manifest.sh sign", "--latest "):
    if want not in text:
        problems.append(f"the repair job lacks: {want}")
for bad in ("release-bifrost-http-finalize.sh", "git tag", "gh release"):
    if bad in text:
        problems.append(f"the repair job touches the release itself: {bad}")
dl = [s for s in job["steps"] if "download-artifact" in (s.get("uses") or "")]
if not dl or "steps.record.outputs.run-id" not in str((dl[0].get("with") or {}).get("run-id")):
    problems.append("the checksums are not downloaded from the release run the lookup found")
pipeline = open(os.path.join(root, ".github/workflows/release-pipeline.yml")).read()
if "gateway-binary-repair.yml" not in pipeline:
    problems.append("the missing-signature annotation does not name the repair workflow")
docs = open(os.path.join(root, "docs/deployment-guides/verify-a-release.mdx")).read()
for want in ("Repair Gateway Binary Signature", "90 days", "Do not re-run the `sign-gateway-binaries` job", "2.6.6 or newer", "3.1.6 or newer"):
    if want not in docs:
        problems.append(f"the docs lack: {want}")
if problems:
    print("\n".join(problems)); sys.exit(1)
PY

# ---------------------------------------------------------------------------
# RM-19: a signature is reported only once it verifies. A bundle that cosign
# wrote but that does not verify for the signing identity is removed and the
# result is a missing signature, so it never satisfies the strict-mode hold.
# ---------------------------------------------------------------------------
case_start "RM-19 a new signature that does not verify is not reported"
cp "$WORK/m.first" "$WORK/m19.json"
RM_ENV=(COSIGN_PUB="$OTHER_PUB")
rm_run rm19 sign "$WORK/m19.json"
[[ "$RC" -eq 0 && "$(out signature rm19)" == missing && ! -e "$WORK/m19.json.sigstore.json" ]] || fail "RM-19 exit $RC, output '$(out signature rm19)', bundle kept: $([[ -e "$WORK/m19.json.sigstore.json" ]] && echo yes || echo no)"
RM_ENV=(COSIGN_PUB="$OTHER_PUB" REQUIRE_SIGNATURES=true)
rm_run rm19s sign "$WORK/m19.json"
RM_ENV=()
[[ "$RC" -eq 1 ]] || fail "RM-19 strict mode: expected exit 1, got $RC"
rm_run rm19ok sign "$WORK/m19.json"
[[ "$RC" -eq 0 && "$(out signature rm19ok)" == signed ]] || fail "RM-19 a signature that verifies was not reported (exit $RC, '$(out signature rm19ok)')"

# ---------------------------------------------------------------------------
# RM-20: inputs that would give a manifest nobody can verify are refused: an
# empty platform set and a checksum that is not hexadecimal. A skipped signing
# never publishes a bundle left from an earlier signing of the same path.
# ---------------------------------------------------------------------------
case_start "RM-20 empty platform set, non-hex checksum, stale bundle on skip"
mkdir -p "$WORK/emptydist"
rm_run rm20a build --product bifrost-http --version 1.2.3 --out "$WORK/m20.json" --platforms " " "$WORK/emptydist"
[[ "$RC" -eq 2 && ! -e "$WORK/m20.json" ]] || fail "RM-20a an empty platform set gave a manifest (exit $RC)"
Z="$WORK/zdist"; make_dist "$Z" bifrost-http linux/amd64
printf '%s  bifrost-http\n' "$(printf 'z%.0s' $(seq 64))" > "$Z/linux/amd64/bifrost-http.sha256"
rm_run rm20b build --product bifrost-http --version 1.2.3 --out "$WORK/m20.json" --platforms "linux/amd64" "$Z"
[[ "$RC" -eq 2 && ! -e "$WORK/m20.json" ]] || fail "RM-20b a checksum that is not hexadecimal was accepted (exit $RC)"
rm_run rm20c build --product bifrost-http --version 1.2.3 --out "$WORK/m20.json" --platforms "linux/arm64" "$ARM"
[[ "$RC" -eq 0 ]] || fail "RM-20c a non-empty platform subset was refused (exit $RC)"
rm_run rm20d sign "$WORK/m20.json"
[[ -f "$WORK/m20.json.sigstore.json" ]] || fail "RM-20 fixture: no bundle from the first signing"
cp "$WORK/m20.json.sigstore.json" "$WORK/old-bundle"
RM_ENV=(SKIP_SIGNING="planned rollback")
rm_run rm20e sign "$WORK/m20.json"
[[ ! -e "$WORK/m20.json.sigstore.json" ]] || fail "RM-20e a skipped signing left the earlier bundle next to the manifest"
cp "$WORK/old-bundle" "$WORK/m20.json.sigstore.json"
rm_run rm20f upload --manifest "$WORK/m20.json" --dest s3://bucket/bifrost/v1.2.9/
RM_ENV=()
[[ "$RC" -eq 0 && "$(out signature rm20f)" == skipped ]] || fail "RM-20f upload with signing skipped reported '$(out signature rm20f)' (exit $RC)"
[[ -f "$S3/bifrost/v1.2.9/release-manifest.json" && ! -e "$S3/bifrost/v1.2.9/release-manifest.json.sigstore.json" ]] || fail "RM-20f a stale bundle was published although signing was skipped"

# ---------------------------------------------------------------------------
# RM-21: skipping while signatures are required is a policy conflict. Both
# steps report `skipped` and fail, so the signing job is red and the release
# stays held; without strict mode a skip stays a success.
# ---------------------------------------------------------------------------
case_start "RM-21 a skip in strict mode fails"
cp "$WORK/m.first" "$WORK/m21.json"
RM_ENV=(SKIP_SIGNING="planned rollback" REQUIRE_SIGNATURES=true)
rm_run rm21a sign "$WORK/m21.json"
[[ "$RC" -eq 1 && "$(out signature rm21a)" == skipped ]] || fail "RM-21a sign: expected exit 1 and 'skipped', got $RC and '$(out signature rm21a)'"
grep -q '^::error.*SKIP_SIGNING is set while REQUIRE_SIGNATURES' "$WORK/rm21a.log" || fail "RM-21a the policy conflict was not reported"
rm_run rm21b upload --manifest "$WORK/m21.json" --dest s3://bucket/bifrost/v1.2.10/
[[ "$RC" -eq 1 && "$(out signature rm21b)" == skipped ]] || fail "RM-21b upload: expected exit 1 and 'skipped', got $RC and '$(out signature rm21b)'"
RM_ENV=(SKIP_SIGNING="planned rollback")
rm_run rm21c sign "$WORK/m21.json"
RM_ENV=()
[[ "$RC" -eq 0 && "$(out signature rm21c)" == skipped ]] || fail "RM-21c a skip without strict mode: exit $RC, '$(out signature rm21c)'"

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
    if n not in (fin.get("needs") or []):
        problems.append("bifrost-http-release does not run after the signing job (latest must move after signing)")
    cond = str(fin.get("if", ""))
    if "always()" not in cond or f"needs.{n}" in cond or "REQUIRE_SIGNATURES" in cond:
        problems.append("the `if` of bifrost-http-release depends on signing; a held finalize must fail in a step, not be skipped")
    hold = [s for s in fin.get("steps", []) if "REQUIRE_SIGNATURES" in str(s.get("if", "")) and "exit 1" in (s.get("run") or "")]
    if not hold or fin["steps"].index(hold[0]) > 1 or f"needs.{n}.outputs.signature != 'signed'" not in str(hold[0].get("if")):
        problems.append("bifrost-http-release has no first step that fails in strict mode without a signature")
    j = jobs[n]
    r = runs(j)
    if not isinstance(j.get("timeout-minutes"), int):
        problems.append(f"{n}: no timeout-minutes")
    for want in ("--verify-binaries", "--exclude '*.sha256'", "timeout "):
        if want not in r:
            problems.append(f"{n}: the signing steps lack {want}")
    names = [s.get("name") for s in j.get("steps", [])]
    steps_by = {s.get("name"): s for s in j.get("steps", [])}
    inst = next((s for s in j["steps"] if "install-awscli.sh" in (s.get("run") or "")), None)
    conf = next((s for s in j["steps"] if "configure-r2.sh" in (s.get("run") or "")), None)
    if inst is None or conf is None or j["steps"].index(inst) > j["steps"].index(conf) or inst.get("env") \
            or (conf.get("env") or {}).get("SKIP_AWSCLI_INSTALL") != "true":
        problems.append(f"{n}: the AWS CLI is not installed pinned, without credentials, before R2 is configured")
    if any("secrets." in str(s.get("env")) for s in j["steps"][:j["steps"].index(conf)] if conf is not None):
        problems.append(f"{n}: a secret is present before the AWS CLI is installed")
    for st in j["steps"]:
        if "${{" in (st.get("run") or ""):
            problems.append(f"{n}: step '{st.get('name')}' pastes an expression into its script instead of passing it through env")
for b in ("build-binaries-x86", "build-binaries-arm64"):
    up = next(s for s in jobs[b]["steps"] if "upload-artifact" in (s.get("uses") or ""))
    w = up.get("with") or {}
    if "transport-version" not in str(w.get("name")) or w.get("retention-days") != 90:
        problems.append(f"{b}: the checksum artifact is not named for the version and kept 90 days")
notify = jobs["notify"]
if not set(signers) <= set(notify.get("needs") or []) or "release-signature-summary.sh" not in runs(notify):
    problems.append("notify does not wait for the signing jobs and report a missing signature")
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
