#!/usr/bin/env bash
set -euo pipefail

# Guard on the release pipeline's vulnerability gate.
#
# Every job of the release workflow is classified as publishing the gateway or
# not; a job in neither list fails, so a new job must be classified. Every
# publishing job needs the gate job and requires its success as a top-level
# AND term of its if, so always() cannot carry it past a failed, cancelled or
# skipped gate. The jobs that build or tag the gateway check out the commit
# the gate scanned, and the docker builders, which build a later commit, check
# it out with checkout-release-commit.sh in one pinned step that proves its Go
# source equals the scanned commit's; no other git command in a publishing job
# moves HEAD. The commit the gate scans is resolved by one job whose output is
# a checked 40-hex SHA, and the resolver and the gate run exactly in the
# release modes that publish the gateway. The gate itself cannot be
# skipped, softened or pointed at other code, and it scans every Go version
# and tag set the image Dockerfiles build with. Each gate leg runs on the
# runner of the build it scans, installs the C compilers that build installs,
# and runs run-vuln-gate.sh unchanged; that script's lines that fix the scan's
# directory, cgo, GOOS, tags and package are required. Its scan table is
# exactly the builds: one row per platform each builder job passes to
# build-executables.sh, with the tags and compiler that script uses for it,
# and one per image build. Comments satisfy no check, and a construct the
# guard cannot read fails it.
#
# Usage: check-vuln-gate.sh [--workflow FILE] [--runner FILE] [--builder FILE] [--dockerfile FILE]...
#   Defaults: .github/workflows/release-pipeline.yml,
#   .github/workflows/scripts/run-vuln-gate.sh,
#   .github/workflows/scripts/build-executables.sh, transports/Dockerfile and
#   transports/Dockerfile.redhat. Each failure prints "FAIL <file> :: <message>".

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"
WORKFLOW="${REPO_ROOT}/.github/workflows/release-pipeline.yml"
RUNNER="${SCRIPT_DIR}/run-vuln-gate.sh"
BUILDER="${SCRIPT_DIR}/build-executables.sh"
DOCKERFILES=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --workflow) WORKFLOW="$2"; shift 2 ;;
    --runner) RUNNER="$2"; shift 2 ;;
    --builder) BUILDER="$2"; shift 2 ;;
    --dockerfile) DOCKERFILES+=("$2"); shift 2 ;;
    *) echo "usage: $0 [--workflow FILE] [--runner FILE] [--builder FILE] [--dockerfile FILE]..." >&2; exit 2 ;;
  esac
done
if [[ ${#DOCKERFILES[@]} -eq 0 ]]; then
  DOCKERFILES=("${REPO_ROOT}/transports/Dockerfile" "${REPO_ROOT}/transports/Dockerfile.redhat")
fi

python3 - "$WORKFLOW" "$RUNNER" "$BUILDER" "${DOCKERFILES[@]}" <<'PY'
import fnmatch
import re
import sys
import yaml

workflow, runner, builder, dockerfiles = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4:]
GATE, COMMIT, PREP = "vuln-gate", "vuln-gate-commit", "bifrost-http-prep"
SCANNED = "${{needs.vuln-gate-commit.outputs.sha}}"
PUBLISHERS = {
    "build-binaries-x86", "build-binaries-arm64", "sign-gateway-binaries", "bifrost-http-release",
    "docker-build-amd64", "docker-build-arm64", "docker-build-ubi9-amd64", "docker-build-ubi9-arm64",
    "docker-manifest", "docker-manifest-ubi9", "docker-sign", "docker-sign-ubi9", "docker-promote-latest",
}
# Jobs that publish nothing a customer pulls as the gateway: control, tests and
# their approvals, the Go library tags, the dependency commit the gate scans,
# commit resolution, docs, template pins that run only after a gated manifest,
# and notification.
OTHERS = {
    "check-skip", "approve-run", "detect-changes", "resolve-cli-versions", "build-gateway",
    "test-core", "test-proxy-e2e", "test-core-integrations", "test-core-unit", "approve-flaky-test-core",
    "test-memory", "approve-memory-regression", "test-cli-harness", "test-vllm", "test-framework",
    "test-plugins", "test-bifrost-http", "test-live", "test-migrations", "test-agentgateway",
    "test-api-integrations", "test-warp", "test-cost-accuracy", "test-load-performance",
    "test-docker-image-amd64", "test-docker-image-arm64", "core-release", "framework-release",
    "plugins-release", PREP, "release-commit", "push-mintlify-changelog", "pin-deploy-templates",
    "pin-deploy-templates-signed", "pin-deploy-templates-dev", "pin-deploy-templates-dev-signed",
    "notify", COMMIT, GATE,
}
SCANNED_CHECKOUT = ("build-binaries-x86", "build-binaries-arm64", "bifrost-http-release", GATE)
# Each image builder, the Dockerfile it builds and its platform.
DOCKER_IMAGES = {"docker-build-amd64": ("./transports/Dockerfile", "linux/amd64"),
                 "docker-build-arm64": ("./transports/Dockerfile", "linux/arm64"),
                 "docker-build-ubi9-amd64": ("./transports/Dockerfile.redhat", "linux/amd64"),
                 "docker-build-ubi9-arm64": ("./transports/Dockerfile.redhat", "linux/arm64")}
DOCKER_BUILDERS = tuple(DOCKER_IMAGES)
RESOLVE_STEP_RUN = ('./.github/workflows/scripts/resolve-scan-commit.sh "$PREP_RESULT" "$PREP_SHA" '
                    '"$GATEWAY_RELEASE" "$REPO_URL" "$BRANCH"')
RESOLVE_STEP_ENV = {"PREP_RESULT": f"${{{{needs.{PREP}.result}}}}", "PREP_SHA": f"${{{{needs.{PREP}.outputs.sha}}}}",
                    "GATEWAY_RELEASE": "${{needs.detect-changes.outputs.bifrost-http-needs-release}}",
                    "REPO_URL": "${{github.server_url}}/${{github.repository}}", "BRANCH": "${{github.ref_name}}"}
# The jobs whose if results the resolver and the gate read, so each must need
# them directly.
DIRECT_NEEDS = {COMMIT: {"check-skip", "detect-changes", PREP}, GATE: {"check-skip", "detect-changes", PREP, COMMIT}}
RELEASE_STEP_RUN = './.github/workflows/scripts/checkout-release-commit.sh "$RELEASE_SHA" "$BRANCH" "$SCANNED_SHA"'
RELEASE_STEP_ENV = {"RELEASE_SHA": "${{needs.release-commit.outputs.sha}}", "BRANCH": "${{github.ref_name}}",
                    "SCANNED_SHA": SCANNED}
HEAD_MOVES = re.compile(r"\b(git)\b[^\n;&|]*?\s(checkout|switch|reset|pull|merge|rebase|cherry-pick|restore|read-tree|apply|stash)\b"
                        r"|\b(gh)\b[^\n;&|]*?\s(pr\s+checkout|co|repo\s+clone|repo\s+sync)\b")
# An image built by a run step, or by an action other than build-push-action,
# which the guard cannot check like that action.
IMAGE_RUN = re.compile(r"\b(?:docker|podman|buildah|nerdctl)\b[^\n;&|]*?\s(?:build|bake|bud|buildx\s+b)\b")
IMAGE_ACTION = re.compile(r"^(?![^@]*/setup-)[^@]*(?:build|bake)[^@]*@")
SCAN_RUN = "./.github/workflows/scripts/run-vuln-gate.sh ${{ matrix.leg }}"
# The build job each gate leg scans and how that build installs its C
# compilers, keyed by leg. The leg runs on the build's runner and its job runs
# the same installers before the scan.
LEG_BUILDS = {
    "x86": ("build-binaries-x86", r"install-cross-compilers\.sh"),
    "arm64": ("build-binaries-arm64", r"install-arm64-runner-deps\.sh[^\n]*\bbuild\b"),
}
# Settings that would change what a scan loads if set around run-vuln-gate.sh.
SCAN_ENV = re.compile(r"^(GO\w*|CGO_\w+|CC|CXX|VULN_GATE_\w+)$")
# The lines of run-vuln-gate.sh that fix how every scan runs.
RUNNER_LINES = (
    ("set -euo pipefail", "stop on the first unhandled error"),
    ("STATUS=1", "record a failed scan"),
    ('exit "$STATUS"', "exit with the scans' status"),
    ("unset GOVULNDB GOFLAGS GOEXPERIMENT", "drop GOVULNDB, GOFLAGS and GOEXPERIMENT, so no earlier step changes the database or the build"),
    ("FORKS=true", "check the forked dependencies on a leg's first scan"),
    ('-forks="$FORKS"', "pass the fork check setting"),
    ('cd "${REPO_ROOT}/transports"', "scan from transports/"),
    ('CGO="${VULN_GATE_CGO:-1}"', "scan with cgo on unless VULN_GATE_CGO=0"),
    ('CGO_ENABLED="$CGO"', "pass the cgo setting to the scan"),
    ('GOOS="${platform%/*}"', "set GOOS from the scan row"),
    ('CC="$cc"', "pass the scan row's compiler"),
    ('args+=(-tags "$tags")', "pass the scan row's tags"),
    ('-scanner "${BIN}/govulncheck"', "run the scanner it installed once"),
    ('"${args[@]}" ./bifrost-http)', "scan ./bifrost-http"),
)
failures = []
TAGS = re.compile(r"""-tags(?:=|\s+)(?:"([^"]*)"|'([^']*)'|([^\s"'\\]+))""")


def fail(path, message):
    failures.append(f"FAIL {path} :: {message}")


def code(text):
    """Drops comments: whole comment lines and a trailing comment after
    whitespace, so text in a comment satisfies no check."""
    lines = (re.sub(r"\s+#.*$", "", line) for line in str(text or "").splitlines()
             if not line.lstrip().startswith("#"))
    return "\n".join(lines)


def tags_of(text, path, what):
    """Returns the build tags of the one -tags flag in text as a sorted,
    comma-joined set ("" without the flag). A second -tags flag, or a value
    other than names separated by commas or spaces, fails."""
    found = TAGS.findall(text)
    if len(re.findall(r"-tags\b", text)) != len(found) or len(found) > 1:
        fail(path, f"{path} has a -tags flag in {what} the guard cannot read")
        return None
    value = "".join(found[0]) if found else ""
    if not re.fullmatch(r"\s*([\w.]+([\s,]+[\w.]+)*)?\s*,?\s*", value):
        fail(path, f"{path} spells -tags '{value}' in {what} in a way the guard cannot read")
        return None
    names = set(re.split(r"[\s,]+", value.strip(" ,"))) - {""}
    return ",".join(sorted(names))


def run_of(step):
    return code(step.get("run"))


def softened(step):
    return "if" in step or "continue-on-error" in step


def squash(text):
    return re.sub(r"\s+", "", str(text or ""))


def needs_of(job):
    needs = job.get("needs") or []
    return [needs] if isinstance(needs, str) else list(needs)


def expression(job):
    text = str(job.get("if") or "").strip()
    match = re.fullmatch(r"\$\{\{(.*)\}\}", text, re.S)
    return match.group(1).strip() if match else text


def top_level_terms(text):
    """Splits an if expression at &&s outside parentheses and strings, in
    lower case, since GitHub compares names and strings case-insensitively. An
    expression with an || outside parentheses has no top-level AND terms."""
    terms, depth, quoted, start, i = [], 0, False, 0, 0
    while i < len(text):
        c = text[i]
        if c == "'":
            quoted = not quoted
        elif not quoted and c == "(":
            depth += 1
        elif not quoted and c == ")":
            depth -= 1
        elif not quoted and depth == 0 and text[i:i + 2] in ("&&", "||"):
            if text[i:i + 2] == "||":
                return []
            terms.append(text[start:i])
            start = i = i + 2
            continue
        i += 1
    terms.append(text[start:])
    out = []
    for term in terms:
        term = squash(term).lower()
        while wrapped(term):
            term = term[1:-1]
        out.append(term)
    return out


def wrapped(term):
    """Reports whether the whole term sits inside one pair of parentheses."""
    if not (term.startswith("(") and term.endswith(")")):
        return False
    depth = 0
    for i, c in enumerate(term):
        depth += {"(": 1, ")": -1}.get(c, 0)
        if depth == 0 and i < len(term) - 1:
            return False
    return True


TOKEN = re.compile(r"\s*(\|\||&&|==|!=|!|\(|\)|,|'(?:[^']|'')*'|[A-Za-z_][\w.\-*\[\]]*)")


def unevaluable(name, text):
    """Returns why the if of job name cannot be evaluated: each function it
    calls other than always(), in any letter case. A status function there
    (success, failure, cancelled) changes when the job runs in a way the
    release modes below do not model."""
    problems = []
    for fn in re.findall(r"([A-Za-z_][\w-]*)\s*\(", text):
        if fn.lower() in ("success", "failure", "cancelled"):
            problems.append(f"job '{name}' uses {fn.lower()}() in its if; only always() may decide when it runs")
        elif fn.lower() != "always":
            problems.append(f"job '{name}' calls {fn}(), which the guard cannot evaluate, in its if")
    return problems


def evaluate(text, values):
    """Evaluates an if expression with the given context values. Names and
    strings are read in lower case, as GitHub reads them. always() holds and
    any other function is an error (check unevaluable first). A value
    this check does not model is taken to hold, so only the modelled
    conditions decide the result."""
    tokens, pos = [], 0
    while pos < len(text.rstrip()):
        match = TOKEN.match(text, pos)
        if not match:
            raise ValueError(f"cannot read the expression at {text[pos:pos + 20]!r}")
        tokens.append(match.group(1))
        pos = match.end()
    tokens.append(None)
    index = [0]

    def peek():
        return tokens[index[0]]

    def take():
        index[0] += 1
        return tokens[index[0] - 1]

    def primary():
        token = take()
        if token == "(":
            value = disjunction()
            take()
            return value
        if token == "!":
            value = primary()
            return None if value is None else not truthy(value)
        if token.startswith("'"):
            return token[1:-1].lower()
        if peek() == "(":
            take()
            if token.lower() != "always" or take() != ")":
                raise ValueError(f"cannot evaluate {token}()")
            return True
        return values.get(token.lower())

    def comparison():
        left = primary()
        while peek() in ("==", "!="):
            op, right = take(), primary()
            left = None if left is None or right is None else ((left == right) == (op == "=="))
        return left

    def truthy(value):
        return value is None or value is True or (value not in (False, "", "false"))

    def conjunction():
        value = truthy(comparison())
        while peek() == "&&":
            take()
            value = truthy(comparison()) and value
        return value

    def disjunction():
        value = conjunction()
        while peek() == "||":
            take()
            value = conjunction() or value
        return value

    return disjunction()


def steps_of(job):
    return [s for s in job.get("steps") or [] if isinstance(s, dict)]


def step_label(step):
    return step.get("name") or step.get("uses") or (step.get("run") or "").strip().splitlines()[0]


def step_index(steps, predicate):
    return next((i for i, s in enumerate(steps) if predicate(s)), None)


doc = yaml.safe_load(open(workflow)) or {}
jobs = doc.get("jobs") or {}
if GATE not in jobs:
    fail(workflow, f"no job '{GATE}' scans the gateway for reachable vulnerabilities")

for name, job in jobs.items():
    job = job or {}
    if name not in PUBLISHERS and name not in OTHERS:
        fail(workflow, f"job '{name}' is not classified: add it to PUBLISHERS or OTHERS in check-vuln-gate.sh")
    if "needs.vuln-gate-commit" in squash(job) and COMMIT not in needs_of(job):
        fail(workflow, f"job '{name}' reads needs.{COMMIT} but does not need {COMMIT}")
    if name in PUBLISHERS or name == GATE:
        what = "publishes the gateway and runs" if name in PUBLISHERS else "runs"
        for step in steps_of(job):
            for match in HEAD_MOVES.finditer(run_of(step)):
                command = " ".join(g for g in match.groups() if g)
                fail(workflow, f"job '{name}' {what} {command} in step '{step_label(step)}'; only its checkout "
                               f"and the pinned checkout-release-commit.sh step change what is checked out")
    if name in PUBLISHERS:
        if GATE not in needs_of(job):
            fail(workflow, f"job '{name}' publishes the gateway but does not need {GATE}")
        if "needs.vuln-gate.result=='success'" not in top_level_terms(expression(job)):
            fail(workflow, f"job '{name}' publishes the gateway but its if does not require "
                           f"needs.vuln-gate.result == 'success' as a top-level AND term")
        if "always()" not in top_level_terms(expression(job)):
            fail(workflow, f"job '{name}' publishes the gateway but its if has no top-level always() term, so a "
                           f"skipped need stops it without its own terms deciding")
        for step in steps_of(job):
            if "checkout-release-commit.sh" in run_of(step) and run_of(step).strip() != RELEASE_STEP_RUN:
                fail(workflow, f"job '{name}' step '{step_label(step)}' runs checkout-release-commit.sh "
                               f"other than as {RELEASE_STEP_RUN}")
    if name in SCANNED_CHECKOUT:
        checkouts = [s for s in steps_of(job) if "actions/checkout" in (s.get("uses") or "")]
        if (COMMIT not in needs_of(job) or not checkouts
                or any(squash((s.get("with") or {}).get("ref")) != SCANNED for s in checkouts)):
            fail(workflow, f"job '{name}' does not check out the scanned commit (needs.{COMMIT}.outputs.sha)")
        for step in checkouts:
            if softened(step):
                fail(workflow, f"job '{name}' step '{step_label(step)}' has an if or continue-on-error")
    if name in DOCKER_BUILDERS:
        terms = top_level_terms(expression(job))
        if not {"needs.release-commit.outputs.sha!=''", "needs.release-commit.result=='success'"} & set(terms):
            fail(workflow, f"job '{name}' can build with an empty release commit")
        steps = steps_of(job)
        pinned = [i for i, s in enumerate(steps) if run_of(s).strip() == RELEASE_STEP_RUN]
        checkouts = [i for i, s in enumerate(steps) if "actions/checkout" in (s.get("uses") or "")]
        builds = [i for i, s in enumerate(steps)
                  if IMAGE_ACTION.match(s.get("uses") or "") or IMAGE_RUN.search(run_of(s))]
        if not builds:
            fail(workflow, f"job '{name}' has no image build step")
        if len(pinned) != 1:
            fail(workflow, f"job '{name}' does not run {RELEASE_STEP_RUN} in exactly one step")
        else:
            step = steps[pinned[0]]
            if {k: squash(v) for k, v in (step.get("env") or {}).items()} != RELEASE_STEP_ENV:
                fail(workflow, f"job '{name}' step '{step_label(step)}' does not set exactly {RELEASE_STEP_ENV}")
            if softened(step):
                fail(workflow, f"job '{name}' step '{step_label(step)}' has an if or continue-on-error")
            if checkouts and max(checkouts) > pinned[0]:
                fail(workflow, f"job '{name}' checks out code after it verifies the release commit")
            if builds and min(builds) < pinned[0]:
                fail(workflow, f"job '{name}' builds before it verifies the release commit")
        dockerfile, platform = DOCKER_IMAGES[name]
        for step in (steps[i] for i in builds):
            if "build-push-action" not in (step.get("uses") or "") or run_of(step):
                fail(workflow, f"job '{name}' step '{step_label(step)}' builds an image other than with "
                               f"build-push-action, which the guard cannot check")
                continue
            given = step.get("with") or {}
            if (given.get("context") != "." or given.get("file") != dockerfile or given.get("platforms") != platform):
                fail(workflow, f"job '{name}' step '{step_label(step)}' does not build {dockerfile} for {platform} "
                               f"from the checked-out tree (context: .)")
    if name in (GATE, COMMIT):
        first = (steps_of(job) or [{}])[0]
        if ("step-security/harden-runner" not in (first.get("uses") or "")
                or (first.get("with") or {}).get("egress-policy") != "block" or softened(first)):
            fail(workflow, f"job '{name}' does not start with harden-runner blocking egress")
        if name == COMMIT and ("continue-on-error" in job or any(softened(s) for s in steps_of(job))):
            fail(workflow, f"job '{name}' has a step with an if or continue-on-error, or continue-on-error")

prep = jobs.get(PREP)
if prep:
    steps = steps_of(prep)
    match = re.fullmatch(r"\$\{\{steps\.([\w-]+)\.outputs\.sha\}\}", squash((prep.get("outputs") or {}).get("sha")))
    record = step_index(steps, lambda s: match and s.get("id") == match.group(1))
    prepared = step_index(steps, lambda s: s.get("id") == "prep")
    if (record is None or prepared is None or record < prepared or "if" in steps[record]
            or "continue-on-error" in steps[record] or "git rev-parse HEAD" not in run_of(steps[record])):
        fail(workflow, f"job '{PREP}' does not always output the commit it leaves (outputs.sha from an "
                       f"unconditional git rev-parse HEAD step after the prep step)")

commit = jobs.get(COMMIT)
if commit is None:
    fail(workflow, f"no job '{COMMIT}' resolves the commit the gate scans")
else:
    steps = steps_of(commit)
    match = re.fullmatch(r"\$\{\{steps\.([\w-]+)\.outputs\.sha\}\}", squash((commit.get("outputs") or {}).get("sha")))
    resolve = step_index(steps, lambda s: match and s.get("id") == match.group(1))
    checkouts = [i for i, s in enumerate(steps) if "actions/checkout" in (s.get("uses") or "")]
    if resolve is None or run_of(steps[resolve]).strip() != RESOLVE_STEP_RUN:
        fail(workflow, f"job '{COMMIT}' does not output the commit {RESOLVE_STEP_RUN} resolves")
    elif {k: squash(v) for k, v in (steps[resolve].get("env") or {}).items()} != RESOLVE_STEP_ENV:
        fail(workflow, f"job '{COMMIT}' step '{step_label(steps[resolve])}' does not set exactly {RESOLVE_STEP_ENV}")
    elif (len(checkouts) != 1 or checkouts[0] > resolve
          or set(steps[checkouts[0]].get("with") or {}) - {"persist-credentials"}):
        fail(workflow, f"job '{COMMIT}' does not check out the triggering commit once before it resolves")

for name, want in DIRECT_NEEDS.items():
    if name in jobs:
        missing = want - set(needs_of(jobs[name]))
        if missing:
            fail(workflow, f"job '{name}' does not need {', '.join(sorted(missing))}, whose results its if reads")
        if "always()" not in top_level_terms(expression(jobs[name])):
            fail(workflow, f"job '{name}' has no top-level always() term, so a skipped {PREP} stops it "
                           f"for a docker-only release")

# The release modes, as the values the resolver's and the gate's ifs read, and
# whether the gateway is published in each. Each if is checked on its own: the
# gate is evaluated as if the resolver succeeded, so its own terms must keep
# it from running in a mode that publishes nothing. The skip modes carry a
# docker-only release's values, so only their skip terms can stop the job.
MODES = (
    ("a gateway release", {"gateway": "true", "docker": "true", "prep": "success"}, True),
    ("a gateway release without images", {"gateway": "true", "docker": "false", "prep": "success"}, True),
    ("a docker-only release", {"gateway": "false", "docker": "true", "prep": "skipped"}, True),
    ("a tests-only run", {"tests-only": "true", "gateway": "false", "docker": "true", "prep": "skipped"}, False),
    ("a skipped pipeline", {"should-skip": "true", "gateway": "false", "docker": "true", "prep": "skipped"}, False),
    ("a library-only release", {"gateway": "false", "docker": "false", "prep": "skipped"}, False),
    ("a failed prep", {"gateway": "true", "docker": "true", "prep": "failure"}, False),
    ("a cancelled prep", {"gateway": "true", "docker": "true", "prep": "cancelled"}, False),
    ("a prep skipped although a gateway release is due", {"gateway": "true", "docker": "true", "prep": "skipped"}, False),
)
for name in (COMMIT, GATE):
    if name not in jobs:
        continue
    problems = unevaluable(name, expression(jobs[name]))
    for problem in problems:
        fail(workflow, problem)
    if problems:
        continue
    for mode, given, publishes in MODES:
        runs = evaluate(expression(jobs[name]), {
            "needs.check-skip.outputs.should-skip": given.get("should-skip", "false"),
            "needs.check-skip.outputs.tests-only": given.get("tests-only", "false"),
            "needs.detect-changes.result": "success",
            "needs.detect-changes.outputs.bifrost-http-needs-release": given["gateway"],
            "needs.detect-changes.outputs.docker-needs-release": given["docker"],
            f"needs.{PREP}.result": given["prep"],
            f"needs.{COMMIT}.result": "success",
        })
        if runs != publishes:
            fail(workflow, f"job '{name}' {'does not run' if publishes else 'runs'} for {mode}")

gate = jobs.get(GATE) or {}
go_version = None
if gate:
    if "continue-on-error" in gate:
        fail(workflow, f"job '{GATE}' has continue-on-error")
    steps = steps_of(gate)
    for step in steps:
        for key, what in (("continue-on-error", "has continue-on-error"), ("if", "has an if")):
            if key in step:
                fail(workflow, f"job '{GATE}' step '{step_label(step)}' {what}")
    condition = expression(gate)
    if re.search(r"skip[-_]tests", condition):
        fail(workflow, f"job '{GATE}' is skipped by skip-tests")

    if COMMIT not in needs_of(gate) or f"needs.{COMMIT}.result=='success'" not in top_level_terms(condition):
        fail(workflow, f"job '{GATE}' does not require needs.{COMMIT}.result == 'success' as a top-level AND term")
    scan = step_index(steps, lambda s: "run-vuln-gate.sh" in run_of(s))
    ui = step_index(steps, lambda s: re.search(r"^\s*(?:mkdir -p transports/bifrost-http/ui && )?"
                                               r"touch transports/bifrost-http/ui/\.placeholder\s*$", run_of(s), re.M))
    if scan is None:
        fail(workflow, f"job '{GATE}' does not run run-vuln-gate.sh")
    elif ui is None or ui > scan:
        fail(workflow, f"job '{GATE}' has no UI placeholder step before the scan")
    include = ((gate.get("strategy") or {}).get("matrix") or {}).get("include") or []
    legs = {str(entry.get("leg")): entry.get("runner") for entry in include}
    if not {"x86", "arm64"} <= set(legs):
        fail(workflow, f"job '{GATE}' does not scan both legs (x86, arm64)")
    want = {leg: (jobs.get(build) or {}).get("runs-on") for leg, (build, _) in LEG_BUILDS.items()}
    if legs != want or squash(gate.get("runs-on")) != "${{matrix.runner}}":
        fail(workflow, f"job '{GATE}' legs {legs} do not run on the runners of the builds they scan {want}")
    for build, installer in LEG_BUILDS.values():
        if build in jobs and not any(re.search(installer, run_of(s)) for s in steps_of(jobs[build])):
            fail(workflow, f"job '{build}' no longer runs {installer}; install the gate's compilers the way it does")
    install = step_index(steps, lambda s: all(re.search(i, run_of(s)) for _, i in LEG_BUILDS.values()))
    if install is None or scan is None or install > scan:
        fail(workflow, f"job '{GATE}' does not install the C compilers its builds install before the scan")
    else:
        step = steps[install]
        if squash((step.get("env") or {}).get("LEG")) != "${{matrix.leg}}":
            fail(workflow, f"job '{GATE}' step '{step_label(step)}' does not pick the installer by LEG=${{{{ matrix.leg }}}}")
        for leg, (_, installer) in LEG_BUILDS.items():
            arm = re.search(rf"^\s*{leg}\)([^\n]*?);;", run_of(step), re.M)
            others = [i for other, (_, i) in LEG_BUILDS.items() if other != leg]
            if not arm or not re.search(installer, arm.group(1)) or any(re.search(i, arm.group(1)) for i in others):
                fail(workflow, f"job '{GATE}' step '{step_label(step)}' does not run {installer} alone for leg {leg}")
    for step in steps:
        if re.search(r"GITHUB_(ENV|PATH)\b", run_of(step)):
            fail(workflow, f"job '{GATE}' step '{step_label(step)}' writes GITHUB_ENV or GITHUB_PATH, which changes what later steps run")
        if "actions/checkout" in (step.get("uses") or "") and set(step.get("with") or {}) - {"ref", "persist-credentials"}:
            fail(workflow, f"job '{GATE}' step '{step_label(step)}' sets checkout inputs other than ref and persist-credentials")
        if "run-vuln-gate.sh" in run_of(step):
            for key in ("shell", "timeout-minutes"):
                if key in step:
                    fail(workflow, f"job '{GATE}' step '{step_label(step)}' sets {key}")
            if run_of(step).strip() != SCAN_RUN:
                fail(workflow, f"job '{GATE}' step '{step_label(step)}' runs more than {SCAN_RUN}")
            if "working-directory" in step:
                fail(workflow, f"job '{GATE}' step '{step_label(step)}' sets a working-directory")
    if doc.get("defaults"):
        fail(workflow, "the workflow sets defaults, which reach the gate's steps")
    for scope, env, defaults in (("the workflow", doc.get("env"), doc.get("defaults")),
                                 (f"job '{GATE}'", gate.get("env"), gate.get("defaults")),
                                 *((f"job '{GATE}' step '{step_label(s)}'", s.get("env"), None)
                                   for s in steps if "run-vuln-gate.sh" in run_of(s))):
        for key in env or {}:
            if SCAN_ENV.match(str(key)):
                fail(workflow, f"{scope} sets {key}, which changes what the gate scans")
        if ((defaults or {}).get("run") or {}).get("working-directory"):
            fail(workflow, f"{scope} sets a default working-directory for the gate")
        if ((defaults or {}).get("run") or {}).get("shell"):
            fail(workflow, f"{scope} sets a default shell for the gate")
    go_version = next((str((s.get("with") or {}).get("go-version")) for s in steps
                       if "actions/setup-go" in (s.get("uses") or "")), None)
    for build, _ in LEG_BUILDS.values():
        versions = {str((s.get("with") or {}).get("go-version")) for s in steps_of(jobs.get(build) or {})
                    if "actions/setup-go" in (s.get("uses") or "")}
        if versions != {go_version}:
            fail(workflow, f"job '{build}' sets up Go {sorted(versions)} but job '{GATE}' sets up Go {go_version}")


def read(path):
    try:
        with open(path) as fh:
            return fh.read()
    except OSError as err:
        fail(path, f"cannot read {path}: {err.strerror}")
        return None


runner_code = code(read(runner))
for line, what in RUNNER_LINES:
    if line not in runner_code:
        fail(runner, f"{runner} does not {what} ({line})")
for pattern, what in ((r"\bGOWORK=(?!off\b)", "GOWORK"), (r"\bGOFLAGS=", "GOFLAGS")):
    if re.search(pattern, runner_code):
        fail(runner, f"{runner} sets {what}, which changes what the gate scans")

# The runner's scan table: (leg, goos/goarch, tags, compiler) rows, the
# compiler from its case on the platform.
compilers = re.findall(r'^\s*([\w/*]+)\)\s*cc="([^"]*)"', runner_code, re.M)
scans = set()
for line in runner_code.splitlines():
    match = re.match(r"\s*scan\s+(\S+)\s+(\S+)\s+(\S+)\s*$", line)
    if match:
        leg, platform, tags = match.groups()
        cc = next((c for pattern, c in compilers if fnmatch.fnmatch(platform, pattern)), None)
        scans.add((leg, platform, "" if tags == "-" else ",".join(sorted(set(tags.split(",")) - {""})), cc))

# What build-executables.sh uses per OS: the -tags of its go build and the
# first compiler set for each architecture (linux builds are native on each
# leg's runner, so the first branch is the one taken). Its final else builds
# the one OS left, darwin. Every build sets CGO_ENABLED=1.
builds = {}
builder_code = code(read(builder))
builder_code = builder_code[max(builder_code.find('if [[ "$GOOS" = '), 0):]
blocks = re.split(r'^\s*(?:el)?if \[\[ "\$GOOS" = "(\w+)" \]\];[^\n]*$|^\s*(else)\s*$', builder_code, flags=re.M)
for i in range(1, len(blocks) - 2, 3):
    goos = blocks[i] or "darwin"
    body = blocks[i + 2]
    tags = tags_of(body, builder, f"its {goos} build")
    if "CGO_ENABLED=1" not in body:
        fail(builder, f"{builder} does not build {goos} with CGO_ENABLED=1")
    for arch in ("amd64", "arm64"):
        cc = re.search(rf'"\$GOARCH" = "{arch}"[^\n]*\n\s*(?:echo[^\n]*\n\s*)?CC_COMPILER="(?:\$\{{CC:-)?([\w-]+)', body)
        if cc:
            builds[f"{goos}/{arch}"] = (tags, cc.group(1))

want = set()
for leg, (build, _) in LEG_BUILDS.items():
    calls = [m for s in steps_of(jobs.get(build) or {})
             for m in re.findall(r'build-executables\.sh\s+"[^"]*"\s+"([^"]*)"', run_of(s))]
    if not calls and build in jobs:
        fail(workflow, f"job '{build}' runs no build-executables.sh with a platform list the guard can read")
    for platform in " ".join(calls).split():
        if platform not in builds:
            fail(builder, f"{builder} has no tags and compiler the guard can read for {platform}")
            continue
        want.add((leg, platform) + builds[platform])
for path in dockerfiles:
    text = read(path)
    if text is None:
        continue
    text = code(text)
    match = re.search(r"^\s*FROM\s+golang:(\d+\.\d+\.\d+)\b", text, re.M)
    if not match:
        fail(path, f"{path} has no golang builder stage with a literal FROM golang:<x.y.z>")
        continue
    if gate and match.group(1) != go_version:
        fail(path, f"{path} uses Go {match.group(1)} but job '{GATE}' sets up Go {go_version}")
    image_builds = re.findall(r"go build(?:[^\n]*\\\n)*[^\n]*", text)
    if not image_builds:
        fail(path, f"{path} has no go build the guard can read")
    if not re.search(r"^\s*ENV\b[^\n]*\bCGO_ENABLED=1\b", text, re.M):
        fail(path, f"{path} does not build with CGO_ENABLED=1")
    # The build reads its target and flags only from the scanned settings: no
    # ENV or shell export may change them before go build.
    allowed = {"CGO_ENABLED": "1", "GOOS": "linux"}
    env_lines = "\n".join(re.findall(r"^\s*ENV\b([^\n]*)", text, re.M))
    for setting, value in re.findall(r"\b(CGO_ENABLED|GOOS|GOARCH|GOFLAGS|GOEXPERIMENT)=(\S*)", env_lines):
        if allowed.get(setting) != value:
            fail(path, f"{path} sets {setting} for the build ({setting}={value})")
    for run in re.findall(r"^\s*RUN\b((?:[^\n]*\\\n)*[^\n]*)", text, re.M):
        before = run.split("go build")[0] if "go build" in run else ""
        for setting in re.findall(r"\b(CGO_ENABLED|GOOS|GOARCH|GOFLAGS|GOEXPERIMENT)=", before):
            fail(path, f"{path} sets {setting} for the build in a RUN before go build")
    for image_build in image_builds:
        if not re.search(r"\s\./bifrost-http\s*$", image_build):
            fail(path, f"{path} has a go build that does not build ./bifrost-http")
        tags = tags_of(image_build, path, "its go build")
        if tags is None:
            continue
        for leg, arch in (("x86", "amd64"), ("arm64", "arm64")):
            if (leg, f"linux/{arch}", tags, "gcc") not in scans:
                fail(path, f"{path} builds with tags '{tags}' that no linux/{arch} scan covers in {runner}")
            want.add((leg, f"linux/{arch}", tags, "gcc"))

for leg, platform, tags, cc in sorted(want - scans):
    fail(runner, f"{runner} has no {leg} scan of {platform} with tags '{tags}' and CC {cc}, which a build uses")
for leg, platform, tags, cc in sorted(scans - want, key=str):
    fail(runner, f"{runner} scans {leg} {platform} with tags '{tags}' and CC {cc}, which no build uses")

for line in failures:
    print(line, file=sys.stderr)
if failures:
    sys.exit(1)
print(f"OK: {workflow}: every publishing job needs the vulnerability gate; {len(dockerfiles)} Dockerfile(s) covered.")
PY
