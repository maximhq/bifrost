#!/usr/bin/env bash
set -euo pipefail

# Tests for check-egress-allowlist.sh with fixture workflows.
#
#   EA-01 (regression): the release workflows this check guards for signing
#          pass (the whole-repository run also carries the provider-harness
#          host guard, which is outside these cases).
#   EA-02: a blocked-egress job that runs cosign (or installs it) without the
#          Sigstore hosts fails the check, naming the job and the missing hosts.
#   EA-03: the same job with fulcio.sigstore.dev, rekor.sigstore.dev and
#          tuf-repo-cdn.sigstore.dev allowlisted passes.
#   EA-04 (regression): an audit-mode job running cosign is not checked.
#   EA-07: a matrix job that runs the vulnerability gate, each leg on a build
#          job's runner, passes with the hosts its legs reach and fails
#          naming each one removed (apt and its SRV probes on either leg,
#          GitHub downloads, the Go proxy, toolchain store, checksum and
#          vulnerability databases); a leg on a runner no build runs on fails;
#          a job running only the gate tool's unit tests is not held to them.
#   EA-08: an apt-using matrix job is checked for every runner its matrix
#          names, so an arm64 runner needs ports.ubuntu.com.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CHECK="$SCRIPT_DIR/check-egress-allowlist.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT
FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }

HARDEN='step-security/harden-runner@fe104658747b27e96e4f7e80cd0a94068e53901d # v2.16.1'

# fixture <file> <policy> <hosts> <run line>
fixture() {
  cat > "$1" <<YML
name: fixture
on: push
jobs:
  sign-thing:
    runs-on: ubuntu-latest
    permissions:
      id-token: write
    steps:
      - uses: $HARDEN
        with:
          egress-policy: $2
          allowed-endpoints: >
$(for h in $3; do printf '            %s\n' "$h"; done)
      - run: $4
YML
}

# EA-01
WF="$SCRIPT_DIR/.."
"$CHECK" "$WF/helm-release.yml" "$WF/release-cli.yml" "$WF/release-bifrost-migration-cli.yml" "$WF/workflow-lint.yml" "$WF/npx-publish.yml" \
  > "$WORK/ea01.log" 2>&1 || fail "EA-01 the release workflows fail the check: $(tail -3 "$WORK/ea01.log")"

# EA-02
fixture "$WORK/ea02.yml" block "github.com:443" "cosign sign-blob --yes --bundle b.json file"
if "$CHECK" "$WORK/ea02.yml" > "$WORK/ea02.log" 2>&1; then
  fail "EA-02 a cosign job without Sigstore hosts passed"
else
  grep -q "sign-thing" "$WORK/ea02.log" || fail "EA-02 failure does not name the job"
  grep -q "fulcio.sigstore.dev:443" "$WORK/ea02.log" || fail "EA-02 failure does not name fulcio.sigstore.dev:443"
fi
fixture "$WORK/ea02b.yml" block "github.com:443" "./.github/workflows/scripts/sign-helm-chart.sh"
sed -i 's|      - run: ./.github|      - uses: sigstore/cosign-installer@0000000000000000000000000000000000000000 # v3\n      - run: ./.github|' "$WORK/ea02b.yml"
"$CHECK" "$WORK/ea02b.yml" > "$WORK/ea02b.log" 2>&1 && fail "EA-02b a job installing cosign without Sigstore hosts passed"

# EA-03
fixture "$WORK/ea03.yml" block "github.com:443 fulcio.sigstore.dev:443 rekor.sigstore.dev:443 tuf-repo-cdn.sigstore.dev:443" "cosign sign-blob --yes --bundle b.json file"
"$CHECK" "$WORK/ea03.yml" > "$WORK/ea03.log" 2>&1 || fail "EA-03 a complete Sigstore allowlist failed: $(tail -2 "$WORK/ea03.log")"

# EA-04
fixture "$WORK/ea04.yml" audit "" "cosign sign-blob --yes --bundle b.json file"
"$CHECK" "$WORK/ea04.yml" > "$WORK/ea04.log" 2>&1 || fail "EA-04 an audit-mode job was checked: $(tail -2 "$WORK/ea04.log")"

# EA-05: every guard runs even when an earlier one fails, and the exit status
# is non-zero when any failed.
fixture "$WORK/ea05.yml" block "github.com:443" "sudo apt-get update && cosign sign-blob --yes --bundle b.json file"
if "$CHECK" "$WORK/ea05.yml" > "$WORK/ea05.log" 2>&1; then
  fail "EA-05 a job failing two guards passed"
else
  grep -q "archive.ubuntu.com" "$WORK/ea05.log" || fail "EA-05 the APT guard did not report"
  grep -q "fulcio.sigstore.dev:443" "$WORK/ea05.log" || fail "EA-05 the Sigstore guard did not run after the APT guard failed"
fi

# EA-06: the whole-repository run reaches the Sigstore guard, whatever the
# other guards find, and it covers every workflow that signs.
"$CHECK" > "$WORK/ea06.log" 2>&1 || true
SIGNERS="$(python3 - "$WF" <<'PY'
import glob, os, sys, yaml
n = 0
for path in glob.glob(os.path.join(sys.argv[1], "*.yml")):
    for job in (yaml.safe_load(open(path)).get("jobs") or {}).values():
        runs = " ".join(s.get("run") or "" for s in job.get("steps") or [] if isinstance(s, dict))
        if (job.get("permissions") or {}).get("id-token") == "write" and any(
                x in runs for x in ("sign-helm-chart.sh", "sign-docker-image.sh", "release-manifest.sh sign")):
            n += 1
print(n)
PY
)"
GUARDED="$(sed -n 's/^OK: all \([0-9]*\) signing blocked-egress job(s).*/\1/p' "$WORK/ea06.log")"
[[ -n "$GUARDED" && "$GUARDED" -ge 1 && "$GUARDED" -eq "$SIGNERS" ]] \
  || fail "EA-06 the Sigstore guard checked '${GUARDED}' signing jobs in the whole-repository run, the workflows hold ${SIGNERS}: $(grep -E 'signs with cosign' "$WORK/ea06.log" | head -3)"

# gate_fixture <file> [drop-host] [runner-override]: two build jobs and a gate
# whose legs run on their runners; the gate allowlists what its legs reach,
# minus drop-host.
gate_fixture() {
  python3 - "$HARDEN" "$@" <<'PY'
import sys
import yaml

harden, out = sys.argv[1], sys.argv[2]
drop = sys.argv[3] if len(sys.argv) > 3 else ""
arm_runner = sys.argv[4] if len(sys.argv) > 4 and sys.argv[4] else "arm-64-2cpu-8gb"
APT_X86 = ["archive.ubuntu.com:443", "_https._tcp.archive.ubuntu.com:443", "esm.ubuntu.com:443",
           "_https._tcp.esm.ubuntu.com:443", "_https._tcp.motd.ubuntu.com:443",
           "packages.microsoft.com:443", "_https._tcp.packages.microsoft.com:443"]
APT_ARM = ["ports.ubuntu.com:443", "_https._tcp.ports.ubuntu.com:443"]
SHARED = ["github.com:443", "api.github.com:443", "release-assets.githubusercontent.com:443",
          "proxy.golang.org:443", "storage.googleapis.com:443"]
BUILD_ONLY = ["registry.npmjs.org:443", "abc.r2.cloudflarestorage.com:443"]


def job(runner, hosts, *runs, **extra):
    steps = [{"uses": harden, "with": {"egress-policy": "block", "allowed-endpoints": "\n".join(hosts) + "\n"}}]
    return dict(extra, **{"runs-on": runner, "steps": steps + [{"run": r} for r in runs]})


gate_hosts = [h for h in APT_X86 + APT_ARM + SHARED + ["sum.golang.org:443", "vuln.go.dev:443"] if h != drop]
doc = {"name": "fixture", "on": "push", "jobs": {
    "build-x86": job("builder-8-32", APT_X86 + SHARED + BUILD_ONLY,
                     "bash ./.github/workflows/scripts/install-cross-compilers.sh",
                     'bash ./.github/workflows/scripts/build-executables.sh 1.0.0 "linux/amd64"'),
    "build-arm64": job("arm-64-2cpu-8gb", APT_ARM + SHARED + BUILD_ONLY,
                       "bash ./.github/workflows/scripts/install-arm64-runner-deps.sh build",
                       'bash ./.github/workflows/scripts/build-executables.sh 1.0.0 "linux/arm64"'),
    "vuln-gate": job("${{ matrix.runner }}", gate_hosts,
                     'case "$LEG" in\n  x86) bash ./.github/workflows/scripts/install-cross-compilers.sh ;;\n'
                     '  arm64) bash ./.github/workflows/scripts/install-arm64-runner-deps.sh build ;;\nesac\n',
                     "./.github/workflows/scripts/run-vuln-gate.sh ${{ matrix.leg }}",
                     strategy={"matrix": {"include": [{"leg": "x86", "runner": "builder-8-32"},
                                                      {"leg": "arm64", "runner": arm_runner}]}}),
}}
with open(out, "w") as fh:
    yaml.safe_dump(doc, fh, sort_keys=False, width=1000)
PY
}

# EA-07
gate_fixture "$WORK/ea07.yml"
"$CHECK" "$WORK/ea07.yml" > "$WORK/ea07.log" 2>&1 || fail "EA-07 the complete gate allowlist failed: $(grep FAIL "$WORK/ea07.log" | head -3)"
grep -q "OK: all 1 vulnerability gate" "$WORK/ea07.log" || fail "EA-07 the gate job was not checked: $(tail -2 "$WORK/ea07.log")"
for host in ports.ubuntu.com:443 _https._tcp.ports.ubuntu.com:443 archive.ubuntu.com:443 \
  _https._tcp.packages.microsoft.com:443 github.com:443 release-assets.githubusercontent.com:443 \
  proxy.golang.org:443 storage.googleapis.com:443 sum.golang.org:443 vuln.go.dev:443; do
  gate_fixture "$WORK/ea07-$host.yml" "$host"
  if "$CHECK" "$WORK/ea07-$host.yml" > "$WORK/ea07-$host.log" 2>&1; then
    fail "EA-07 a gate allowlist without $host passed"
  else
    grep -F "job 'vuln-gate' runs the vulnerability gate under egress-policy: block but omits" "$WORK/ea07-$host.log" | grep -qF "$host" \
      || fail "EA-07 the failure without $host does not name it for the gate: $(grep FAIL "$WORK/ea07-$host.log" | head -2)"
  fi
done
gate_fixture "$WORK/ea07b.yml" "" "arm-64-other"
if "$CHECK" "$WORK/ea07b.yml" > "$WORK/ea07b.log" 2>&1; then
  fail "EA-07b a gate leg on a runner no build runs on passed"
else
  grep -qF "runs a gate leg on arm-64-other, where no build job runs" "$WORK/ea07b.log" \
    || fail "EA-07b the failure does not name the leg's runner: $(grep FAIL "$WORK/ea07b.log" | head -2)"
fi
fixture "$WORK/ea07c.yml" block "github.com:443 proxy.golang.org:443 sum.golang.org:443" "cd .github/workflows/scripts/vulngate && GOWORK=off go test ./..."
"$CHECK" "$WORK/ea07c.yml" > "$WORK/ea07c.log" 2>&1 || fail "EA-07c the gate tool's unit tests were held to the gate's hosts: $(tail -2 "$WORK/ea07c.log")"

# EA-08: the apt rule reads a matrix runner as each runner it names.
grep -qF "job 'vuln-gate' runs apt-get under egress-policy: block but needs ports.ubuntu.com:443" "$WORK/ea07-ports.ubuntu.com:443.log" \
  || fail "EA-08 the apt rule did not check the matrix's arm64 runner: $(grep FAIL "$WORK/ea07-ports.ubuntu.com:443.log" | head -2)"

if [[ "$FAILED" -ne 0 ]]; then echo "check-egress-allowlist.test.sh: FAILED" >&2; exit 1; fi
echo "check-egress-allowlist.test.sh: all cases passed"
