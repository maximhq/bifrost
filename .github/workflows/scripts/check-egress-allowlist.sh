#!/usr/bin/env bash
set -euo pipefail

# Three guards on harden-runner egress allowlists:
#
#   1. every job that runs apt-get under `egress-policy: block` allowlists the
#      Ubuntu APT hosts it will need;
#   2. every job that runs the provider harness allowlists each external host
#      the harness will dial - see the second python block for why that is not
#      the same set as "the hosts the collection sends requests to";
#   3. every job that signs with cosign allowlists the Sigstore hosts;
#   4. every job that runs the vulnerability gate allowlists each host its own
#      steps reach on every leg: the apt, toolchain and Go hosts of the build
#      job the leg mirrors, the checksum database and the vulnerability
#      database.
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

# Every guard runs, whatever the others found; the exit status is the worst.
STATUS=0
if [[ $# -gt 0 ]]; then
  FILES=("$@")
else
  FILES=()
  while IFS= read -r f; do FILES+=("$f"); done < <(find "${WORKFLOW_DIR}" -maxdepth 1 -name '*.yml' -o -maxdepth 1 -name '*.yaml' | sort)
fi

python3 - "${FILES[@]}" <<'PY' || STATUS=1
import re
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
        # A matrix job runs on each runner its matrix names, and one
        # allowlist serves them all.
        runs_on = str(job.get("runs-on") or "")
        match = re.fullmatch(r"\$\{\{\s*matrix\.([\w-]+)\s*\}\}", runs_on.strip())
        matrix = (job.get("strategy") or {}).get("matrix") or {}
        runners = ([str(e.get(match.group(1))) for e in matrix.get("include") or []] + list(matrix.get(match.group(1)) or [])
                   if match else [runs_on])
        required = ()
        for runner in runners:
            required += REQUIRED_ARM64_APT_HOSTS if "arm" in runner.lower() else REQUIRED_APT_HOSTS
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

python3 - "${FILES[@]}" <<'PY' || STATUS=1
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
# EGRESS_CHECK_PROVIDER_CONFIG does the same for the seeded provider config.
PROVIDER_CONFIG = os.environ.get("EGRESS_CHECK_PROVIDER_CONFIG") or os.path.join(REPO_ROOT, "tests/integrations/python/config.json")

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
    "ai.google.dev": "doc link in a folder or request description",
    "code.claude.com": "doc link in a folder description",
    "learn.microsoft.com": "doc link in a test script comment",
    # Identifiers inside request bodies that name a format, not a server.
    "www.w3.org": "SSML xmlns namespace URI in Azure speech bodies; namespaces are names, not fetches",
    "www.ietf.org": "RTP header-extension URI on an SDP extmap line in WebRTC offers; an identifier, not a fetch",
    "petstore3.swagger.io": "servers URL in inline OpenAPI specs; an openapi MCP client is served in-process and calls its base URL only for a tool call, and no case calls a petstore tool",
    # Header values the gateway compares and never dials.
    "evil.example": "an Origin or forwarded-host header value; a header, not a URL anyone fetches",
    "inspector.example.com": "an Origin header value on a CORS preflight; a header, not a URL anyone fetches",
    "unlisted.example": "a redirect_uri in an OAuth client registration Bifrost refuses with a 400; the server never calls a redirect URI",
    "other-mcp.invalid": "the resource a local fixture advertises in its protected resource metadata; compared, never dialled",
    # Configurations Bifrost refuses, or stores without dialling.
    "auth.example.invalid": "OAuth URLs in an MCP client create Bifrost refuses with a 400 before connecting",
    "mcp.example.invalid": "MCP connection_string in a client create Bifrost refuses with a 400 before connecting",
    "idp.example": "token_url of provider key configs Bifrost refuses at save with a 400",
    "harness-endpoint-guard.example.invalid": "Azure key endpoint in an update Bifrost refuses with a 401",
    "harness-plugin-guard.example.invalid": "otel collector_url in a disabled plugin config Bifrost refuses with a 401",
    "harness-credential-guard.example.invalid": "token_url inside a Vertex credential JSON; the key that stores it is disabled and serves only an unused model",
    "harness-lib-installed.invalid": "connection_url of an MCP library entry, which is a catalog row Bifrost stores without connecting",
    # Deliberately unresolvable - negative tests assert the failure path.
    "does-not-resolve.invalid": "reserved .invalid TLD; the case asserts Bifrost refuses an unresolvable MCP target",
    "dbx-fixture-workspace.invalid": "reserved .invalid TLD; the case asserts the Databricks token request to it fails",
    # Fetched by the provider's own server-side tooling, never by Bifrost.
    "does-not-exist-h150.invalid": "OpenAI-hosted MCP tool server_url; OpenAI calls the MCP server",
    "mcp.deepwiki.com": "remote MCP server URL on Anthropic mcp_servers and OpenAI Responses mcp tools; the provider calls it",
    "www.wikipedia.org": "Gemini urlContext target named in a prompt; Google fetches the page",
    "does-not-exist-h146.search.windows.net": "Azure On Your Data search endpoint; Azure OpenAI calls the search service",
    "replace-me.search.windows.net": "placeholder default of the azureSearchEndpoint collection variable; Azure OpenAI calls the search service",
}

# NOT_DIALLED_HOSTS exempts a host only where it is named: a description, a comment, a
# request's header or body value, a config value, an assertion. A host that is a request's
# URL, or a literal in a script outside its comments and assertions, is dialled by the
# runner and always counts; see always_dialled. Scripts pass pm.sendRequest destinations
# through variables (BASE, FX, req), so any executable literal is treated as a destination.

# The Vertex AWS workload identity exchange (core/providers/vertex/awsfederation.go). Every
# AWS federated credential trades its AWS identity at Google STS; it calls IAM Credentials
# only to impersonate a service account (a non-empty service_account_email on
# aws_workload_identity, or service_account_impersonation_url in an AWS external_account
# JSON). Both hosts are built in Go, so they are required from what a job configures
# (federation_hosts), not from the source.
GCP_STS_HOST = "sts.googleapis.com"
GCP_IAM_CREDENTIALS_HOST = "iamcredentials.googleapis.com"
# A credential federates from AWS when it sets the aws_workload_identity key field (in a
# body, or built in a script) or is an external_account whose credential_source.environment_id
# is AWS; it impersonates when its service_account_email or service_account_impersonation_url
# has a value other than an empty string or null. Detection reads the text of each credential
# (credential_units), so a field name a script assembles at run time is not detected.
EMPTY_VALUE = r"""\\*["']?\s*:\s*(?:\\*["']\\*["']|null\b|undefined\b)"""
FEDERATION_RE = re.compile(r"\baws_workload_identity\b(?!" + EMPTY_VALUE + r")|\benvironment_id\W{1,40}aws")
IMPERSONATION_RE = re.compile(r"\b(?:service_account_email|service_account_impersonation_url)\b(?!" + EMPTY_VALUE + ")")
# Credentials a job reads from a secret (env.VERTEX_CREDENTIALS, ADC) are invisible here, so a
# job whose Vertex credentials federate from AWS says so in its job-level env:
#   VERTEX_AUTH_EGRESS: aws-federation                (STS)
#   VERTEX_AUTH_EGRESS: aws-federation-impersonation  (STS and IAM Credentials)
# Unset, or none, means the job's Vertex credentials need neither host. Only the job's env
# is read; a step that sets it fails the check.
VERTEX_AUTH_DECLARATION = "VERTEX_AUTH_EGRESS"
VERTEX_AUTH_HOSTS = {
    "none": set(),
    "aws-federation": {GCP_STS_HOST},
    "aws-federation-impersonation": {GCP_STS_HOST, GCP_IAM_CREDENTIALS_HOST},
}
VARIABLE_RE = re.compile(r"\{\{([^{}]+)\}\}")


def collection_variables(collection):
    """A collection's variables whose value is a string, by key."""
    return {v.get("key"): v["value"] for v in collection.get("variable") or [] if isinstance(v, dict) and isinstance(v.get("value"), str)}


def resolve_variables(text, variables):
    """text with each {{var}} the collection defines replaced by its value, nested ones too."""
    for _ in range(5):
        resolved = VARIABLE_RE.sub(lambda m: variables.get(m.group(1).strip(), m.group(0)), text)
        if resolved == text:
            break
        text = resolved
    return text


def credential_dicts(node):
    """Every object under a parsed JSON value that holds a credential of its own: one with
    an aws_workload_identity or auth_credentials field."""
    found = []
    if isinstance(node, dict):
        if "aws_workload_identity" in node or "auth_credentials" in node:
            found.append(node)
        else:
            for child in node.values():
                found += credential_dicts(child)
    elif isinstance(node, list):
        for child in node:
            found += credential_dicts(child)
    return found


def decoded(node):
    """A parsed JSON value with every string that is itself a JSON object or array replaced
    by what it parses to (auth_credentials holds a credential JSON as a string), so a
    credential reads the same however its text is spaced or escaped."""
    if isinstance(node, dict):
        return {k: decoded(v) for k, v in node.items()}
    if isinstance(node, list):
        return [decoded(v) for v in node]
    if isinstance(node, str) and node.lstrip()[:1] in ("{", "["):
        try:
            return decoded(json.loads(node))
        except ValueError:
            return node
    return node


def model_entry_matches(entry, model):
    """Whether a key's models entry matches a model name, as schemas.MatchEntry does: a
    case-insensitive exact match, or a full case-insensitive match of a "regex:" pattern.
    The gateway matches with RE2, so a pattern Python cannot read the same way counts as a
    match and its key is never dropped: one Python cannot compile, and one with a POSIX
    bracket class ("[:"), which Python compiles to something else."""
    if not isinstance(entry, str) or not entry.startswith("regex:"):
        return str(entry).lower() == model.lower()
    if "[:" in entry:
        return True
    try:
        return re.fullmatch(entry[len("regex:"):], model, re.IGNORECASE) is not None
    except re.error:
        return True


def key_serves(key, models):
    """Whether a seeded key can serve one of the selected models: "*", an entry that matches
    the model (model_entry_matches), or one of its aliases. Every key serves when models is
    empty (no selection)."""
    allowed = key.get("models") or ["*"]
    if not models or "*" in allowed or models & set(key.get("aliases") or {}):
        return True
    return any(model_entry_matches(entry, model) for entry in allowed for model in models)


def credential_units(text, selected_models=None):
    """Splits a harness source into texts that each hold one credential, so fields of
    different keys never combine.

    The seeded provider config gives one text per key (in a scoped job, only the keys that
    serve the selected models, as configured_endpoints picks them). A Postman collection
    gives, with its variables resolved: each credential object of a request body that
    parses as JSON, or the whole request when none is found; each script; and each
    collection variable, which a script may read. Any other text is one unit.
    """
    try:
        doc = json.loads(text)
    except ValueError:
        return [text]
    if isinstance(doc, dict) and isinstance(doc.get("providers"), dict):
        return [
            json.dumps(decoded(key))
            for provider, entry in doc["providers"].items()
            for key in (entry or {}).get("keys") or []
            if selected_models is None or key_serves(key, selected_models.get(provider))
        ]
    if not isinstance(doc, dict) or "item" not in doc:
        return [text]
    variables = collection_variables(doc)
    units = [json.dumps(decoded(resolve_variables(value, variables))) for value in variables.values()]

    def walk(node):
        if isinstance(node, list):
            for child in node:
                walk(child)
        elif isinstance(node, dict):
            request = node.get("request")
            if request is not None:
                body = request.get("body") if isinstance(request, dict) else None
                raw = resolve_variables(body.get("raw") or "", variables) if isinstance(body, dict) and isinstance(body.get("raw"), str) else ""
                try:
                    credentials = credential_dicts(json.loads(raw))
                except ValueError:
                    credentials = []
                units.extend(json.dumps(decoded(c)) for c in credentials)
                if not credentials:
                    units.append(resolve_variables(json.dumps(request), variables))
            for event in node.get("event") or []:
                units.append(resolve_variables(json.dumps(event), variables))
            walk(node.get("item"))

    walk(doc)
    return units


def federation_hosts(texts, declaration, selected_models=None):
    """Returns (hosts, problems): the Google token exchange hosts a job needs for the AWS
    federation its harness sources configure (texts, read one credential at a time) or its
    job env declares (declaration, the VERTEX_AUTH_EGRESS value or None)."""
    hosts, problems = set(), []
    for text in texts:
        for unit in credential_units(text, selected_models):
            if FEDERATION_RE.search(unit):
                hosts.add(GCP_STS_HOST)
                if IMPERSONATION_RE.search(unit):
                    hosts.add(GCP_IAM_CREDENTIALS_HOST)
    if declaration is not None:
        if declaration not in VERTEX_AUTH_HOSTS:
            problems.append(f"a known {VERTEX_AUTH_DECLARATION} value (got {declaration!r}; use one of {', '.join(sorted(VERTEX_AUTH_HOSTS))}, or leave it unset)")
        else:
            hosts |= VERTEX_AUTH_HOSTS[declaration]
    return hosts, problems


# {{var}} placeholders resolve at run time from secrets; the concrete hosts they
# expand to (regional Bedrock/Vertex endpoints) cannot be known statically, so
# they are out of scope here and stay a manual review item.
TEMPLATED = re.compile(r"\{\{")
ENDPOINT_RE = re.compile(r"(https?)://([A-Za-z0-9._-]+\.[A-Za-z]{2,})(?::([0-9]+))?")
DEFAULT_PORTS = {"http": "80", "https": "443"}


# Provider endpoints Bifrost builds in Go rather than reading from config, which
# is why scanning the seeded config alone is not enough: discoveryengine
# (the Vertex reranker backend) is assembled in core/providers/vertex and appears
# in no config file, so it was missing from two workflows' allowlists at once.
# Restricted to the cloud-provider domains whose hostnames are constructed this
# way; anything else in that source tree is a doc link, not a dial.
GO_HOST_SUFFIXES = (".googleapis.com", ".amazonaws.com", ".api.aws")


def hosts_in_go(root):
    """host:port endpoints (the scheme's default port when none is written) of the Go-built
    provider hosts under root/core/providers on the cloud-provider domains, minus the exempt
    names and the token exchange hosts federation_hosts requires from what a job configures."""
    found = set()
    providers_dir = os.path.join(root, "core", "providers")
    for dirpath, _, filenames in os.walk(providers_dir):
        for name in filenames:
            if not name.endswith(".go") or name.endswith("_test.go"):
                continue
            with open(os.path.join(dirpath, name), encoding="utf-8", errors="ignore") as fh:
                text = fh.read()
            for scheme, host, port in ENDPOINT_RE.findall(text):
                if host.endswith(GO_HOST_SUFFIXES) and host not in NOT_DIALLED_HOSTS and host not in (GCP_STS_HOST, GCP_IAM_CREDENTIALS_HOST):
                    found.add(f"{host}:{port or DEFAULT_PORTS[scheme]}")
    return found


def endpoints_in_text(raw):
    """Literal host:port endpoints in raw text (the scheme's default port when none is
    written), minus the exempt and loopback names, skipping URLs whose authority is a
    {{var}} template."""
    found = set()
    for line in raw.splitlines():
        if TEMPLATED.search(line):
            # Strip only URLs whose AUTHORITY is templated. A literal host with a templated
            # PATH still dials a knowable host, so the span before {{ excludes "/".
            line = re.sub(r"https?://[^\s\"'/]*\{\{[^\s\"']*", " ", line)
        for scheme, host, port in ENDPOINT_RE.findall(line):
            if host not in NOT_DIALLED_HOSTS and host != "localhost":
                found.add(f"{host}:{port or DEFAULT_PORTS[scheme]}")
    return found


SCRIPT_COMMENT_LINE = re.compile(r"^\s*(//|/\*|\*)")
ASSERTION_CALL = re.compile(r"\bpm\.(expect|test)\(")
STRING_LITERAL = re.compile(r"""\s*("(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|`(?:[^`\\]|\\.)*`)""")
CHAINED_MEMBER = re.compile(r"\s*\.\s*[A-Za-z_$][\w$]*")
# A request a script sends: pm.sendRequest, the harness wrapper the augmenter rewrites it to,
# and fetch.
FETCH_CALL = re.compile(r"(?:\bpm\.sendRequest|\b__bfSend|\bfetch)\(")


def call_end(text, start):
    """Index just past the parenthesis that closes the one opened at text[start], reading
    over string literals; len(text) when it never closes."""
    depth, i, quote = 0, start, None
    while i < len(text):
        ch = text[i]
        if quote:
            if ch == "\\":
                i += 1
            elif ch == quote:
                quote = None
        elif ch in "\"'`":
            quote = ch
        elif ch == "(":
            depth += 1
        elif ch == ")":
            depth -= 1
            if depth == 0:
                return i + 1
        i += 1
    return len(text)


def string_free(text, strings=True):
    """text with the inside of every string literal and every /* */ and // comment blanked,
    quotes read as call_end reads them, so a search of it finds only what is code. A ${...}
    substitution of a template literal is code and stays, with its own strings blanked; a
    comment marker inside a string is part of the string. Offsets match text. With
    strings=False only the comments are blanked and the string literals stay."""
    out, quote, i = list(text), None, 0
    while i < len(text):
        ch = text[i]
        if quote:
            if ch == quote:
                quote = None
            elif quote == "`" and text.startswith("${", i):
                end = call_end(text.replace("{", "(").replace("}", ")"), i + 1)
                out[i + 2:end - 1] = string_free(text[i + 2:end - 1], strings)
                i = end - 1
            else:
                out[i] = " " if strings else ch
                if ch == "\\" and i + 1 < len(text):
                    i += 1
                    out[i] = " " if strings else text[i]
        elif ch in "\"'`":
            quote = ch
        elif text.startswith(("/*", "//"), i):
            end = text.find("*/", i + 2) + 2 if text[i + 1] == "*" else text.find("\n", i)
            end = len(text) if end < i + 2 else end
            out[i:end] = " " * (end - i)
            i = end - 1
        i += 1
    return "".join(out)


def fetch_calls(text):
    """The request calls inside text (FETCH_CALL), each with its arguments read through
    without_assertions: what an assertion's arguments run before the assertion does. A call
    written inside a string literal is a value, not a call, and a comment inside a call is
    not part of what it sends."""
    code, out, pos = string_free(text), [], 0
    while True:
        m = FETCH_CALL.search(code, pos)
        if m is None:
            return " ".join(out)
        pos = call_end(text, m.end() - 1)
        out.append(without_assertions(string_free(text[m.start():pos], strings=False)))


def executable_script(lines):
    """A script's text without what only names a host: comment lines, each pm.expect(...)
    call with the matcher chain after it, and the name argument of each pm.test(...). The
    rest stays, so a fetch on the line of an assertion, inside a test callback, or evaluated
    in an assertion's arguments counts."""
    return without_assertions("\n".join(line for line in lines if isinstance(line, str) and not SCRIPT_COMMENT_LINE.search(line)))


def without_assertions(text):
    """text with each assertion reduced to the requests its arguments send; see executable_script."""
    out, pos = [], 0
    while True:
        m = ASSERTION_CALL.search(text, pos)
        if m is None:
            return "".join(out) + text[pos:]
        out.append(text[pos:m.end()])
        if m.group(1) == "test":
            name = STRING_LITERAL.match(text, m.end())
            pos = name.end() if name else m.end()
            continue
        pos = call_end(text, m.end() - 1)
        out.append(fetch_calls(text[m.end():pos]))
        while True:
            member = CHAINED_MEMBER.match(text, pos)
            if member is None:
                break
            pos = member.end()
            if text[pos:pos + 1] == "(":
                pos = call_end(text, pos)


def request_url(request, variables):
    """A Postman request's URL as one string with the collection variables resolved: its
    raw form when it has one, else built from the url object's protocol, host, port and
    path. None when the request has no URL."""
    url = request.get("url") if isinstance(request, dict) else None
    if isinstance(url, dict):
        if isinstance(url.get("raw"), str) and url["raw"]:
            url = url["raw"]
        else:
            host = url.get("host") or ""
            host = ".".join(str(h) for h in host) if isinstance(host, list) else str(host)
            path = url.get("path") or ""
            path = "/".join(str(p) for p in path) if isinstance(path, list) else str(path)
            port = f":{url['port']}" if url.get("port") else ""
            url = f"{url.get('protocol') or 'http'}://{host}{port}/{path.lstrip('/')}" if host else None
    return resolve_variables(url, variables) if isinstance(url, str) else None


def always_dialled(raw):
    """host:port endpoints a collection's runner dials whatever NOT_DIALLED_HOSTS says: the
    authority of every request URL (request_url; a URL without a scheme is http, as Postman
    sends it) and every literal URL in the executable text of a script (executable_script).
    Loopback names are dropped; an authority still templated after the collection variables
    resolve stays unknown, as does anything in a URL's path or query."""
    collection = json.loads(raw)
    variables = collection_variables(collection)
    found = set()

    def add(text, authority_only=False):
        matches = [ENDPOINT_RE.match(text)] if authority_only else ENDPOINT_RE.finditer(text)
        for m in matches:
            if m and m.group(2) != "localhost":
                found.add(f"{m.group(2)}:{m.group(3) or DEFAULT_PORTS[m.group(1)]}")

    def walk(node):
        if isinstance(node, list):
            for child in node:
                walk(child)
            return
        if not isinstance(node, dict):
            return
        url = request_url(node.get("request"), variables)
        if url:
            url = url.strip()
            url = url if re.match(r"https?://", url) else "http://" + url
            # An authority still templated anywhere (its port included) is unknown.
            if "{{" not in re.match(r"https?://([^/?#]*)", url).group(1):
                add(url, authority_only=True)
        for event in node.get("event") or []:
            script = (event or {}).get("script") or {}
            lines = script.get("exec") or []
            text = executable_script(lines.split("\n") if isinstance(lines, str) else lines)
            add(re.sub(r"https?://[^\s\"'/]*\{\{[^\s\"']*", " ", text))
        for key, child in node.items():
            if key not in ("request", "event"):
                walk(child)

    walk(collection)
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
        if not key_serves(key, models):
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
    selected_texts = []
    with tempfile.TemporaryDirectory(prefix="egress-scope-") as workdir:
        for path in runner_selection(manifest_rel, workdir):
            with open(path, encoding="utf-8") as fh:
                raw = fh.read()
            endpoints |= endpoints_in_text(raw) | always_dialled(raw)
            selected_texts.append(raw)
            for provider, model in MODEL_FIELD_RE.findall(raw):
                selected_models.setdefault(provider, set()).add(model)
    with open(PROVIDER_CONFIG, encoding="utf-8") as fh:
        config_text = fh.read()
    config = json.loads(config_text)
    selected_texts.append(config_text)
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
    return endpoints, problems, selected_texts, selected_models


with open(COLLECTION, encoding="utf-8") as fh:
    COLLECTION_TEXT = fh.read()
with open(PROVIDER_CONFIG, encoding="utf-8") as fh:
    PROVIDER_CONFIG_TEXT = fh.read()
# Every source names the scheme of its URL (a request, a script fetch, a URL the gateway
# downloads from a body, a config value, a Go-built endpoint), so the full census holds each
# to its exact host:port entry, as the scoped one does: another port of the host is no entry.
required_endpoints = endpoints_in_text(COLLECTION_TEXT) | endpoints_in_text(PROVIDER_CONFIG_TEXT) | hosts_in_go(REPO_ROOT) | always_dialled(COLLECTION_TEXT)
required = {e.rsplit(":", 1)[0] for e in required_endpoints}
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
        declaration = (job.get("env") or {}).get(VERTEX_AUTH_DECLARATION)
        declaration = None if declaration is None else str(declaration).strip()
        misplaced = [
            f"a job-level {VERTEX_AUTH_DECLARATION} (step {step.get('name') or step.get('id') or index + 1!r} sets it; only the job's env is read)"
            for index, step in enumerate(steps)
            if isinstance(step, dict) and VERTEX_AUTH_DECLARATION in (step.get("env") or {})
        ]
        entries = set((with_block.get("allowed-endpoints") or "").split())
        if markers <= set(SCOPED_HARNESS):
            missing, texts, models = [], [], {}
            for manifest_rel in sorted({SCOPED_HARNESS[m] for m in markers}):
                if manifest_rel not in scoped:
                    scoped[manifest_rel] = scoped_census(manifest_rel)
                job_endpoints, problems, selected_texts, selected_models = scoped[manifest_rel]
                texts += selected_texts
                for provider, names in selected_models.items():
                    models.setdefault(provider, set()).update(names)
                missing += sorted(e for e in job_endpoints if e not in entries) + problems
            exchange, problems = federation_hosts(texts, declaration, models)
            missing += sorted(e for e in (f"{h}:443" for h in exchange) if e not in entries and e not in missing) + problems
        else:
            exchange, problems = federation_hosts((COLLECTION_TEXT, PROVIDER_CONFIG_TEXT), declaration)
            exact = required_endpoints | {f"{h}:443" for h in exchange}
            missing = sorted(e for e in exact if e not in entries) + problems
        missing += misplaced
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

python3 - "${FILES[@]}" <<'PY' || STATUS=1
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

# ---------------------------------------------------------------------------
# 3. Sigstore hosts
# ---------------------------------------------------------------------------
# Keyless cosign signing asks Fulcio for a certificate, records the signature
# in Rekor and reads the trust root from the TUF CDN. Under egress-policy: block
# a job missing any of them fails at signing time, which only a release shows.
python3 - "${FILES[@]}" <<'PY' || STATUS=1
import re, sys
import yaml

SIGSTORE_HOSTS = ("fulcio.sigstore.dev:443", "rekor.sigstore.dev:443", "tuf-repo-cdn.sigstore.dev:443")
COSIGN_RUN = re.compile(r"(^|[\s/;&|(])cosign\s+(sign|verify|attest)")
SIGNING_SCRIPTS = ("sign-helm-chart.sh", "sign-docker-image.sh", "release-manifest.sh sign")

failures, checked = [], 0
for path in sys.argv[1:]:
    with open(path) as fh:
        doc = yaml.safe_load(fh) or {}
    for job_name, job in (doc.get("jobs") or {}).items():
        steps = [s for s in (job or {}).get("steps") or [] if isinstance(s, dict)]
        runs = [s.get("run") or "" for s in steps]
        signs = (any("sigstore/cosign-installer" in (s.get("uses") or "") for s in steps)
                 or any(COSIGN_RUN.search(r) or any(x in r for x in SIGNING_SCRIPTS) for r in runs))
        harden = next((s for s in steps if "step-security/harden-runner" in (s.get("uses") or "")), None)
        if not signs or harden is None:
            continue
        with_block = harden.get("with") or {}
        if str(with_block.get("egress-policy", "")).strip() != "block":
            continue
        checked += 1
        allowed = set((with_block.get("allowed-endpoints") or "").split())
        missing = [h for h in SIGSTORE_HOSTS if h not in allowed]
        if missing:
            failures.append((path, job_name, missing))

for path, job_name, missing in failures:
    print(f"FAIL {path} :: job '{job_name}' signs with cosign under egress-policy: block "
          f"but omits {', '.join(missing)}", file=sys.stderr)
if failures:
    sys.exit(1)
print(f"OK: all {checked} signing blocked-egress job(s) allowlist the Sigstore hosts.")
PY

# ---------------------------------------------------------------------------
# 4. Vulnerability gate hosts
# ---------------------------------------------------------------------------
# Each leg of the gate runs on the runner of a build job and repeats that
# build's checkout, compiler installers and Go setup, then installs the pinned
# govulncheck and reads the vulnerability database. So a leg needs the hosts
# of its build's allowlist that serve those steps (apt and its SRV probes,
# GitHub downloads, the Go proxy and toolchain store), the checksum database
# and the vulnerability database. The build's upload, Node and Python hosts
# are not the gate's. Under egress-policy: block a host missing here fails the
# gate, which only a release shows. A job that only runs the gate tool's unit
# tests is not held to them.
python3 - "${FILES[@]}" <<'PY' || STATUS=1
import re
import sys
import yaml

GATE_HOSTS = {"vuln.go.dev:443", "proxy.golang.org:443", "sum.golang.org:443"}
GATE_STEP_HOSTS = re.compile(r"(^|\.)(ubuntu\.com|packages\.microsoft\.com|github\.com|githubusercontent\.com"
                             r"|golang\.org|storage\.googleapis\.com):443$")


def steps_of(job):
    return [s for s in (job or {}).get("steps") or [] if isinstance(s, dict)]


def harden_of(job):
    harden = next((s for s in steps_of(job) if "step-security/harden-runner" in (s.get("uses") or "")), None)
    return (harden or {}).get("with") or {}


def allowlist(job):
    return set((harden_of(job).get("allowed-endpoints") or "").split())


failures, checked = [], 0
for path in sys.argv[1:]:
    with open(path) as fh:
        doc = yaml.safe_load(fh) or {}
    jobs = doc.get("jobs") or {}
    builds = {name: job for name, job in jobs.items()
              if any("build-executables.sh" in (s.get("run") or "") for s in steps_of(job))}
    for job_name, job in jobs.items():
        if not any("run-vuln-gate.sh" in (s.get("run") or "") for s in steps_of(job)):
            continue
        if str(harden_of(job).get("egress-policy", "")).strip() != "block":
            continue
        checked += 1
        runs_on = str(job.get("runs-on") or "").strip()
        match = re.fullmatch(r"\$\{\{\s*matrix\.([\w-]+)\s*\}\}", runs_on)
        include = ((job.get("strategy") or {}).get("matrix") or {}).get("include") or []
        runners = [str(e.get(match.group(1))) for e in include] if match else [runs_on]
        required = set(GATE_HOSTS)
        for runner in runners:
            mirrored = [b for b in builds.values() if str(b.get("runs-on")) == runner]
            if not mirrored:
                failures.append((path, job_name, f"runs a gate leg on {runner}, where no build job runs to take its hosts from"))
            for build in mirrored:
                required |= {h for h in allowlist(build) if GATE_STEP_HOSTS.search(h)}
        missing = sorted(required - allowlist(job))
        if missing:
            failures.append((path, job_name, f"runs the vulnerability gate under egress-policy: block but omits {', '.join(missing)}"))

for path, job_name, message in failures:
    print(f"FAIL {path} :: job '{job_name}' {message}", file=sys.stderr)
if failures:
    sys.exit(1)
print(f"OK: all {checked} vulnerability gate blocked-egress job(s) allowlist the hosts their legs reach.")
PY
exit "$STATUS"
