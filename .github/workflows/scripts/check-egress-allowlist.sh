#!/usr/bin/env bash
set -euo pipefail

# Two guards on harden-runner egress allowlists:
#
#   1. every job that runs apt-get under `egress-policy: block` allowlists the
#      Ubuntu APT hosts it will need;
#   2. every job that runs the provider harness allowlists each external host
#      the harness will dial - see the second python block for why that is not
#      the same set as "the hosts the collection sends requests to".
#
# harden-runner's `egress-policy: block` drops every destination absent from
# `allowed-endpoints`, so a job that shells out to `apt-get update` fails at the
# mirror fetch unless those hosts are listed. The failure only surfaces when the
# workflow actually runs - release-pipeline.yml triggers on push to main, not on
# pull requests - so a job added with a copied-but-incomplete allowlist reaches
# production untested and takes the release with it.
#
# Usage: ./check-egress-allowlist.sh [workflow.yml ...]
#   With no arguments, checks every workflow in .github/workflows.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORKFLOW_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
# Exported for the python blocks below. They run from stdin (`python3 - ...`),
# where __file__ is "<stdin>" rather than a path - deriving the repo root there
# silently resolves somewhere above the checkout, every input file reads as
# absent, and the check passes having examined nothing.
REPO_ROOT="$(cd "${WORKFLOW_DIR}/../.." && pwd)"
export REPO_ROOT

if [[ $# -gt 0 ]]; then
  FILES=("$@")
else
  FILES=()
  while IFS= read -r f; do FILES+=("$f"); done < <(find "${WORKFLOW_DIR}" -maxdepth 1 -name '*.yml' -o -maxdepth 1 -name '*.yaml' | sort)
fi

python3 - "${FILES[@]}" <<'PY'
import sys
import yaml

# Hosts apt-get needs on a GitHub-hosted ubuntu runner once apt-sources-https.sh
# has moved the sources to HTTPS. The images point at the Azure-local mirror over
# plain HTTP, which serves no HTTPS, so the script swaps it for archive.ubuntu.com;
# esm.ubuntu.com serves the Expanded Security Maintenance lists apt refreshes
# alongside it.
REQUIRED_APT_HOSTS = ("archive.ubuntu.com:443", "esm.ubuntu.com:443")
# arm64 Ubuntu pulls from the ports mirror (ubuntu-ports), never the archive one;
# the arm-64-2cpu-8gb image's apt sources point straight at ports.ubuntu.com.
REQUIRED_ARM64_APT_HOSTS = ("ports.ubuntu.com:443",)
# install-arm64-runner-deps.sh runs apt-get itself, so a step calling it never
# shows "apt-get" here; its `docker` component also adds Docker's apt repo.
ARM64_INSTALLER = "install-arm64-runner-deps.sh"
# Installers that run apt-get themselves, and switch the sources to HTTPS first.
APT_INSTALLERS = (ARM64_INSTALLER, "install-cross-compilers.sh")
APT_SOURCES_HTTPS = "apt-sources-https.sh"
# Docker's apt repo, plus apt's SRV probe for it, and the sigstore TUF root that
# the freshly installed dockerd fetches when buildx bootstraps its builder.
DOCKER_HOSTS = (
    "download.docker.com:443",
    "_https._tcp.download.docker.com:443",
    "tuf-repo-cdn.sigstore.dev:443",
)
# The `aws` component pip-installs awscli into a venv.
PYPI_HOSTS = ("pypi.org:443", "files.pythonhosted.org:443")

failures = []
checked = 0

for path in sys.argv[1:]:
    with open(path) as fh:
        doc = yaml.safe_load(fh) or {}

    for job_name, job in (doc.get("jobs") or {}).items():
        if not isinstance(job, dict):
            continue
        steps = job.get("steps") or []

        runs = [step.get("run") or "" for step in steps if isinstance(step, dict)]
        uses_apt = any("apt-get" in run or any(i in run for i in APT_INSTALLERS) for run in runs)
        if not uses_apt:
            continue
        installs_docker = any(
            ARM64_INSTALLER in line and "docker" in line.split(ARM64_INSTALLER, 1)[1].split()
            for run in runs
            for line in run.splitlines()
        )
        installs_aws = any(
            ARM64_INSTALLER in line and "aws" in line.split(ARM64_INSTALLER, 1)[1].split()
            for run in runs
            for line in run.splitlines()
        )

        harden = next(
            (
                step
                for step in steps
                if isinstance(step, dict)
                and "step-security/harden-runner" in (step.get("uses") or "")
            ),
            None,
        )
        if harden is None:
            continue

        with_block = harden.get("with") or {}
        if str(with_block.get("egress-policy", "")).strip() != "block":
            continue

        checked += 1
        allowed = set((with_block.get("allowed-endpoints") or "").split())
        # An inline apt-get update must switch the sources to HTTPS first, in the
        # same step: otherwise apt reaches for the plain-HTTP mirror, which no
        # allowlist carries any more, and fails as an opaque fetch timeout.
        for run in runs:
            update = run.find("apt-get update")
            if update != -1 and run.find(APT_SOURCES_HTTPS) not in range(0, update):
                failures.append((path, job_name, [f"{APT_SOURCES_HTTPS} before apt-get update"]))
        plain = sorted(e for e in allowed if e.endswith("ubuntu.com:80"))
        if plain:
            failures.append((path, job_name, [f"no plain-HTTP apt host ({', '.join(plain)})"]))
        is_arm = "arm" in str(job.get("runs-on") or "").lower()
        required = REQUIRED_ARM64_APT_HOSTS if is_arm else REQUIRED_APT_HOSTS
        if installs_docker:
            required += DOCKER_HOSTS
        if installs_aws:
            required += PYPI_HOSTS
        missing = [host for host in required if host not in allowed]
        if missing:
            failures.append((path, job_name, missing))

for path, job_name, missing in failures:
    print(f"FAIL {path} :: job '{job_name}' runs apt-get under egress-policy: block "
          f"but needs {', '.join(missing)}", file=sys.stderr)

if failures:
    print(f"\n{len(failures)} of {checked} apt-using blocked-egress job(s) have an "
          f"incomplete allowlist.", file=sys.stderr)
    sys.exit(1)

print(f"OK: all {checked} apt-using blocked-egress job(s) allowlist the Ubuntu APT hosts.")
PY

# ---------------------------------------------------------------------------
# 2. Provider-harness hosts
# ---------------------------------------------------------------------------
#
# The harness sends nearly every request to 127.0.0.1:8080, so its collection
# looks like it needs no egress at all. It does: bifrost-http runs on the SAME
# runner and makes the upstream provider calls, and it downloads any URL passed
# as a document/image source for providers whose APIs cannot take a URL
# directly. Those fetches leave the runner and are governed by the same
# allowlist.
#
# That combination is why this check exists. A blocked host surfaces as a
# connection error attributed to the provider, so it reads as a flaky provider
# rather than a firewall - and release-pipeline.yml only runs on push to main,
# so the first time anyone sees it is during a real release.
#
# The rule enforced here is deliberately blunt: every external host appearing in
# the harness collection or its seeded provider config must be either
# allowlisted or listed in NOT_DIALLED_HOSTS with a reason. Classifying
# automatically would mean deciding which URLs Bifrost fetches and which the
# provider fetches, which depends on per-provider API shape and would silently
# get it wrong. Forcing a human to say which one it is cannot.

python3 - "${FILES[@]}" <<'PY'
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import yaml

REPO_ROOT = os.environ["REPO_ROOT"]
# EGRESS_CHECK_COLLECTION points the check at another copy of the collection (the
# runner lib tests use it to prove a host reached through the selection is required).
COLLECTION = os.environ.get("EGRESS_CHECK_COLLECTION") or os.path.join(REPO_ROOT, "tests/e2e/api/collections/provider-harness.json")
PROVIDER_CONFIG = os.path.join(REPO_ROOT, "tests/integrations/python/config.json")

# A missing input means this check verified nothing, which must be an error and
# not a silent pass - that is the exact failure mode the REPO_ROOT export fixes.
for required_input in (COLLECTION, PROVIDER_CONFIG):
    if not os.path.exists(required_input):
        print(f"::error::egress check input not found: {required_input}", file=sys.stderr)
        sys.exit(1)

# Scripts that mean "this job runs the provider harness".
HARNESS_MARKERS = ("test-core.sh", "test-provider-harness.sh", "test-proxy-e2e.sh")

# Harness scripts that run only the rows a selection manifest names, mapped to that
# manifest. A job whose harness steps are all scoped is held to what its selection
# reaches (see scoped_census), not to every host the collection and provider source
# name: allowlisting hosts a credential-bearing job never dials only widens its egress.
# Every other harness job keeps the full census.
SCOPED_HARNESS = {
    "test-proxy-e2e.sh": "tests/e2e/api/collections/proxy-smoke-manifest.json",
}

# Hosts that appear in the sources scanned above but that the runner never
# dials, each with the reason it is exempt. Anything not listed here and not
# allowlisted fails this check, so a new host forces an explicit decision rather
# than being quietly assumed harmless.
NOT_DIALLED_HOSTS = {
    # Fetched by the provider's own server-side tooling, never by Bifrost.
    "example.com": "MCP server_url and web_fetch targets - dereferenced by the provider",
    "www.youtube.com": "Gemini video input - Google fetches the URL server-side",
    "en.wikipedia.org": "googleSearch excludeDomains filter value, not a URL anyone fetches",
    "placeholder.search.windows.net": "Azure AI Search placeholder in a request body; never resolved",
    # Deliberately unresolvable - negative tests assert the failure path.
    "bifrost.invalid": "reserved .invalid TLD; negative-path tests assert it fails to resolve",
    # Documentation links inside descriptions and comments.
    "anthropic.com": "doc link in a folder description",
    "www.anthropic.com": "doc link in a folder description",
    "platform.claude.com": "doc link in a folder description",
    "developers.openai.com": "doc link in a folder description",
    "docs.aws.amazon.com": "doc link in a folder description",
    "docs.x.ai": "doc link in a folder description",
    "schema.getpostman.com": "Postman collection schema declaration, not fetched at run time",
    # Identifiers that merely look like endpoints.
    "s3.amazonaws.com": "XML namespace URI in a ListBucketResult document; namespaces are names, not fetches",
    "www.googleapis.com": "the cloud-platform OAuth SCOPE string; the token exchange itself goes to oauth2.googleapis.com",
    "bifrost-harness-other-site.example": "an Origin header value the CORS cases send; a header, not a URL anyone fetches",
    # Configurations Bifrost validates, previews or stores without dialling them.
    "api.example.com": "base_url of a relay config sent to the usage preview, which prices a body and calls nothing",
    "s3.us-east-1.amazonaws.com": "base_url of a relay the case creates and deletes without sending traffic through it",
    "logs.example.com": "servers URL inside an OpenAPI spec the MCP spec preview parses; the preview calls no server",
    "mcp.example.com": "MCP server_url in a request Bifrost refuses with a 400 before any provider call",
    "public.example.invalid": "reserved .invalid TLD in a config update Bifrost refuses with a 400 before writing",
    "skills.example.invalid": "reserved .invalid TLD in a config update Bifrost refuses with a 400 before writing",
    # Fetched by the provider's own server-side tooling, never by Bifrost.
    "gemini-api-docs-mcp.dev": "MCP server_url on a Google Interactions request; Google calls the MCP server",
    # Citation URLs inside web_search results replayed as conversation history.
    "example.org": "web_search_result URL replayed as history; nothing fetches it",
    "angrysysops.com": "web_search_result URL replayed as history; nothing fetches it",
    "docs.netscaler.com": "web_search_result URL replayed as history; nothing fetches it",
    "esxi-patches.v-front.de": "web_search_result URL replayed as history; nothing fetches it",
    "knowledge-broadcom-com.translate.goog": "web_search_result URL replayed as history; nothing fetches it",
    "knowledge.broadcom.com": "web_search_result URL replayed as history; nothing fetches it",
    "support.broadcom.com": "web_search_result URL replayed as history; nothing fetches it",
    "techdocs.broadcom.com": "web_search_result URL replayed as history; nothing fetches it",
    "vibsdepot.hpe.com": "web_search_result URL replayed as history; nothing fetches it",
    "vinfrastructure.it": "web_search_result URL replayed as history; nothing fetches it",
    "www.progressiverobot.com": "web_search_result URL replayed as history; nothing fetches it",
    "www.virten.net": "web_search_result URL replayed as history; nothing fetches it",
    "runware.ai": "doc link in a folder description",
}

HOST_RE = re.compile(r"https?://([A-Za-z0-9._-]+\.[A-Za-z]{2,})")
# {{var}} placeholders resolve at run time from secrets; the concrete hosts they
# expand to (regional Bedrock/Vertex endpoints) cannot be known statically, so
# they are out of scope here and stay a manual review item.
TEMPLATED = re.compile(r"\{\{")


def hosts_in(path):
    if not os.path.exists(path):
        return set()
    with open(path, encoding="utf-8") as fh:
        return hosts_in_text(fh.read())


def hosts_in_text(raw):
    """Literal hosts in raw text, skipping URLs whose authority is a {{var}} template."""
    found = set()
    for line in raw.splitlines():
        if TEMPLATED.search(line):
            # Strip only URLs whose AUTHORITY is templated -- those expand to hosts that
            # cannot be known statically. A literal host with a templated PATH
            # ("https://files.example.com/{{file_id}}") still dials a knowable host and
            # must stay in the census, or the validator passes a blocked-egress job that
            # harden-runner will then kill at the request. Excluding "/" from the span
            # before the placeholder is what draws that line.
            line = re.sub(r"https?://[^\s\"'/]*\{\{[^\s\"']*", " ", line)
        for m in HOST_RE.finditer(line):
            found.add(m.group(1))
    return found


# Provider endpoints Bifrost builds in Go rather than reading from config, which
# is why scanning the seeded config alone is not enough: discoveryengine
# (the Vertex reranker backend) is assembled in core/providers/vertex and appears
# in no config file, so it was missing from two workflows' allowlists at once.
# Restricted to the cloud-provider domains whose hostnames are constructed this
# way; anything else in that source tree is a doc link, not a dial.
GO_HOST_SUFFIXES = (".googleapis.com", ".amazonaws.com", ".api.aws")


def hosts_in_go(root):
    found = set()
    providers_dir = os.path.join(root, "core", "providers")
    for dirpath, _, filenames in os.walk(providers_dir):
        for name in filenames:
            if not name.endswith(".go") or name.endswith("_test.go"):
                continue
            with open(os.path.join(dirpath, name), encoding="utf-8", errors="ignore") as fh:
                text = fh.read()
            for m in HOST_RE.finditer(text):
                host = m.group(1)
                if host.endswith(GO_HOST_SUFFIXES):
                    found.add(host)
    return found


def dialled(hosts):
    """Drops the exempt and loopback names from a census."""
    return {h for h in hosts if h not in NOT_DIALLED_HOSTS and h != "localhost"}


ENDPOINT_RE = re.compile(r"(https?)://([A-Za-z0-9._-]+\.[A-Za-z]{2,})(?::([0-9]+))?")
DEFAULT_PORTS = {"http": "80", "https": "443"}


def endpoints_in_text(raw):
    """Literal host:port endpoints in raw text (the scheme's default port when none is
    written), skipping URLs whose authority is a {{var}} template, as hosts_in does."""
    found = set()
    for line in raw.splitlines():
        if TEMPLATED.search(line):
            line = re.sub(r"https?://[^\s\"'/]*\{\{[^\s\"']*", " ", line)
        for scheme, host, port in ENDPOINT_RE.findall(line):
            if host not in NOT_DIALLED_HOSTS and host != "localhost":
                found.add(f"{host}:{port or DEFAULT_PORTS[scheme]}")
    return found


def runner_selection(manifest_rel, workdir):
    """Writes the collections the harness recipe runs for `SMOKE=<manifest> PARALLEL=0`
    and returns their paths.

    These are the recipe's own steps (the Makefile's run-provider-harness-test): augment
    the collection, then filter it into the main pass (the manifest's rows minus
    cache-parity) and the deferred cache-parity pass. filter-collection.mjs selects every
    row a manifest key matches and pulls in the producers they chain to through templates
    and script reads, and the cleanup rows of those producers, so each output is exactly
    what newman runs, with its collection variables and collection and folder scripts.
    """
    node = shutil.which("node")
    if node is None:
        print("::error::node is required to build the scoped harness selection", file=sys.stderr)
        sys.exit(1)
    runners = os.path.join(REPO_ROOT, "tests", "e2e", "api", "runners")
    manifest = os.path.join(REPO_ROOT, manifest_rel)
    augmented = os.path.join(workdir, "augmented.json")
    passes = {
        os.path.join(workdir, "main.json"): ["--exclude-feature-any", "cache-parity"],
        os.path.join(workdir, "cache.json"): ["--feature", "cache-parity"],
    }
    steps = [[os.path.join(runners, "augment-provider-harness.mjs"), "--source", COLLECTION, "--out", augmented]]
    for out, args in passes.items():
        steps.append([os.path.join(runners, "filter-collection.mjs"), "--source", augmented, "--out", out, *args, "--smoke", manifest])
    for step in steps:
        run = subprocess.run([node, *step], cwd=REPO_ROOT, capture_output=True, text=True)
        if run.returncode != 0:
            print(f"::error::{os.path.basename(step[0])} failed building the selection for {manifest_rel}: {run.stderr.strip()}", file=sys.stderr)
            sys.exit(1)
    return list(passes)


def is_literal_host(pattern):
    """Whether a manifest host regex names one fixed host (only escaped dots)."""
    return re.fullmatch(r"[A-Za-z0-9-]+(\\\.[A-Za-z0-9-]+)+", pattern) is not None


# Providers whose upstream host is built from a field of the seeded key's config
# rather than a fixed base URL: field, the host a literal value builds, and the shape
# of the hosts it can build (what a declared endpoint must look like).
def vertex_host(region):
    """The Vertex API host for a region (core/providers/vertex getVertexAPIHost)."""
    if region == "global":
        return "aiplatform.googleapis.com"
    if region in ("us", "eu"):
        return f"aiplatform.{region}.rep.googleapis.com"
    return f"{region}-aiplatform.googleapis.com"


CONFIGURED_HOSTS = {
    "vertex": ("vertex_key_config", "region", vertex_host, r"(^|[a-z0-9-]+-)aiplatform\.googleapis\.com$|^aiplatform\.(us|eu)\.rep\.googleapis\.com$"),
    "bedrock": ("bedrock_key_config", "region", lambda r: f"bedrock-runtime.{r}.amazonaws.com", r"^bedrock-runtime\.[a-z0-9-]+\.amazonaws\.com$"),
    "bedrock_mantle": ("bedrock_mantle_key_config", "region", lambda r: f"bedrock-mantle.{r}.api.aws", r"^bedrock-mantle\.[a-z0-9-]+\.api\.aws$"),
    "azure": ("azure_key_config", "endpoint", lambda u: re.sub(r"^https?://([^/:]+).*$", r"\1", u), r"\.openai\.azure\.com$|\.cognitiveservices\.azure\.com$"),
}
# "model": "<provider>/<model>" in a selected request body (escaped inside raw strings).
MODEL_FIELD_RE = re.compile(r'\\?"model\\?"\s*:\s*\\?"([a-z0-9_-]+)/([^"\\]+)')


def configured_endpoints(provider, config, models, declared):
    """Returns (endpoints, problems) for the hosts a provider builds from its seeded keys.

    A key counts when it can serve a selected model ("*", the model, or one of its
    aliases; every key when no selected body names the provider). A literal region or
    endpoint gives its host on 443. A value read from the environment (env.X) is not
    known here, so the pillar must declare the concrete endpoint it resolves to on CI,
    in the shape that provider builds. A key config field that names a region or an
    endpoint on a provider with no rule here is a problem, so a new regional provider
    forces a rule instead of passing unchecked.
    """
    found, problems = set(), []
    for key in (config.get("providers") or {}).get(provider, {}).get("keys") or []:
        allowed = key.get("models") or ["*"]
        if models and "*" not in allowed and not (models & (set(allowed) | set(key.get("aliases") or {}))):
            continue
        for name, value in key.items():
            if not name.endswith("_key_config") or not isinstance(value, dict):
                continue
            rule = CONFIGURED_HOSTS.get(provider)
            if rule is None or rule[0] != name:
                if any(f in value for f in ("region", "endpoint")):
                    problems.append(f"a host rule for {provider} keys, whose {name} sets a region or endpoint (add it to CONFIGURED_HOSTS)")
                continue
            setting = value.get(rule[1])
            if not isinstance(setting, str) or not setting:
                continue
            if setting.startswith("env."):
                if not any(re.search(rule[3], e.rsplit(":", 1)[0]) for e in declared):
                    problems.append(f"a declared endpoint for pillar {provider}: key '{key.get('name')}' takes its {rule[1]} from {setting}")
            else:
                found.add(rule[2](setting) + ":443")
    return found, problems


def scoped_census(manifest_rel):
    """Returns (endpoints, problems) for a manifest-scoped harness job.

    endpoints: every host:port the job reaches, each of which must be an exact
    allowlist entry:
    - every literal endpoint in the collections the runner builds from the manifest
      (runner_selection), so every matching row, its template and script producers,
      their cleanups, and the collection and folder scripts and variables they run with;
    - every literal endpoint in the seeded provider config the gateway boots with;
    - each manifest provider or token host that names one fixed host (on 443);
    - every endpoint a pillar declares under "endpoints", each of which must match one
      of its patterns; a regional or suffix pattern (bedrock-runtime.<region>,
      *.openai.azure.com) must have one. A pattern only says which proxy log lines
      count; a firewall entry is a host and port, so a pattern never stands in for one;
    - the hosts a provider builds from the seeded keys that serve the selected models
      (configured_endpoints): the Vertex region, the Bedrock and Bedrock Mantle
      regions, the Azure endpoint.
    problems: patterns with no concrete endpoint to check, or declared endpoints that
    do not match their pattern. Relay pillars reach a local fixture and add nothing.
    The Go-built provider hosts outside the manifest (reranking, workload identity
    exchanges) are not required: no selected row reaches them.
    """
    with open(os.path.join(REPO_ROOT, manifest_rel), encoding="utf-8") as fh:
        manifest = json.load(fh)
    endpoints, problems = set(), []
    with open(PROVIDER_CONFIG, encoding="utf-8") as fh:
        endpoints |= endpoints_in_text(fh.read())
    selected_models = {}
    with tempfile.TemporaryDirectory(prefix="egress-scope-") as workdir:
        for path in runner_selection(manifest_rel, workdir):
            with open(path, encoding="utf-8") as fh:
                raw = fh.read()
            endpoints |= endpoints_in_text(raw)
            for provider, model in MODEL_FIELD_RE.findall(raw):
                selected_models.setdefault(provider, set()).add(model)
    with open(PROVIDER_CONFIG, encoding="utf-8") as fh:
        config = json.load(fh)
    for pillar in manifest.get("pillars") or []:
        if pillar.get("harness") == "relay":
            continue
        declared = pillar.get("endpoints") or []
        endpoints.update(e for e in declared if ":" in e)
        found, missing = configured_endpoints(pillar.get("key"), config, selected_models.get(pillar.get("key")), declared)
        endpoints |= found
        problems += missing
        for pattern in (pillar.get("hosts") or []) + (pillar.get("token_hosts") or []):
            if is_literal_host(pattern):
                endpoints.add(pattern.replace("\\.", ".") + ":443")
                continue
            matching = [e for e in declared if re.search(pattern, e.rsplit(":", 1)[0])]
            if not matching:
                problems.append(f"a concrete endpoint for /{pattern}/ (declare it in pillar {pillar.get('key')}'s endpoints)")
        for entry in declared:
            host = entry.rsplit(":", 1)[0]
            if ":" not in entry or not any(re.search(p, host) for p in (pillar.get("hosts") or []) + (pillar.get("token_hosts") or [])):
                problems.append(f"pillar {pillar.get('key')} endpoint {entry} (must be host:port and match one of its host patterns)")
    return endpoints, problems


required = dialled(hosts_in(COLLECTION) | hosts_in(PROVIDER_CONFIG) | hosts_in_go(REPO_ROOT))
scoped = {}

failures = []
checked = 0

for path in sys.argv[1:]:
    with open(path, encoding="utf-8") as fh:
        doc = yaml.safe_load(fh) or {}

    for job_name, job in (doc.get("jobs") or {}).items():
        if not isinstance(job, dict):
            continue
        steps = job.get("steps") or []

        markers = {
            marker
            for step in steps
            if isinstance(step, dict)
            for marker in HARNESS_MARKERS
            if marker in (step.get("run") or "")
        }
        if not markers:
            continue

        harden = next(
            (
                step
                for step in steps
                if isinstance(step, dict)
                and "step-security/harden-runner" in (step.get("uses") or "")
            ),
            None,
        )
        if harden is None:
            continue

        with_block = harden.get("with") or {}
        if str(with_block.get("egress-policy", "")).strip() != "block":
            continue

        checked += 1
        allowed = {
            entry.rsplit(":", 1)[0]
            for entry in (with_block.get("allowed-endpoints") or "").split()
        }
        if markers <= set(SCOPED_HARNESS):
            entries = set((with_block.get("allowed-endpoints") or "").split())
            missing = []
            for manifest_rel in sorted({SCOPED_HARNESS[m] for m in markers}):
                if manifest_rel not in scoped:
                    scoped[manifest_rel] = scoped_census(manifest_rel)
                job_endpoints, problems = scoped[manifest_rel]
                missing += sorted(e for e in job_endpoints if e not in entries) + problems
        else:
            missing = sorted(h for h in required if h not in allowed)
        if missing:
            failures.append((path, job_name, missing))

for path, job_name, missing in failures:
    print(
        f"FAIL {path} :: job '{job_name}' runs the provider harness under "
        f"egress-policy: block but omits {', '.join(missing)}",
        file=sys.stderr,
    )

if failures:
    print(
        "\nEach host above appears in the provider harness collection or its seeded\n"
        "provider config. Either add it to that job's allowed-endpoints, or - if the\n"
        "provider dereferences it server-side and the runner never dials it - add it to\n"
        "NOT_DIALLED_HOSTS in this script with the reason.",
        file=sys.stderr,
    )
    sys.exit(1)

if checked == 0:
    print("OK: no harness-running blocked-egress jobs found.")
else:
    print(
        f"OK: all {checked} harness-running blocked-egress job(s) allowlist the "
        f"{len(required)} host(s) the harness dials."
    )
PY

# ---------------------------------------------------------------------------
# 3. Provider default hosts for the keys a job is given
# ---------------------------------------------------------------------------
#
# Guard 2 only sees hosts that appear in the harness collection or config. Most
# providers' hosts appear in neither: they are the default BaseURL in Go. A job
# that passes RUNWAY_API_KEY under egress-policy: block runs Runway's live tests,
# and if api.dev.runwayml.com is not allowlisted those tests fail as a
# connection error that reads like a flaky provider.
#
# So: for every blocked-egress job that runs the per-provider live suites (those
# run every provider whose key is set), each <PROVIDER>_API_KEY / _TOKEN /
# _CREDENTIALS it sets is matched to core/providers/<provider>/, and every host
# on a non-comment BaseURL line there must be allowlisted or exempted below.
# Jobs that hold keys for other reasons (release, plugin, docker-image tests)
# dial only the providers they use, so they are not held to every default host.

python3 - "${FILES[@]}" <<'PY'
import os
import re
import sys
import yaml

REPO_ROOT = os.environ["REPO_ROOT"]
PROVIDERS_DIR = os.path.join(REPO_ROOT, "core", "providers")
if not os.path.isdir(PROVIDERS_DIR):
    print(f"::error::egress check input not found: {PROVIDERS_DIR}", file=sys.stderr)
    sys.exit(1)

# Hosts on a BaseURL line that the test suites never dial, each with the reason.
NOT_DIALLED_PROVIDER_HOSTS = {
    "iamcredentials.googleapis.com": "vertex AWS-federation token exchange; CI authenticates with a service-account key",
}

# Scripts that run core/providers' live suites for every key that is set.
PROVIDER_SUITE_MARKERS = ("run-tests.sh", "test-core.sh")

KEY_RE = re.compile(r"^([A-Z0-9_]+?)_(?:API_KEY|API_TOKEN|TOKEN|CREDENTIALS)$")
HOST_RE = re.compile(r"\"https://([A-Za-z0-9.-]+\.[A-Za-z]{2,})")


def provider_hosts(provider):
    hosts = set()
    pdir = os.path.join(PROVIDERS_DIR, provider)
    for name in os.listdir(pdir):
        if not name.endswith(".go") or name.endswith("_test.go"):
            continue
        with open(os.path.join(pdir, name), encoding="utf-8", errors="ignore") as fh:
            for line in fh:
                if line.lstrip().startswith("//") or "baseurl" not in line.lower():
                    continue
                hosts.update(HOST_RE.findall(line))
    return hosts - set(NOT_DIALLED_PROVIDER_HOSTS)


providers = {d for d in os.listdir(PROVIDERS_DIR) if os.path.isdir(os.path.join(PROVIDERS_DIR, d))}
failures = []
checked = 0

for path in sys.argv[1:]:
    with open(path, encoding="utf-8") as fh:
        doc = yaml.safe_load(fh) or {}

    for job_name, job in (doc.get("jobs") or {}).items():
        if not isinstance(job, dict):
            continue
        steps = [s for s in (job.get("steps") or []) if isinstance(s, dict)]
        if not any(m in (s.get("run") or "") for s in steps for m in PROVIDER_SUITE_MARKERS):
            continue
        harden = next((s for s in steps if "step-security/harden-runner" in (s.get("uses") or "")), None)
        if harden is None:
            continue
        with_block = harden.get("with") or {}
        if str(with_block.get("egress-policy", "")).strip() != "block":
            continue

        env_names = set(job.get("env") or {})
        for s in steps:
            env_names.update(s.get("env") or {})
        wanted = {}
        for name in env_names:
            m = KEY_RE.match(name)
            if not m:
                continue
            provider = m.group(1).lower().replace("_", "")
            if provider in providers:
                wanted[name] = provider_hosts(provider)
        if not wanted:
            continue

        checked += 1
        allowed = {e.rsplit(":", 1)[0] for e in (with_block.get("allowed-endpoints") or "").split()}
        missing = sorted({f"{h} ({k})" for k, hs in wanted.items() for h in hs if h not in allowed})
        if missing:
            failures.append((path, job_name, missing))

for path, job_name, missing in failures:
    print(f"FAIL {path} :: job '{job_name}' runs the provider suites under egress-policy: block "
          f"but omits {', '.join(missing)}", file=sys.stderr)

if failures:
    print("\nEach host above is a provider's default BaseURL in core/providers. Add it to\n"
          "that job's allowed-endpoints, or to NOT_DIALLED_PROVIDER_HOSTS with the reason.",
          file=sys.stderr)
    sys.exit(1)

print(f"OK: all {checked} provider-suite blocked-egress job(s) allowlist their providers' default hosts.")
PY
