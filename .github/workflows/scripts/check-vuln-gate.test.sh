#!/usr/bin/env bash
set -euo pipefail

# Tests for check-vuln-gate.sh with fixture workflows.
#
# The guard's command line:
#
#   check-vuln-gate.sh [--workflow FILE] [--runner FILE] [--dockerfile FILE]...
#
# Defaults: .github/workflows/release-pipeline.yml,
# .github/workflows/scripts/run-vuln-gate.sh, and transports/Dockerfile plus
# transports/Dockerfile.redhat. --dockerfile may repeat; once given, only the
# files named are read. It evaluates every rule, prints each failure to stderr
# as "FAIL <file> :: <message>", exits 1 when any rule fails, and otherwise
# prints a line starting "OK:" and exits 0.
#
# Every case below starts from one passing fixture (the release pipeline's
# shape with the gate in place) and changes it one way. The fixture is built
# by a small python generator so each case names its change.
#
#   VG-01: the passing fixture passes, and says OK.
#   VG-02 (regression): the real release workflow with any vuln-gate job
#          removed fails, naming the missing gate and an unguarded publisher.
#   VG-03: a publishing job without vuln-gate in needs fails.
#   VG-04: the gate's success only inside an OR fails.
#   VG-05: a publishing job that needs the gate but does not test its result
#          fails.
#   VG-06: continue-on-error on a gate step fails.
#   VG-07: an if on a gate step fails.
#   VG-08: continue-on-error on the gate job fails.
#   VG-09: a gate job that the skip-tests input can skip fails (job output and
#          input spelling).
#   VG-10: a job in neither list fails as unclassified.
#   VG-11: a publishing job that runs git pull fails.
#   VG-12: gate legs given different commits fail.
#   VG-13: the release tag job on a commit other than the scanned one fails.
#   VG-14: a binary builder on a commit other than the scanned one fails.
#   VG-15: a docker builder that can run with an empty release commit fails;
#          the release-commit success form passes.
#   VG-16: a docker builder without the transports diff step fails.
#   VG-17: a docker builder whose diff step comes after the build fails.
#   VG-18: a docker builder whose diff step comes before the release commit
#          checkout fails.
#   VG-19: prep whose commit output is written only when it pushed fails.
#   VG-20: prep without a commit output fails.
#   VG-21: a gate that runs when prep was skipped although a gateway release
#          is due fails.
#   VG-22: a docker-only release (prep skipped, no gateway release) passes
#          with the condition spelled either way.
#   VG-23: a gate that cannot run for a docker-only release fails.
#   VG-24: a Dockerfile with a tag set no linux scan covers fails, per
#          architecture.
#   VG-25: a Dockerfile on another Go version than the gate fails.
#   VG-26: a gate without the UI placeholder step fails.
#   VG-27: a UI placeholder step after the scan fails.
#   VG-28: a gate matrix without both legs fails.
#   VG-29: every failing rule is reported in one run.
#   VG-30: a workflow with no gate job fails.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CHECK="$SCRIPT_DIR/check-vuln-gate.sh"
REPO_ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT
FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }

cat > "$WORK/fixture.py" <<'PY'
"""Writes a release workflow fixture with the vulnerability gate in place,
changed by the named mutations. Usage: fixture.py <out.yml> [mutation...]"""
import sys
import yaml

HARDEN = "step-security/harden-runner@fe104658747b27e96e4f7e80cd0a94068e53901d # v2.16.1"
CHECKOUT = "actions/checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd # v6.0.2"
SETUP_GO = "actions/setup-go@4b73464bb391d4059bd26b0524d20df3927bd417 # v6.3.0"
BUILD_PUSH = "step-security/docker-build-push-action@846549baaf047e867d038826129a64d81df0f704 # v7.1.0"
SCANNED = "${{ needs.vuln-gate-commit.outputs.sha }}"
GATE_OK = "needs.vuln-gate.result == 'success'"
GATEWAY_DUE = "needs.detect-changes.outputs.bifrost-http-needs-release"


def harden(*hosts):
    return {"name": "Harden Runner", "uses": HARDEN,
            "with": {"egress-policy": "block", "allowed-endpoints": "\n".join(hosts) + "\n"}}


def gate_job():
    return {
        "needs": ["check-skip", "detect-changes", "bifrost-http-prep", "vuln-gate-commit"],
        "if": ("always() && needs.check-skip.outputs.should-skip != 'true'"
               " && needs.check-skip.outputs.tests-only != 'true'"
               " && needs.detect-changes.result == 'success'"
               " && needs.vuln-gate-commit.result == 'success'"
               f" && ({GATEWAY_DUE} == 'true' || needs.detect-changes.outputs.docker-needs-release == 'true')"
               " && (needs.bifrost-http-prep.result == 'success'"
               f" || (needs.bifrost-http-prep.result == 'skipped' && {GATEWAY_DUE} != 'true'))"),
        "strategy": {"fail-fast": False, "matrix": {"include": [
            {"leg": "x86", "runner": "builder-8-32"},
            {"leg": "arm64", "runner": "arm-64-2cpu-8gb"},
        ]}},
        "runs-on": "${{ matrix.runner }}",
        "timeout-minutes": 60,
        "permissions": {"contents": "read"},
        "steps": [
            harden("github.com:443", "proxy.golang.org:443", "sum.golang.org:443",
                   "storage.googleapis.com:443", "vuln.go.dev:443"),
            {"name": "Checkout the scanned commit", "uses": CHECKOUT,
             "with": {"ref": SCANNED, "persist-credentials": False}},
            {"name": "Set up Go", "uses": SETUP_GO, "with": {"go-version": "1.27.4"}},
            {"name": "Prepare the embedded UI directory",
             "run": "mkdir -p transports/bifrost-http/ui && touch transports/bifrost-http/ui/.placeholder"},
            {"name": "Scan for reachable vulnerabilities",
             "run": "./.github/workflows/scripts/run-vuln-gate.sh ${{ matrix.leg }}"},
        ],
    }


def docker_builder(arch, ubi):
    flavor = "UBI9 " if ubi else ""
    dockerfile = "./transports/Dockerfile.redhat" if ubi else "./transports/Dockerfile"
    return {
        "needs": ["check-skip", "detect-changes", "bifrost-http-release", "release-commit",
                  "vuln-gate", "vuln-gate-commit"],
        "if": ("always() && needs.check-skip.outputs.should-skip != 'true'"
               " && needs.detect-changes.result == 'success'"
               " && needs.detect-changes.outputs.docker-needs-release == 'true'"
               f" && {GATE_OK}"
               " && needs.release-commit.outputs.sha != ''"
               f" && ({GATEWAY_DUE} == 'false' || needs.bifrost-http-release.result == 'success')"),
        "runs-on": "builder-8-32" if arch == "amd64" else "arm-64-2cpu-8gb",
        "steps": [
            harden("github.com:443", "registry-1.docker.io:443"),
            {"name": "Checkout repository", "uses": CHECKOUT, "with": {"fetch-depth": 0, "fetch-tags": True}},
            {"name": "Determine Docker tags", "id": "tags",
             "run": ('./.github/workflows/scripts/checkout-release-commit.sh'
                     ' "${{ needs.release-commit.outputs.sha }}" "${{ github.ref_name }}"\n'
                     'echo "commit=$(git rev-parse HEAD)" >> "$GITHUB_OUTPUT"\n')},
            {"name": "Check transports is the scanned source",
             "env": {"SCANNED": SCANNED},
             "run": 'git diff --quiet "$SCANNED" HEAD -- transports/\n'},
            {"name": f"Build and push {flavor}{arch} image", "id": "build", "uses": BUILD_PUSH,
             "with": {"context": ".", "file": dockerfile, "push": True, "platforms": f"linux/{arch}"}},
        ],
    }


def binary_builder(platforms, runner):
    return {
        "needs": ["bifrost-http-prep", "detect-changes", "vuln-gate", "vuln-gate-commit"],
        "if": f"always() && {GATE_OK} && needs.bifrost-http-prep.result == 'success'",
        "runs-on": runner,
        "steps": [
            harden("github.com:443", "proxy.golang.org:443"),
            {"name": "Checkout the scanned commit", "uses": CHECKOUT,
             "with": {"ref": SCANNED, "fetch-depth": 0, "fetch-tags": True}},
            {"name": "Build executables",
             "run": f'bash ./.github/workflows/scripts/build-executables.sh "1.0.0" "{platforms}"'},
            {"name": "Upload to R2",
             "run": 'bash ./.github/workflows/scripts/upload-to-r2.sh "transports/v1.0.0"'},
        ],
    }


def follower(needs, run):
    checkout = {"name": "Checkout repository", "uses": CHECKOUT, "with": {"persist-credentials": False}}
    return {
        "needs": needs + ["vuln-gate"],
        "if": f"always() && {GATE_OK} && " + " && ".join(f"needs.{n}.result == 'success'" for n in needs),
        "runs-on": "builder-8-32",
        "steps": [harden("github.com:443"), checkout, {"name": "Publish", "run": run}],
    }


def workflow():
    jobs = {
        "check-skip": {"runs-on": "builder-8-32",
                       "outputs": {"should-skip": "${{ steps.c.outputs.should-skip }}",
                                   "skip-tests": "${{ steps.c.outputs.skip-tests }}",
                                   "tests-only": "${{ steps.c.outputs.tests-only }}"},
                       "steps": [{"id": "c", "run": "echo should-skip=false >> \"$GITHUB_OUTPUT\""}]},
        "detect-changes": {"needs": ["check-skip"], "runs-on": "builder-8-32",
                           "outputs": {"bifrost-http-needs-release": "${{ steps.d.outputs.http }}",
                                       "docker-needs-release": "${{ steps.d.outputs.docker }}"},
                           "steps": [{"id": "d", "run": "echo http=true >> \"$GITHUB_OUTPUT\""}]},
        "test-bifrost-http": {"needs": ["check-skip", "detect-changes"], "runs-on": "builder-8-32",
                              "if": "needs.check-skip.outputs.skip-tests != 'true'",
                              "steps": [{"run": "make test-bifrost-http"}]},
        "core-release": {"needs": ["detect-changes", "test-bifrost-http"], "runs-on": "builder-8-32",
                         "steps": [{"run": "./.github/workflows/scripts/release-core.sh 1.0.0"}]},
        "bifrost-http-prep": {
            "needs": ["check-skip", "detect-changes", "test-bifrost-http"],
            "if": "always() && needs.detect-changes.outputs.bifrost-http-needs-release == 'true'",
            "runs-on": "builder-8-32",
            "outputs": {"success": "${{ steps.prep.outputs.success }}", "sha": "${{ steps.commit.outputs.sha }}"},
            "steps": [
                harden("github.com:443"),
                {"name": "Checkout repository", "uses": CHECKOUT, "with": {"fetch-depth": 0}},
                {"name": "Prep bifrost-http release", "id": "prep",
                 "run": './.github/workflows/scripts/release-bifrost-http-prep.sh "1.0.0"'},
                {"name": "Record the commit to release", "id": "commit",
                 "run": 'echo "sha=$(git rev-parse HEAD)" >> "$GITHUB_OUTPUT"'},
            ],
        },
        "vuln-gate-commit": {
            "needs": ["check-skip", "detect-changes", "bifrost-http-prep"],
            "if": "always() && needs.detect-changes.result == 'success'",
            "runs-on": "builder-8-32",
            "outputs": {"sha": "${{ steps.resolve.outputs.sha }}"},
            "steps": [harden("github.com:443"),
                      {"name": "Resolve the commit to scan", "id": "resolve",
                       "env": {"PREP_SHA": "${{ needs.bifrost-http-prep.outputs.sha }}"},
                       "run": 'echo "sha=${PREP_SHA:-$(git ls-remote origin refs/heads/main | cut -f1)}" >> "$GITHUB_OUTPUT"'}],
        },
        "vuln-gate": gate_job(),
        "build-binaries-x86": binary_builder("darwin/amd64 darwin/arm64 linux/amd64 windows/amd64", "builder-8-32"),
        "build-binaries-arm64": binary_builder("linux/arm64", "arm-64-2cpu-8gb"),
        "sign-gateway-binaries": follower(["build-binaries-x86", "build-binaries-arm64"],
                                          "./.github/workflows/scripts/release-manifest.sh sign release-manifest.json"),
        "bifrost-http-release": {
            "needs": ["build-binaries-x86", "build-binaries-arm64", "detect-changes", "bifrost-http-prep",
                      "sign-gateway-binaries", "vuln-gate", "vuln-gate-commit"],
            "if": (f"always() && {GATE_OK} && needs.build-binaries-x86.result == 'success'"
                   " && needs.build-binaries-arm64.result == 'success'"),
            "runs-on": "builder-8-32",
            "steps": [
                harden("github.com:443"),
                {"name": "Checkout the scanned commit", "uses": CHECKOUT,
                 "with": {"ref": SCANNED, "fetch-depth": 0, "fetch-tags": True}},
                {"name": "Finalize bifrost-http release", "id": "release",
                 "run": './.github/workflows/scripts/release-bifrost-http-finalize.sh "1.0.0"'},
            ],
        },
        "release-commit": {
            "needs": ["detect-changes", "core-release", "bifrost-http-release"],
            "if": "always() && needs.detect-changes.outputs.docker-needs-release == 'true'",
            "runs-on": "builder-8-32",
            "outputs": {"sha": "${{ steps.resolve.outputs.sha }}"},
            "steps": [harden("github.com:443"),
                      {"id": "resolve", "run": 'echo "sha=$(git ls-remote origin refs/heads/main | cut -f1)" >> "$GITHUB_OUTPUT"'}],
        },
        "docker-build-amd64": docker_builder("amd64", False),
        "docker-build-arm64": docker_builder("arm64", False),
        "docker-manifest": follower(["docker-build-amd64", "docker-build-arm64"],
                                    "./.github/workflows/scripts/create-docker-manifest.sh 1.0.0 a b"),
        "docker-build-ubi9-amd64": docker_builder("amd64", True),
        "docker-build-ubi9-arm64": docker_builder("arm64", True),
        "docker-manifest-ubi9": follower(["docker-build-ubi9-amd64", "docker-build-ubi9-arm64"],
                                         "./.github/workflows/scripts/create-docker-manifest-ubi9.sh 1.0.0 a b"),
        "docker-sign": follower(["docker-manifest"], "./.github/workflows/scripts/sign-docker-image.sh"),
        "docker-sign-ubi9": follower(["docker-manifest-ubi9"], "./.github/workflows/scripts/sign-docker-image.sh"),
        "docker-promote-latest": follower(["docker-sign", "docker-sign-ubi9"],
                                          "./.github/workflows/scripts/promote-docker-latest.sh"),
        "notify": {"needs": ["check-skip", "bifrost-http-release", "docker-manifest"], "if": "always()",
                   "runs-on": "builder-8-32", "steps": [{"run": "echo done"}]},
    }
    return {"name": "Release Pipeline", "on": {"push": {"branches": ["main"]}},
            "permissions": {"contents": "read"}, "jobs": jobs}


def step(job, name):
    return next(s for s in job["steps"] if s.get("name") == name)


def drop_step(job, name):
    job["steps"] = [s for s in job["steps"] if s.get("name") != name]


def move_step(job, name, index):
    s = step(job, name)
    job["steps"].remove(s)
    job["steps"].insert(index, s)


GATE_SCAN = "Scan for reachable vulnerabilities"
GATE_UI = "Prepare the embedded UI directory"
DIFF = "Check transports is the scanned source"
PREP_CLAUSE = f"(needs.bifrost-http-prep.result == 'skipped' && {GATEWAY_DUE} != 'true')"


def replace_if(job, old, new):
    assert old in job["if"], (old, job["if"])
    job["if"] = job["if"].replace(old, new)


MUTATIONS = {
    "no-gate-need": lambda j: j["docker-manifest"]["needs"].remove("vuln-gate"),
    "gate-in-or": lambda j: replace_if(j["sign-gateway-binaries"], GATE_OK,
                                       "(needs.vuln-gate.result == 'success' || needs.vuln-gate.result == 'skipped')"),
    "gate-not-tested": lambda j: replace_if(j["docker-promote-latest"], f"{GATE_OK} && ", ""),
    "gate-step-continue": lambda j: step(j["vuln-gate"], GATE_SCAN).update({"continue-on-error": True}),
    "gate-step-if": lambda j: step(j["vuln-gate"], GATE_SCAN).update({"if": "github.event_name == 'push'"}),
    "gate-job-continue": lambda j: j["vuln-gate"].update({"continue-on-error": True}),
    "gate-skip-tests": lambda j: replace_if(j["vuln-gate"], "always() && ",
                                            "always() && needs.check-skip.outputs.skip-tests != 'true' && "),
    "gate-skip-tests-input": lambda j: replace_if(j["vuln-gate"], "always() && ",
                                                  "always() && !inputs.skip_tests && "),
    "unclassified": lambda j: j.update({"publish-extra-image": {"runs-on": "builder-8-32",
                                                                "steps": [{"run": "docker push maximhq/bifrost:extra"}]}}),
    "git-pull": lambda j: j["build-binaries-arm64"]["steps"].insert(
        2, {"name": "Pull latest changes", "run": "git pull origin ${{ github.ref_name }}"}),
    "legs-differ": lambda j: step(j["vuln-gate"], "Checkout the scanned commit")["with"].update(
        {"ref": "${{ matrix.leg == 'x86' && needs.bifrost-http-prep.outputs.sha || github.sha }}"}),
    "release-other-commit": lambda j: step(j["bifrost-http-release"], "Checkout the scanned commit")["with"].pop("ref"),
    "binary-other-commit": lambda j: step(j["build-binaries-x86"], "Checkout the scanned commit")["with"].update(
        {"ref": "${{ github.ref_name }}"}),
    "docker-empty-commit": lambda j: replace_if(j["docker-build-arm64"], " && needs.release-commit.outputs.sha != ''", ""),
    "docker-commit-result": lambda j: replace_if(j["docker-build-arm64"], "needs.release-commit.outputs.sha != ''",
                                                 "needs.release-commit.result == 'success'"),
    "diff-missing": lambda j: drop_step(j["docker-build-ubi9-amd64"], DIFF),
    "diff-after-build": lambda j: move_step(j["docker-build-ubi9-arm64"], DIFF, 4),
    "diff-before-checkout": lambda j: move_step(j["docker-build-amd64"], DIFF, 1),
    "prep-commit-only-on-push": lambda j: step(j["bifrost-http-prep"], "Record the commit to release").update(
        {"if": "steps.prep.outputs.pushed == 'true'"}),
    "prep-no-commit-output": lambda j: j["bifrost-http-prep"]["outputs"].pop("sha"),
    "prep-skipped-due": lambda j: replace_if(j["vuln-gate"], PREP_CLAUSE, "needs.bifrost-http-prep.result == 'skipped'"),
    "docker-only-false": lambda j: replace_if(j["vuln-gate"], f"{GATEWAY_DUE} != 'true'))", f"{GATEWAY_DUE} == 'false'))"),
    "docker-only-blocked": lambda j: replace_if(j["vuln-gate"], " || " + PREP_CLAUSE, ""),
    "ui-missing": lambda j: drop_step(j["vuln-gate"], GATE_UI),
    "ui-after-scan": lambda j: move_step(j["vuln-gate"], GATE_UI, len(j["vuln-gate"]["steps"]) - 1),
    "one-leg": lambda j: j["vuln-gate"]["strategy"]["matrix"]["include"].pop(),
    "no-gate": lambda j: j.pop("vuln-gate"),
    "gate-failure-fn": lambda j: j["vuln-gate"].update({"if": j["vuln-gate"]["if"] + " && failure()"}),
    "gate-spaced-fn": lambda j: j["vuln-gate"].update({"if": j["vuln-gate"]["if"] + " && failure ()"}),
    "gate-success-fn": lambda j: j["vuln-gate"].update({"if": j["vuln-gate"]["if"] + " && success()"}),
    "gate-cancelled-fn": lambda j: j["vuln-gate"].update({"if": j["vuln-gate"]["if"] + " && Cancelled()"}),
    "gate-other-fn": lambda j: j["vuln-gate"].update(
        {"if": j["vuln-gate"]["if"] + " && contains(github.ref, 'nothing')"}),
}

doc = workflow()
for name in sys.argv[2:]:
    MUTATIONS[name](doc["jobs"])
with open(sys.argv[1], "w") as fh:
    yaml.safe_dump(doc, fh, sort_keys=False, width=1000)
PY

# runner <file> [drop-pattern]: the scan table of run-vuln-gate.sh. Each scan
# is a line "scan <leg> <goos>/<goarch> <tags>", tags "-" for none.
runner() {
  cat > "$1" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  x86)
    scan x86 linux/amd64 netgo,osusergo,sqlite_static
    scan x86 linux/amd64 sqlite_static
    scan x86 darwin/amd64 -
    scan x86 darwin/arm64 -
    scan x86 windows/amd64 -
    ;;
  arm64)
    scan arm64 linux/arm64 netgo,osusergo,sqlite_static
    scan arm64 linux/arm64 sqlite_static
    ;;
esac
SH
  if [[ -n "${2:-}" ]]; then
    grep -v -- "$2" "$1" > "$1.tmp" && mv "$1.tmp" "$1"
  fi
}

# dockerfile <file> <go version> <tags>: the builder stage of an image.
dockerfile() {
  cat > "$1" <<DOCKER
FROM node:24-alpine3.24 AS ui-builder
RUN npm ci

  FROM golang:$2-alpine3.24@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS builder
  ENV CGO_ENABLED=1 GOOS=linux
  WORKDIR /app/transports
  RUN go build \\
    -trimpath \\
    -tags "$3" \\
    -ldflags="-w -s -extldflags '-static'" \\
    -o /app/main \\
    ./bifrost-http

FROM alpine:3.24
COPY --from=builder /app/main .
DOCKER
}

runner "$WORK/runner.sh"
dockerfile "$WORK/Dockerfile" 1.27.4 sqlite_static
dockerfile "$WORK/Dockerfile.redhat" 1.27.4 sqlite_static
DEFAULT_FILES=(--runner "$WORK/runner.sh" --dockerfile "$WORK/Dockerfile" --dockerfile "$WORK/Dockerfile.redhat")

# guard <case> [extra guard arguments...]: runs the guard on fixture
# $WORK/<case>.yml with the default runner and Dockerfiles unless the extra
# arguments name others, and leaves its output in $WORK/<case>.log.
guard() {
  local id="$1"; shift
  local args=("$@")
  [[ ${#args[@]} -gt 0 ]] || args=("${DEFAULT_FILES[@]}")
  "$CHECK" --workflow "$WORK/$id.yml" "${args[@]}" > "$WORK/$id.log" 2>&1
}

# passes <case> <mutation...>: the fixture with the mutations must pass.
passes() {
  local id="$1"; shift
  python3 "$WORK/fixture.py" "$WORK/$id.yml" "$@"
  guard "$id" || fail "$id fixture ($*) failed the guard: $(head -5 "$WORK/$id.log")"
}

# fails <case> <job> <message> <mutation...>: the fixture with the mutations
# must fail, and the failure must name the job and contain the message.
fails() {
  local id="$1" job="$2" message="$3"; shift 3
  python3 "$WORK/fixture.py" "$WORK/$id.yml" "$@"
  if guard "$id"; then
    fail "$id ($*) passed the guard"
    return
  fi
  grep -F -- "$message" "$WORK/$id.log" | grep -qF -- "$job" \
    || fail "$id ($*) failure does not say \"$message\" for '$job': $(head -5 "$WORK/$id.log")"
}

# VG-01
passes VG-01
grep -q '^OK:' "$WORK/VG-01.log" || fail "VG-01 a passing run does not print OK: $(head -3 "$WORK/VG-01.log")"

# VG-02: the real workflow with the gate job and every need of it removed.
# Before the gate lands this is today's workflow; after, it proves the guard
# notices the gate's removal.
python3 - "$REPO_ROOT/.github/workflows/release-pipeline.yml" "$WORK/VG-02.yml" <<'PY'
import sys
import yaml
doc = yaml.safe_load(open(sys.argv[1]))
doc["jobs"].pop("vuln-gate", None)
for job in doc["jobs"].values():
    needs = job.get("needs")
    if isinstance(needs, list) and "vuln-gate" in needs:
        needs.remove("vuln-gate")
    elif needs == "vuln-gate":
        job.pop("needs")
yaml.safe_dump(doc, open(sys.argv[2], "w"), sort_keys=False, width=1000)
PY
if "$CHECK" --workflow "$WORK/VG-02.yml" > "$WORK/VG-02.log" 2>&1; then
  fail "VG-02 the release workflow without a gate passed"
else
  grep -qF "no job 'vuln-gate'" "$WORK/VG-02.log" || fail "VG-02 failure does not name the missing gate: $(head -3 "$WORK/VG-02.log")"
  grep -F "does not need vuln-gate" "$WORK/VG-02.log" | grep -qF "build-binaries-x86" \
    || fail "VG-02 failure does not name the unguarded binary builder: $(head -3 "$WORK/VG-02.log")"
fi

fails VG-03 docker-manifest "publishes the gateway but does not need vuln-gate" no-gate-need
fails VG-04 sign-gateway-binaries "top-level AND term" gate-in-or
fails VG-05 docker-promote-latest "top-level AND term" gate-not-tested
fails VG-06 vuln-gate "has continue-on-error" gate-step-continue
fails VG-07 vuln-gate "has an if" gate-step-if
fails VG-08 vuln-gate "job 'vuln-gate' has continue-on-error" gate-job-continue
fails VG-09 vuln-gate "is skipped by skip-tests" gate-skip-tests
fails VG-09b vuln-gate "is skipped by skip-tests" gate-skip-tests-input
fails VG-10 publish-extra-image "is not classified" unclassified
fails VG-11 build-binaries-arm64 "publishes the gateway and runs git pull" git-pull
fails VG-12 vuln-gate "does not check out the scanned commit" legs-differ
fails VG-13 bifrost-http-release "does not check out the scanned commit" release-other-commit
fails VG-14 build-binaries-x86 "does not check out the scanned commit" binary-other-commit
fails VG-15 docker-build-arm64 "can build with an empty release commit" docker-empty-commit
passes VG-15b docker-commit-result
fails VG-16 docker-build-ubi9-amd64 "has no transports diff step" diff-missing
fails VG-17 docker-build-ubi9-arm64 "runs the transports diff step after the build" diff-after-build
fails VG-18 docker-build-amd64 "runs the transports diff step before it checks out the release commit" diff-before-checkout
fails VG-19 bifrost-http-prep "does not always output the commit" prep-commit-only-on-push
fails VG-20 bifrost-http-prep "does not always output the commit" prep-no-commit-output
fails VG-21 vuln-gate "runs when bifrost-http-prep was skipped although a gateway release is due" prep-skipped-due
passes VG-22 docker-only-false
fails VG-23 vuln-gate "cannot run for a docker-only release" docker-only-blocked

# VG-24: a tag set no scan covers, then a scan table that drops the arm64
# image configuration.
python3 "$WORK/fixture.py" "$WORK/VG-24.yml"
dockerfile "$WORK/Dockerfile.extra" 1.27.4 "sqlite_static,jsoniter"
if guard VG-24 --runner "$WORK/runner.sh" --dockerfile "$WORK/Dockerfile.extra"; then
  fail "VG-24 a Dockerfile with uncovered tags passed"
else
  grep -F "no linux/amd64 scan covers" "$WORK/VG-24.log" | grep -qF "sqlite_static,jsoniter" \
    || fail "VG-24 failure does not name the uncovered tags: $(head -3 "$WORK/VG-24.log")"
fi
runner "$WORK/runner-noarm.sh" "scan arm64 linux/arm64 sqlite_static"
cp "$WORK/VG-24.yml" "$WORK/VG-24b.yml"
if guard VG-24b --runner "$WORK/runner-noarm.sh" --dockerfile "$WORK/Dockerfile"; then
  fail "VG-24b images built for arm64 with no arm64 image scan passed"
else
  grep -qF "no linux/arm64 scan covers" "$WORK/VG-24b.log" \
    || fail "VG-24b failure does not name the uncovered architecture: $(head -3 "$WORK/VG-24b.log")"
fi

# VG-25
dockerfile "$WORK/Dockerfile.newgo" 1.27.5 sqlite_static
cp "$WORK/VG-24.yml" "$WORK/VG-25.yml"
if guard VG-25 --runner "$WORK/runner.sh" --dockerfile "$WORK/Dockerfile.newgo"; then
  fail "VG-25 a Dockerfile on another Go version passed"
else
  grep -F "sets up Go 1.27.4" "$WORK/VG-25.log" | grep -qF "1.27.5" \
    || fail "VG-25 failure does not name both Go versions: $(head -3 "$WORK/VG-25.log")"
fi

fails VG-26 vuln-gate "has no UI placeholder step before the scan" ui-missing
fails VG-27 vuln-gate "has no UI placeholder step before the scan" ui-after-scan
fails VG-28 vuln-gate "does not scan both legs (x86, arm64)" one-leg

# VG-29
python3 "$WORK/fixture.py" "$WORK/VG-29.yml" no-gate-need git-pull ui-missing
if guard VG-29; then
  fail "VG-29 a workflow failing three rules passed"
else
  for m in "does not need vuln-gate" "runs git pull" "no UI placeholder step"; do
    grep -qF "$m" "$WORK/VG-29.log" || fail "VG-29 the rule \"$m\" did not report when others failed"
  done
fi

# VG-66: the gate's if uses no status function but always(), in any letter
# case, and no function the guard cannot evaluate.
fails VG-66 vuln-gate "uses failure() in its if" gate-failure-fn
fails VG-66g vuln-gate "uses failure() in its if" gate-spaced-fn
fails VG-66b vuln-gate "uses success() in its if" gate-success-fn
fails VG-66c vuln-gate "uses cancelled() in its if" gate-cancelled-fn
fails VG-66d vuln-gate "calls contains(), which the guard cannot evaluate" gate-other-fn

fails VG-30 vuln-gate "no job 'vuln-gate'" no-gate

if [[ "$FAILED" -ne 0 ]]; then echo "check-vuln-gate.test.sh: FAILED" >&2; exit 1; fi
echo "check-vuln-gate.test.sh: all cases passed"
