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
#   VG-31: a scan step with a working-directory fails.
#   VG-32: cgo turned off around the scan fails (CGO_ENABLED, VULN_GATE_CGO).
#   VG-33: GOOS set on the gate job fails.
#   VG-34: GOWORK set for the whole workflow fails.
#   VG-35: a scan step that runs more than run-vuln-gate.sh fails.
#   VG-36: a gate leg moved to a runner other than its build's fails.
#   VG-37: a gate without the build legs' compiler installs before the scan
#          fails (no install step, arm64 without "build"), and so does a
#          build that stops running the installer the gate copies.
#   VG-38: an if on a vuln-gate-commit step fails.
#   VG-39: continue-on-error on a scanned-commit checkout fails.
#   VG-40: an if on a docker builder's diff step, or continue-on-error on its
#          release commit checkout, fails.
#   VG-41: harden-runner in audit mode on the gate or vuln-gate-commit fails.
#   VG-42: text only in a comment satisfies no check (the diff step, prep's
#          commit step, the scan step).
#   VG-43: a runner script that scans from another directory, with cgo off,
#          without GOOS or the tags, another package, or GOWORK set fails.
#   VG-45: a job that reads needs.vuln-gate-commit without needing it fails.
#   VG-46: a gate that cannot run for a gateway release fails.
#   VG-47: a default working-directory on the gate job or the workflow fails.
#   VG-48: a Dockerfile or runner script the guard cannot read fails.
#   VG-49: each of the 13 publishing jobs without the gate in needs fails.
#   VG-60..63: gate env writes, scan shell and checkout inputs; the resolver's
#          env bindings and checkout; direct needs and always(); image build
#          context, Dockerfile and platform (each block below says more).
#   VG-44: a Dockerfile with no literal FROM golang:<x.y.z>, no go build, a
#          go build only in a comment, or one of another package fails.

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


COMMIT_IF = ("always() && needs.check-skip.outputs.should-skip != 'true'"
             " && needs.check-skip.outputs.tests-only != 'true'"
             " && needs.detect-changes.result == 'success'"
             f" && ({GATEWAY_DUE} == 'true' || needs.detect-changes.outputs.docker-needs-release == 'true')"
             " && (needs.bifrost-http-prep.result == 'success'"
             f" || (needs.bifrost-http-prep.result == 'skipped' && {GATEWAY_DUE} != 'true'))")
RESOLVE_RUN = ('./.github/workflows/scripts/resolve-scan-commit.sh "$PREP_RESULT" "$PREP_SHA" '
               '"$GATEWAY_RELEASE" "$REPO_URL" "$BRANCH"\n')
RESOLVE_ENV = {"PREP_RESULT": "${{ needs.bifrost-http-prep.result }}",
               "PREP_SHA": "${{ needs.bifrost-http-prep.outputs.sha }}",
               "GATEWAY_RELEASE": f"${{{{ {GATEWAY_DUE} }}}}",
               "REPO_URL": "${{ github.server_url }}/${{ github.repository }}", "BRANCH": "${{ github.ref_name }}"}
RESOLVE_STEP = "Resolve the commit to scan"
RELEASE_STEP = "Check out the release commit and verify it is the scanned source"
RELEASE_RUN = './.github/workflows/scripts/checkout-release-commit.sh "$RELEASE_SHA" "$BRANCH" "$SCANNED_SHA"'


def gate_job():
    return {
        "needs": ["check-skip", "detect-changes", "bifrost-http-prep", "vuln-gate-commit"],
        "if": COMMIT_IF.replace(" && needs.detect-changes.result == 'success'",
                                " && needs.detect-changes.result == 'success' && needs.vuln-gate-commit.result == 'success'"),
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
            {"name": INSTALL, "env": {"LEG": "${{ matrix.leg }}"},
             "run": ('case "$LEG" in\n'
                     '  x86) bash ./.github/workflows/scripts/install-cross-compilers.sh ;;\n'
                     '  arm64) bash ./.github/workflows/scripts/install-arm64-runner-deps.sh build ;;\n'
                     'esac\n')},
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
            {"name": RELEASE_STEP,
             "env": {"RELEASE_SHA": "${{ needs.release-commit.outputs.sha }}", "BRANCH": "${{ github.ref_name }}",
                     "SCANNED_SHA": SCANNED},
             "run": RELEASE_RUN},
            {"name": "Determine Docker tags", "id": "tags",
             "run": 'echo "commit=$(git rev-parse HEAD)" >> "$GITHUB_OUTPUT"\n'},
            {"name": f"Build and push {flavor}{arch} image", "id": "build", "uses": BUILD_PUSH,
             "with": {"context": ".", "file": dockerfile, "push": True, "platforms": f"linux/{arch}"}},
        ],
    }


INSTALL = "Install the C compilers the builds use"


def binary_builder(platforms, runner, installer):
    return {
        "needs": ["bifrost-http-prep", "detect-changes", "vuln-gate", "vuln-gate-commit"],
        "if": f"always() && {GATE_OK} && needs.bifrost-http-prep.result == 'success'",
        "runs-on": runner,
        "steps": [
            harden("github.com:443", "proxy.golang.org:443"),
            {"name": "Checkout the scanned commit", "uses": CHECKOUT,
             "with": {"ref": SCANNED, "fetch-depth": 0, "fetch-tags": True}},
            {"name": "Install toolchains", "run": f"bash ./.github/workflows/scripts/{installer}"},
            {"name": "Set up Go", "uses": SETUP_GO, "with": {"go-version": "1.27.4"}},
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
            "if": COMMIT_IF,
            "runs-on": "builder-8-32",
            "outputs": {"sha": "${{ steps.resolve.outputs.sha }}"},
            "steps": [harden("github.com:443"),
                      {"name": "Checkout the resolver", "uses": CHECKOUT, "with": {"persist-credentials": False}},
                      {"name": RESOLVE_STEP, "id": "resolve", "env": dict(RESOLVE_ENV), "run": RESOLVE_RUN}],
        },
        "vuln-gate": gate_job(),
        "build-binaries-x86": binary_builder("darwin/amd64 darwin/arm64 linux/amd64 windows/amd64", "builder-8-32",
                                             "install-cross-compilers.sh"),
        "build-binaries-arm64": binary_builder("linux/arm64", "arm-64-2cpu-8gb",
                                               "install-arm64-runner-deps.sh node build aws"),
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
DIFF = RELEASE_STEP


def insert_after(job, name, new):
    job["steps"].insert(job["steps"].index(step(job, name)) + 1, new)
PREP_CLAUSE = f"(needs.bifrost-http-prep.result == 'skipped' && {GATEWAY_DUE} != 'true')"


def replace_if(job, old, new):
    assert old in job["if"], (old, job["if"])
    job["if"] = job["if"].replace(old, new)


MUTATIONS = {
    "gate-env-write": lambda j: step(j["vuln-gate"], GATE_UI).update(
        {"run": step(j["vuln-gate"], GATE_UI)["run"] + '\necho "GOFLAGS=-tags=other" >> "$GITHUB_ENV"'}),
    "gate-path-write": lambda j: step(j["vuln-gate"], GATE_UI).update(
        {"run": step(j["vuln-gate"], GATE_UI)["run"] + '\necho "$PWD/bin" >> "$GITHUB_PATH"'}),
    "scan-shell": lambda j: step(j["vuln-gate"], GATE_SCAN).update({"shell": "bash -c 'bash {0} || true'"}),
    "scan-timeout": lambda j: step(j["vuln-gate"], GATE_SCAN).update({"timeout-minutes": 1}),
    "gate-default-shell": lambda j: j["vuln-gate"].update({"defaults": {"run": {"shell": "bash -c 'bash {0} || true'"}}}),
    "gate-checkout-repository": lambda j: step(j["vuln-gate"], "Checkout the scanned commit")["with"].update(
        {"repository": "someone/else"}),
    "gate-upper-never": lambda j: j["vuln-gate"].update({"if": j["vuln-gate"]["if"] + " && NEEDS.Bifrost-Http-Prep.Result == 'never'"}),
    "publisher-upper-term": lambda j: replace_if(j["docker-manifest"], GATE_OK, "NEEDS.Vuln-Gate.Result == 'SUCCESS'"),
    "build-go-version": lambda j: step(j["build-binaries-arm64"], "Set up Go")["with"].update({"go-version": "1.27.5"}),
    "ui-dir-only": lambda j: step(j["vuln-gate"], GATE_UI).update({"run": "mkdir -p transports/bifrost-http/ui"}),
    "install-reversed": lambda j: step(j["vuln-gate"], INSTALL).update({"run": step(j["vuln-gate"], INSTALL)["run"]
                                      .replace("x86)", "LEGX)").replace("arm64)", "x86)").replace("LEGX)", "arm64)")}),
    "install-no-leg-env": lambda j: step(j["vuln-gate"], INSTALL).pop("env"),
    "build-fewer-platforms": lambda j: step(j["build-binaries-x86"], "Build executables").update(
        {"run": step(j["build-binaries-x86"], "Build executables")["run"].replace(" darwin/arm64", "")}),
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
    "pin-or-true": lambda j: step(j["docker-build-amd64"], DIFF).update({"run": RELEASE_RUN + " || true"}),
    "pin-echo": lambda j: step(j["docker-build-arm64"], DIFF).update({"run": "echo " + RELEASE_RUN}),
    "pin-other-revision": lambda j: step(j["docker-build-ubi9-amd64"], DIFF)["env"].update(
        {"SCANNED_SHA": "${{ needs.release-commit.outputs.sha }}"}),
    "pin-extra-env": lambda j: step(j["docker-build-amd64"], DIFF)["env"].update({"GIT_DIR": "/tmp/other"}),
    "checkout-after-pin": lambda j: insert_after(j["docker-build-ubi9-arm64"], DIFF,
                                                 {"name": "Checkout again", "uses": CHECKOUT}),
    "git-checkout-after-pin": lambda j: insert_after(j["docker-build-amd64"], DIFF,
                                                     {"name": "Use main", "run": "git checkout main"}),
    "helper-in-tags": lambda j: step(j["docker-build-arm64"], "Determine Docker tags").update(
        {"run": './.github/workflows/scripts/checkout-release-commit.sh "$RELEASE_SHA" main\n'}),
    "commit-missing": lambda j: j.pop("vuln-gate-commit"),
    **{f"git-{c}": (lambda c: lambda j: j["bifrost-http-release"]["steps"].append(
        {"name": f"git {c}", "run": f"git -C . fetch origin && git {c} {a}"}))(c)
       for c, a in (("switch", "main"), ("reset", "--hard origin/main"), ("merge", "origin/main"),
                    ("rebase", "origin/main"), ("cherry-pick", "abc123"),
                    ("restore", "--source origin/main -- transports"), ("read-tree", "-u --reset origin/main"),
                    ("apply", "change.patch"), ("stash", "pop"))},
    "commit-output-other": lambda j: j["vuln-gate-commit"]["outputs"].update({"sha": "${{ github.sha }}"}),
    "commit-other-run": lambda j: step(j["vuln-gate-commit"], RESOLVE_STEP).update(
        {"run": 'echo "sha=$PREP_SHA" >> "$GITHUB_OUTPUT"\n'}),
    "commit-run-or-true": lambda j: step(j["vuln-gate-commit"], RESOLVE_STEP).update(
        {"run": RESOLVE_RUN.strip() + " || true\n"}),
    "commit-no-prep-sha": lambda j: step(j["vuln-gate-commit"], RESOLVE_STEP)["env"].pop("PREP_SHA"),
    "commit-prep-sha-other": lambda j: step(j["vuln-gate-commit"], RESOLVE_STEP)["env"].update(
        {"PREP_SHA": "${{ github.sha }}"}),
    "commit-gateway-other": lambda j: step(j["vuln-gate-commit"], RESOLVE_STEP)["env"].update(
        {"GATEWAY_RELEASE": "false"}),
    "commit-no-checkout": lambda j: j["vuln-gate-commit"]["steps"].pop(1),
    "commit-checkout-other": lambda j: step(j["vuln-gate-commit"], "Checkout the resolver")["with"].update(
        {"ref": "main"}),
    "commit-no-always": lambda j: replace_if(j["vuln-gate-commit"], "always() && ", ""),
    "gate-no-always": lambda j: replace_if(j["vuln-gate"], "always() && ", ""),
    "commit-no-prep-need": lambda j: j["vuln-gate-commit"]["needs"].remove("bifrost-http-prep"),
    "gate-no-skip-need": lambda j: j["vuln-gate"]["needs"].remove("check-skip"),
    "publisher-no-always": lambda j: replace_if(j["docker-manifest"], "always() && ", ""),
    "image-build-before-pin": lambda j: insert_after(j["docker-build-amd64"], "Checkout repository", {
        "name": "Early push", "uses": "docker/build-push-action@0000000000000000000000000000000000000000",
        "with": {"context": ".", "file": "./transports/Dockerfile", "push": True, "platforms": "linux/amd64"}}),
    "image-no-build": lambda j: drop_step(j["docker-build-arm64"], "Build and push arm64 image"),
    "image-run-build-before-pin": lambda j: insert_after(j["docker-build-amd64"], "Checkout repository", {
        "name": "Early push", "run": "docker buildx build --push --platform linux/amd64 -f transports/Dockerfile ."}),
    "image-bake-before-pin": lambda j: insert_after(j["docker-build-ubi9-arm64"], "Checkout repository", {
        "name": "Early push", "uses": "docker/bake-action@0000000000000000000000000000000000000000",
        "with": {"push": True}}),
    "gate-gh-checkout": lambda j: insert_after(j["vuln-gate"], "Checkout the scanned commit", {
        "name": "Use a pull request", "run": "gh pr checkout 1"}),
    "gate-git-option-move": lambda j: insert_after(j["vuln-gate"], "Checkout the scanned commit", {
        "name": "Use an older commit", "run": "git -c advice.detachedHead=false checkout HEAD~1"}),
    "gate-git-move": lambda j: insert_after(j["vuln-gate"], "Checkout the scanned commit", {
        "name": "Use main", "run": "git fetch origin main && git checkout FETCH_HEAD"}),
    "gate-git-restore": lambda j: insert_after(j["vuln-gate"], "Checkout the scanned commit", {
        "name": "Use main sources", "run": "git restore --source origin/main -- transports"}),
    "image-no-context": lambda j: step(j["docker-build-amd64"], "Build and push amd64 image")["with"].pop("context"),
    "image-git-context": lambda j: step(j["docker-build-arm64"], "Build and push arm64 image")["with"].update(
        {"context": "{{defaultContext}}"}),
    "image-other-context": lambda j: step(j["docker-build-amd64"], "Build and push amd64 image")["with"].update(
        {"context": "./transports"}),
    "image-other-file": lambda j: step(j["docker-build-ubi9-amd64"], "Build and push UBI9 amd64 image")["with"].update(
        {"file": "./transports/Dockerfile.local"}),
    "image-other-platform": lambda j: step(j["docker-build-ubi9-arm64"], "Build and push UBI9 arm64 image")["with"].update(
        {"platforms": "linux/amd64"}),
    "gate-no-commit-term": lambda j: replace_if(j["vuln-gate"], " && needs.vuln-gate-commit.result == 'success'", ""),
    "commit-on-tests-only": lambda j: replace_if(j["vuln-gate-commit"], " && needs.check-skip.outputs.tests-only != 'true'", ""),
    "gate-on-skipped-pipeline": lambda j: replace_if(j["vuln-gate"], " && needs.check-skip.outputs.should-skip != 'true'", ""),
    "commit-on-library-only": lambda j: replace_if(j["vuln-gate-commit"], f"({GATEWAY_DUE} == 'true' || needs.detect-changes.outputs.docker-needs-release == 'true')", "true"),
    "gate-on-failed-prep": lambda j: replace_if(j["vuln-gate"], "(needs.bifrost-http-prep.result == 'success'",
                                                "(needs.bifrost-http-prep.result != 'skipped'"),
    "commit-on-cancelled-prep": lambda j: replace_if(j["vuln-gate-commit"], "(needs.bifrost-http-prep.result == 'success'",
                                                     "(needs.bifrost-http-prep.result != 'failure'"),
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
    "commit-failure-fn": lambda j: j["vuln-gate-commit"].update({"if": j["vuln-gate-commit"]["if"] + " && FAILURE()"}),
    "commit-success-fn": lambda j: j["vuln-gate-commit"].update({"if": j["vuln-gate-commit"]["if"] + " && success()"}),
    "gate-other-fn": lambda j: j["vuln-gate"].update(
        {"if": j["vuln-gate"]["if"] + " && contains(github.ref, 'nothing')"}),
    "platforms-in-variable": lambda j: step(j["build-binaries-arm64"], "Build executables").update(
        {"run": 'bash ./.github/workflows/scripts/build-executables.sh "1.0.0" $PLATFORMS'}),
    "unknown-platform": lambda j: step(j["build-binaries-x86"], "Build executables").update(
        {"run": step(j["build-binaries-x86"], "Build executables")["run"].replace("windows/amd64", "windows/amd64 freebsd/amd64")}),
    "diff-commit-not-needed": lambda j: j["docker-build-amd64"]["needs"].remove("vuln-gate-commit"),
    "gate-never-for-gateway": lambda j: replace_if(j["vuln-gate"], "(needs.bifrost-http-prep.result == 'success'",
                                                   "(needs.bifrost-http-prep.result == 'failure'"),
    "gate-default-workdir": lambda j: j["vuln-gate"].update({"defaults": {"run": {"working-directory": "transports"}}}),
    "workflow-default-workdir": lambda j: doc.update({"defaults": {"run": {"working-directory": "transports"}}}),
    **{f"no-gate-need-{name}": (lambda name: lambda j: j[name]["needs"].remove("vuln-gate"))(name) for name in (
        "build-binaries-x86", "build-binaries-arm64", "sign-gateway-binaries", "bifrost-http-release",
        "docker-build-amd64", "docker-build-arm64", "docker-build-ubi9-amd64", "docker-build-ubi9-arm64",
        "docker-manifest", "docker-manifest-ubi9", "docker-sign", "docker-sign-ubi9", "docker-promote-latest")},
    "scan-workdir": lambda j: step(j["vuln-gate"], GATE_SCAN).update({"working-directory": "transports"}),
    "scan-cgo-off": lambda j: step(j["vuln-gate"], GATE_SCAN).update({"env": {"CGO_ENABLED": "0"}}),
    "scan-local-cgo": lambda j: step(j["vuln-gate"], GATE_SCAN).update({"env": {"VULN_GATE_CGO": "0"}}),
    "gate-goos": lambda j: j["vuln-gate"].update({"env": {"GOOS": "darwin"}}),
    "workflow-gowork": lambda j: doc.update({"env": {"GOWORK": "go.work"}}),
    "scan-or-true": lambda j: step(j["vuln-gate"], GATE_SCAN).update(
        {"run": "./.github/workflows/scripts/run-vuln-gate.sh ${{ matrix.leg }} || true"}),
    "leg-other-runner": lambda j: j["vuln-gate"]["strategy"]["matrix"]["include"][1].update({"runner": "builder-8-32"}),
    "no-install": lambda j: drop_step(j["vuln-gate"], INSTALL),
    "install-no-arm-build": lambda j: step(j["vuln-gate"], INSTALL).update(
        {"run": step(j["vuln-gate"], INSTALL)["run"].replace(" build ;;", " ;;")}),
    "build-other-installer": lambda j: drop_step(j["build-binaries-arm64"], "Install toolchains"),
    "commit-step-if": lambda j: step(j["vuln-gate-commit"], "Resolve the commit to scan").update({"if": "false"}),
    "checkout-continue": lambda j: step(j["build-binaries-x86"], "Checkout the scanned commit").update(
        {"continue-on-error": True}),
    "diff-if-false": lambda j: step(j["docker-build-amd64"], DIFF).update({"if": "false"}),
    "release-checkout-continue": lambda j: step(j["docker-build-arm64"], DIFF).update(
        {"continue-on-error": True}),
    "gate-harden-audit": lambda j: j["vuln-gate"]["steps"][0]["with"].update({"egress-policy": "audit"}),
    "commit-harden-audit": lambda j: j["vuln-gate-commit"]["steps"][0]["with"].update({"egress-policy": "audit"}),
    "diff-in-comment": lambda j: step(j["docker-build-ubi9-amd64"], DIFF).update(
        {"run": '# git diff --quiet "$SCANNED" HEAD -- transports/\ntrue\n'}),
    "prep-commit-in-comment": lambda j: step(j["bifrost-http-prep"], "Record the commit to release").update(
        {"run": '# git rev-parse HEAD\necho "sha=0" >> "$GITHUB_OUTPUT"\n'}),
    "scan-in-comment": lambda j: step(j["vuln-gate"], GATE_SCAN).update(
        {"run": "# ./.github/workflows/scripts/run-vuln-gate.sh ${{ matrix.leg }}\ntrue\n"}),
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
unset GOVULNDB GOFLAGS GOEXPERIMENT
REPO_ROOT="$(pwd)"
CGO="${VULN_GATE_CGO:-1}"
BIN="$(mktemp -d)"
STATUS=0
FORKS=true
scan() {
  local platform="$2" tags="$3" cc=""
  case "$platform" in
    linux/*) cc="gcc" ;;
    darwin/amd64) cc="o64-clang" ;;
    darwin/arm64) cc="oa64-clang" ;;
    windows/amd64) cc="x86_64-w64-mingw32-gcc" ;;
  esac
  local args=(-allow transports/vulnallow.txt -scanner "${BIN}/govulncheck" -forks="$FORKS" -goarch "${platform#*/}")
  [[ "$tags" == "-" ]] || args+=(-tags "$tags")
  if ! (cd "${REPO_ROOT}/transports" && \
    GOOS="${platform%/*}" CGO_ENABLED="$CGO" CC="$cc" "${BIN}/vulngate" "${args[@]}" ./bifrost-http); then
    STATUS=1
  fi
  FORKS=false
}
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
exit "$STATUS"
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
cp "$SCRIPT_DIR/build-executables.sh" "$WORK/builder.sh"
dockerfile "$WORK/Dockerfile" 1.27.4 sqlite_static
dockerfile "$WORK/Dockerfile.redhat" 1.27.4 sqlite_static
DEFAULT_FILES=(--runner "$WORK/runner.sh" --builder "$WORK/builder.sh" --dockerfile "$WORK/Dockerfile" --dockerfile "$WORK/Dockerfile.redhat")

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
fails VG-16 docker-build-ubi9-amd64 "in exactly one step" diff-missing
fails VG-17 docker-build-ubi9-arm64 "builds before it verifies the release commit" diff-after-build
fails VG-18 docker-build-amd64 "checks out code after it verifies the release commit" diff-before-checkout
fails VG-19 bifrost-http-prep "does not always output the commit" prep-commit-only-on-push
fails VG-20 bifrost-http-prep "does not always output the commit" prep-no-commit-output
fails VG-21 vuln-gate "runs for a prep skipped although a gateway release is due" prep-skipped-due
passes VG-22 docker-only-false
fails VG-23 vuln-gate "does not run for a docker-only release" docker-only-blocked

# VG-24: a tag set no scan covers, then a scan table that drops the arm64
# image configuration.
python3 "$WORK/fixture.py" "$WORK/VG-24.yml"
dockerfile "$WORK/Dockerfile.extra" 1.27.4 "sqlite_static,jsoniter"
if guard VG-24 --runner "$WORK/runner.sh" --dockerfile "$WORK/Dockerfile.extra"; then
  fail "VG-24 a Dockerfile with uncovered tags passed"
else
  grep -F "no linux/amd64 scan covers" "$WORK/VG-24.log" | grep -qF "jsoniter,sqlite_static" \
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
fails VG-66e vuln-gate-commit "uses failure() in its if" commit-failure-fn
fails VG-66f vuln-gate-commit "uses success() in its if" commit-success-fn

fails VG-30 vuln-gate "no job 'vuln-gate'" no-gate

fails VG-31 vuln-gate "sets a working-directory" scan-workdir
fails VG-32 vuln-gate "sets CGO_ENABLED" scan-cgo-off
fails VG-32b vuln-gate "sets VULN_GATE_CGO" scan-local-cgo
fails VG-33 vuln-gate "sets GOOS" gate-goos
fails VG-34 "the workflow" "sets GOWORK" workflow-gowork
fails VG-35 vuln-gate "runs more than" scan-or-true
fails VG-36 vuln-gate "do not run on the runners of the builds they scan" leg-other-runner
fails VG-37 vuln-gate "does not install the C compilers its builds install" no-install
fails VG-37b vuln-gate "does not install the C compilers its builds install" install-no-arm-build
fails VG-37c build-binaries-arm64 "no longer runs" build-other-installer
fails VG-38 vuln-gate-commit "has a step with an if" commit-step-if
fails VG-39 build-binaries-x86 "has an if or continue-on-error" checkout-continue
fails VG-40 docker-build-amd64 "has an if or continue-on-error" diff-if-false
fails VG-40b docker-build-arm64 "has an if or continue-on-error" release-checkout-continue
fails VG-41 "job 'vuln-gate'" "does not start with harden-runner blocking egress" gate-harden-audit
fails VG-41b vuln-gate-commit "does not start with harden-runner blocking egress" commit-harden-audit
fails VG-42 docker-build-ubi9-amd64 "in exactly one step" diff-in-comment
fails VG-42b bifrost-http-prep "does not always output the commit" prep-commit-in-comment
fails VG-42c vuln-gate "does not run run-vuln-gate.sh" scan-in-comment

# file_fails <case> <message> <guard arguments...>: the passing workflow with
# the named runner or Dockerfile must fail with the message.
file_fails() {
  local id="$1" message="$2"; shift 2
  cp "$WORK/VG-01.yml" "$WORK/$id.yml"
  if guard "$id" "$@"; then
    fail "$id passed the guard"
  else
    grep -qF -- "$message" "$WORK/$id.log" || fail "$id failure does not say \"$message\": $(head -3 "$WORK/$id.log")"
  fi
}

# edited <out> <in> <old> <new>: a copy of a fixture file with one text replaced.
edited() {
  python3 - "$@" <<'PY'
import sys
out, src, old, new = sys.argv[1:]
text = open(src).read()
assert old in text, (old, src)
open(out, "w").write(text.replace(old, new.replace("\\n", "\n")))
PY
}

# VG-43: run-vuln-gate.sh changed one way at a time.
i=0
while IFS='|' read -r old new message; do
  i=$((i + 1))
  edited "$WORK/runner-$i.sh" "$WORK/runner.sh" "$old" "$new"
  file_fails "VG-43-$i" "$message" --runner "$WORK/runner-$i.sh" --dockerfile "$WORK/Dockerfile"
done <<'CASES'
(cd "${REPO_ROOT}/transports" && |(cd "${REPO_ROOT}" && |does not scan from transports/
CGO="${VULN_GATE_CGO:-1}"|CGO="${VULN_GATE_CGO:-0}"|does not scan with cgo on
CGO_ENABLED="$CGO"|CGO_ENABLED=0|does not pass the cgo setting
GOOS="${platform%/*}" |GOOS=linux |does not set GOOS from the scan row
args+=(-tags "$tags")|: # args+=(-tags "$tags")|does not pass the scan row's tags
"${args[@]}" ./bifrost-http)|"${args[@]}" ./cmd/other)|does not scan ./bifrost-http
REPO_ROOT="$(pwd)"|REPO_ROOT="$(pwd)"; export GOWORK="$REPO_ROOT/go.work"|sets GOWORK
-scanner "${BIN}/govulncheck"|-scanner "$(command -v govulncheck)"|does not run the scanner it installed once
REPO_ROOT="$(pwd)"|REPO_ROOT="$(pwd)"; export GOFLAGS=-mod=mod|sets GOFLAGS
unset GOVULNDB GOFLAGS GOEXPERIMENT|unset GOVULNDB GOEXPERIMENT|drop GOVULNDB, GOFLAGS and GOEXPERIMENT
unset GOVULNDB GOFLAGS GOEXPERIMENT|unset GOVULNDB GOFLAGS|drop GOVULNDB, GOFLAGS and GOEXPERIMENT
set -euo pipefail|set -uo pipefail|stop on the first unhandled error
    STATUS=1|    true|record a failed scan
exit "$STATUS"|exit 0|exit with the scans' status
unset GOVULNDB|export GOVULNDB=https://mirror.example.com|drop GOVULNDB
FORKS=true|FORKS=false|check the forked dependencies on a leg's first scan
-forks="$FORKS"|-forks=false|pass the fork check setting
CC="$cc"|CC=gcc|pass the scan row's compiler
darwin/arm64) cc="oa64-clang"|darwin/arm64) cc="o64-clang"|has no x86 scan of darwin/arm64 with tags '' and CC oa64-clang
    scan x86 windows/amd64 -|    :|has no x86 scan of windows/amd64 with tags '' and CC x86_64-w64-mingw32-gcc
scan arm64 linux/arm64 sqlite_static|scan x86 linux/arm64 sqlite_static|has no arm64 scan of linux/arm64 with tags 'sqlite_static' and CC gcc
    scan x86 linux/amd64 sqlite_static|    scan x86 linux/amd64 sqlite_static\n    scan x86 linux/386 -|scans x86 linux/386 with tags '' and CC gcc, which no build uses
CASES

# VG-44: an image Dockerfile the guard cannot read, or that builds another package.
i=0
while IFS='|' read -r old new message; do
  i=$((i + 1))
  edited "$WORK/Dockerfile-$i" "$WORK/Dockerfile" "$old" "$new"
  file_fails "VG-44-$i" "$message" --runner "$WORK/runner.sh" --dockerfile "$WORK/Dockerfile-$i"
done <<'CASES'
FROM golang:1.27.4-alpine3.24|ARG GO_VERSION=1.27.4\n  FROM golang:${GO_VERSION}-alpine3.24|literal FROM golang:<x.y.z>
RUN go build \|RUN make build \|has no go build
RUN go build \|# RUN go build \|has no go build
    ./bifrost-http|    ./cmd/other|does not build ./bifrost-http
ENV CGO_ENABLED=1 GOOS=linux|ENV CGO_ENABLED=0 GOOS=linux|does not build with CGO_ENABLED=1
    -tags "sqlite_static" \|    -tags "sqlite_static netgo" \|builds with tags 'netgo,sqlite_static' that no linux/amd64 scan covers
    -tags "sqlite_static" \|    -tags=$TAGS \|spells -tags '$TAGS'
    -tags "sqlite_static" \|    -tags "sqlite_static" -tags "netgo" \|has a -tags flag in its go build the guard cannot read
ENV CGO_ENABLED=1 GOOS=linux|ENV CGO_ENABLED=1 GOOS=linux GOFLAGS=-mod=mod|sets GOFLAGS for the build
ENV CGO_ENABLED=1 GOOS=linux|ENV CGO_ENABLED=1 GOOS=linux\n  ENV GOEXPERIMENT=boringcrypto|sets GOEXPERIMENT for the build
ENV CGO_ENABLED=1 GOOS=linux|ENV CGO_ENABLED=1 GOOS=windows|sets GOOS for the build
RUN go build \|RUN export CGO_ENABLED=0 && go build \|sets CGO_ENABLED for the build
RUN go build \|RUN export GOOS=darwin; go build \|sets GOOS for the build
RUN go build \|RUN GOARCH=386 go build \|sets GOARCH for the build
RUN go build \|RUN export GOFLAGS=-tags=other && \\\n    go build \|sets GOFLAGS for the build
RUN go build \|RUN GOEXPERIMENT=nocoverageredesign go build \|sets GOEXPERIMENT for the build
CASES

# VG-54: build-executables.sh changed one way at a time; the scan table must
# follow the tags, compiler and cgo setting of each build.
i=0
while IFS='|' read -r old new message; do
  i=$((i + 1))
  edited "$WORK/builder-$i.sh" "$WORK/builder.sh" "$old" "$new"
  file_fails "VG-54-$i" "$message" --runner "$WORK/runner.sh" --builder "$WORK/builder-$i.sh" --dockerfile "$WORK/Dockerfile"
done <<'CASES'
-tags "netgo,osusergo,sqlite_static"|-tags "netgo,sqlite_static"|has no x86 scan of linux/amd64 with tags 'netgo,sqlite_static' and CC gcc
-tags "netgo,osusergo,sqlite_static"|-tags "netgo,osusergo sqlite_static purego"|has no x86 scan of linux/amd64 with tags 'netgo,osusergo,purego,sqlite_static' and CC gcc
CC_COMPILER="oa64-clang"|CC_COMPILER="oa64-clang-17"|has no x86 scan of darwin/arm64 with tags '' and CC oa64-clang-17
CGO_ENABLED=1|CGO_ENABLED=0|does not build linux with CGO_ENABLED=1
CASES
file_fails VG-54b "cannot read $WORK/missing-builder.sh" --runner "$WORK/runner.sh" --builder "$WORK/missing-builder.sh" --dockerfile "$WORK/Dockerfile"

# VG-55: GitHub reads context names case-insensitively, so a gate that can
# never run is caught however its contexts are spelled, and a publisher's gate
# term in other case still counts.
fails VG-55 vuln-gate "does not run for a gateway release" gate-upper-never
passes VG-55b publisher-upper-term

# VG-64: a binary builder whose platform list the guard cannot read fails.
fails VG-64 build-binaries-arm64 "runs no build-executables.sh with a platform list the guard can read" platforms-in-variable
# VG-65: a platform build-executables.sh has no tags and compiler for fails.
fails VG-65 freebsd/amd64 "has no tags and compiler the guard can read for" unknown-platform

# VG-60: no gate step writes the environment or path later steps read, and
# the scan step, its job and the workflow set no shell, timeout or defaults;
# the gate's checkout takes only ref and persist-credentials.
fails VG-60 vuln-gate "writes GITHUB_ENV or GITHUB_PATH" gate-env-write
fails VG-60b vuln-gate "writes GITHUB_ENV or GITHUB_PATH" gate-path-write
fails VG-60c vuln-gate "sets shell" scan-shell
fails VG-60d vuln-gate "sets timeout-minutes" scan-timeout
fails VG-60e "job 'vuln-gate'" "sets a default shell for the gate" gate-default-shell
fails VG-60f "the workflow" "sets defaults" workflow-default-workdir
fails VG-60g vuln-gate "sets checkout inputs other than ref and persist-credentials" gate-checkout-repository

# VG-56: a docker builder verifies the release commit only through the pinned
# helper step: changed, echoed, pointed at another revision, followed by
# another checkout, or called from another step, it fails.
fails VG-56 docker-build-amd64 "in exactly one step" pin-or-true
fails VG-56b docker-build-arm64 "runs checkout-release-commit.sh other than as" pin-echo
fails VG-56c docker-build-ubi9-amd64 "does not set exactly" pin-other-revision
fails VG-56d docker-build-amd64 "does not set exactly" pin-extra-env
fails VG-56e docker-build-ubi9-arm64 "checks out code after it verifies the release commit" checkout-after-pin
fails VG-56f docker-build-amd64 "runs git checkout in step 'Use main'" git-checkout-after-pin
fails VG-56g docker-build-arm64 "runs checkout-release-commit.sh other than as" helper-in-tags

# VG-57: no publishing job runs a git command that moves HEAD or rewrites the
# checked-out tree.
for c in switch reset merge rebase cherry-pick restore read-tree apply stash; do
  fails "VG-57-$c" bifrost-http-release "publishes the gateway and runs git $c" "git-$c"
done

# VG-58: the resolved commit is the output of the pinned resolve-scan-commit.sh
# step of the one resolver job, and the gate requires that job's success.
fails VG-58 vuln-gate-commit "no job 'vuln-gate-commit' resolves" commit-missing
fails VG-58b vuln-gate-commit "does not output the commit" commit-output-other
fails VG-58c vuln-gate-commit "does not output the commit" commit-other-run
fails VG-58d vuln-gate-commit "does not output the commit" commit-run-or-true
fails VG-58f vuln-gate "does not require needs.vuln-gate-commit.result == 'success'" gate-no-commit-term

# VG-61: the resolver runs resolve-scan-commit.sh from the triggering commit,
# with prep's result and commit and the gateway release flag bound exactly.
fails VG-61 vuln-gate-commit "does not set exactly" commit-no-prep-sha
fails VG-61b vuln-gate-commit "does not set exactly" commit-prep-sha-other
fails VG-61c vuln-gate-commit "does not set exactly" commit-gateway-other
fails VG-61d vuln-gate-commit "does not check out the triggering commit once" commit-no-checkout
fails VG-61e vuln-gate-commit "does not check out the triggering commit once" commit-checkout-other

# VG-62: the resolver and the gate need prep, detect-changes and check-skip
# directly (the gate the resolver too) and keep always(), so a skipped prep
# leaves a docker-only release scanned.
fails VG-62 vuln-gate-commit "has no top-level always() term" commit-no-always
fails VG-62b vuln-gate "has no top-level always() term" gate-no-always
fails VG-62c vuln-gate-commit "does not need bifrost-http-prep" commit-no-prep-need
fails VG-62d vuln-gate "does not need check-skip" gate-no-skip-need

# VG-63: every image build builds its own Dockerfile for its own platform from
# the checked-out tree.
fails VG-63 docker-build-amd64 "from the checked-out tree" image-no-context
fails VG-63b docker-build-arm64 "from the checked-out tree" image-git-context
fails VG-63c docker-build-amd64 "from the checked-out tree" image-other-context
fails VG-63d docker-build-ubi9-amd64 "from the checked-out tree" image-other-file
fails VG-63e docker-build-ubi9-arm64 "from the checked-out tree" image-other-platform

# VG-67: a docker builder verifies the release commit before every image
# build, whichever build action a step uses, and builds at least once.
fails VG-67 docker-build-amd64 "builds before it verifies the release commit" image-build-before-pin
fails VG-67b docker-build-arm64 "has no image build step" image-no-build
# VG-70: an image built or pushed by a run step or another build action before
# the verification fails too.
fails VG-70 docker-build-amd64 "builds before it verifies the release commit" image-run-build-before-pin
fails VG-70b docker-build-ubi9-arm64 "builds before it verifies the release commit" image-bake-before-pin

# VG-69: every publisher keeps always() as a top-level AND term.
fails VG-69 docker-manifest "its if has no top-level always() term" publisher-no-always

# VG-68: no step of the gate changes what its checkout left before the scan.
fails VG-68 vuln-gate "job 'vuln-gate' runs git checkout in step 'Use main'" gate-git-move
fails VG-68b vuln-gate "job 'vuln-gate' runs git restore in step 'Use main sources'" gate-git-restore
fails VG-68c vuln-gate "job 'vuln-gate' runs git checkout in step 'Use an older commit'" gate-git-option-move
# VG-71: a pull request checkout in the gate fails like a git one.
fails VG-71 vuln-gate "in step 'Use a pull request'" gate-gh-checkout

# VG-59: the resolver and the gate run exactly in the release modes that
# publish the gateway.
fails VG-59 vuln-gate-commit "runs for a tests-only run" commit-on-tests-only
fails VG-59b vuln-gate "runs for a skipped pipeline" gate-on-skipped-pipeline
fails VG-59c vuln-gate-commit "runs for a library-only release" commit-on-library-only
fails VG-59d vuln-gate "runs for a failed prep" gate-on-failed-prep
fails VG-59e vuln-gate-commit "runs for a cancelled prep" commit-on-cancelled-prep

fails VG-50 build-binaries-arm64 "sets up Go ['1.27.5'] but job 'vuln-gate' sets up Go 1.27.4" build-go-version
fails VG-51 vuln-gate "has no UI placeholder step before the scan" ui-dir-only
fails VG-52 vuln-gate "alone for leg x86" install-reversed
fails VG-52b vuln-gate "does not pick the installer by LEG" install-no-leg-env
fails VG-53 runner.sh "scans x86 darwin/arm64 with tags '' and CC oa64-clang, which no build uses" build-fewer-platforms

fails VG-45 docker-build-amd64 "reads needs.vuln-gate-commit but does not need vuln-gate-commit" diff-commit-not-needed
fails VG-46 vuln-gate "does not run for a gateway release" gate-never-for-gateway
fails VG-47 "job 'vuln-gate'" "sets a default working-directory for the gate" gate-default-workdir
fails VG-47b "the workflow" "sets a default working-directory for the gate" workflow-default-workdir

# VG-48: an input file the guard cannot read fails; it is never skipped.
file_fails VG-48 "cannot read $WORK/missing.Dockerfile" --runner "$WORK/runner.sh" --dockerfile "$WORK/missing.Dockerfile"
file_fails VG-48b "cannot read $WORK/missing-runner.sh" --runner "$WORK/missing-runner.sh" --dockerfile "$WORK/Dockerfile"

# VG-49: every publishing job, not only the ones other cases name, fails
# without the gate in needs.
for job in build-binaries-x86 build-binaries-arm64 sign-gateway-binaries bifrost-http-release \
  docker-build-amd64 docker-build-arm64 docker-build-ubi9-amd64 docker-build-ubi9-arm64 \
  docker-manifest docker-manifest-ubi9 docker-sign docker-sign-ubi9 docker-promote-latest; do
  fails "VG-49-$job" "$job" "publishes the gateway but does not need vuln-gate" "no-gate-need-$job"
done

if [[ "$FAILED" -ne 0 ]]; then echo "check-vuln-gate.test.sh: FAILED" >&2; exit 1; fi
echo "check-vuln-gate.test.sh: all cases passed"
