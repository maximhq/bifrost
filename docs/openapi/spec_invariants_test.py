#!/usr/bin/env python3
"""Structural invariants for the split OpenAPI sources. Run directly: `python3 spec_invariants_test.py`.
Needs PyYAML and jsonschema: `pip install pyyaml jsonschema`.

No test framework needed (docs/openapi has no test runner configured). These guard the
kinds of drift that survive a successful bundle: the bundler resolves whatever `$ref`s it
is handed and never checks that the path catalogue is coherent, so a duplicate template, a
null Path Item, an orphaned fragment, or a legacy URL mounted on the current spec all
produce a clean `openapi.json` that documents the wrong surface.
"""

from __future__ import annotations

import json
import re
import sys
from pathlib import Path

import yaml


HERE = Path(__file__).resolve().parent
REPO_ROOT = HERE.parent.parent
ENTRY = HERE / "openapi.yaml"
PATHS_DIR = HERE / "paths" / "management"

# Fragment files whose definitions are mounted by openapi.yaml. Anything defined in one of
# these and never referenced is dead weight that silently drifts out of sync with the code.
FRAGMENT_FILES = sorted(PATHS_DIR.glob("*.yaml"))

REF_RE = re.compile(r"\./paths/management/([\w.-]+)\.yaml#/([\w~/{}.-]+)")

# Fragments that are genuinely unmounted and predate this work. Listed rather than skipped
# so they stay visible; removing one is a separate change from keeping the catalogue honest.
KNOWN_ORPHANS: dict = {}

passed = 0
failed = 0


def check(name, fn):
    global passed, failed
    try:
        fn()
        passed += 1
        print(f"  ok - {name}")
    except AssertionError as exc:
        failed += 1
        print(f"  FAIL - {name}\n    {exc}")


def load(path: Path):
    return yaml.safe_load(path.read_text(encoding="utf-8"))


spec = load(ENTRY)
paths = spec.get("paths") or {}
entry_text = ENTRY.read_text(encoding="utf-8")


def pointer_tokens(pointer: str) -> tuple[str, ...]:
    """Split on `/` first, then unescape - `~1` is a literal `/` inside one token, so
    `~1plugins~1{name}` is the single key `/plugins/{name}`, not three steps."""
    return tuple(
        token.replace("~1", "/").replace("~0", "~") for token in pointer.split("/")
    )


mounted_refs = {
    (filename, pointer_tokens(pointer))
    for filename, pointer in REF_RE.findall(entry_text)
}


def normalize(template: str) -> str:
    """Collapse `{anything}` so two paths differing only in parameter name collide."""
    return re.sub(r"\{[^}]+\}", "{}", template)


def test_no_null_path_items():
    empty = sorted(key for key, value in paths.items() if value is None)
    assert not empty, f"path keys with no Path Item: {empty}"


def test_no_duplicate_path_templates():
    seen: dict[str, list[str]] = {}
    for key in paths:
        seen.setdefault(normalize(key), []).append(key)
    dupes = {norm: keys for norm, keys in seen.items() if len(keys) > 1}
    assert not dupes, f"paths that collide after parameter normalization: {dupes}"


def resolve_pointer(document, tokens):
    """Walk already-unescaped pointer tokens, returning None when any step is absent."""
    node = document
    for token in tokens:
        if not isinstance(node, dict) or token not in node:
            return None
        node = node[token]
    return node


def test_every_mounted_fragment_exists():
    missing = []
    for filename, tokens in sorted(mounted_refs):
        source = PATHS_DIR / f"{filename}.yaml"
        if not source.exists():
            missing.append(f"{filename}.yaml (file)")
            continue
        if resolve_pointer(load(source) or {}, tokens) is None:
            missing.append(f"{filename}.yaml#/{'/'.join(tokens)}")
    assert not missing, f"openapi.yaml references fragments that do not exist: {missing}"


def test_no_orphaned_fragments():
    orphans = []
    for source in FRAGMENT_FILES:
        stem = source.stem
        defined = set(load(source) or {})
        referenced = {tokens[0] for name, tokens in mounted_refs if name == stem}
        # A fragment also counts as used when another fragment composes it by $ref -
        # cross-file (the legacy aliases pull in `./governanceextensions.yaml#/x/put`)
        # or same-file (logging.yaml's shared `_*-parameters` blocks).
        composed = set()
        for other in FRAGMENT_FILES:
            text = other.read_text(encoding="utf-8")
            for frag in defined:
                cross_file = f"{stem}.yaml#/{frag}/" in text
                same_file = other == source and any(f"{q}#/{frag}/" in text for q in "'\"")
                if cross_file or same_file:
                    composed.add(frag)
        unused = sorted(defined - referenced - composed - KNOWN_ORPHANS.get(source.name, set()))
        if unused:
            orphans.append(f"{source.name}: {unused}")
    assert not orphans, "fragments defined but never mounted or composed:\n    " + "\n    ".join(orphans)


def test_duplicate_operation_ids():
    """Two mounted operations must never share an operationId."""
    seen: dict[str, list[str]] = {}
    for filename, tokens in sorted(mounted_refs):
        source = PATHS_DIR / f"{filename}.yaml"
        if not source.exists():
            continue
        item = resolve_pointer(load(source) or {}, tokens) or {}
        for method, operation in item.items():
            if not isinstance(operation, dict):
                continue
            op_id = operation.get("operationId")
            if op_id:
                seen.setdefault(op_id, []).append(f"{filename}.yaml#/{'/'.join(tokens)}.{method}")
    dupes = {op: where for op, where in seen.items() if len(where) > 1}
    assert not dupes, f"operationId declared by more than one mounted operation: {dupes}"


def test_legacy_aliases_mount_legacy_fragments():
    """Every legacy alias defined in governancelegacy.yaml must be mounted, and each of its
    declared successors must itself be a documented path."""
    legacy_file = PATHS_DIR / "governancelegacy.yaml"
    legacy = load(legacy_file) or {}
    referenced = {tokens[0] for name, tokens in mounted_refs if name == "governancelegacy"}
    unmounted = sorted(set(legacy) - referenced)
    assert not unmounted, f"legacy aliases defined but never mounted: {unmounted}"

    missing_successors = set()
    for fragment, item in legacy.items():
        for operation in (item or {}).values():
            if not isinstance(operation, dict):
                continue
            successor = operation.get("x-bifrost-successor")
            if successor and successor not in paths:
                missing_successors.add(f"{fragment} -> {successor}")
    assert not missing_successors, (
        "legacy aliases point at successor paths that are not documented: "
        f"{sorted(missing_successors)}"
    )


def test_vk_rotation_cooldown_bounds_match_config_schema():
    """The client-config contract lives in transports/config.schema.json; every copy of
    the vk_rotation_cooldown property in the OpenAPI sources and bundle must carry the
    same minimum/maximum, or generated clients silently drop the 30-day bound."""
    import json

    contract = json.loads(
        (HERE.parent.parent / "transports" / "config.schema.json").read_text(encoding="utf-8")
    )
    client_config = contract["properties"]["client"]["properties"]["vk_rotation_cooldown"]
    want = {"minimum": client_config["minimum"], "maximum": client_config["maximum"]}

    def collect(node, where, out):
        if isinstance(node, dict):
            prop = node.get("vk_rotation_cooldown")
            if isinstance(prop, dict) and "type" in prop:
                out.append((where, prop))
            for value in node.values():
                collect(value, where, out)
        elif isinstance(node, list):
            for value in node:
                collect(value, where, out)

    copies = []
    collect(load(HERE / "schemas" / "management" / "config.yaml"), "schemas/management/config.yaml", copies)
    collect(json.loads((HERE / "openapi.json").read_text(encoding="utf-8")), "openapi.json", copies)
    assert copies, "no vk_rotation_cooldown property found in the OpenAPI sources"
    drifted = [
        f"{where}: has minimum={prop.get('minimum')} maximum={prop.get('maximum')}, want {want}"
        for where, prop in copies
        if {"minimum": prop.get("minimum"), "maximum": prop.get("maximum")} != want
    ]
    assert not drifted, "vk_rotation_cooldown bounds drift from config.schema.json:\n    " + "\n    ".join(drifted)


def test_bulk_rotate_ids_requires_min_items():
    """The bulk rotate handler 400s on an empty ids array; the schema must say so via
    minItems in both the YAML source and the bundle, or generated clients allow []."""
    import json

    source = load(PATHS_DIR / "governance.yaml")
    source_ids = source["virtual-keys-rotate"]["post"]["requestBody"]["content"][
        "application/json"
    ]["schema"]["properties"]["ids"]
    bundle = json.loads((HERE / "openapi.json").read_text(encoding="utf-8"))
    bundle_ids = bundle["paths"]["/api/governance/virtual-keys/rotate"]["post"]["requestBody"][
        "content"
    ]["application/json"]["schema"]["properties"]["ids"]
    drifted = [
        f"{where}: ids minItems={ids.get('minItems')}, want 1"
        for where, ids in (("paths/management/governance.yaml", source_ids), ("openapi.json", bundle_ids))
        if ids.get("minItems") != 1
    ]
    assert not drifted, "bulk rotate ids schema permits []:\n    " + "\n    ".join(drifted)


def test_dataset_curation_ids_carry_the_request_bounds():
    """AddFromLogs refuses an empty log_ids list and more than MaxLogsPerRequest (500), and
    AddFromSessions refuses an empty session_ids list and more than MaxSessionsPerRequest (100).
    Both arrays carry those bounds in the source and in both bundles."""
    cases = (
        ("DatasetFromLogsRequest", "/api/evals/datasets/{id}/rows/from-logs", "log_ids", 500),
        ("DatasetFromSessionsRequest", "/api/evals/datasets/{id}/rows/from-sessions", "session_ids", 100),
    )
    problems = []
    for source_name, path, field, most in cases:
        for where, schema in _request_schemas("evalsdatasets.yaml", source_name, path, "post").items():
            ids = (schema.get("properties") or {}).get(field) or {}
            if ids.get("minItems") != 1 or ids.get("maxItems") != most:
                problems.append(f"{where}: {field} bounds are {ids.get('minItems')!r}..{ids.get('maxItems')!r}, want 1..{most}")
    assert not problems, "dataset curation id bounds drift:\n    " + "\n    ".join(problems)

def test_every_operation_declares_security():
    """Every mounted operation must declare its own `security`.

    The root `security` block is a fail-closed fallback, not a default to lean on: an
    operation that omits `security` silently advertises the root's inference-shaped
    credentials, which is how `/health`, `/metrics` and `/ws` drifted. `security: []`
    is a valid, meaningful declaration (genuinely public endpoints); absence is not.
    """
    methods = {"get", "post", "put", "delete", "patch", "head", "options", "trace"}
    missing: list[str] = []
    for template, item in sorted(paths.items()):
        if not isinstance(item, dict):
            continue
        ref = item.get("$ref")
        if not ref:
            continue
        file_part, _, pointer = ref.partition("#/")
        source = (HERE / file_part.lstrip("./")).resolve()
        if not source.exists():
            continue  # test_every_mounted_fragment_exists owns this failure
        resolved = resolve_pointer(load(source) or {}, pointer_tokens(pointer)) or {}
        for method, operation in resolved.items():
            if method not in methods or not isinstance(operation, dict):
                continue
            # A legacy alias is a $ref to a real operation and inherits its security.
            if "$ref" in operation:
                continue
            if "security" not in operation:
                missing.append(f"{method.upper()} {template} ({file_part}#/{pointer})")
    assert not missing, (
        "operation does not declare `security` and falls through to the root default:\n    "
        + "\n    ".join(missing)
    )


def test_virtual_key_request_contract_is_current():
    """Virtual Key writes use multi-budget arrays and provider-scoped key IDs.
    Guard both the modular source and published bundle against pre-v1.5 request fields."""
    import json

    source = load(HERE / "schemas" / "management" / "governance.yaml")
    bundle = json.loads((HERE / "openapi.json").read_text(encoding="utf-8"))[
        "components"
    ]["schemas"]
    problems = []

    for schema_name in ("CreateVirtualKeyRequest", "UpdateVirtualKeyRequest"):
        for where, schema in (
            ("schemas/management/governance.yaml", source[schema_name]),
            ("openapi.json", bundle[schema_name]),
        ):
            properties = schema["properties"]
            provider_properties = properties["provider_configs"]["items"]["properties"]

            for legacy in ("budget", "budget_id", "allowed_keys", "key_ids"):
                if legacy in properties:
                    problems.append(f"{where} {schema_name}: unexpected top-level {legacy}")
            if "budgets" not in properties:
                problems.append(f"{where} {schema_name}: missing top-level budgets array")

            for legacy in ("budget", "budget_id", "allowed_keys"):
                if legacy in provider_properties:
                    problems.append(
                        f"{where} {schema_name}.provider_configs: unexpected {legacy}"
                    )
            for current in ("budgets", "key_ids"):
                if current not in provider_properties:
                    problems.append(
                        f"{where} {schema_name}.provider_configs: missing {current}"
                    )

            example = schema.get("example") or {}
            example_provider = (example.get("provider_configs") or [{}])[0]
            if not isinstance(example.get("budgets"), list):
                problems.append(f"{where} {schema_name} example: budgets is not an array")
            if example_provider.get("key_ids") != ["*"]:
                problems.append(
                    f'{where} {schema_name} example: key_ids must explicitly use ["*"]'
                )
            if not isinstance(example_provider.get("budgets"), list):
                problems.append(
                    f"{where} {schema_name} example: provider budgets is not an array"
                )

    assert not problems, "Virtual Key request contract drift:\n    " + "\n    ".join(problems)


def test_project_content_logging_descriptions_state_the_contract():
    """Every project disable_content_logging description, in the modular source and in each copy
    the bundle inlines, states the three rules a request body alone does not decide: the
    per-request header still wins for the log store, a project never loosens a connector's own
    flag, and object-storage retention keeps a content-disabled payload as hidden content."""
    import json

    required = {
        "x-bf-disable-content-logging": "the per-request header rule",
        "own disable_content_logging": "the connector's own flag",
        "retain_content_in_object_storage": "the object-storage retention exception",
    }
    source = load(HERE / "schemas" / "management" / "projects.yaml")
    described = [
        (f"schemas/management/projects.yaml {name}", source[name]["properties"]["disable_content_logging"])
        for name in ("Project", "CreateProjectRequest", "UpdateProjectRequest")
    ]

    def walk(node, where):
        if isinstance(node, dict):
            properties = node.get("properties")
            if isinstance(properties, dict) and "disable_content_logging" in properties and "access_rule" in properties:
                described.append((f"openapi.json {where}", properties["disable_content_logging"]))
            for key, value in node.items():
                walk(value, f"{where}/{key}")
        elif isinstance(node, list):
            for index, value in enumerate(node):
                walk(value, f"{where}/{index}")

    walk(json.loads((HERE / "openapi.json").read_text(encoding="utf-8")), "")
    assert len(described) > 3, "the bundle carries no project schema with disable_content_logging"

    problems = []
    for where, schema in described:
        description = " ".join(str(schema.get("description", "")).split())
        for phrase, rule in required.items():
            if phrase not in description:
                problems.append(f"{where}: does not state {rule} ({phrase!r})")
    assert not problems, "Project content-logging description drift:\n    " + "\n    ".join(problems)


def test_virtual_key_metadata_contract():
    """Virtual key metadata: update accepts null (leave unchanged), create and update exclude
    the reserved keys (isAsyncRequest, bifrost_alb_*) the same way config.schema.json does,
    and the list endpoint does not declare a literal `metadata_<key>` query parameter."""
    import json

    source = load(HERE / "schemas" / "management" / "governance.yaml")
    bundle_doc = json.loads((HERE / "openapi.json").read_text(encoding="utf-8"))
    bundle = bundle_doc["components"]["schemas"]
    config_schema = json.loads((REPO_ROOT / "transports" / "config.schema.json").read_text(encoding="utf-8"))
    config_metadata = config_schema["properties"]["governance"]["properties"]["virtual_keys"]["items"][
        "properties"
    ]["metadata"]
    problems = []

    for schema_name in ("CreateVirtualKeyRequest", "UpdateVirtualKeyRequest"):
        for where, schema in (
            ("schemas/management/governance.yaml", source[schema_name]),
            ("openapi.json", bundle[schema_name]),
        ):
            metadata = schema["properties"]["metadata"]
            if metadata.get("propertyNames") != config_metadata["propertyNames"]:
                problems.append(f"{where} {schema_name}.metadata: propertyNames differ from config.schema.json")
            types = metadata.get("type")
            types = types if isinstance(types, list) else [types]
            want_null = schema_name == "UpdateVirtualKeyRequest"
            if ("null" in types) != want_null:
                problems.append(f"{where} {schema_name}.metadata: null allowed={'null' in types}, want {want_null}")

    source_list = load(PATHS_DIR / "governance.yaml")["virtual-keys"]["get"]
    bundle_list = bundle_doc["paths"]["/api/governance/virtual-keys"]["get"]
    for where, operation in (("paths/management/governance.yaml", source_list), ("openapi.json", bundle_list)):
        names = [p.get("name", "") for p in operation.get("parameters", [])]
        if any("<" in name for name in names):
            problems.append(f"{where} listVirtualKeys: templated query parameter name in {names}")
        if "metadata_<key>" not in operation.get("description", ""):
            problems.append(f"{where} listVirtualKeys: description does not document metadata_<key> filters")

    assert not problems, "Virtual Key metadata contract drift:\n    " + "\n    ".join(problems)



def test_warp_credential_contract_is_current():
    """Warp's settings API carries `api_key_id`, a reference to a configured provider key.
    There is no write-only `api_key` and no `api_key_set` presence flag, so no redaction
    step and no omitted-versus-empty rule. `base_url` is retired with them: Warp calls the
    gateway in-process, so nothing may describe an endpoint it defaults to. Guard the
    modular source and the published bundle against prose that still describes the
    abandoned design."""
    import json

    schema_source = load(HERE / "schemas" / "management" / "warp.yaml")
    schema_text = (HERE / "schemas" / "management" / "warp.yaml").read_text(encoding="utf-8")
    path_text = (HERE / "paths" / "management" / "warp.yaml").read_text(encoding="utf-8")
    bundle = json.loads((HERE / "openapi.json").read_text(encoding="utf-8"))
    bundle_schemas = bundle["components"]["schemas"]
    problems = []

    # The retired design: a write-only secret, its presence flag, and the
    # redaction and omitted-versus-empty rules that only a secret field needs.
    retired = ("api_key_set", "credential redacted", "the credential redacted")

    # One checker, used for the source fragments and for the bundle. The bundler
    # only resolves refs - it validates no wording - so a bundled description can
    # drift from the fragment it came from, and two separate checkers let the
    # source side pass text the bundle side rejected.
    def check_bundled(where, description):
        if not description:
            return
        for phrase in retired:
            if phrase in description:
                problems.append(f"{where}: mentions retired `{phrase}`")
        if re.search(r"`api_key`", description):
            problems.append(f"{where}: documents a write-only `api_key` field")
        if "Defaults to this Bifrost's own origin" in description:
            problems.append(f"{where}: base_url claims it defaults to this Bifrost's origin")
        # A redaction *claim*, not any mention of the word: the corrected text
        # says "not a redacted credential", and flagging that would fail the
        # contract for stating it correctly. Whitespace is collapsed first
        # because YAML block folding puts newlines inside the phrase.
        flat = " ".join(description.split())
        if re.search(r"(?<!not a )redacted credential|credentials? (is|are) redacted|with the credential redacted", flat):
            problems.append(f"{where}: claims redaction")

    # One checker for the source text and the bundle, so the two cannot drift.
    # The source loop used to reject only the three exact `retired` phrases, so
    # wording like "credentials are redacted" passed here while check_bundled
    # rejected it - and a source fragment that had not been rebundled yet was
    # exactly the case this invariant exists to catch.
    for where, blob in (
        ("schemas/management/warp.yaml", schema_text),
        ("paths/management/warp.yaml", path_text),
    ):
        check_bundled(where, blob)

    for schema_name in ("WarpConfig", "WarpConfigInput"):
        for where, schema in (
            ("schemas/management/warp.yaml", schema_source[schema_name]),
            ("openapi.json", bundle_schemas[schema_name]),
        ):
            properties = schema["properties"]
            for legacy in ("api_key", "api_key_set"):
                if legacy in properties:
                    problems.append(f"{where} {schema_name}: unexpected {legacy} property")
            if "api_key_id" not in properties:
                problems.append(f"{where} {schema_name}: missing api_key_id")

            descriptions = [schema.get("description") or ""]
            descriptions += [
                (prop.get("description") or "") for prop in properties.values()
            ]
            for description in descriptions:
                for phrase in retired:
                    if phrase in description:
                        problems.append(
                            f"{where} {schema_name}: description still mentions `{phrase}`"
                        )
                if "Defaults to this Bifrost's own origin" in description:
                    problems.append(
                        f"{where} {schema_name}: base_url description claims the wrong default"
                    )

    operations = bundle["paths"]["/api/warp/config"]
    for method, operation in operations.items():
        if not isinstance(operation, dict):
            continue
        check_bundled(f"openapi.json {method.upper()} /api/warp/config", operation.get("description"))
        for status, response in (operation.get("responses") or {}).items():
            if isinstance(response, dict):
                check_bundled(
                    f"openapi.json {method.upper()} /api/warp/config {status}", response.get("description")
                )

    # Schema descriptions land in the bundle too, and checking only the
    # operation and response descriptions let a stale `components.schemas` entry
    # keep the retired wording while this invariant passed. The property
    # descriptions are where the credential model is actually spelled out.
    for name, schema in (bundle.get("components", {}).get("schemas") or {}).items():
        if not isinstance(schema, dict) or not name.startswith("Warp"):
            continue
        check_bundled(f"openapi.json components.schemas.{name}", schema.get("description"))
        for prop, definition in (schema.get("properties") or {}).items():
            if isinstance(definition, dict):
                check_bundled(f"openapi.json components.schemas.{name}.{prop}", definition.get("description"))

    assert not problems, "Warp credential contract drift:\n    " + "\n    ".join(problems)


def test_warp_chat_response_contract_is_current():
    """WarpSessionResponse mirrors warp.ChatResponse: usage is BifrostLLMUsage, not a bare
    object, and error.code is the closed set the agent actually emits. The chat route is
    always registered and reports its unavailability as a 503 carrying a machine-readable
    reason, so that and the 413 for oversized conversations are the part of the contract a
    generated client has to handle - and a 404 must not reappear."""
    import json

    schema_source = load(HERE / "schemas" / "management" / "warp.yaml")
    path_source = load(HERE / "paths" / "management" / "warp.yaml")
    bundle = json.loads((HERE / "openapi.json").read_text(encoding="utf-8"))
    problems = []

    # The codes the agent emits, read from the Go source rather than restated here:
    # a constant that stops being emitted must not linger in the published enum.
    agent = (REPO_ROOT / "framework" / "warp" / "agent.go").read_text(encoding="utf-8")
    constants = dict(re.findall(r'(Err[A-Za-z]+)\s+=\s+"([a-z_]+)"', agent))
    names = set(re.findall(r"Code:\s+(Err[A-Za-z]+)", agent))
    # Governance refusals are emitted as Code: code, the value governanceRefusal returns,
    # so the constants it returns or assigns are emitted too.
    refusal = re.search(r"func governanceRefusal\(.*?\n}\n", agent, re.S)
    if refusal:
        names |= set(re.findall(r"(?:return|code =)\s+(Err[A-Za-z]+)", refusal.group(0)))
    else:
        problems.append("could not find governanceRefusal in framework/warp/agent.go")
    emitted = sorted({constants[name] for name in names if name in constants})
    if not emitted:
        problems.append("could not read any emitted error codes from framework/warp/agent.go")

    response = schema_source["WarpSessionResponse"]["properties"]
    usage = response["usage"]
    # Either a direct $ref, or allOf[$ref] - the latter is how OpenAPI 3.0 keeps a
    # description alongside a referenced schema.
    refs = [usage["$ref"]] if "$ref" in usage else [
        entry["$ref"] for entry in (usage.get("allOf") or []) if "$ref" in entry
    ]
    if not refs:
        problems.append(
            "schemas/management/warp.yaml WarpSessionResponse.usage is a bare object; "
            "reference BifrostLLMUsage so clients get typed token fields"
        )
    elif not any("usage.yaml#/BifrostLLMUsage" in ref for ref in refs):
        problems.append(f"WarpSessionResponse.usage references {refs}, not BifrostLLMUsage")

    error = response["error"]
    declared = sorted(((error.get("properties") or {}).get("code") or {}).get("enum") or [])
    if declared != emitted:
        problems.append(
            f"WarpSessionResponse.error.code enum is {declared}, but the agent emits {emitted}"
        )
    if sorted(error.get("required") or []) != ["code", "message"]:
        problems.append("WarpSessionResponse.error must require both code and message")

    # The bundle has to carry the resolved usage properties, not an empty object.
    # Looked up defensively: `check` only catches AssertionError, so a KeyError
    # here would abort the whole invariant script instead of reporting the very
    # drift this test exists to report.
    bundled = (bundle.get("components") or {}).get("schemas") or {}
    if "WarpSessionResponse" not in bundled:
        problems.append("openapi.json does not define WarpSessionResponse")
    else:
        bundled_usage = (bundled["WarpSessionResponse"].get("properties") or {}).get("usage")
        if bundled_usage is None:
            problems.append("openapi.json WarpSessionResponse has no usage property")
        elif not (bundled_usage.get("properties") or bundled_usage.get("allOf") or bundled_usage.get("$ref")):
            problems.append("openapi.json WarpSessionResponse.usage resolved to an untyped object")

    chat_responses = (((path_source.get("warp-session") or {}).get("post") or {}).get("responses") or {})
    if not chat_responses:
        problems.append("paths/management/warp.yaml declares no warp-session responses")
    for status in ("503", "413"):
        if status not in chat_responses:
            problems.append(f"paths/management/warp.yaml warp-session does not declare {status}")
    # The route is registered unconditionally, so a deployment that cannot answer
    # says so in a 503 body the dashboard branches on. A documented 404 would
    # send a generated client looking for a route that always exists.
    if "404" in chat_responses:
        problems.append(
            "warp-session documents a 404, but the route is always registered; "
            "an unusable deployment answers 503 with a WarpUnavailable reason"
        )
    unavailable = chat_responses.get("503") or {}
    if "WarpUnavailable" not in json.dumps(unavailable.get("content") or {}):
        problems.append("warp-session 503 must return WarpUnavailable so the reason is machine-readable")
    if "413" in chat_responses and "content" not in chat_responses["413"]:
        problems.append("warp-session 413 returns a JSON error body but documents no schema")
    # The route is registered unconditionally now, so a deployment that cannot
    # answer says so in a 503 body the dashboard branches on. A documented 404
    # would send a generated client looking for a route that always exists.
    if "404" in chat_responses:
        problems.append(
            "warp-session documents a 404, but the route is always registered; "
            "an unusable deployment answers 503 with a WarpUnavailable reason"
        )
    # Checked structurally, not by searching the serialized response. A substring
    # match passes when some other schema merely mentions WarpUnavailable in a
    # description or example, which is exactly when the machine-readable `reason`
    # would have gone missing without the invariant noticing.
    unavailable = chat_responses.get("503") or {}
    json_body = ((unavailable.get("content") or {}).get("application/json") or {})
    ref = (json_body.get("schema") or {}).get("$ref") or ""
    if not ref.endswith("#/WarpUnavailable"):
        problems.append(
            "warp-session 503 application/json must $ref WarpUnavailable directly "
            f"so the reason stays machine-readable (found {ref!r})"
        )

    assert not problems, "Warp chat response contract drift:\n    " + "\n    ".join(problems)


def test_warp_unconfigured_response_validates():
    """An unconfigured deployment gets 200 with configured:false and zero-valued fields,
    deliberately, so the settings page can render its empty form. The schema has to admit
    that response: a minimum that the documented empty state cannot satisfy makes every
    fresh install fail its own contract."""
    schema = load(HERE / "schemas" / "management" / "warp.yaml")["WarpConfig"]
    problems = []

    # Fields ConfigView leaves at zero when no row exists.
    for field in ("embedding_dimension",):
        # .get, not [field]: check() catches AssertionError only, so a KeyError
        # here would abort the whole invariant script instead of reporting the
        # drift it exists to report - and a WarpConfig that lost this property
        # is exactly the drift worth hearing about.
        spec = schema.get("properties", {}).get(field)
        if spec is None:
            problems.append(f"WarpConfig has no {field} property; the unconfigured response contract cannot be checked")
            continue
        minimum = spec.get("minimum")
        if minimum is not None and minimum > 0 and "oneOf" not in schema and "allOf" not in schema:
            problems.append(
                f"WarpConfig.{field} requires minimum {minimum}, but an unconfigured "
                "deployment returns 0 - the documented empty state fails its own schema"
            )

    assert not problems, "Warp unconfigured response contract:\n    " + "\n    ".join(problems)


def test_warp_config_input_models_the_embedding_contract():
    """ValidateConfigInput requires provider, model, embedding_provider, embedding_model
    and a positive embedding_dimension once enabled is true, and allows an incomplete
    draft when it is false. The schema has to say the same, or a generated client sends
    a body the server rejects and the contract is only discoverable by trying it."""
    schema = load(HERE / "schemas" / "management" / "warp.yaml")["WarpConfigInput"]
    problems = []

    conditional = schema.get("if")
    if not conditional:
        problems.append(
            "WarpConfigInput has no enabled:true conditional, so an enabled request with "
            "embedding_dimension 0 or missing required fields validates but is refused"
        )
    else:
        if (conditional.get("properties") or {}).get("enabled", {}).get("const") is not True:
            problems.append("the conditional does not key on enabled: true")
        then = schema.get("then") or {}
        required = set(then.get("required") or [])
        for field in ("provider", "model", "embedding_provider", "embedding_model", "embedding_dimension"):
            if field not in required:
                problems.append(f"an enabled config must require {field}")
        minimum = ((then.get("properties") or {}).get("embedding_dimension") or {}).get("minimum")
        if minimum != 1:
            problems.append(f"an enabled config needs embedding_dimension minimum 1, found {minimum}")

    # The draft path must stay open, or the form cannot be filled in over two sittings.
    if "required" in schema:
        problems.append("WarpConfigInput must not require fields unconditionally; a disabled draft is valid")

    assert not problems, "Warp config input contract:\n    " + "\n    ".join(problems)

def test_oss_bundle_is_the_full_bundle_without_enterprise_operations():
    """openapi-oss.json is what the OSS gateway's /v1/mcp builds its tools from: the
    full bundle with the enterprise-only operations removed, written by the same
    bundle.py run. A spec change bundled without it, or an OSS file left behind by
    a later bundle, fails here."""
    import copy

    sys.path.insert(0, str(HERE))
    from bundle import filter_oss_edition, is_enterprise_operation

    oss_path = HERE / "openapi-oss.json"
    assert oss_path.exists(), "openapi-oss.json is missing; run bundle.py, which writes it beside openapi.json"
    full = json.loads((HERE / "openapi.json").read_text(encoding="utf-8"))
    oss = json.loads(oss_path.read_text(encoding="utf-8"))
    expected = copy.deepcopy(full)
    removed = filter_oss_edition(expected)
    assert removed > 0, "openapi.json has no enterprise-only operation to remove"
    assert oss == expected, "openapi-oss.json is not openapi.json without its enterprise-only operations; run bundle.py"
    leaked = [
        f"{method.upper()} {path}"
        for path, item in oss.get("paths", {}).items()
        for method, op in item.items()
        if isinstance(op, dict) and is_enterprise_operation(op)
    ]
    assert not leaked, f"enterprise-only operations in openapi-oss.json: {leaked[:5]}"


def test_evals_install_pass_criteria_replaces_the_whole_rule_set():
    """InstallConfig replaces the built-in's pass rules with the override as a whole and validates
    it without filling defaults, so an override that gives only entry_level answers 400. The schema
    requires both levels whenever pass_criteria is given."""
    try:
        import jsonschema
    except ImportError as exc:
        raise AssertionError("needs the jsonschema package: pip install jsonschema") from exc

    entry = {"name": "score", "operator": ">=", "value": 0.5}
    run = {"name": "mean_score", "operator": ">=", "value": 0.5}
    cases = [
        ("an entry-only override", {"pass_criteria": {"entry_level": entry}}, False),
        ("a run-only override", {"pass_criteria": {"run_level": run}}, False),
        ("both levels", {"pass_criteria": {"entry_level": entry, "run_level": run}}, True),
        ("no override", {}, True),
    ]
    problems = []
    for name in ("openapi.json", "openapi-oss.json"):
        bundle = json.loads((HERE / name).read_text(encoding="utf-8"))
        schema = bundle["paths"]["/api/evals/catalog/{key}/install"]["post"]["requestBody"]["content"]["application/json"]["schema"]
        validator = jsonschema.Draft202012Validator(schema)
        for label, body, want in cases:
            if validator.is_valid(body) != want:
                problems.append(f"{name}: {label} is {'refused' if want else 'accepted'}, want {'accepted' if want else 'refused'}")
    assert not problems, "InstallRequest.pass_criteria drift:\n    " + "\n    ".join(problems)


check("no path key has a null Path Item", test_no_null_path_items)
check("no two paths collide after parameter normalization", test_no_duplicate_path_templates)
check("every fragment openapi.yaml mounts exists", test_every_mounted_fragment_exists)
check("no fragment is defined but never used", test_no_orphaned_fragments)
check("no operationId is claimed by two mounted operations", test_duplicate_operation_ids)
def test_warp_config_input_models_the_enabled_contract():
    """ValidateConfigInput rejects an enabled config with no provider or model, so the
    schema has to say so too. Leaving the fields merely optional means `{"enabled": true}`
    validates against the published contract and then gets a 400 from the API - a generated
    client would have checked the payload and still been wrong."""
    import json

    problems = []
    for source, schema in (
        ("warp.yaml", load(HERE / "schemas" / "management" / "warp.yaml")["WarpConfigInput"]),
        ("openapi.json", json.loads((HERE / "openapi.json").read_text(encoding="utf-8"))["components"]["schemas"]["WarpConfigInput"]),
    ):
        condition = schema.get("if") or {}
        enabled = (condition.get("properties") or {}).get("enabled") or {}
        if enabled.get("const") is not True:
            problems.append(f"{source}: WarpConfigInput has no `if enabled is true` condition")
            continue
        then = schema.get("then") or {}
        required = set(then.get("required") or [])
        then_properties = then.get("properties") or {}
        for field in ("provider", "model"):
            if field not in required:
                problems.append(f"{source}: an enabled WarpConfigInput does not require `{field}`")
            # `required` only checks presence; ValidateConfigInput trims and
            # rejects the empty result, so both constraints have to be here or a
            # client validates "   " and still gets a 400.
            constraint = then_properties.get(field) or {}
            if constraint.get("minLength") != 1:
                problems.append(f"{source}: an enabled `{field}` has no minLength 1")
            if not constraint.get("pattern"):
                problems.append(f"{source}: an enabled `{field}` has no non-whitespace pattern")

        # base_url is retired. Warp calls the gateway in-process, so there is no
        # endpoint to override and the server has no such field. A schema that
        # still offers one documents a setting that does nothing, and a client
        # generated from it sends a value that is silently dropped.
        if "base_url" in (schema.get("properties") or {}):
            problems.append(f"{source}: WarpConfigInput still documents the retired `base_url`")

    assert not problems, "Warp enabled-config contract:\n    " + "\n    ".join(problems)




# Secret-shaped schemas that are deliberately object-only because they only ever appear in
# responses, where the API never emits a bare string. Listed so the bare-string check below can
# demand a string branch from every other secret value without a description heuristic.
RESPONSE_ONLY_SECRET_PATHS = {
    "/components/schemas/WebhookEndpoint/properties/headers/additionalProperties",  # RedactedSecretVar
}


def test_secret_capable_values_accept_bare_strings():
    """schemas.SecretVar unmarshals a bare string as well as the {value, ref, type} object, so every
    inlined secret value in the bundle must be a oneOf of both shapes. Fields are found by shape
    (an object with exactly value/ref/type, or a oneOf containing one) rather than by description,
    and the collection must stay non-trivial so a regression cannot hide behind an empty result."""
    import json

    def is_secret_object(node):
        return (
            isinstance(node, dict)
            and node.get("type") == "object"
            and set((node.get("properties") or {})) == {"value", "ref", "type"}
        )

    def is_secret_field(node):
        if is_secret_object(node):
            return True
        branches = node.get("oneOf") if isinstance(node, dict) else None
        return isinstance(branches, list) and any(is_secret_object(b) for b in branches)

    def accepts_string(node):
        branches = node.get("oneOf") if isinstance(node, dict) else None
        if not isinstance(branches, list):
            return False
        return any(b.get("type") == "string" for b in branches) and any(is_secret_object(b) for b in branches)

    source = load(HERE / "schemas" / "management" / "common.yaml")["EnvVar"]
    assert accepts_string(source), "common.yaml#/EnvVar is object-only; it must be a oneOf [string, object]"

    def collect(node, out, path=""):
        if isinstance(node, dict):
            if is_secret_field(node):
                out.append((path, node))
                return
            for key, value in node.items():
                collect(value, out, f"{path}/{key}")
        elif isinstance(node, list):
            for index, value in enumerate(node):
                collect(value, out, f"{path}[{index}]")

    fields = []
    collect(json.loads((HERE / "openapi.json").read_text(encoding="utf-8")), fields)
    fields = [(path, node) for path, node in fields if path not in RESPONSE_ONLY_SECRET_PATHS]
    assert len(fields) >= 35, f"only {len(fields)} secret-capable fields found in openapi.json; the collector is broken"
    object_only = [path for path, node in fields if not accepts_string(node)]
    assert not object_only, "openapi.json inlines object-only secret-capable value(s):\n    " + "\n    ".join(object_only)


def test_vertex_aws_workload_identity_contract():
    """The Vertex aws_workload_identity block is defined in transports/config.schema.json;
    the OpenAPI source and bundle must document the same five fields, require the audience,
    and reject unknown properties like the configuration contract does."""
    import json

    contract = json.loads(
        (REPO_ROOT / "transports" / "config.schema.json").read_text(encoding="utf-8")
    )
    want = contract["$defs"]["vertex_key"]["allOf"][1]["properties"]["vertex_key_config"]["properties"]["aws_workload_identity"]

    def check_block(where, vertex):
        block = (vertex.get("properties") or {}).get("aws_workload_identity")
        assert isinstance(block, dict), f"{where}: vertex_key_config has no aws_workload_identity"
        assert set(block.get("properties") or {}) == set(want["properties"]), (
            f"{where}: aws_workload_identity fields {sorted(block.get('properties') or {})} "
            f"differ from config.schema.json {sorted(want['properties'])}"
        )
        assert block.get("required") == want["required"], f"{where}: required must be {want['required']}"
        assert block.get("additionalProperties") is False, f"{where}: aws_workload_identity must set additionalProperties: false"
        assert "force_single_region" in (vertex.get("properties") or {}), f"{where}: vertex_key_config is missing force_single_region"
        # config.schema.json forbids a non-empty auth_credentials next to aws_workload_identity; the
        # management schema must carry the same conditional so generated clients reject it too.
        cond = vertex.get("if")
        assert isinstance(cond, dict) and cond.get("required") == ["aws_workload_identity"], (
            f"{where}: vertex_key_config needs `if: required: [aws_workload_identity]`"
        )
        then = ((vertex.get("then") or {}).get("properties") or {}).get("auth_credentials")
        assert isinstance(then, dict), f"{where}: vertex_key_config `then` must constrain auth_credentials"
        # The constraint must leave only the empty forms of a secret value: an empty string, or an
        # object whose value and ref are both empty. Anything looser lets a credentials JSON through.
        branches = then.get("anyOf")
        assert isinstance(branches, list), f"{where}: `then` auth_credentials must be an anyOf of the empty forms"
        empty_string = any(b.get("type") == "string" and b.get("maxLength") == 0 for b in branches)
        empty_object = any(
            b.get("type") == "object"
            and all(((b.get("properties") or {}).get(field) or {}).get("maxLength") == 0 for field in ("value", "ref"))
            for b in branches
        )
        assert empty_string and empty_object, f"{where}: `then` auth_credentials must permit only an empty string or an object with empty value and ref"

    check_block("schemas/management/providers.yaml", load(HERE / "schemas" / "management" / "providers.yaml")["VertexKeyConfig"])

    bundle = json.loads((HERE / "openapi.json").read_text(encoding="utf-8"))
    found = []

    def collect(node):
        if isinstance(node, dict):
            vertex = node.get("vertex_key_config")
            if isinstance(vertex, dict) and "properties" in vertex:
                found.append(vertex)
            for value in node.values():
                collect(value)
        elif isinstance(node, list):
            for value in node:
                collect(value)

    collect(bundle)
    assert found, "openapi.json has no inlined vertex_key_config"
    for vertex in found:
        check_block("openapi.json", vertex)

def test_injected_tools_contract_matches_config_schema():
    """config.schema.json is the contract for injected_tools; every OpenAPI copy (the YAML
    source and each node inlined into openapi.json) must enforce the same constraints, or a
    client built from the spec sends values the gateway rejects."""
    import json

    defs = json.loads((REPO_ROOT / "transports" / "config.schema.json").read_text(encoding="utf-8"))["$defs"]
    ref_def = defs["injected_tool"]
    expected_fields = sorted(ref_def["required"])
    problems = []

    def check_ref(where, ref):
        if not isinstance(ref, dict):
            problems.append(f"{where}: items is not an object schema")
            return
        if sorted(ref.get("required") or []) != expected_fields:
            problems.append(f"{where}: required {ref.get('required')} != {expected_fields}")
        if ref.get("additionalProperties") is not ref_def["additionalProperties"]:
            problems.append(f"{where}: items additionalProperties is {ref.get('additionalProperties')!r}")
        for field in expected_fields:
            got_prop = (ref.get("properties") or {}).get(field, {})
            want_prop = ref_def["properties"][field]
            for constraint in ("minLength", "pattern"):
                if got_prop.get(constraint) != want_prop.get(constraint):
                    problems.append(
                        f"{where}: {field}.{constraint} is {got_prop.get(constraint)!r}, config.schema.json says {want_prop.get(constraint)!r}"
                    )

    def check_tools(where, tools, resolve):
        # An update request wraps the list as oneOf [list, null]; check the list.
        for alt in tools.get("oneOf") or []:
            if isinstance(alt, dict) and alt.get("type") != "null":
                tools = resolve(alt)
        if tools.get("type") != defs["injected_tools"]["type"]:
            problems.append(f"{where}: injected_tools type is {tools.get('type')!r}, config.schema.json says {defs['injected_tools']['type']!r}")
        check_ref(where, resolve(tools.get("items")))

    source = load(HERE / "schemas" / "management" / "providers.yaml")
    resolve_yaml = lambda node: source[node["$ref"].split("/")[-1]] if isinstance(node, dict) and "$ref" in node else node
    check_tools("providers.yaml InjectedToolsConfig", source["InjectedToolsConfig"], resolve_yaml)

    found = []

    def collect(node):
        if isinstance(node, dict):
            injected = (node.get("properties") or {}).get("injected_tools") if isinstance(node.get("properties"), dict) else None
            if isinstance(injected, dict):
                found.append(injected)
            for value in node.values():
                collect(value)
        elif isinstance(node, list):
            for value in node:
                collect(value)

    collect(json.loads((HERE / "openapi.json").read_text(encoding="utf-8")))
    assert found, "openapi.json has no injected_tools property"
    for i, tools in enumerate(found):
        check_tools(f"openapi.json injected_tools copy {i + 1}", tools, lambda node: node)
    # PUT clears the saved list with an explicit null, so the update request must allow it.
    def allows_null(prop):
        return isinstance(prop, dict) and any(
            isinstance(alt, dict) and alt.get("type") == "null" for alt in (prop.get("oneOf") or prop.get("anyOf") or [])
        )

    if not allows_null((source["UpdateProviderRequest"].get("properties") or {}).get("injected_tools")):
        problems.append("providers.yaml UpdateProviderRequest.injected_tools does not allow null (how PUT clears it)")
    bundled = json.loads((HERE / "openapi.json").read_text(encoding="utf-8"))
    update_schemas = [
        schema for name, schema in bundled.get("components", {}).get("schemas", {}).items() if name == "UpdateProviderRequest"
    ]

    def collect_update(node):
        if isinstance(node, dict):
            description = node.get("description")
            if isinstance(description, str) and description.startswith("Update provider request") and "properties" in node:
                update_schemas.append(node)
            for value in node.values():
                collect_update(value)
        elif isinstance(node, list):
            for value in node:
                collect_update(value)

    collect_update(bundled)
    assert update_schemas, "openapi.json has no UpdateProviderRequest schema"
    for i, schema in enumerate(update_schemas):
        if not allows_null((schema.get("properties") or {}).get("injected_tools")):
            problems.append(f"openapi.json UpdateProviderRequest copy {i + 1}: injected_tools does not allow null")
    assert not problems, "injected_tools drifts from config.schema.json:\n    " + "\n    ".join(problems)



def test_oauth_key_config_contract_matches_server_validation():
    """OAuthKeyConfig.Validate (core/schemas/account.go) requires client_id and client_secret
    for client_credentials and private_key, issuer and audience for jwt_bearer, and
    transports/config.schema.json rejects unknown OAuth fields. The published OpenAPI schema
    must say the same, or generated clients accept blocks the server rejects on save."""
    import copy

    try:
        import jsonschema
    except ImportError as exc:  # keep the run going; the other checks need only PyYAML
        raise AssertionError("needs the jsonschema package: pip install jsonschema") from exc

    schema = copy.deepcopy(load(HERE / "schemas" / "management" / "providers.yaml")["OAuthKeyConfig"])

    def inline_envvar(node):
        if isinstance(node, dict):
            if node.get("$ref", "").endswith("common.yaml#/EnvVar"):
                node.pop("$ref")
                node["type"] = ["string", "object"]
            for value in node.values():
                inline_envvar(value)
        elif isinstance(node, list):
            for value in node:
                inline_envvar(value)

    inline_envvar(schema)
    validator = jsonschema.Draft202012Validator(schema)
    token_url = "https://idp.example/oauth2/token"
    cases = [
        ("client_credentials with both credentials", {"grant_type": "client_credentials", "token_url": token_url, "client_id": "id", "client_secret": "s"}, True),
        ("client_credentials without client_secret", {"grant_type": "client_credentials", "token_url": token_url, "client_id": "id"}, False),
        ("client_credentials without client_id", {"grant_type": "client_credentials", "token_url": token_url, "client_secret": "s"}, False),
        ("jwt_bearer with key, issuer and audience", {"grant_type": "jwt_bearer", "token_url": token_url, "private_key": "pem", "issuer": "i", "audience": "a"}, True),
        ("jwt_bearer without audience", {"grant_type": "jwt_bearer", "token_url": token_url, "private_key": "pem", "issuer": "i"}, False),
        ("jwt_bearer without issuer", {"grant_type": "jwt_bearer", "token_url": token_url, "private_key": "pem", "audience": "a"}, False),
        ("jwt_bearer without private_key", {"grant_type": "jwt_bearer", "token_url": token_url, "issuer": "i", "audience": "a"}, False),
        # Validate trims and rejects a blank issuer or audience; config.schema.json says minLength 1.
        ("jwt_bearer with an empty audience", {"grant_type": "jwt_bearer", "token_url": token_url, "private_key": "pem", "issuer": "i", "audience": ""}, False),
        ("jwt_bearer with an empty issuer", {"grant_type": "jwt_bearer", "token_url": token_url, "private_key": "pem", "issuer": "", "audience": "a"}, False),
        ("an unknown field", {"grant_type": "client_credentials", "token_url": token_url, "client_id": "id", "client_secret": "s", "client_secrett": "s"}, False),
        # Validate accepts 0 as "use the default lifetime" and bounds the rest at 3600.
        ("assertion_lifetime_seconds 0 means the default", {"grant_type": "jwt_bearer", "token_url": token_url, "private_key": "pem", "issuer": "i", "audience": "a", "assertion_lifetime_seconds": 0}, True),
        ("a negative assertion lifetime", {"grant_type": "jwt_bearer", "token_url": token_url, "private_key": "pem", "issuer": "i", "audience": "a", "assertion_lifetime_seconds": -1}, False),
        ("an assertion lifetime above an hour", {"grant_type": "jwt_bearer", "token_url": token_url, "private_key": "pem", "issuer": "i", "audience": "a", "assertion_lifetime_seconds": 3601}, False),
    ]
    problems = [
        f"{name}: OpenAPI says {'valid' if validator.is_valid(block) else 'invalid'}, server says {'valid' if want else 'invalid'}"
        for name, block, want in cases
        if validator.is_valid(block) != want
    ]
    assert not problems, "OAuthKeyConfig drifts from server validation:\n    " + "\n    ".join(problems)


def test_mcp_client_credentials_contract_matches_server_validation():
    """MCPClientCredentialsConfig.Validate (core/schemas/mcp.go) requires a client_secret or a
    private_key set but not both, ties auth_method to the secret and the assertion settings to the
    key, takes one scope per item, and create defaults an omitted auth_type to headers, which refuses a
    client_credentials block. The published OpenAPI schema must say the same."""
    import copy

    try:
        import jsonschema
    except ImportError as exc:
        raise AssertionError("needs the jsonschema package: pip install jsonschema") from exc

    mcp = load(HERE / "schemas" / "management" / "mcp.yaml")
    common = load(HERE / "schemas" / "management" / "common.yaml")

    def inline(node):
        # Replaces the EnvVar and same-file refs the block uses with their definitions.
        if isinstance(node, dict):
            ref = node.get("$ref", "")
            if ref.endswith("common.yaml#/EnvVar"):
                return inline(copy.deepcopy(common["EnvVar"]))
            if ref.startswith("#/"):
                return inline(copy.deepcopy(mcp[ref[2:]]))
            return {key: inline(value) for key, value in node.items()}
        if isinstance(node, list):
            return [inline(value) for value in node]
        return node

    block = inline(mcp["MCPClientCredentialsConfig"])
    masked_secret = {"value": "****", "type": "plain_text"}
    masked_key = {"value": "****", "ref": "env.CC_KEY", "type": "env"}
    # The create body's client_credentials rules, which reference nothing outside themselves.
    rules = [r for r in mcp["MCPClientCreateRequestBase"]["allOf"] if "client_credentials" in json.dumps(r)]
    cases = [
        (block, "no credential", {"client_id": "id"}, False),
        (block, "both credentials", {"client_id": "id", "client_secret": "s", "private_key": "pem"}, False),
        (block, "secret only", {"client_id": "id", "client_secret": "s"}, True),
        (block, "key only", {"client_id": "id", "private_key": "pem"}, True),
        (block, "secret with signing_algorithm", {"client_id": "id", "client_secret": "s", "signing_algorithm": "RS256"}, False),
        (block, "secret with key_id", {"client_id": "id", "client_secret": "s", "key_id": "k1"}, False),
        (block, "key with auth_method", {"client_id": "id", "private_key": "pem", "auth_method": "client_secret_post"}, False),
        (block, "secret with auth_method", {"client_id": "id", "client_secret": "s", "auth_method": "client_secret_post"}, True),
        (block, "key with signing_algorithm and key_id", {"client_id": "id", "private_key": "pem", "signing_algorithm": "ES256", "key_id": "k1"}, True),
        (block, "secret with an empty signing_algorithm", {"client_id": "id", "client_secret": "s", "signing_algorithm": ""}, True),
        (block, "key with an empty auth_method", {"client_id": "id", "private_key": "pem", "auth_method": ""}, True),
        # Credentials are secret values: a bare string in, a {value, ref, type} object out, and
        # "set" means a non-empty value or ref, as SecretVar.IsSet does.
        (block, "a read secret sent back", {"client_id": {"value": "****", "type": "plain_text"}, "client_secret": masked_secret}, True),
        (block, "a read key reference sent back", {"client_id": "id", "private_key": masked_key, "signing_algorithm": "ES256"}, True),
        (block, "an empty secret", {"client_id": "id", "client_secret": ""}, False),
        (block, "an empty secret object", {"client_id": "id", "client_secret": {"value": ""}}, False),
        (block, "an empty secret and a key", {"client_id": "id", "client_secret": "", "private_key": "pem"}, True),
        (block, "a secret and an empty key object", {"client_id": "id", "client_secret": masked_secret, "private_key": {"value": ""}}, True),
        (block, "an empty key with signing_algorithm", {"client_id": "id", "client_secret": "s", "private_key": "", "signing_algorithm": "RS256"}, False),
        (block, "auth_method with an empty secret", {"client_id": "id", "client_secret": "", "private_key": "pem", "auth_method": "client_secret_post"}, False),
        # An object is a reference only with its type (SecretVar.UnmarshalJSON), and a
        # plain_text value is set by its value alone, whatever ref it carries.
        (block, "a ref-only client_id", {"client_id": {"ref": "env.MCP_CLIENT_ID"}, "client_secret": "s"}, False),
        (block, "a ref-only secret", {"client_id": "id", "client_secret": {"ref": "env.CC_SECRET"}}, False),
        (block, "a plain_text secret with only a ref", {"client_id": "id", "client_secret": {"type": "plain_text", "value": "", "ref": "env.CC_SECRET"}}, False),
        (block, "a typed env secret", {"client_id": "id", "client_secret": {"type": "env", "ref": "env.CC_SECRET"}}, True),
        (block, "an untyped value", {"client_id": {"value": "id"}, "client_secret": {"value": "s"}}, True),
        # Validate takes each scope as one non-empty scope.
        (block, "separate scopes", {"client_id": "id", "client_secret": "s", "scopes": ["read", "write"]}, True),
        (block, "no scopes", {"client_id": "id", "client_secret": "s", "scopes": []}, True),
        (block, "an empty scope", {"client_id": "id", "client_secret": "s", "scopes": [""]}, False),
        (block, "two scopes in one item", {"client_id": "id", "client_secret": "s", "scopes": ["read write"]}, False),
        ({"allOf": rules}, "block without auth_type", {"client_credentials": {"client_id": "id"}}, False),
        ({"allOf": rules}, "neither auth_type nor block", {}, True),
        ({"allOf": rules}, "block with auth_type client_credentials", {"auth_type": "client_credentials", "client_credentials": {"client_id": "id"}}, True),
        ({"allOf": rules}, "block with auth_type headers", {"auth_type": "headers", "client_credentials": {"client_id": "id"}}, False),
        ({"allOf": rules}, "auth_type client_credentials without the block", {"auth_type": "client_credentials"}, False),
    ]
    problems = [
        f"{name}: OpenAPI says {'valid' if jsonschema.Draft202012Validator(schema).is_valid(body) else 'invalid'}, server says {'valid' if want else 'invalid'}"
        for schema, name, body, want in cases
        if jsonschema.Draft202012Validator(schema).is_valid(body) != want
    ]
    assert not problems, "MCP client_credentials drifts from server validation:\n    " + "\n    ".join(problems)



def test_mcp_aws_sigv4_contract_matches_server_validation():
    """MCPAWSSigV4Config.Validate (core/schemas/mcp.go) refuses an external_id or session_name
    that is set without a role_arn that is set. The published OpenAPI schema must say the same."""
    import copy

    try:
        import jsonschema
    except ImportError as exc:
        raise AssertionError("needs the jsonschema package: pip install jsonschema") from exc

    mcp = load(HERE / "schemas" / "management" / "mcp.yaml")
    common = load(HERE / "schemas" / "management" / "common.yaml")

    def inline(node):
        if isinstance(node, dict):
            ref = node.get("$ref", "")
            if ref.endswith("common.yaml#/EnvVar"):
                return inline(copy.deepcopy(common["EnvVar"]))
            if ref.startswith("#/"):
                return inline(copy.deepcopy(mcp[ref[2:]]))
            return {key: inline(value) for key, value in node.items()}
        if isinstance(node, list):
            return [inline(value) for value in node]
        return node

    block = inline(mcp["MCPAWSSigV4Config"])
    role = "arn:aws:iam::123456789012:role/gateway"
    cases = [
        ("region only", {"region": "us-east-1"}, True),
        ("region with a role", {"region": "us-east-1", "role_arn": role}, True),
        ("a role with external_id and session_name", {"region": "us-east-1", "role_arn": role, "external_id": "ext", "session_name": "bifrost"}, True),
        ("external_id without a role", {"region": "us-east-1", "external_id": "ext"}, False),
        ("session_name without a role", {"region": "us-east-1", "session_name": "bifrost"}, False),
        ("an empty external_id without a role", {"region": "us-east-1", "external_id": ""}, True),
        ("external_id with an empty role", {"region": "us-east-1", "role_arn": "", "external_id": "ext"}, False),
        ("a read external_id sent back with a role", {"region": "us-east-1", "role_arn": role, "external_id": {"value": "***", "type": "plain_text"}}, True),
        ("a session_name reference without a role", {"region": "us-east-1", "session_name": {"type": "env", "ref": "env.SESSION"}}, False),
    ]
    validator = jsonschema.Draft202012Validator(block)
    problems = [
        f"{name}: OpenAPI says {'valid' if validator.is_valid(body) else 'invalid'}, server says {'valid' if want else 'invalid'}"
        for name, body, want in cases
        if validator.is_valid(body) != want
    ]
    assert not problems, "MCP aws_sigv4 drifts from server validation:\n    " + "\n    ".join(problems)


def test_oauth_token_url_descriptions_state_the_server_rules():
    """OAuthKeyConfig.Validate accepts plain http for loopback hosts only and rejects a token_url
    carrying userinfo, a query or a fragment (extra parameters go in extra_params). Every
    published description of token_url must say so, or an operator reads "https URL", cannot
    configure a local token endpoint, and discovers the query rule only on save."""
    sources = {
        "docs/openapi providers.yaml OAuthKeyConfig.token_url": load(HERE / "schemas" / "management" / "providers.yaml")["OAuthKeyConfig"]["properties"]["token_url"]["description"],
        "transports/config.schema.json base_key.oauth_key_config.token_url": json.loads((REPO_ROOT / "transports" / "config.schema.json").read_text(encoding="utf-8"))["$defs"]["base_key"]["properties"]["oauth_key_config"]["properties"]["token_url"]["description"],
        "helm values.schema.json providerKey.oauth_key_config.token_url": json.loads((REPO_ROOT / "helm-charts" / "bifrost" / "values.schema.json").read_text(encoding="utf-8"))["$defs"]["providerKey"]["properties"]["oauth_key_config"]["properties"]["token_url"]["description"],
    }
    problems = []
    for where, description in sources.items():
        text = description.lower()
        for needle in ("https", "loopback", "userinfo", "query", "fragment", "extra_params"):
            if needle not in text:
                problems.append(f"{where}: description does not mention {needle!r}: {description!r}")
    assert not problems, "token_url descriptions drift from OAuthKeyConfig.Validate:\n    " + "\n    ".join(problems)


def test_adaptive_routing_legacy_alias_declares_deprecation_headers_on_every_response():
    """The enterprise handler wraps /api/load-balancer-config outside its middleware chain, so every
    response from the alias, an auth refusal or a validation error included, carries the Link to
    /api/adaptive-routing/config and the Warning 299. A response that only $refs a shared error
    response, or omits either header, documents a reply without the pointer to the successor."""
    fragments = load(PATHS_DIR / "adaptiverouting.yaml") or {}
    assert "adaptive-routing-config-legacy" in fragments, "adaptive-routing-config-legacy fragment is missing"
    legacy = fragments["adaptive-routing-config-legacy"]
    problems = []
    for method, operation in legacy.items():
        if not isinstance(operation, dict):
            continue
        if "responses" not in operation:
            problems.append(f"{method.upper()}: missing responses")
            continue
        for status, response in operation["responses"].items():
            headers = (response or {}).get("headers") or {}
            missing = [name for name in ("Link", "Warning") if name not in headers]
            if missing:
                problems.append(f"{method.upper()} {status}: missing {missing}")
    assert not problems, "legacy adaptive routing responses without deprecation headers:\n    " + "\n    ".join(problems)


def test_adaptive_routing_put_descriptions_state_the_empty_reroute_target():
    """The enterprise settings handler accepts an omitted or empty reroute_target and stores it as
    pool, and refuses only other values. Every description of the PUT and of the field must say so,
    or a caller reads that anything but pool or fallbacks earns a 400."""
    paths = load(PATHS_DIR / "adaptiverouting.yaml") or {}
    schemas = load(HERE / "schemas" / "management" / "adaptiverouting.yaml") or {}
    sources = {
        "PUT /api/adaptive-routing/config": ((paths.get("adaptive-routing-config") or {}).get("put") or {}).get("description", ""),
        "PUT /api/load-balancer-config": ((paths.get("adaptive-routing-config-legacy") or {}).get("put") or {}).get("description", ""),
    }
    sources.update({
        f"{name}.reroute_target": ((schema.get("properties") or {}).get("reroute_target") or {}).get("description", "")
        for name, schema in schemas.items()
        if isinstance(schema, dict) and "reroute_target" in (schema.get("properties") or {})
    })
    problems = []
    for where, description in sources.items():
        text = " ".join(description.lower().split())
        for needle in ("omitted or empty", "stored as `pool`"):
            if needle not in text:
                problems.append(f"{where}: description does not mention {needle!r}")
    assert not problems, "reroute_target descriptions drift from the settings handler:\n    " + "\n    ".join(problems)


HANDLERS_DIR = REPO_ROOT / "transports" / "bifrost-http" / "handlers"

# Every list handler that calls ClampPaginationParams, mapped to the fragment that documents
# its GET. The clamp turns limit <= 0 into 25 and anything above 100 into 100 without an error,
# so a spec that leaves out the bound reads like `?limit=1000` returns 1000 rows.
CLAMPED_LIST_HANDLERS = {
    "getVirtualKeys": ("governance.yaml", "virtual-keys"),
    "getTeams": ("governance.yaml", "teams"),
    "getCustomers": ("governance.yaml", "customers"),
    "getModelConfigs": ("governance.yaml", "model-configs"),
    "getPricingOverrides": ("governance.yaml", "pricing-overrides"),
    "listModelRouters": ("routing.yaml", "model-routers"),
    "getMCPClientsPaginated": ("mcp.yaml", "clients"),
    "listVirtualMCPs": ("virtualmcps.yaml", "virtual-mcps"),
    "listPushConfigs": ("agents.yaml", "agent-push-configs"),
    "listWebhookEndpoints": ("webhooks.yaml", "webhooks"),
    "listWebhookDeliveries": ("webhooks.yaml", "webhooks-deliveries"),
    "searchWebhookDeliveries": ("webhooks.yaml", "webhooks-deliveries-search"),
}

# List operations that clamp their page in the service instead of ClampPaginationParams, with
# their own bounds and cursors: (fragment, key, default, maximum, cursors). A limit above the
# maximum is read as the maximum, not refused, so the spec states both numbers in words and
# sets only `minimum: 0`, never `maximum`. cursors names every paging parameter the operation
# takes, `offset` and `after`.
SERVICE_CLAMPED_LIST_OPERATIONS = {
    "listEvalDatasetRows": ("evalsdatasets.yaml", "datasets-rows", 100, 200, ("after", "offset")),
    "listEvalDatasets": ("evalsdatasets.yaml", "datasets", 50, 200, ("offset",)),
    "diffEvalDatasetVersions": ("evalsdatasets.yaml", "datasets-version-diff", 100, 200, ("after",)),
    "listEvalRuns": ("evalsruns.yaml", "runs", 50, 200, ("offset",)),
    "listEvalRunEntries": ("evalsruns.yaml", "run-entries", 100, 200, ("offset",)),
    "compareEvalRuns": ("evalsruns.yaml", "runs-compare", 100, 200, ("offset",)),
}

# Clamped handlers whose route has no operation in the spec yet. Listed so the gap stays visible.
UNDOCUMENTED_CLAMPED_HANDLERS = {
    "getMCPLibrary",  # GET /api/mcp/library
}

GO_FUNC_RE = re.compile(r"^func (?:\([^)]*\) )?(\w+)\(")


def clamped_handler_names() -> set[str]:
    names = set()
    for path in sorted(HANDLERS_DIR.glob("*.go")):
        if path.name.endswith("_test.go"):
            continue
        current = None
        for line in path.read_text(encoding="utf-8").splitlines():
            match = GO_FUNC_RE.match(line)
            if match:
                current = match.group(1)
            elif current and current != "ClampPaginationParams" and "ClampPaginationParams(" in line:
                names.add(current)
    return names


def test_clamped_list_endpoints_document_the_page_bounds():
    """Each handler that clamps limit must document maximum 100 and default 25 on that limit.
    A new clamped handler fails here until it is added to CLAMPED_LIST_HANDLERS."""
    found = clamped_handler_names()
    known = set(CLAMPED_LIST_HANDLERS) | UNDOCUMENTED_CLAMPED_HANDLERS
    problems = []
    for name in sorted(found - known):
        problems.append(f"{name}: calls ClampPaginationParams but is not in CLAMPED_LIST_HANDLERS")
    for name in sorted(known - found):
        problems.append(f"{name}: listed but no longer calls ClampPaginationParams")
    for name, (filename, key) in sorted(CLAMPED_LIST_HANDLERS.items()):
        operation = ((load(PATHS_DIR / filename) or {}).get(key) or {}).get("get") or {}
        params = {p.get("name"): p for p in operation.get("parameters") or [] if isinstance(p, dict)}
        schema = (params.get("limit") or {}).get("schema") or {}
        if not schema:
            problems.append(f"{name} ({filename}#/{key}): no limit parameter")
            continue
        if schema.get("maximum") != 100 or schema.get("default") != 25:
            problems.append(
                f"{name} ({filename}#/{key}): limit schema {schema} lacks maximum: 100 and default: 25"
            )
        if "offset" not in params:
            problems.append(f"{name} ({filename}#/{key}): no offset parameter")
    for name, (filename, key, default, maximum, cursors_expected) in sorted(SERVICE_CLAMPED_LIST_OPERATIONS.items()):
        operation = ((load(PATHS_DIR / filename) or {}).get(key) or {}).get("get") or {}
        params = {p.get("name"): p for p in operation.get("parameters") or [] if isinstance(p, dict)}
        limit = params.get("limit") or {}
        description = limit.get("description") or ""
        if (limit.get("schema") or {}).get("minimum") != 0:
            problems.append(f"{name} ({filename}#/{key}): limit lacks minimum: 0")
        if "maximum" in (limit.get("schema") or {}):
            problems.append(f"{name} ({filename}#/{key}): limit sets a maximum, but a limit above {maximum} is read as {maximum}, not refused")
        if not re.search(rf"0 or absent means {default}(?!\d)", description) or not re.search(rf"above {maximum} is read as {maximum}(?!\d)", description):
            problems.append(f"{name} ({filename}#/{key}): limit description {description!r} lacks the default {default} and cap {maximum}")
        cursors = [cursor for cursor in ("offset", "after") if cursor in params]
        for parameter in ["limit", *cursors]:
            declared = params.get(parameter) or {}
            if declared.get("in") != "query" or (declared.get("schema") or {}).get("type") != "integer":
                problems.append(f"{name} ({filename}#/{key}): {parameter} is not an integer query parameter")
        if set(cursors) != set(cursors_expected):
            problems.append(f"{name} ({filename}#/{key}): cursors {sorted(cursors)} != {sorted(cursors_expected)}")
        for cursor in cursors:
            if ((params.get(cursor) or {}).get("schema") or {}).get("minimum") != 0:
                problems.append(f"{name} ({filename}#/{key}): {cursor} lacks minimum: 0")
        if len(cursors) == 2 and "positive offset cannot be combined with a positive after" not in ((params.get("offset") or {}).get("description") or ""):
            problems.append(f"{name} ({filename}#/{key}): offset does not say a positive offset cannot be combined with a positive after")
    assert not problems, "clamped list endpoints drift from ClampPaginationParams:\n    " + "\n    ".join(problems)


def test_pricing_patch_above_12hr_fields():
    """The eight OpenAI 12h cache-creation rates on PricingPatch are non-negative numbers,
    identical in governance.yaml and the bundled openapi.json."""
    import json

    keys = [
        "cache_creation_input_token_cost_above_12hr",
        "cache_creation_input_token_cost_above_12hr_above_272k_tokens",
        "cache_creation_input_token_cost_above_12hr_priority",
        "cache_creation_input_token_cost_above_12hr_above_272k_tokens_priority",
        "cache_creation_input_token_cost_above_12hr_flex",
        "cache_creation_input_token_cost_above_12hr_above_272k_tokens_flex",
        "cache_creation_input_token_cost_above_12hr_ultrafast",
        "cache_creation_input_token_cost_above_12hr_above_272k_tokens_ultrafast",
    ]
    source = load(HERE / "schemas" / "management" / "governance.yaml")["PricingPatch"]["properties"]
    bundle = json.loads((HERE / "openapi.json").read_text(encoding="utf-8"))["components"]["schemas"][
        "PricingPatch"
    ]["properties"]
    problems = []
    for key in keys:
        src, out = source.get(key), bundle.get(key)
        if src is None or out is None:
            problems.append(f"{key}: missing (governance.yaml={src is not None}, openapi.json={out is not None})")
            continue
        if src.get("type") != "number" or src.get("minimum") != 0:
            problems.append(f"{key}: governance.yaml has type={src.get('type')} minimum={src.get('minimum')}")
        if out != src:
            problems.append(f"{key}: openapi.json {out} != governance.yaml {src}")
    assert not problems, "PricingPatch 1hr+ tier drift:\n    " + "\n    ".join(problems)


def test_genai_interactions_input_types_match_the_decoder():
    """GeminiInteractionsInput.UnmarshalJSON accepts a string, an object, an array or null and
    refuses anything else, and an array holds objects. The create schema has to say the same, in the
    source and the bundle, or a validator accepts `"input": 42` or `["hi"]` that the route rejects."""
    import jsonschema

    source = load(HERE / "paths" / "integrations" / "genai" / "interactions.yaml")
    schemas = [("interactions.yaml", source["collection"]["post"]["requestBody"]["content"]["application/json"]["schema"])]
    bundle = json.loads((HERE / "openapi.json").read_text(encoding="utf-8"))
    for path, item in bundle.get("paths", {}).items():
        if path.startswith("/genai/") and path.endswith("/interactions") and "post" in item:
            schemas.append((f"openapi.json {path}", item["post"]["requestBody"]["content"]["application/json"]["schema"]))
    problems = []
    for name, schema in schemas:
        validator = jsonschema.Draft202012Validator(schema)
        for value in ("hi", {"type": "text", "text": "hi"}, [{"type": "text", "text": "hi"}], None):
            if not validator.is_valid({"model": "gemini-3-flash-preview", "input": value}):
                problems.append(f"{name}: rejects input {value!r}, which the route accepts")
        if not validator.is_valid({"model": "gemini-3-flash-preview"}):
            problems.append(f"{name}: rejects an omitted input")
        for value in (42, True, ["hi"], [42], [[{"type": "text", "text": "hi"}]]):
            if validator.is_valid({"model": "gemini-3-flash-preview", "input": value}):
                problems.append(f"{name}: accepts input {value!r}, which the route rejects")
    assert len(schemas) > 1, "no /genai interactions create operation found in openapi.json"
    assert not problems, "GenAI Interactions input contract:\n    " + "\n    ".join(problems)


def test_access_programs_contract():
    """OpenAI's access_programs (Daybreak): cyber documents the three known programs
    without restricting the value, because Bifrost forwards unlisted strings and
    non-string values for OpenAI to validate; members Bifrost does not model are
    allowed and forwarded too, and every Responses body that carries the field
    references the one component, in the YAML sources and in both bundles."""
    import jsonschema

    programs = ["standard", "daybreak_blue", "daybreak_red"]
    forwarded = [{"cyber": p} for p in programs] + [{"cyber": "daybreak_future"}, {"cyber": 1}, {"cyebr": "daybreak_red"}]

    def cyber_problems(name, schema):
        found = []
        rejected = [v for v in forwarded if not jsonschema.Draft202012Validator(schema).is_valid(v)]
        if rejected:
            found.append(f"{name} AccessPrograms rejects values Bifrost forwards to OpenAI: {rejected}")
        cyber_doc = ((schema.get("properties") or {}).get("cyber") or {}).get("description") or ""
        missing = [p for p in programs if p not in cyber_doc]
        if missing:
            found.append(f"{name} AccessPrograms.cyber description does not name {missing}")
        return found
    inference = load(HERE / "schemas" / "inference" / "responses.yaml")
    integration = load(HERE / "schemas" / "integrations" / "openai" / "responses.yaml")
    problems = []

    component = inference.get("AccessPrograms") or {}
    problems += cyber_problems("responses.yaml", component)
    if component.get("additionalProperties") is not True:
        problems.append("responses.yaml AccessPrograms must set additionalProperties: true (unknown members are forwarded to OpenAI)")
    if "forward" not in (component.get("description") or ""):
        problems.append("responses.yaml AccessPrograms description must say unknown members are forwarded")

    source_refs = [
        ("responses.yaml ResponsesRequest", inference.get("ResponsesRequest"), "#/AccessPrograms"),
        ("responses.yaml ResponsesResponse", inference.get("ResponsesResponse"), "#/AccessPrograms"),
        ("integrations/openai/responses.yaml OpenAIResponsesRequest", integration.get("OpenAIResponsesRequest"), "../../inference/responses.yaml#/AccessPrograms"),
    ]
    for name, schema, want in source_refs:
        got = ((schema or {}).get("properties") or {}).get("access_programs", {}).get("$ref")
        if got != want:
            problems.append(f"{name}.access_programs $ref is {got}, want {want}")

    for bundle_name in ("openapi.json", "openapi-oss.json"):
        schemas = json.loads((HERE / bundle_name).read_text(encoding="utf-8"))["components"]["schemas"]
        bundled = schemas.get("AccessPrograms") or {}
        problems += cyber_problems(bundle_name, bundled)
        if bundled.get("properties") != component.get("properties") or bundled.get("additionalProperties") is not True:
            problems.append(f"{bundle_name} AccessPrograms drifted from responses.yaml: {bundled}")
        for owner in ("ResponsesRequest", "ResponsesResponse", "OpenAIResponsesRequest"):
            got = ((schemas.get(owner) or {}).get("properties") or {}).get("access_programs", {}).get("$ref")
            if got != "#/components/schemas/AccessPrograms":
                problems.append(f"{bundle_name} {owner}.access_programs $ref is {got}")
    assert not problems, "access_programs contract drift:\n    " + "\n    ".join(problems)


def test_users_service_account_contract():
    """Creating a user requires an email unless is_service_account is true, which refuses one; the
    list filters by user_type, role_id, team_id and business_unit_id; a user carries is_service_account."""
    try:
        import jsonschema
    except ImportError as exc:
        raise AssertionError("needs the jsonschema package: pip install jsonschema") from exc

    schemas = load(HERE / "schemas" / "management" / "users.yaml")
    validator = jsonschema.Draft202012Validator(schemas["CreateUserRequest"])
    cases = [
        ("human with email", {"name": "Alice", "email": "alice@example.com"}, True),
        ("human without email", {"name": "Alice"}, False),
        ("explicit human without email", {"name": "Alice", "is_service_account": False}, False),
        ("explicit human with email", {"name": "Alice", "email": "alice@example.com", "is_service_account": False}, True),
        ("service account without email", {"name": "Bot", "is_service_account": True}, True),
        ("service account with email", {"name": "Bot", "is_service_account": True, "email": "bot@example.com"}, False),
        ("service account with a role", {"name": "Bot", "is_service_account": True, "role_id": 2}, True),
        ("no name", {"email": "alice@example.com"}, False),
    ]
    problems = [
        f"{name}: OpenAPI says {'valid' if validator.is_valid(body) else 'invalid'}, server says {'valid' if want else 'invalid'}"
        for name, body, want in cases
        if validator.is_valid(body) != want
    ]
    if schemas["UserObject"]["properties"].get("is_service_account", {}).get("type") != "boolean":
        problems.append("UserObject.is_service_account is not a boolean property")

    params = {p["name"]: p for p in load(PATHS_DIR / "users.yaml")["users"]["get"]["parameters"]}
    for name in ("user_type", "role_id", "team_id", "business_unit_id"):
        if params.get(name, {}).get("in") != "query":
            problems.append(f"listUsers has no {name} query parameter")
    user_type = params.get("user_type", {}).get("schema", {})
    if user_type.get("enum") != ["all", "human", "service_account"] or user_type.get("default") != "all":
        problems.append(f"listUsers user_type is {user_type}")
    # role_id also takes the words none and all, so it cannot be an integer.
    role_id = params.get("role_id", {}).get("schema", {})
    if role_id.get("type") != "string" or role_id.get("default") != "all":
        problems.append(f"listUsers role_id is {role_id}")
    assert not problems, "users service account contract drift:\n    " + "\n    ".join(problems)


def test_key_eval_concurrency_is_a_nullable_integer_in_31_form():
    """Key.eval_concurrency and TableKey.eval_concurrency accept null (an update clears the stored
    cap with it). The bundles are OpenAPI 3.1, where `nullable` is ignored, so null must be in the
    type list itself. Both write paths refuse values outside 1..256, so both schemas carry the bounds."""
    sources = {
        "providers.yaml Key": load(HERE / "schemas" / "management" / "providers.yaml")["Key"]["properties"]["eval_concurrency"],
        "governance.yaml TableKey": load(HERE / "schemas" / "management" / "governance.yaml")["TableKey"]["properties"]["eval_concurrency"],
    }
    for name in ("openapi.json", "openapi-oss.json"):
        bundle = json.loads((HERE / name).read_text(encoding="utf-8"))
        for schema_name in ("Key", "TableKey"):
            sources[f"{name} {schema_name}"] = bundle["components"]["schemas"][schema_name]["properties"]["eval_concurrency"]
    problems = []
    for where, schema in sources.items():
        types = schema.get("type")
        if not isinstance(types, list) or "integer" not in types or "null" not in types:
            problems.append(f"{where}: type is {types!r}, want a list holding integer and null")
        if "nullable" in schema:
            problems.append(f"{where}: carries nullable, which 3.1 ignores")
        if schema.get("minimum") != 1 or schema.get("maximum") != 256:
            problems.append(f"{where}: bounds are {schema.get('minimum')}..{schema.get('maximum')}, want 1..256")
    assert not problems, "Key.eval_concurrency drift:\n    " + "\n    ".join(problems)


def _evals_bundle_schemas(bundle):
    """The evals request schemas as inlined in a bundle: the create body, the update body, and the
    entry-level Criterion the create body's config carries."""
    evaluators = bundle["paths"]["/api/evals/evaluators"]["post"]["requestBody"]["content"]["application/json"]["schema"]
    update = bundle["paths"]["/api/evals/evaluators/{id}"]["put"]["requestBody"]["content"]["application/json"]["schema"]
    criterion = evaluators["properties"]["config"]["properties"]["pass_criteria"]["properties"]["entry_level"]
    return criterion, evaluators, update


def test_evals_criterion_models_the_server_validation():
    """validateCriterion takes a number for the ordering operators, a string, number or boolean for
    = and != at entry level, and a non-empty string list for `is one of`. The entry name must be
    `score` (an empty name is filled with it)."""
    want = {
        (">", "<", ">=", "<="): {"type": "number"},
        ("=", "!="): {"type": ["string", "number", "boolean"]},
        ("is one of",): {"type": "array", "items": {"type": "string"}, "minItems": 1},
    }
    sources = {"evals.yaml Criterion": load(HERE / "schemas" / "management" / "evals.yaml")["Criterion"]}
    for name in ("openapi.json", "openapi-oss.json"):
        bundle = json.loads((HERE / name).read_text(encoding="utf-8"))
        sources[f"{name} Criterion"] = _evals_bundle_schemas(bundle)[0]
    problems = []
    for where, schema in sources.items():
        enum = (schema.get("properties", {}).get("name") or {}).get("enum")
        if sorted(enum or []) != sorted(["score", ""]):
            problems.append(f"{where}: name enum is {enum!r}, want [score, '']")
        got = {}
        for cond in schema.get("allOf") or []:
            op = ((cond.get("if") or {}).get("properties") or {}).get("operator") or {}
            ops = tuple(op.get("enum") or ([op["const"]] if "const" in op else []))
            value = ((cond.get("then") or {}).get("properties") or {}).get("value")
            got[ops] = value
        for ops, value in want.items():
            if got.get(ops) != value:
                problems.append(f"{where}: operators {ops} constrain value to {got.get(ops)!r}, want {value!r}")
    assert not problems, "Criterion drift:\n    " + "\n    ".join(problems)


def test_evals_create_requires_config_and_update_does_not():
    """Every type create accepts fails on an empty config, so create requires config. Update keeps
    config optional (an omitted config keeps the stored one)."""
    create = {"evals.yaml": load(HERE / "schemas" / "management" / "evals.yaml")["CreateEvaluatorRequest"]}
    update = {"evals.yaml": load(HERE / "schemas" / "management" / "evals.yaml")["UpdateEvaluatorRequest"]}
    for name in ("openapi.json", "openapi-oss.json"):
        bundle = json.loads((HERE / name).read_text(encoding="utf-8"))
        _, create[name], update[name] = _evals_bundle_schemas(bundle)
    problems = []
    for where, schema in create.items():
        if sorted(schema.get("required") or []) != ["config", "name", "type"]:
            problems.append(f"{where} create: required is {schema.get('required')!r}, want [name, type, config]")
    for where, schema in update.items():
        if "config" in (schema.get("required") or []):
            problems.append(f"{where} update: requires config")
    assert not problems, "evaluator request drift:\n    " + "\n    ".join(problems)


def _request_schemas(source_file, source_name, path, method):
    """A request body schema in its source file and as inlined in both bundles."""
    out = {f"{source_file} {source_name}": load(HERE / "schemas" / "management" / source_file)[source_name]}
    for name in ("openapi.json", "openapi-oss.json"):
        bundle = json.loads((HERE / name).read_text(encoding="utf-8"))
        out[name] = bundle["paths"][path][method]["requestBody"]["content"]["application/json"]["schema"]
    return out


def test_commit_session_request_refuses_empty_values():
    """commitSession answers 400 to an empty commit_message and to an empty message_indices list
    (it selects nothing), so the schema refuses both."""
    problems = []
    for where, schema in _request_schemas("prompts.yaml", "CommitSessionRequest", "/api/prompt-repo/sessions/{id}/commit", "post").items():
        props = schema.get("properties") or {}
        if (props.get("commit_message") or {}).get("minLength") != 1:
            problems.append(f"{where}: commit_message minLength is {(props.get('commit_message') or {}).get('minLength')!r}, want 1")
        if (props.get("message_indices") or {}).get("minItems") != 1:
            problems.append(f"{where}: message_indices minItems is {(props.get('message_indices') or {}).get('minItems')!r}, want 1")
    assert not problems, "CommitSessionRequest drift:\n    " + "\n    ".join(problems)


def test_evals_validate_request_needs_type_or_evaluator_id():
    """With evaluator_id the handler uses the saved evaluator's type when type is empty, so type is
    required only without evaluator_id."""
    problems = []
    for where, schema in _request_schemas("evals.yaml", "ValidateRequest", "/api/evals/evaluators/validate", "post").items():
        if schema.get("required"):
            problems.append(f"{where}: top-level required is {schema.get('required')!r}, want none")
        branches = sorted(tuple(branch.get("required") or []) for branch in schema.get("anyOf") or [])
        if branches != [("evaluator_id",), ("type",)]:
            problems.append(f"{where}: anyOf requires {branches!r}, want [type] or [evaluator_id]")
    assert not problems, "ValidateRequest drift:\n    " + "\n    ".join(problems)


def test_run_comparison_accepts_missing_entry():
    """A compared row holds one entry per run, null for a run without the row. The bundles are
    OpenAPI 3.1, where `nullable` is ignored, so the items schema must be an anyOf of the RunEntry
    ref and a `type: null` branch."""
    sources = {"evalsruns.yaml RunComparedRow": load(HERE / "schemas" / "management" / "evalsruns.yaml")["RunComparedRow"]["properties"]["entries"]["items"]}
    for name in ("openapi.json", "openapi-oss.json"):
        bundle = json.loads((HERE / name).read_text(encoding="utf-8"))
        schema = bundle["paths"]["/api/evals/runs/compare"]["get"]["responses"]["200"]["content"]["application/json"]["schema"]
        sources[f"{name} compare rows"] = schema["properties"]["rows"]["items"]["properties"]["entries"]["items"]
    problems = []
    for where, items in sources.items():
        branches = items.get("anyOf")
        if not isinstance(branches, list):
            problems.append(f"{where}: items has no anyOf: {items!r}")
            continue
        if not any(isinstance(b, dict) and str(b.get("$ref", "")).endswith("RunEntry") for b in branches):
            problems.append(f"{where}: no RunEntry ref branch")
        if not any(isinstance(b, dict) and b.get("type") == "null" for b in branches):
            problems.append(f"{where}: no type null branch")
        if "nullable" in items:
            problems.append(f"{where}: carries nullable, which 3.1 ignores")
    assert not problems, "RunComparedRow.entries drift:\n    " + "\n    ".join(problems)


def test_bundled_internal_refs_point_into_components():
    """Every internal $ref in a bundle names a registered component. A schema that refers to
    itself by its fragment name (`#/RunEntry`) bundles to a pointer that resolves nowhere unless
    the schema is registered under components."""

    def walk(node, where, problems):
        if isinstance(node, dict):
            ref = node.get("$ref")
            if isinstance(ref, str) and ref.startswith("#/") and not ref.startswith("#/components/"):
                problems.append(f"{where}: {ref}")
            for key, value in node.items():
                walk(value, f"{where}/{key}", problems)
        elif isinstance(node, list):
            for i, value in enumerate(node):
                walk(value, f"{where}/{i}", problems)

    problems = []
    for name in ("openapi.json", "openapi-oss.json"):
        walk(json.loads((HERE / name).read_text(encoding="utf-8")), name, problems)
    assert not problems, "internal refs outside #/components/:\n    " + "\n    ".join(problems[:20])


def _bundle_operations(bundle, wanted):
    """The operations named in wanted, keyed by operationId, from a bundle's paths."""
    found = {}
    for item in bundle["paths"].values():
        for op in item.values():
            if isinstance(op, dict) and op.get("operationId") in wanted:
                found[op["operationId"]] = op
    return found


def _evals_ops_sources(wanted):
    """The named operations from the evals path sources and both bundles, keyed by where."""
    sources = {}
    for fname in ("evalsruns.yaml", "evalsdatasets.yaml"):
        doc = load(HERE / "paths" / "management" / fname)
        for item in doc.values():
            if not isinstance(item, dict):
                continue
            for op in item.values():
                if isinstance(op, dict) and op.get("operationId") in wanted:
                    sources[f"{fname} {op['operationId']}"] = op
    for name in ("openapi.json", "openapi-oss.json"):
        bundle = json.loads((HERE / name).read_text(encoding="utf-8"))
        for op_id, op in _bundle_operations(bundle, wanted).items():
            sources[f"{name} {op_id}"] = op
    return sources


def test_evals_operations_declare_their_error_statuses():
    """deleteEvalDataset answers 409 for a dataset a test run reads (ErrEvalDatasetHasRuns).
    createEvalRun, rerunEvalRun and addEvalRunEvaluators answer 422 when no runner is configured
    (runs.ErrNoRunner), and createEvalRun answers 404 for a dataset deleted during the create."""
    want = {
        "deleteEvalDataset": {"409"},
        "createEvalRun": {"404", "422"},
        "rerunEvalRun": {"422"},
        "addEvalRunEvaluators": {"422"},
    }
    sources = _evals_ops_sources(set(want))
    problems = []
    for op_id in want:
        for where in ("openapi.json", "openapi-oss.json"):
            if f"{where} {op_id}" not in sources:
                problems.append(f"{where}: {op_id} missing")
    for where, op in sources.items():
        op_id = where.split(" ")[1]
        missing = sorted(want[op_id] - set(op.get("responses") or {}))
        if missing:
            problems.append(f"{where}: does not declare {missing}")
    assert not problems, "evals error status drift:\n    " + "\n    ".join(problems)


def _create_run_target(schema):
    """The target schema of a createEvalRun body, or None. In the source it is a $ref to
    RunCreateTarget, which is read from the schemas file."""
    target = (schema.get("properties") or {}).get("target")
    if isinstance(target, dict) and target.get("$ref") == "#/RunCreateTarget":
        return load(HERE / "schemas" / "management" / "evalsruns.yaml")["RunCreateTarget"]
    return target


def _target_requirements(target):
    got = {}
    for cond in (target or {}).get("allOf") or []:
        kind = (((cond.get("if") or {}).get("properties") or {}).get("type") or {}).get("const")
        got[kind] = sorted((cond.get("then") or {}).get("required") or [])
    return got


def test_create_run_body_requires_the_target_fields():
    """resolveTarget refuses a model target without provider and model, a prompt target without
    prompt_id, and an http target without http. createEvalRun's body says so; validateEvalRun keeps
    taking an incomplete draft."""
    want = {"model": ["model", "provider"], "prompt": ["prompt_id"], "http": ["http"]}
    create = {"evalsruns.yaml RunCreateInput": load(HERE / "schemas" / "management" / "evalsruns.yaml")["RunCreateInput"]}
    validate = {}
    for name in ("openapi.json", "openapi-oss.json"):
        bundle = json.loads((HERE / name).read_text(encoding="utf-8"))
        ops = _bundle_operations(bundle, {"createEvalRun", "validateEvalRun"})
        create[name] = ops["createEvalRun"]["requestBody"]["content"]["application/json"]["schema"]
        validate[name] = ops["validateEvalRun"]["requestBody"]["content"]["application/json"]["schema"]
    problems = []
    for where, schema in create.items():
        got = _target_requirements(_create_run_target(schema))
        for kind, fields in want.items():
            if got.get(kind) != fields:
                problems.append(f"{where}: a {kind} target requires {got.get(kind)!r}, want {fields!r}")
    for where, schema in validate.items():
        if "if" in json.dumps(schema):
            problems.append(f"{where}: validateEvalRun body carries target conditionals")
    # validateEvalRun reports each missing field as a problem in a 200 valid: false, so its
    # body requires nothing; createEvalRun refuses a run without the four.
    want_required = ["dataset_id", "evaluators", "name", "target"]
    validate["evalsruns.yaml RunInput"] = load(HERE / "schemas" / "management" / "evalsruns.yaml")["RunInput"]
    for where, schema in validate.items():
        if schema.get("required"):
            problems.append(f"{where}: validateEvalRun body requires {schema.get('required')!r}")
    for where, schema in create.items():
        required = set(schema.get("required") or [])
        if sorted(required) != want_required:
            problems.append(f"{where}: createEvalRun body requires {sorted(required)!r}, want {want_required!r}")
    # A target without a type is a problem in validateEvalRun's 200 valid: false (resolveTarget),
    # so RunTarget requires nothing and validateEvalRun accepts {"target":{}}; createEvalRun's
    # target requires type next to its conditionals.
    run_target = load(HERE / "schemas" / "management" / "evalsruns.yaml")["RunTarget"]
    if run_target.get("required"):
        problems.append(f"evalsruns.yaml RunTarget requires {run_target.get('required')!r}")
    for where, schema in validate.items():
        target = (schema.get("properties") or {}).get("target") or {}
        if target.get("required"):
            problems.append(f"{where}: validateEvalRun target requires {target.get('required')!r}")
    for where, schema in create.items():
        target = _create_run_target(schema) or {}
        if sorted(target.get("required") or []) != ["type"]:
            problems.append(f"{where}: createEvalRun target requires {target.get('required')!r}, want ['type']")
    assert not problems, "createEvalRun target drift:\n    " + "\n    ".join(problems)


def test_run_version_numbers_are_not_negative():
    """Create refuses a negative prompt_version, evaluator version or dataset_version, and a
    stored run's prompt_version is never negative. validateEvalRun takes a negative
    dataset_version or prompt_version and reports it as a problem in a 200 valid: false, so its
    body sets no minimum on either."""
    doc = load(HERE / "schemas" / "management" / "evalsruns.yaml")
    sources = {
        "evalsruns.yaml RunTarget.prompt_version": doc["RunTarget"]["properties"]["prompt_version"],
        "evalsruns.yaml RunCreateTarget.prompt_version": doc["RunCreateTarget"]["properties"]["prompt_version"],
        "evalsruns.yaml RunEvaluatorRef.version": doc["RunEvaluatorRef"]["properties"]["version"],
        "evalsruns.yaml RunCreateInput.dataset_version": doc["RunCreateInput"]["properties"]["dataset_version"],
    }
    drafts = {
        "evalsruns.yaml RunInput.dataset_version": doc["RunInput"]["properties"]["dataset_version"],
        "evalsruns.yaml RunDraftTarget.prompt_version": doc["RunDraftTarget"]["properties"]["prompt_version"],
    }
    for name in ("openapi.json", "openapi-oss.json"):
        bundle = json.loads((HERE / name).read_text(encoding="utf-8"))
        ops = _bundle_operations(bundle, {"createEvalRun", "validateEvalRun"})
        props = ops["createEvalRun"]["requestBody"]["content"]["application/json"]["schema"]["properties"]
        sources[f"{name} prompt_version"] = props["target"]["properties"]["prompt_version"]
        sources[f"{name} evaluator version"] = props["evaluators"]["items"]["properties"]["version"]
        sources[f"{name} dataset_version"] = props["dataset_version"]
        draft = ops["validateEvalRun"]["requestBody"]["content"]["application/json"]["schema"]["properties"]
        drafts[f"{name} validate dataset_version"] = draft["dataset_version"]
        drafts[f"{name} validate prompt_version"] = draft["target"]["properties"]["prompt_version"]
    problems = [f"{where}: minimum is {s.get('minimum')!r}, want 0" for where, s in sources.items() if s.get("minimum") != 0]
    problems += [f"{where}: minimum is {s.get('minimum')!r}, want none" for where, s in drafts.items() if "minimum" in s]
    assert not problems, "run version bounds drift:\n    " + "\n    ".join(problems)


def _run_body_validators(op_ids):
    """jsonschema validators for the request bodies of op_ids, from both bundles."""
    import jsonschema

    validators = {}
    for name in ("openapi.json", "openapi-oss.json"):
        bundle = json.loads((HERE / name).read_text(encoding="utf-8"))
        for op_id, op in _bundle_operations(bundle, set(op_ids)).items():
            schema = op["requestBody"]["content"]["application/json"]["schema"]
            validators[f"{name} {op_id}"] = jsonschema.Draft202012Validator(schema)
    return validators


def test_run_bodies_check_what_the_handlers_check():
    """The create, validate and update handlers refuse unknown keys (400). validateEvalRun takes a
    draft the service reports on (a negative version, an unsupported target type) in a 200
    valid: false; createEvalRun refuses it. An HTTP target needs method, url and
    output_mapping.score to start (APIConfig.Validate)."""
    validators = _run_body_validators({"createEvalRun", "validateEvalRun", "updateEvalRun"})
    http = {"method": "POST", "url": "https://example.com", "output_mapping": {"score": "$.score"}}
    base = {"name": "r", "dataset_id": "d", "evaluators": [{"id": "e"}]}
    cases = {
        "validateEvalRun": [
            ({"dataset_id": "d", "dataset_version": -1}, True),
            ({"target": {"type": "prompt", "prompt_id": "p", "prompt_version": -1}}, True),
            ({"target": {"type": "other"}}, True),
            ({"target": {"type": "http", "http": {}}}, True),
            ({"dataset_id": "d", "splitId": "s"}, False),
        ],
        "createEvalRun": [
            ({**base, "target": {"type": "dataset"}}, True),
            ({**base, "target": {"type": "http", "http": http}}, True),
            ({**base, "target": {"type": "http", "http": {}}}, False),
            ({**base, "target": {"type": "http", "http": {"method": "POST", "url": "https://example.com", "output_mapping": {}}}}, False),
            ({**base, "target": {"type": "dataset"}, "dataset_version": -1}, False),
            ({**base, "target": {"type": "prompt", "prompt_id": "p", "prompt_version": -1}}, False),
            ({**base, "target": {"type": "other"}}, False),
            ({**base, "target": {"type": "model", "provider": "openai", "model": "m", "params": {"min_p": 0.1}}}, True),
            ({**base, "target": {"type": "dataset"}, "splitId": "s"}, False),
        ],
        "updateEvalRun": [
            ({"name": "renamed", "tags": ["keep"]}, True),
            ({"name": "renamed", "taags": ["keep"]}, False),
        ],
    }
    problems = []
    for where, validator in validators.items():
        for body, want in cases[where.split(" ")[1]]:
            if validator.is_valid(body) != want:
                problems.append(f"{where}: {body!r} {'refused' if want else 'accepted'}, want {'accepted' if want else 'refused'}")
    assert len(validators) == 6, f"missing operations: {sorted(validators)}"
    assert not problems, "run request body drift:\n    " + "\n    ".join(problems)


def test_create_run_body_defines_each_property_once():
    """The MCP tool builder keeps only the last definition of each property of an allOf
    (framework/openapimcp/schema.go mergeAllOf). createEvalRun's body is one object, so its
    tool declares the target's type, provider and model and the evaluators' item shape."""
    problems = []
    for name in ("openapi.json", "openapi-oss.json"):
        bundle = json.loads((HERE / name).read_text(encoding="utf-8"))
        body = _bundle_operations(bundle, {"createEvalRun"})["createEvalRun"]["requestBody"]["content"]["application/json"]["schema"]
        if "allOf" in body:
            problems.append(f"{name}: createEvalRun body is an allOf")
        props = body.get("properties") or {}
        target = (props.get("target") or {}).get("properties") or {}
        for field in ("type", "provider", "model"):
            if field not in target:
                problems.append(f"{name}: createEvalRun target does not declare {field}")
        if "id" not in (((props.get("evaluators") or {}).get("items") or {}).get("properties") or {}):
            problems.append(f"{name}: createEvalRun evaluators items do not declare id")
    assert not problems, "createEvalRun body shape drift:\n    " + "\n    ".join(problems)


def test_rerun_requires_a_selector():
    """Rerun answers 400 to a request with neither a scope nor a nonempty entry_ids list, so the
    schema refuses {} and {"entry_ids": []}."""
    try:
        import jsonschema
    except ImportError as exc:
        raise AssertionError("needs the jsonschema package: pip install jsonschema") from exc
    sources = {"evalsruns.yaml RunRerunRequest": load(HERE / "schemas" / "management" / "evalsruns.yaml")["RunRerunRequest"]}
    for name in ("openapi.json", "openapi-oss.json"):
        bundle = json.loads((HERE / name).read_text(encoding="utf-8"))
        op = _bundle_operations(bundle, {"rerunEvalRun"})["rerunEvalRun"]
        sources[name] = op["requestBody"]["content"]["application/json"]["schema"]
    cases = [
        ({}, False),
        ({"entry_ids": []}, False),
        ({"scope": "failed"}, True),
        ({"entry_ids": ["e1"]}, True),
        ({"scope": "all", "entry_ids": ["e1"]}, True),
        ({"scope": "all"}, True),
        ({"scope": "selected"}, False),
        ({"scope": "selected", "entry_ids": ["e1"]}, True),
    ]
    problems = []
    for where, schema in sources.items():
        validator = jsonschema.Draft202012Validator(schema)
        for body, want in cases:
            if validator.is_valid(body) != want:
                problems.append(f"{where}: {body!r} {'refused' if want else 'accepted'}, want {'accepted' if want else 'refused'}")
    assert not problems, "RunRerunRequest drift:\n    " + "\n    ".join(problems)


def test_evals_operation_tags_are_declared():
    """Every tag an /api/evals operation uses is declared in the root tags list, in the source and
    both bundles. Older tags elsewhere in the spec predate this check and are not covered."""
    def used_tags(document_paths, resolve):
        tags = set()
        for path, item in (document_paths or {}).items():
            if not path.startswith("/api/evals"):
                continue
            item = resolve(item)
            if not isinstance(item, dict):
                continue
            for op in item.values():
                if isinstance(op, dict):
                    tags.update(op.get("tags") or [])
        return tags

    def resolve_source(item):
        ref = item.get("$ref") if isinstance(item, dict) else None
        if not ref:
            return item
        match = REF_RE.fullmatch(ref.strip())
        if not match:
            return item
        doc = load(PATHS_DIR / f"{match.group(1)}.yaml")
        return resolve_pointer(doc, pointer_tokens(match.group(2)))

    sources = {"openapi.yaml": (spec, resolve_source)}
    for name in ("openapi.json", "openapi-oss.json"):
        sources[name] = (json.loads((HERE / name).read_text(encoding="utf-8")), lambda item: item)
    problems = []
    for where, (document, resolve) in sources.items():
        declared = {t.get("name") for t in document.get("tags") or []}
        missing = sorted(used_tags(document.get("paths"), resolve) - declared)
        if missing:
            problems.append(f"{where}: undeclared tags {missing!r}")
    assert not problems, "tag drift:\n    " + "\n    ".join(problems)


def _evals_validators():
    """Validators for the evals operation schemas as inlined in each bundle, keyed by bundle name
    and then by a short label: request bodies by operation, and responses by operation and status."""
    try:
        import jsonschema
    except ImportError as exc:
        raise AssertionError("needs the jsonschema package: pip install jsonschema") from exc

    def body(op):
        return op["requestBody"]["content"]["application/json"]["schema"]

    def response(op, status):
        return op["responses"][status]["content"]["application/json"]["schema"]

    out = {}
    for name in ("openapi.json", "openapi-oss.json"):
        p = json.loads((HERE / name).read_text(encoding="utf-8"))["paths"]
        schemas = {
            "create": body(p["/api/evals/evaluators"]["post"]),
            "update": body(p["/api/evals/evaluators/{id}"]["put"]),
            "duplicate": body(p["/api/evals/evaluators/{id}/duplicate"]["post"]),
            "validate": body(p["/api/evals/evaluators/validate"]["post"]),
            "validate 200": response(p["/api/evals/evaluators/validate"]["post"], "200"),
            "install": body(p["/api/evals/catalog/{key}/install"]["post"]),
            "execute 200": response(p["/api/evals/evaluators/{id}/execute"]["post"], "200"),
            "execute 202": response(p["/api/evals/evaluators/{id}/execute"]["post"], "202"),
            "draft 200": response(p["/api/evals/evaluators/execute"]["post"], "200"),
            "draft 202": response(p["/api/evals/evaluators/execute"]["post"], "202"),
            "get execution 200": response(p["/api/evals/executions/{id}"]["get"], "200"),
        }
        out[name] = {label: jsonschema.Draft202012Validator(schema) for label, schema in schemas.items()}
    return out


def _check_cases(cases):
    """Runs (label, body, want) cases against every bundle and returns the mismatches."""
    problems = []
    for bundle, validators in _evals_validators().items():
        for schema, label, body, want in cases:
            if validators[schema].is_valid(body) != want:
                problems.append(f"{bundle} {schema}: {label} is {'refused' if want else 'accepted'}, want {'accepted' if want else 'refused'}")
    return problems


def test_evals_request_bodies_refuse_unknown_fields():
    """The handlers ignore fields they do not know, so a misspelt field reads as omitted: on update
    that clears the stored tags, and on duplicate it names the copy by default. The fixed request
    objects are closed; config and the variable maps stay open."""
    cases = [
        ("update", "a misspelt tags", {"tag": ["a"]}, False),
        ("update", "tags", {"tags": ["a"]}, True),
        ("update", "a config with its own fields", {"config": {"instructions": "x", "anything": 1}}, True),
        ("duplicate", "a misspelt name", {"nmae": "Custom copy"}, False),
        ("duplicate", "a name", {"name": "Custom copy"}, True),
        ("duplicate", "an empty body", {}, True),
    ]
    problems = _check_cases(cases)
    assert not problems, "evals request drift:\n    " + "\n    ".join(problems)


def test_evals_create_models_the_server_validation():
    """Create trims the name and refuses a blank one, and each type refuses a config without its
    required fields, so the schema does too."""
    ai = {"instructions": "Grade it", "grading_style": "yes_no", "provider": "openai", "model": "gpt-4o-mini"}
    cases = [
        ("create", "a blank name", {"name": "   ", "type": "human", "config": {"evaluation_type": "yes_no"}}, False),
        ("create", "a padded name", {"name": " Reviewer ", "type": "human", "config": {"evaluation_type": "yes_no"}}, True),
        ("create", "an empty AI config", {"name": "Quality", "type": "ai", "config": {}}, False),
        ("create", "a complete AI config", {"name": "Quality", "type": "ai", "config": ai}, True),
        ("create", "a programmatic config without code", {"name": "Q", "type": "programmatic", "config": {"response_type": "yes_no"}}, False),
        ("create", "an API config without a url", {"name": "Q", "type": "api", "config": {"method": "POST", "output_mapping": {"score": "s"}}}, False),
        ("create", "a human config without an evaluation type", {"name": "Q", "type": "human", "config": {}}, False),
        ("create", "an entry rule with an operator and no value", {"name": "Q", "type": "ai", "config": {**ai, "pass_criteria": {"entry_level": {"operator": ">="}}}}, False),
        ("create", "an entry rule with a value and no operator", {"name": "Q", "type": "ai", "config": {**ai, "pass_criteria": {"entry_level": {"value": 1}}}}, False),
        ("create", "an entry rule with only a name", {"name": "Q", "type": "ai", "config": {**ai, "pass_criteria": {"entry_level": {"name": "score"}}}}, True),
        ("create", "a run rule with a name only", {"name": "Q", "type": "ai", "config": {**ai, "pass_criteria": {"run_level": {"name": "mean_score"}}}}, False),
        ("create", "a run rule without its value", {"name": "Q", "type": "ai", "config": {**ai, "pass_criteria": {"run_level": {"name": "mean_score", "operator": ">="}}}}, False),
        ("create", "empty rules", {"name": "Q", "type": "ai", "config": {**ai, "pass_criteria": {"entry_level": {}, "run_level": {}}}}, True),
        ("create", "a complete run rule at zero", {"name": "Q", "type": "ai", "config": {**ai, "pass_criteria": {"run_level": {"name": "queries_passed", "operator": ">=", "value": 0}}}}, True),
    ]
    problems = _check_cases(cases)
    assert not problems, "CreateEvaluatorRequest drift:\n    " + "\n    ".join(problems)


def test_evals_validate_takes_what_it_reports_on():
    """Validate answers valid:false for a config that would not save, so its body takes any config
    object. A nonempty evaluator_id stands in for type; an empty one does not. Its answer always
    carries valid."""
    cases = [
        ("validate", "a string threshold", {"type": "ai", "config": {"pass_criteria": {"entry_level": {"operator": ">=", "value": "0.8"}}}}, True),
        ("validate", "a saved evaluator without type", {"evaluator_id": "ev-1", "config": {}}, True),
        ("validate", "an empty evaluator_id without type", {"evaluator_id": "", "config": {}}, False),
        ("validate", "no type and no evaluator_id", {"config": {}}, False),
        ("validate 200", "an answer without valid", {"error": "instructions is required", "variables": []}, False),
        ("validate 200", "an invalid answer", {"valid": False, "error": "instructions is required", "variables": []}, True),
    ]
    problems = _check_cases(cases)
    assert not problems, "ValidateRequest drift:\n    " + "\n    ".join(problems)


def test_evals_execution_responses_match_the_handler():
    """Execute answers 200 only with a result and 202 without one, and both carry the execution ID to
    poll. A result always has a score, and pass only on an ok score. GET returns an execution in any
    state."""
    ok = {"status": "ok", "bool": True}
    done = {"id": "x", "status": "completed", "result": {"score": ok, "pass": True, "latency_ms": 3}}
    cases = []
    for op in ("execute", "draft"):
        cases += [
            (f"{op} 200", "a completed execution", {"execution": done}, True),
            (f"{op} 200", "an execution without a result", {"execution": {"id": "x", "status": "queued"}}, False),
            (f"{op} 202", "an accepted execution", {"execution": {"id": "x", "status": "queued"}}, True),
            (f"{op} 202", "an execution without an ID", {"execution": {"status": "queued"}}, False),
            (f"{op} 202", "an execution with its result", {"execution": done}, False),
        ]
    cases += [
        ("get execution 200", "a queued execution", {"execution": {"id": "x", "status": "queued"}}, True),
        ("get execution 200", "a result without a score", {"execution": {"id": "x", "status": "completed", "result": {"latency_ms": 3}}}, False),
        ("get execution 200", "pass on an na score", {"execution": {"id": "x", "status": "completed", "result": {"score": {"status": "na"}, "pass": True}}}, False),
        ("get execution 200", "pass false on an ok score", {"execution": {"id": "x", "status": "completed", "result": {"score": ok, "pass": False}}}, True),
        ("get execution 200", "an ok score without pass", {"execution": {"id": "x", "status": "completed", "result": {"score": ok}}}, True),
    ]
    problems = _check_cases(cases)
    assert not problems, "execution response drift:\n    " + "\n    ".join(problems)


def test_evals_install_override_rules_are_complete():
    """InstallConfig fills no default into an override, so each rule needs its name, operator and
    value."""
    entry = {"name": "score", "operator": ">=", "value": 0.5}
    run = {"name": "mean_score", "operator": ">=", "value": 0.5}
    cases = [
        ("install", "an entry rule without its value", {"pass_criteria": {"entry_level": {"name": "score", "operator": ">="}, "run_level": run}}, False),
        ("install", "an empty run rule", {"pass_criteria": {"entry_level": entry, "run_level": {}}}, False),
        ("install", "complete rules", {"pass_criteria": {"entry_level": entry, "run_level": run}}, True),
        ("install", "no override", {}, True),
        ("install", "a misspelt field", {"modle": "gpt-4o"}, False),
    ]
    problems = _check_cases(cases)
    assert not problems, "InstallRequest drift:\n    " + "\n    ".join(problems)


def test_key_use_for_evals_accepts_null():
    """A key update applies an explicit null for use_for_evals as a reset, apart from omitting it, so
    the Key schema takes null as well as a boolean."""
    sources = {"providers.yaml Key": load(HERE / "schemas" / "management" / "providers.yaml")["Key"]["properties"]["use_for_evals"]}
    for name in ("openapi.json", "openapi-oss.json"):
        bundle = json.loads((HERE / name).read_text(encoding="utf-8"))
        sources[f"{name} Key"] = bundle["components"]["schemas"]["Key"]["properties"]["use_for_evals"]
    problems = []
    for where, schema in sources.items():
        types = schema.get("type")
        if not isinstance(types, list) or sorted(types) != ["boolean", "null"]:
            problems.append(f"{where}: type is {types!r}, want [boolean, null]")
    assert not problems, "Key.use_for_evals drift:\n    " + "\n    ".join(problems)


check("legacy aliases are mounted and their successors documented", test_legacy_aliases_mount_legacy_fragments)
check("secret-capable values accept bare strings (EnvVar oneOf)", test_secret_capable_values_accept_bare_strings)
check("vertex aws_workload_identity matches config.schema.json", test_vertex_aws_workload_identity_contract)
check("vk_rotation_cooldown bounds match config.schema.json", test_vk_rotation_cooldown_bounds_match_config_schema)
check("bulk rotate ids schema rejects empty arrays", test_bulk_rotate_ids_requires_min_items)
check("dataset from-logs and from-sessions ids carry 1..500 and 1..100", test_dataset_curation_ids_carry_the_request_bounds)
check("virtual key request contract uses budgets and provider-scoped key_ids", test_virtual_key_request_contract_is_current)
check("virtual key metadata contract: nullable update, reserved keys, no templated filter param", test_virtual_key_metadata_contract)
check("openapi-oss.json is openapi.json without its enterprise-only operations", test_oss_bundle_is_the_full_bundle_without_enterprise_operations)
check("project content-logging descriptions state the header, connector and retention rules", test_project_content_logging_descriptions_state_the_contract)
check("warp credential contract uses api_key_id with no secret field", test_warp_credential_contract_is_current)
check("warp config input models its embedding contract", test_warp_config_input_models_the_embedding_contract)
check("warp chat response contract matches the agent", test_warp_chat_response_contract_is_current)
check("warp unconfigured response satisfies its own schema", test_warp_unconfigured_response_validates)
check("warp config input models its enabled-state contract", test_warp_config_input_models_the_enabled_contract)
check("every operation declares its own security", test_every_operation_declares_security)
check("injected_tools schemas match config.schema.json", test_injected_tools_contract_matches_config_schema)
check("oauth_key_config grant rules match server validation", test_oauth_key_config_contract_matches_server_validation)
check("mcp client_credentials rules match server validation", test_mcp_client_credentials_contract_matches_server_validation)
check("mcp aws_sigv4 rules match server validation", test_mcp_aws_sigv4_contract_matches_server_validation)
check("oauth token_url descriptions state the loopback and URL-part rules", test_oauth_token_url_descriptions_state_the_server_rules)
check("adaptive routing legacy alias declares Link and Warning on every response", test_adaptive_routing_legacy_alias_declares_deprecation_headers_on_every_response)
check("adaptive routing PUT descriptions state that an empty reroute_target is stored as pool", test_adaptive_routing_put_descriptions_state_the_empty_reroute_target)

check("pricing patch OpenAI 12h cache-creation rates are non-negative numbers in source and bundle", test_pricing_patch_above_12hr_fields)
check("clamped list endpoints document limit maximum 100 and default 25", test_clamped_list_endpoints_document_the_page_bounds)
check("genai interactions input types match the decoder", test_genai_interactions_input_types_match_the_decoder)
check("access_programs schema: cyber programs, forwarded unknown members, one component on every Responses body", test_access_programs_contract)
check("users: email required unless is_service_account, list filters by user type, role, team and business unit", test_users_service_account_contract)
check("Key and TableKey eval_concurrency are [integer, null] with bounds 1..256 in source and bundles", test_key_eval_concurrency_is_a_nullable_integer_in_31_form)
check("evals Criterion name enum and per-operator value types match validateCriterion", test_evals_criterion_models_the_server_validation)
check("evals create requires config and update does not", test_evals_create_requires_config_and_update_does_not)
check("CommitSessionRequest refuses an empty commit_message and an empty message_indices", test_commit_session_request_refuses_empty_values)
check("evals ValidateRequest requires type or evaluator_id", test_evals_validate_request_needs_type_or_evaluator_id)
check("bundled internal refs point into #/components/", test_bundled_internal_refs_point_into_components)
check("RunComparedRow entries accept a missing entry as null in 3.1 form", test_run_comparison_accepts_missing_entry)
check("evals operations declare 409, 422 and 404 where the server answers them", test_evals_operations_declare_their_error_statuses)
check("createEvalRun body requires each target type's fields and name, target, dataset_id and evaluators; validateEvalRun requires none", test_create_run_body_requires_the_target_fields)
check("run prompt, evaluator and dataset versions have minimum 0 on create, none on validate", test_run_version_numbers_are_not_negative)
check("RunRerunRequest refuses a body with neither scope nor a nonempty entry_ids", test_rerun_requires_a_selector)
check("run create, validate and update bodies check what the handlers check", test_run_bodies_check_what_the_handlers_check)
check("createEvalRun body defines each property once, for the MCP tool", test_create_run_body_defines_each_property_once)
check("every tag an /api/evals operation uses is declared in the root tags", test_evals_operation_tags_are_declared)
check("evals InstallRequest pass_criteria requires both levels", test_evals_install_pass_criteria_replaces_the_whole_rule_set)
check("evals fixed request bodies refuse unknown fields", test_evals_request_bodies_refuse_unknown_fields)
check("evals create refuses blank names, incomplete configs and partial rules", test_evals_create_models_the_server_validation)
check("evals validate takes any config, needs a nonempty evaluator_id or a type, and answers valid", test_evals_validate_takes_what_it_reports_on)
check("evals execute 200 carries a result, 202 an ID without one; results carry a score", test_evals_execution_responses_match_the_handler)
check("evals install override rules carry name, operator and value", test_evals_install_override_rules_are_complete)
check("Key.use_for_evals accepts null", test_key_use_for_evals_accepts_null)
print(f"\n{passed} passed, {failed} failed")
sys.exit(0 if failed == 0 else 1)
