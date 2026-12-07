#!/usr/bin/env bash
set -euo pipefail

# Guards that signing never becomes a gate for the release jobs that exist
# today. A signing job is a job with `id-token: write`, or one that runs cosign
# or a signing script. The rules, for the release workflows:
#
#   SL-1  every job listed in BASELINE below still exists under its name;
#   SL-2  no BASELINE job gains id-token: write (the npm publish jobs already
#         have it for provenance and are listed in ID_TOKEN_BASELINE) or a
#         signing step (those jobs included), and no workflow grants id-token
#         at the top level;
#   SL-3  a BASELINE job may wait on a signing job, or on a job that waits on
#         one, only with `always()` in its `if`, and may test that job's result
#         only together with vars.REQUIRE_SIGNATURES, so a failed or skipped
#         signing job never skips it unless strict mode is on;
#   SL-4  every action is pinned by a 40-character commit SHA with a version
#         comment.
#
# The checks run on the repository (must pass) and on fixture copies that
# break each rule (must fail), so a pass is not vacuous.
#
# Needs: python3 + PyYAML.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WF_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT
FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }

# lint <workflow dir> [nopin]: "nopin" skips SL-4 for fixtures rewritten by
# PyYAML, which drops the version comments.
lint() {
  python3 - "$1" "${2:-}" <<'PY'
import os, re, sys, yaml
wf_dir = sys.argv[1]
check_pins = sys.argv[2] != "nopin"
# Release jobs that must keep their name and must not gain id-token.
BASELINE = {
    "release-pipeline.yml": """check-skip approve-run detect-changes build-gateway test-core test-proxy-e2e
        test-core-integrations test-core-unit approve-flaky-test-core test-memory approve-memory-regression
        resolve-cli-versions test-cli-harness test-vllm test-framework test-plugins test-bifrost-http test-live
        test-migrations test-agentgateway test-api-integrations test-warp test-cost-accuracy test-load-performance
        test-docker-image-amd64 test-docker-image-arm64 core-release framework-release plugins-release
        bifrost-http-prep build-binaries-x86 build-binaries-arm64 bifrost-http-release docker-build-amd64
        docker-build-arm64 docker-manifest docker-build-ubi9-amd64 docker-build-ubi9-arm64 docker-manifest-ubi9
        push-mintlify-changelog pin-deploy-templates notify""".split(),
    "helm-release.yml": ["release"],
    "release-cli.yml": ["check-version", "test-cli", "release-cli", "push-mintlify-changelog"],
    "release-bifrost-migration-cli.yml": ["check-version", "test-bifrost-migration-cli", "release-bifrost-migration-cli"],
    "npx-publish.yml": ["check-skip", "publish-bifrost", "publish-bifrost-cli"],
}
ID_TOKEN_BASELINE = {("npx-publish.yml", "publish-bifrost"), ("npx-publish.yml", "publish-bifrost-cli")}
SIGN_MARKERS = ("cosign ", "cosign-installer", "sign-helm-chart.sh", "sign-docker-image.sh", "release-manifest.sh sign")
problems = []
for wf, baseline in BASELINE.items():
    path = os.path.join(wf_dir, wf)
    text = open(path).read()
    doc = yaml.safe_load(text)
    jobs = doc.get("jobs") or {}
    if (doc.get("permissions") or {}).get("id-token"):
        problems.append(f"SL-2 {wf}: id-token granted at workflow level")
    for name in baseline:
        if name not in jobs:
            problems.append(f"SL-1 {wf}: job '{name}' is gone or renamed")
    def is_signer(n, j):
        # id-token is excused for the npm provenance jobs; a signing step never is.
        if (j.get("permissions") or {}).get("id-token") == "write" and (wf, n) not in ID_TOKEN_BASELINE:
            return True
        body = " ".join(((s.get("run") or "") + " " + (s.get("uses") or "")) for s in j.get("steps", []) if isinstance(s, dict))
        return any(m in body for m in SIGN_MARKERS)
    def needs(j):
        n = j.get("needs") or []
        return [n] if isinstance(n, str) else list(n)
    signers = {n for n, j in jobs.items() if is_signer(n, j)}
    # Jobs that are signers or wait on one, directly or through other jobs.
    gated = set(signers)
    changed = True
    while changed:
        changed = False
        for n, j in jobs.items():
            if n not in gated and any(d in gated for d in needs(j)):
                gated.add(n); changed = True
    for name in baseline:
        j = jobs.get(name)
        if j is None:
            continue
        if (j.get("permissions") or {}).get("id-token") and (wf, name) not in ID_TOKEN_BASELINE:
            problems.append(f"SL-2 {wf}: existing job '{name}' gained id-token")
        if name in signers:
            problems.append(f"SL-2 {wf}: existing job '{name}' now signs; signing belongs in its own job")
        waits = [d for d in needs(j) if d in gated]
        if not waits:
            continue
        cond = str(j.get("if", ""))
        if "always()" not in cond:
            problems.append(f"SL-3 {wf}: '{name}' needs {waits} (signing) without always() in its if")
        for d in waits:
            if f"needs.{d}." in cond and "REQUIRE_SIGNATURES" not in cond:
                problems.append(f"SL-3 {wf}: '{name}' tests needs.{d} without vars.REQUIRE_SIGNATURES")
    for i, line in enumerate(text.splitlines() if check_pins else [], 1):
        m = re.match(r"^\s*-?\s*uses:\s*(\S+)(.*)$", line)
        if not m or m.group(1).startswith("./"):
            continue
        ref, rest = m.group(1), m.group(2)
        if not re.match(r"^[^@]+@[0-9a-f]{40}$", ref) or not re.search(r"#\s*v?\d", rest):
            problems.append(f"SL-4 {wf}:{i}: '{line.strip()}' is not pinned by SHA with a version comment")
# Workflows that are not release workflows but sign: no workflow-level
# id-token, every action pinned.
for wf in ("docker-image-repair.yml",):
    path = os.path.join(wf_dir, wf)
    if not os.path.exists(path):
        continue
    text = open(path).read()
    if (yaml.safe_load(text).get("permissions") or {}).get("id-token"):
        problems.append(f"SL-2 {wf}: id-token granted at workflow level")
    for i, line in enumerate(text.splitlines() if check_pins else [], 1):
        m = re.match(r"^\s*-?\s*uses:\s*(\S+)(.*)$", line)
        if m and not m.group(1).startswith("./") and (not re.match(r"^[^@]+@[0-9a-f]{40}$", m.group(1)) or not re.search(r"#\s*v?\d", m.group(2))):
            problems.append(f"SL-4 {wf}:{i}: '{line.strip()}' is not pinned by SHA with a version comment")
print("\n".join(problems))
sys.exit(1 if problems else 0)
PY
}

# fixture <name>: a copy of the release workflows to break.
fixture() { rm -rf "${WORK:?}/${1:?}"; mkdir -p "$WORK/$1"; cp "$WF_DIR"/{release-pipeline,helm-release,release-cli,release-bifrost-migration-cli,npx-publish}.yml "$WORK/$1/"; }

# add_job <file> <yaml block>: appends a job to the jobs map (jobs is last).
add_job() { printf '\n%s\n' "$2" >> "$1"; }

# SL-00: the repository passes.
lint "$WF_DIR" > "$WORK/repo.log" 2>&1 || fail "SL-00 the release workflows break the signing rules: $(cat "$WORK/repo.log")"

SIGNER='  sign-cli:
    needs: [release-cli]
    runs-on: ubuntu-latest
    permissions:
      id-token: write
    steps:
      - run: cosign sign-blob --yes --bundle b x'

# SL-3: an existing job waits on the signer plainly.
fixture plain
add_job "$WORK/plain/release-cli.yml" "$SIGNER"
python3 - "$WORK/plain/release-cli.yml" <<'PY'
import sys, yaml
p = sys.argv[1]; d = yaml.safe_load(open(p))
d["jobs"]["push-mintlify-changelog"]["needs"] = ["check-version", "release-cli", "sign-cli"]
d["jobs"]["push-mintlify-changelog"].pop("if", None)
yaml.safe_dump(d, open(p, "w"), sort_keys=False)
PY
lint "$WORK/plain" nopin > "$WORK/plain.log" 2>&1 && fail "SL-3 a plain needs on a signing job passed"
grep -q "SL-3 release-cli.yml: 'push-mintlify-changelog'" "$WORK/plain.log" || fail "SL-3 plain needs: wrong finding: $(cat "$WORK/plain.log")"

# SL-3: always() but a bare result check is still a gate.
fixture gate
add_job "$WORK/gate/release-cli.yml" "$SIGNER"
python3 - "$WORK/gate/release-cli.yml" <<'PY'
import sys, yaml
p = sys.argv[1]; d = yaml.safe_load(open(p))
j = d["jobs"]["push-mintlify-changelog"]
j["needs"] = ["check-version", "release-cli", "sign-cli"]
j["if"] = "always() && needs.sign-cli.result == 'success'"
yaml.safe_dump(d, open(p, "w"), sort_keys=False)
PY
lint "$WORK/gate" nopin > "$WORK/gate.log" 2>&1 && fail "SL-3 an ungated result check on a signing job passed"
grep -q "^SL-3 " "$WORK/gate.log" || fail "SL-3 gate: wrong finding: $(cat "$WORK/gate.log")"

# SL-3 allowed form: always(), result tested only with REQUIRE_SIGNATURES.
fixture ok
add_job "$WORK/ok/release-cli.yml" "$SIGNER"
python3 - "$WORK/ok/release-cli.yml" <<'PY'
import sys, yaml
p = sys.argv[1]; d = yaml.safe_load(open(p))
j = d["jobs"]["push-mintlify-changelog"]
j["needs"] = ["check-version", "release-cli", "sign-cli"]
j["if"] = "always() && needs.release-cli.result == 'success' && (vars.REQUIRE_SIGNATURES != 'true' || needs.sign-cli.result == 'success')"
yaml.safe_dump(d, open(p, "w"), sort_keys=False)
PY
lint "$WORK/ok" nopin > "$WORK/ok.log" 2>&1 || fail "SL-3 the allowed form was refused: $(cat "$WORK/ok.log")"

# SL-3 through a job in between: pin-deploy-templates waits on a promote job
# that plainly waits on a signer.
fixture transitive
add_job "$WORK/transitive/release-pipeline.yml" '  sign-image:
    needs: [docker-manifest]
    runs-on: ubuntu-latest
    permissions:
      id-token: write
    steps:
      - run: ./.github/workflows/scripts/sign-docker-image.sh
  promote-latest:
    needs: [sign-image]
    runs-on: ubuntu-latest
    steps:
      - run: ./.github/workflows/scripts/promote-docker-latest.sh'
python3 - "$WORK/transitive/release-pipeline.yml" <<'PY'
import sys, yaml
p = sys.argv[1]; d = yaml.safe_load(open(p))
j = d["jobs"]["pin-deploy-templates"]
j["needs"] = list(j["needs"]) + ["promote-latest"]
j["if"] = "needs.docker-manifest.result == 'success'"
yaml.safe_dump(d, open(p, "w"), sort_keys=False)
PY
lint "$WORK/transitive" nopin > "$WORK/transitive.log" 2>&1 && fail "SL-3 a needs through a job waiting on signing passed"
grep -q "^SL-3 " "$WORK/transitive.log" || fail "SL-3 transitive: wrong finding: $(cat "$WORK/transitive.log")"

# SL-2: an existing job gains id-token.
fixture idtoken
python3 - "$WORK/idtoken/helm-release.yml" <<'PY'
import sys, yaml
p = sys.argv[1]; d = yaml.safe_load(open(p))
d["jobs"]["release"]["permissions"]["id-token"] = "write"
yaml.safe_dump(d, open(p, "w"), sort_keys=False)
PY
lint "$WORK/idtoken" nopin > "$WORK/idtoken.log" 2>&1 && fail "SL-2 id-token on an existing job passed"
grep -q "^SL-2 " "$WORK/idtoken.log" || fail "SL-2 idtoken: wrong finding: $(cat "$WORK/idtoken.log")"

# SL-2: a job allowed id-token for npm provenance gains a signing step. The
# permission is excused, the signing step is not.
fixture npmsign
python3 - "$WORK/npmsign/npx-publish.yml" <<'PY'
import sys, yaml
p = sys.argv[1]; d = yaml.safe_load(open(p))
d["jobs"]["publish-bifrost"]["steps"].append({"run": "cosign sign-blob --yes --bundle b x"})
yaml.safe_dump(d, open(p, "w"), sort_keys=False)
PY
lint "$WORK/npmsign" nopin > "$WORK/npmsign.log" 2>&1 && fail "SL-2 a signing step in an npm publish job passed"
grep -q "^SL-2 npx-publish.yml: existing job 'publish-bifrost' now signs" "$WORK/npmsign.log" || fail "SL-2 npmsign: wrong finding: $(cat "$WORK/npmsign.log")"

# SL-1: a renamed job.
fixture renamed
sed -i 's/^  docker-manifest-ubi9:$/  docker-manifest-ubi-9:/' "$WORK/renamed/release-pipeline.yml"
lint "$WORK/renamed" nopin > "$WORK/renamed.log" 2>&1 && fail "SL-1 a renamed job passed"
grep -q "^SL-1 " "$WORK/renamed.log" || fail "SL-1 renamed: wrong finding: $(cat "$WORK/renamed.log")"

# SL-4: a tag-pinned action.
fixture tagpin
add_job "$WORK/tagpin/release-cli.yml" '  sign-cli:
    runs-on: ubuntu-latest
    steps:
      - uses: sigstore/cosign-installer@v3'
lint "$WORK/tagpin" > "$WORK/tagpin.log" 2>&1 && fail "SL-4 a tag-pinned action passed"
grep -q "^SL-4 " "$WORK/tagpin.log" || fail "SL-4 tagpin: wrong finding: $(cat "$WORK/tagpin.log")"

# SL-2 and SL-4 on the repair workflow.
fixture repairperm
cp "$WF_DIR/docker-image-repair.yml" "$WORK/repairperm/"
sed -i 's/^permissions:$/permissions:\n  id-token: write/' "$WORK/repairperm/docker-image-repair.yml"
lint "$WORK/repairperm" > "$WORK/repairperm.log" 2>&1 && fail "SL-2 workflow-level id-token on the repair workflow passed"
grep -q "^SL-2 docker-image-repair.yml" "$WORK/repairperm.log" || fail "SL-2 repair workflow: wrong finding: $(cat "$WORK/repairperm.log")"
fixture repairpin
sed 's|uses: actions/checkout@[0-9a-f]* # v[0-9.]*|uses: actions/checkout@v6|' "$WF_DIR/docker-image-repair.yml" > "$WORK/repairpin/docker-image-repair.yml"
lint "$WORK/repairpin" > "$WORK/repairpin.log" 2>&1 && fail "SL-4 a tag-pinned action in the repair workflow passed"
grep -q "^SL-4 docker-image-repair.yml" "$WORK/repairpin.log" || fail "SL-4 repair workflow: wrong finding: $(cat "$WORK/repairpin.log")"

if [[ "$FAILED" -ne 0 ]]; then echo "release-signing-lint.test.sh: FAILED" >&2; exit 1; fi
echo "release-signing-lint.test.sh: all cases passed"
