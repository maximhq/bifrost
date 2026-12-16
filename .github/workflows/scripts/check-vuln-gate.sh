#!/usr/bin/env bash
set -euo pipefail

# Guard on the release pipeline's vulnerability gate.
#
# Every job of the release workflow is classified as publishing the gateway or
# not; a job in neither list fails, so a new job must be classified. Every
# publishing job needs the gate job and requires its success as a top-level
# AND term of its if, so always() cannot carry it past a failed, cancelled or
# skipped gate. The jobs that build or tag the gateway check out the commit
# the gate scanned, and the docker builders, which build a later commit,
# prove transports/ did not change since it. The gate itself cannot be
# skipped, softened or pointed at other code, and it scans every Go version
# and tag set the image Dockerfiles build with.
#
# Usage: check-vuln-gate.sh [--workflow FILE] [--runner FILE] [--dockerfile FILE]...
#   Defaults: .github/workflows/release-pipeline.yml,
#   .github/workflows/scripts/run-vuln-gate.sh, transports/Dockerfile and
#   transports/Dockerfile.redhat. Each failure prints "FAIL <file> :: <message>".

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"
WORKFLOW="${REPO_ROOT}/.github/workflows/release-pipeline.yml"
RUNNER="${SCRIPT_DIR}/run-vuln-gate.sh"
DOCKERFILES=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --workflow) WORKFLOW="$2"; shift 2 ;;
    --runner) RUNNER="$2"; shift 2 ;;
    --dockerfile) DOCKERFILES+=("$2"); shift 2 ;;
    *) echo "usage: $0 [--workflow FILE] [--runner FILE] [--dockerfile FILE]..." >&2; exit 2 ;;
  esac
done
if [[ ${#DOCKERFILES[@]} -eq 0 ]]; then
  DOCKERFILES=("${REPO_ROOT}/transports/Dockerfile" "${REPO_ROOT}/transports/Dockerfile.redhat")
fi

python3 - "$WORKFLOW" "$RUNNER" "${DOCKERFILES[@]}" <<'PY'
import re
import sys
import yaml

workflow, runner, dockerfiles = sys.argv[1], sys.argv[2], sys.argv[3:]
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
DOCKER_BUILDERS = ("docker-build-amd64", "docker-build-arm64", "docker-build-ubi9-amd64", "docker-build-ubi9-arm64")
failures = []


def fail(path, message):
    failures.append(f"FAIL {path} :: {message}")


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
    """Splits an if expression at &&s outside parentheses and strings. An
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
        term = squash(term)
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
    """Evaluates an if expression with the given context values. always() holds
    and any other function is an error (check unevaluable first). A value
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
        return values.get(token)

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
    if name in PUBLISHERS:
        if GATE not in needs_of(job):
            fail(workflow, f"job '{name}' publishes the gateway but does not need {GATE}")
        if "needs.vuln-gate.result=='success'" not in top_level_terms(expression(job)):
            fail(workflow, f"job '{name}' publishes the gateway but its if does not require "
                           f"needs.vuln-gate.result == 'success' as a top-level AND term")
        if any(re.search(r"\bgit\s+pull\b", s.get("run") or "") for s in steps_of(job)):
            fail(workflow, f"job '{name}' publishes the gateway and runs git pull")
    if name in SCANNED_CHECKOUT:
        checkouts = [s for s in steps_of(job) if "actions/checkout" in (s.get("uses") or "")]
        if (COMMIT not in needs_of(job) or not checkouts
                or any(squash((s.get("with") or {}).get("ref")) != SCANNED for s in checkouts)):
            fail(workflow, f"job '{name}' does not check out the scanned commit (needs.{COMMIT}.outputs.sha)")
    if name in DOCKER_BUILDERS:
        terms = top_level_terms(expression(job))
        if not {"needs.release-commit.outputs.sha!=''", "needs.release-commit.result=='success'"} & set(terms):
            fail(workflow, f"job '{name}' can build with an empty release commit")
        steps = steps_of(job)
        diff = step_index(steps, lambda s: "git diff --quiet" in (s.get("run") or "")
                          and "HEAD -- transports/" in (s.get("run") or "")
                          and "needs.vuln-gate-commit.outputs.sha" in squash([s.get("run"), s.get("env")]))
        checkout = step_index(steps, lambda s: "checkout-release-commit.sh" in (s.get("run") or ""))
        build = step_index(steps, lambda s: "docker-build-push-action" in (s.get("uses") or ""))
        if diff is None:
            fail(workflow, f"job '{name}' has no transports diff step against the scanned commit")
        elif build is None or diff > build:
            fail(workflow, f"job '{name}' runs the transports diff step after the build")
        elif checkout is None or diff < checkout:
            fail(workflow, f"job '{name}' runs the transports diff step before it checks out the release commit")

prep = jobs.get(PREP)
if prep:
    steps = steps_of(prep)
    match = re.fullmatch(r"\$\{\{steps\.([\w-]+)\.outputs\.sha\}\}", squash((prep.get("outputs") or {}).get("sha")))
    record = step_index(steps, lambda s: match and s.get("id") == match.group(1))
    prepared = step_index(steps, lambda s: s.get("id") == "prep")
    if (record is None or prepared is None or record < prepared or "if" in steps[record]
            or "continue-on-error" in steps[record] or "git rev-parse HEAD" not in (steps[record].get("run") or "")):
        fail(workflow, f"job '{PREP}' does not always output the commit it leaves (outputs.sha from an "
                       f"unconditional git rev-parse HEAD step after the prep step)")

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

    problems = unevaluable(GATE, condition)
    for problem in problems:
        fail(workflow, problem)

    def runs(prep_result, gateway, docker):
        return evaluate(condition, {
            f"needs.{PREP}.result": prep_result,
            "needs.detect-changes.outputs.bifrost-http-needs-release": gateway,
            "needs.detect-changes.outputs.docker-needs-release": docker,
        })

    if not problems:
        if runs("skipped", "true", "true") or runs("skipped", "true", "false"):
            fail(workflow, f"job '{GATE}' runs when {PREP} was skipped although a gateway release is due")
        if not runs("skipped", "false", "true"):
            fail(workflow, f"job '{GATE}' cannot run for a docker-only release")
        if not runs("success", "true", "false"):
            fail(workflow, f"job '{GATE}' does not run for a gateway release")
    scan = step_index(steps, lambda s: "run-vuln-gate.sh" in (s.get("run") or ""))
    ui = step_index(steps, lambda s: "bifrost-http/ui" in (s.get("run") or ""))
    if scan is None:
        fail(workflow, f"job '{GATE}' does not run run-vuln-gate.sh")
    elif ui is None or ui > scan:
        fail(workflow, f"job '{GATE}' has no UI placeholder step before the scan")
    legs = {str(entry.get("leg")) for entry in ((gate.get("strategy") or {}).get("matrix") or {}).get("include") or []}
    if not {"x86", "arm64"} <= legs:
        fail(workflow, f"job '{GATE}' does not scan both legs (x86, arm64)")
    go_version = next((str((s.get("with") or {}).get("go-version")) for s in steps
                       if "actions/setup-go" in (s.get("uses") or "")), None)



def read(path):
    try:
        with open(path) as fh:
            return fh.read()
    except OSError as err:
        fail(path, f"cannot read {path}: {err.strerror}")
        return None


scans = set()
for line in (read(runner) or "").splitlines():
    match = re.match(r"\s*scan\s+(\S+)\s+linux/(\S+)\s+(\S+)\s*$", line)
    if match:
        tags = "" if match.group(3) == "-" else match.group(3)
        scans.add((match.group(2), frozenset(t for t in tags.split(",") if t)))

for path in dockerfiles:
    text = read(path)
    if text is None:
        continue
    match = re.search(r"^\s*FROM\s+golang:(\d+(?:\.\d+)+)", text, re.M)
    if not match:
        fail(path, f"{path} has no golang builder stage")
        continue
    if gate and match.group(1) != go_version:
        fail(path, f"{path} uses Go {match.group(1)} but job '{GATE}' sets up Go {go_version}")
    build = re.search(r"go build(?:[^\n]*\\\n)*[^\n]*", text)
    tags_match = re.search(r"-tags[= ]+\"?([\w,]*)\"?", build.group(0) if build else "")
    tags = tags_match.group(1) if tags_match else ""
    for arch in ("amd64", "arm64"):
        if (arch, frozenset(t for t in tags.split(",") if t)) not in scans:
            fail(path, f"{path} builds with tags '{tags}' that no linux/{arch} scan covers in {runner}")

for line in failures:
    print(line, file=sys.stderr)
if failures:
    sys.exit(1)
print(f"OK: {workflow}: every publishing job needs the vulnerability gate; {len(dockerfiles)} Dockerfile(s) covered.")
PY
