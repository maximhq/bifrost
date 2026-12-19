#!/usr/bin/env bash
set -euo pipefail

# Tests for signing the CLI and migration CLI binaries with release-manifest.sh
# (its interface is described in release-manifest.test.sh), and for the wiring
# in release-cli.yml and release-bifrost-migration-cli.yml. Each product's
# binaries come from one build job, so its dist directory carries all five
# platforms; the signing job uploads the manifest and bundle next to the
# binaries on R2 (<product dir>/v<V>/ and, for a stable version, latest/).
#
# Needs: cosign (COSIGN_BIN), python3 + PyYAML.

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
mkdir -p "$WORK/keys/good"
(cd "$WORK/keys/good" && COSIGN_PASSWORD=test "$COSIGN" generate-key-pair >/dev/null 2>&1)
KEY="$WORK/keys/good/cosign.key"; PUB="$WORK/keys/good/cosign.pub"
make_aws_stub "$WORK/aws"
S3="$AWS_STUB_ROOT/s3/bucket"
[[ -f "$SUT" ]] || fail "release-manifest.sh does not exist at $SUT"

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

# product <binary name> <R2 directory> <case prefix>
product() {
  local bin="$1" r2="$2" id="$3" d="$WORK/$1"
  make_dist "$d/dist" "$bin" "${ALL_PLATFORMS[@]}"

  case_start "$id-01 $bin: manifest from the build's dist"
  rm_run "$id-01" build --product "$bin" --version 1.0.0 --out "$d/m.json" --verify-binaries "$d/dist"
  [[ "$RC" -eq 0 ]] || fail "$id-01 exited $RC: $(tail -3 "$WORK/$id-01.log")"
  [[ -f "$d/m.json" ]] && python3 - "$d/m.json" "$bin" > "$WORK/$id-01.chk" 2>&1 <<'PY' || fail "$id-01 $(cat "$WORK/$id-01.chk")"
import json, sys
m = json.load(open(sys.argv[1])); b = sys.argv[2]
want = sorted(f"{p}/{b}{'.exe' if p.startswith('windows') else ''}" for p in
              ("darwin/amd64", "darwin/arm64", "linux/amd64", "linux/arm64", "windows/amd64"))
got = [f["path"] for f in m.get("files", [])]
problems = []
if m.get("product") != b: problems.append(f"product is {m.get('product')}")
if got != want: problems.append(f"paths are {got}")
print("\n".join(problems)); sys.exit(1 if problems else 0)
PY

  case_start "$id-02 $bin: missing platform"
  cp -r "$d/dist" "$d/nowin"; rm -rf "${d:?}/nowin/windows"
  rm_run "$id-02" build --product "$bin" --version 1.0.0 --out "$d/m2.json" "$d/nowin"
  [[ "$RC" -eq 2 ]] || fail "$id-02 expected exit 2, got $RC"
  grep -q 'windows/amd64' "$WORK/$id-02.log" || fail "$id-02 message does not name windows/amd64"

  case_start "$id-03 $bin: wrong architecture"
  cp -r "$d/dist" "$d/wrong"
  fake_bin "$d/wrong/darwin/arm64/$bin" darwin amd64
  (cd "$d/wrong/darwin/arm64" && sha256sum "$bin" > "$bin.sha256")
  rm_run "$id-03" build --product "$bin" --version 1.0.0 --out "$d/m3.json" --verify-binaries "$d/wrong"
  [[ "$RC" -eq 2 ]] || fail "$id-03 expected exit 2, got $RC"
  grep -q 'darwin/arm64' "$WORK/$id-03.log" || fail "$id-03 message does not name darwin/arm64"

  case_start "$id-04 $bin: duplicate entry"
  make_dist "$d/extra" "$bin" linux/amd64
  rm_run "$id-04" build --product "$bin" --version 1.0.0 --out "$d/m4.json" "$d/dist" "$d/extra"
  [[ "$RC" -eq 2 ]] || fail "$id-04 expected exit 2, got $RC"

  case_start "$id-05 $bin: tampered binary"
  cp -r "$d/dist" "$d/tampered"; printf 'x' >> "$d/tampered/linux/arm64/$bin"
  rm_run "$id-05" build --product "$bin" --version 1.0.0 --out "$d/m5.json" --verify-binaries "$d/tampered"
  [[ "$RC" -eq 2 ]] || fail "$id-05 expected exit 2, got $RC"

  case_start "$id-06 $bin: sign, upload next to the binaries, verify"
  rm_run "$id-06s" sign "$d/m.json"
  [[ "$RC" -eq 0 && "$(out signature "$id-06s")" == signed ]] || fail "$id-06 sign: exit $RC, output '$(out signature "$id-06s")'"
  rm_run "$id-06u" upload --manifest "$d/m.json" --dest "s3://bucket/$r2/v1.0.0/" --also "s3://bucket/$r2/latest/"
  [[ "$RC" -eq 0 ]] || fail "$id-06 upload exited $RC"
  for p in v1.0.0 latest; do
    cmp -s "$S3/$r2/$p/release-manifest.json" "$d/m.json" || fail "$id-06 $r2/$p/release-manifest.json missing or different"
    [[ -f "$S3/$r2/$p/release-manifest.json.sigstore.json" ]] || fail "$id-06 $r2/$p bundle missing"
  done
  rm_run "$id-06v" verify --manifest "$S3/$r2/v1.0.0/release-manifest.json" --bundle "$S3/$r2/v1.0.0/release-manifest.json.sigstore.json" --dist "$d/dist"
  [[ "$RC" -eq 0 ]] || fail "$id-06 verify exited $RC"
  rm_run "$id-06t" verify --manifest "$S3/$r2/v1.0.0/release-manifest.json" --bundle "$S3/$r2/v1.0.0/release-manifest.json.sigstore.json" --dist "$d/tampered"
  [[ "$RC" -eq 1 ]] || fail "$id-06 tampered binary verified (exit $RC)"

  case_start "$id-07 $bin: bundle upload failure"
  echo "s3://bucket/$r2/v1.0.1/release-manifest.json.sigstore.json" > "$AWS_STUB_ROOT/fail-keys"
  rm_run "$id-07a" upload --manifest "$d/m.json" --dest "s3://bucket/$r2/v1.0.1/"
  [[ "$RC" -eq 0 && "$(out signature "$id-07a")" == missing ]] || fail "$id-07a exit $RC, output '$(out signature "$id-07a")'"
  RM_ENV=(REQUIRE_SIGNATURES=true)
  rm_run "$id-07b" upload --manifest "$d/m.json" --dest "s3://bucket/$r2/v1.0.1/"
  RM_ENV=()
  [[ "$RC" -eq 1 ]] || fail "$id-07b strict: expected exit 1, got $RC"
  rm -f "$AWS_STUB_ROOT/fail-keys"
}

product bifrost bifrost-cli CS
product bifrost-migration-cli bifrost-migration-cli MS

# ---------------------------------------------------------------------------
# CS-10 (regression): a prerelease never touches latest/: the upload scripts
# leave it alone, and the signing job adds latest/ as a second destination
# only for a stable version.
# CS-11 (regression): a stable release after a signed one replaces latest/
# as a whole, so latest/ never keeps the older release's manifest next to
# the newer binaries when the newer release is not signed yet.
# ---------------------------------------------------------------------------
# upload_dist <script> <tag> <dist dir>: runs an existing R2 upload script on a dist.
upload_dist() {
  local wd="$WORK/up.$RANDOM"; mkdir -p "$wd"; cp -r "$3" "$wd/dist"
  set +e
  (cd "$wd" && env PATH="$AWS_STUB_ROOT/bin:$PATH" R2_ENDPOINT=https://r2.invalid R2_BUCKET=bucket INTER_UPLOAD_SLEEP_SECONDS=0 \
    bash "$SCRIPT_DIR/$1" "$2") > "$wd.log" 2>&1
  RC=$?; set -e
}
# tree <dir>: every file under a directory with its checksum.
tree() { (cd "$1" && find . -type f -exec sha256sum {} + | LC_ALL=C sort -k2); }

# latest_rules <binary> <R2 directory> <upload script> <tag prefix> <workflow> <id>
latest_rules() {
  local bin="$1" r2="$2" up="$3" tp="$4" wf="$5" id="$6" d="$WORK/$1"
  case_start "$id-10 $bin: prerelease leaves latest alone"
  local before; before="$(tree "$S3/$r2/latest")"
  make_dist "$d/pre" "$bin" "${ALL_PLATFORMS[@]}"
  upload_dist "$up" "$tp/v1.0.2-rc1" "$d/pre"
  [[ "$RC" -eq 0 ]] || fail "$id-10 prerelease upload exited $RC"
  [[ -f "$S3/$r2/v1.0.2-rc1/linux/amd64/$bin" ]] || fail "$id-10 prerelease binaries not uploaded to their version"
  [[ "$(tree "$S3/$r2/latest")" == "$before" ]] || fail "$id-10 a prerelease upload changed latest/"
  python3 - "$REPO_ROOT/.github/workflows/$wf" "$WORK/$id-10" "$r2" > "$WORK/$id-10.chk" 2>&1 <<'PY' || fail "$id-10 $(cat "$WORK/$id-10.chk")"
import os, subprocess, sys, yaml
wf, work, r2 = sys.argv[1:]
jobs = yaml.safe_load(open(wf))["jobs"]
signer = next((j for j in jobs.values() if (j.get("permissions") or {}).get("id-token") == "write"), None)
if signer is None:
    print("no signing job"); sys.exit(1)
step = next((s for s in signer["steps"] if "release-manifest.sh upload" in (s.get("run") or "")), None)
if step is None:
    print("the signing job has no upload step"); sys.exit(1)
os.makedirs(os.path.join(work, ".github/workflows/scripts"), exist_ok=True)
fake = os.path.join(work, ".github/workflows/scripts/release-manifest.sh")
open(fake, "w").write('#!/usr/bin/env bash\nprintf "%s\\n" "$*"\n'); os.chmod(fake, 0o755)
problems = []
for version, want_latest in (("1.0.2-rc1", False), ("1.0.2", True)):
    env = dict(os.environ, VERSION=version, R2_BUCKET="bucket", R2_ENDPOINT="https://r2.invalid")
    out = subprocess.run(["bash", "-euo", "pipefail", "-c", step["run"]], cwd=work, env=env, capture_output=True, text=True)
    args = out.stdout.strip()
    if out.returncode != 0 or f"--dest s3://bucket/{r2}/v{version}/" not in args:
        problems.append(f"{version}: upload step ran '{args}' (exit {out.returncode}) {out.stderr.strip()}")
    if (f"s3://bucket/{r2}/latest/" in args) != want_latest:
        problems.append(f"{version}: latest/ destination is {'missing' if want_latest else 'present'}: '{args}'")
print("\n".join(problems)); sys.exit(1 if problems else 0)
PY

  case_start "$id-11 $bin: the next stable release replaces latest as a whole"
  [[ -f "$S3/$r2/latest/release-manifest.json" ]] || fail "$id-11 fixture: latest/ has no manifest from the signed 1.0.0"
  make_dist "$d/next" "$bin" "${ALL_PLATFORMS[@]}"
  upload_dist "$up" "$tp/v1.0.3" "$d/next"
  [[ "$RC" -eq 0 ]] || fail "$id-11 stable upload exited $RC"
  [[ ! -e "$S3/$r2/latest/release-manifest.json" && ! -e "$S3/$r2/latest/release-manifest.json.sigstore.json" ]] \
    || fail "$id-11 latest/ keeps the older release's manifest next to the 1.0.3 binaries"
  cmp -s "$S3/$r2/latest/linux/arm64/$bin" "$d/next/linux/arm64/$bin" || fail "$id-11 latest/ does not hold the 1.0.3 binaries"
  cmp -s "$S3/$r2/v1.0.0/release-manifest.json" "$d/m.json" || fail "$id-11 the 1.0.0 manifest changed"
}
# stale_signer <binary> <R2 directory> <upload script> <tag prefix> <id>: a
# signing job of an older stable release that runs again after a newer release
# took latest/. It repairs its own version and leaves latest/ to the newer one.
stale_signer() {
  local bin="$1" r2="$2" up="$3" tp="$4" id="$5" d="$WORK/$1" v
  case_start "$id-12 $bin: an older release's signer after a newer release"
  for v in 1.1.0 1.2.0; do
    make_dist "$d/d$v" "$bin" "${ALL_PLATFORMS[@]}"
    upload_dist "$up" "$tp/v$v" "$d/d$v"
    rm_run "$id-12b$v" build --product "$bin" --version "$v" --out "$d/m$v.json" --verify-binaries "$d/d$v"
    rm_run "$id-12s$v" sign "$d/m$v.json"
    rm_run "$id-12u$v" upload --manifest "$d/m$v.json" --dest "s3://bucket/$r2/v$v/" --latest "s3://bucket/$r2/latest/"
    [[ "$RC" -eq 0 && "$(out signature "$id-12u$v")" == signed ]] || fail "$id-12 $v upload: exit $RC, output '$(out signature "$id-12u$v")'"
    cmp -s "$S3/$r2/latest/release-manifest.json" "$d/m$v.json" || fail "$id-12 latest/ does not carry the $v manifest while it serves $v"
  done
  rm -f "$S3/$r2/v1.1.0/release-manifest.json.sigstore.json"
  rm_run "$id-12r" upload --manifest "$d/m1.1.0.json" --dest "s3://bucket/$r2/v1.1.0/" --latest "s3://bucket/$r2/latest/"
  [[ "$RC" -eq 0 && "$(out signature "$id-12r")" == signed ]] || fail "$id-12 rerun of the 1.1.0 signer: exit $RC, output '$(out signature "$id-12r")'"
  [[ -f "$S3/$r2/v1.1.0/release-manifest.json.sigstore.json" ]] || fail "$id-12 the rerun did not repair v1.1.0/"
  cmp -s "$S3/$r2/latest/release-manifest.json" "$d/m1.2.0.json" || fail "$id-12 the 1.1.0 signer overwrote the manifest of latest/, which serves 1.2.0"
  rm_run "$id-12v" verify --manifest "$S3/$r2/latest/release-manifest.json" --bundle "$S3/$r2/latest/release-manifest.json.sigstore.json" --dist "$S3/$r2/latest"
  [[ "$RC" -eq 0 ]] || fail "$id-12 latest/ no longer verifies after the older signer ran again"
}
# strict_skip <binary> <id>: the CLI signing job's two script steps with signing
# skipped while signatures are required: both fail, so the job is red.
strict_skip() {
  local bin="$1" id="$2" d="$WORK/$1"
  case_start "$id-13 $bin: a skip in strict mode fails the signing job"
  cp "$d/m.json" "$d/m13.json"
  RM_ENV=(SKIP_SIGNING="planned rollback" REQUIRE_SIGNATURES=true)
  rm_run "$id-13s" sign "$d/m13.json"
  [[ "$RC" -eq 1 && "$(out signature "$id-13s")" == skipped ]] || fail "$id-13 sign: expected exit 1 and 'skipped', got $RC and '$(out signature "$id-13s")'"
  rm_run "$id-13u" upload --manifest "$d/m13.json" --dest "s3://bucket/$bin-strict/v1.0.0/"
  RM_ENV=()
  [[ "$RC" -eq 1 && "$(out signature "$id-13u")" == skipped ]] || fail "$id-13 upload: expected exit 1 and 'skipped', got $RC and '$(out signature "$id-13u")'"
}
strict_skip bifrost CS
strict_skip bifrost-migration-cli MS
latest_rules bifrost bifrost-cli upload-cli-to-r2.sh cli release-cli.yml CS
stale_signer bifrost bifrost-cli upload-cli-to-r2.sh cli CS
stale_signer bifrost-migration-cli bifrost-migration-cli upload-bifrost-migration-cli-to-r2.sh bifrost-migration-cli MS
latest_rules bifrost-migration-cli bifrost-migration-cli upload-bifrost-migration-cli-to-r2.sh bifrost-migration-cli release-bifrost-migration-cli.yml MS

# ---------------------------------------------------------------------------
# CS-08: workflow wiring and docs. CS-09 (regression): binary names and their
# .sha256 files are unchanged.
# ---------------------------------------------------------------------------
case_start "CS-08 workflow wiring and docs"
python3 - "$REPO_ROOT" > "$WORK/cs08.log" 2>&1 <<'PY' || fail "CS-08 $(cat "$WORK/cs08.log")"
import os, re, sys, yaml
root = sys.argv[1]
problems = []
for wf, product, existing in (("release-cli.yml", "bifrost", {"release-cli": {"contents": "write"}}),
                              ("release-bifrost-migration-cli.yml", "bifrost-migration-cli",
                               {"release-bifrost-migration-cli": {"contents": "write"}})):
    jobs = yaml.safe_load(open(os.path.join(root, ".github/workflows", wf)))["jobs"]
    signers = [n for n, j in jobs.items() if (j.get("permissions") or {}).get("id-token") == "write"]
    if len(signers) != 1:
        problems.append(f"{wf}: expected one job with id-token: write, found {signers}"); continue
    j = jobs[signers[0]]
    run = "\n".join(s.get("run") or "" for s in j.get("steps", []))
    if "release-manifest.sh" not in run or f"--product {product}" not in run:
        problems.append(f"{wf}: signing job does not run release-manifest.sh --product {product}")
    harden = next((s for s in j.get("steps", []) if "harden-runner" in (s.get("uses") or "")), {})
    w = harden.get("with") or {}
    allowed = set(w.get("allowed-endpoints", "").split())
    if w.get("egress-policy") != "block":
        problems.append(f"{wf}: signing job egress is not block")
    for host in ("fulcio.sigstore.dev:443", "rekor.sigstore.dev:443", "tuf-repo-cdn.sigstore.dev:443",
                 "7defe2860d5ee49a1e667e1eeea34b25.r2.cloudflarestorage.com:443"):
        if host not in allowed:
            problems.append(f"{wf}: signing job does not allow {host}")
    t = yaml.safe_dump(j)
    if "REQUIRE_SIGNATURES" not in t or "SKIP_SIGNING" not in t:
        problems.append(f"{wf}: signing job does not pass REQUIRE_SIGNATURES and the skip variable")
    for s in j.get("steps", []):
        u = s.get("uses") or ""
        if u and not re.match(r"^[^@]+@[0-9a-f]{40}$", u.split()[0]):
            problems.append(f"{wf}: action not pinned by SHA: {u}")
    if not isinstance(j.get("timeout-minutes"), int):
        problems.append(f"{wf}: the signing job has no timeout-minutes")
    for want in ("--verify-binaries", "--exclude '*.sha256'", "--latest ", "timeout "):
        if want not in run:
            problems.append(f"{wf}: the signing steps lack {want}")
    if "--also" in run:
        problems.append(f"{wf}: the signing job writes latest/ without checking which release it serves")
    st = j.get("steps", [])
    inst = next((x for x in st if "install-awscli.sh" in (x.get("run") or "")), None)
    conf = next((x for x in st if "configure-r2.sh" in (x.get("run") or "")), None)
    if inst is None or conf is None or st.index(inst) > st.index(conf) or inst.get("env") or (conf.get("env") or {}).get("SKIP_AWSCLI_INSTALL") != "true" \
            or any("secrets." in str(x.get("env")) for x in st[:st.index(conf)]):
        problems.append(f"{wf}: the AWS CLI is not installed pinned, without credentials, before R2 is configured")
    if any("${{" in (x.get("run") or "") for x in st):
        problems.append(f"{wf}: a signing step pastes an expression into its script instead of passing it through env")
    for name, perms in existing.items():
        up = next((x for x in jobs[name].get("steps", []) if "upload-artifact" in (x.get("uses") or "")), {})
        if (up.get("with") or {}).get("retention-days") != 90:
            problems.append(f"{wf}: the checksum artifact is not kept 90 days")
        if (jobs[name].get("permissions") or {}) != perms:
            problems.append(f"{wf}: {name} permissions changed to {jobs[name].get('permissions')}")
        if not any("upload-artifact" in (s.get("uses") or "") for s in jobs[name].get("steps", [])):
            problems.append(f"{wf}: {name} does not hand its checksums to the signing job as a run artifact")
docs = os.path.join(root, "docs/deployment-guides/verify-a-release.mdx")
t = open(docs).read() if os.path.exists(docs) else ""
for wf in ("release-cli.yml", "release-bifrost-migration-cli.yml"):
    if "a re-run cannot help" not in open(os.path.join(root, ".github/workflows", wf)).read():
        problems.append(f"{wf}: the missing-signature annotation does not say when a re-run cannot repair it")
for want in ("bifrost-cli", "bifrost-migration-cli", "re-run the failed signing job (`sign-cli-binaries` or `sign-migration-cli-binaries`)", "`PRODUCT`", "a re-run cannot repair it"):
    if want not in t:
        problems.append(f"verify-a-release docs do not cover {want}")
# Every identity pattern the docs give is anchored and escaped: it matches the
# workflow on main and nothing that merely contains that identity.
patterns = []
for doc in ("docs/deployment-guides/verify-a-release.mdx", "docs/deployment-guides/helm/verify.mdx"):
    text = open(os.path.join(root, doc)).read()
    patterns += re.findall(r"--certificate-identity-regexp\s+'([^']+)'", text) + re.findall(r"IDENTITY='([^']+)'", text)
    patterns += re.findall(r"`(\^https://[^`]+)`", text)
    if re.search(r"--certificate-identity-regexp\s+\"?https://", text) or "exact URL is a valid pattern" in text:
        problems.append(f"{doc}: a plain URL is given to --certificate-identity-regexp, which cosign matches unanchored")
for product_wf in ("release-cli", "release-bifrost-migration-cli", "release-pipeline"):
    good = f"https://github.com/maximhq/bifrost/.github/workflows/{product_wf}.yml@refs/heads/main"
    mine = [p for p in patterns if re.search(p, good)]
    if not mine:
        problems.append(f"the docs give no identity pattern for {product_wf}.yml")
    for p in mine:
        for bad in (good + "-hotfix", good.replace("github.com", "githubXcom"), "https://evil.example/?" + good, good.replace("/heads/", "/tags/")):
            if re.search(p, bad):
                problems.append(f"docs identity pattern {p} also accepts {bad}")
wl = yaml.safe_load(open(os.path.join(root, ".github/workflows/workflow-lint.yml")))
body = "\n".join(s.get("run") or "" for s in (wl["jobs"].get("release-script-tests") or {}).get("steps", []))
if "release-cli-signing.test.sh" not in body:
    problems.append("release-script-tests does not run release-cli-signing.test.sh")
if problems:
    print("\n".join(problems)); sys.exit(1)
PY

case_start "CS-09 binary names and checksum files unchanged"
for s in build-cli-executables.sh:bifrost build-bifrost-migration-cli-executables.sh:bifrost-migration-cli build-executables.sh:bifrost-http; do
  f="${s%%:*}"; n="${s#*:}"
  grep -q "output_name=\"$n\"" "$SCRIPT_DIR/$f" || fail "CS-09 $f no longer names the binary $n"
  grep -q 'shasum -a 256 "$output_name" > "$output_name.sha256"' "$SCRIPT_DIR/$f" || fail "CS-09 $f no longer writes <binary>.sha256"
done
for s in upload-cli-to-r2.sh:bifrost-cli upload-bifrost-migration-cli-to-r2.sh:bifrost-migration-cli upload-to-r2.sh:bifrost; do
  f="${s%%:*}"; n="${s#*:}"
  grep -q "s3://\$R2_BUCKET/$n/\$CLI_VERSION/" "$SCRIPT_DIR/$f" || fail "CS-09 $f no longer uploads to $n/<version>/"
  grep -q "s3://\$R2_BUCKET/$n/latest/" "$SCRIPT_DIR/$f" || fail "CS-09 $f no longer uploads to $n/latest/"
done

finish release-cli-signing.test.sh
