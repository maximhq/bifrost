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


def test_agent_per_user_oauth_client_metadata_document_rule():
    """use_client_metadata_document refuses only a client_id that is set, as
    core/agent/manager.go checks with SecretVar.IsSet: an empty one passes."""
    import copy

    try:
        import jsonschema
    except ImportError as exc:
        raise AssertionError("needs the jsonschema package: pip install jsonschema") from exc
    agents = load(HERE / "schemas" / "management" / "agents.yaml")
    mcp = load(HERE / "schemas" / "management" / "mcp.yaml")
    common = load(HERE / "schemas" / "management" / "common.yaml")

    def inline(node):
        if isinstance(node, dict):
            ref = node.get("$ref", "")
            if ref.endswith("common.yaml#/EnvVar"):
                return inline(copy.deepcopy(common["EnvVar"]))
            if ref.startswith("./mcp.yaml#/"):
                return inline(copy.deepcopy(mcp[ref.split("#/")[1]]))
            return {key: inline(value) for key, value in node.items()}
        if isinstance(node, list):
            return [inline(value) for value in node]
        return node

    validator = jsonschema.Draft202012Validator(inline(agents["AgentPerUserOAuthConfig"]))
    cases = [
        ("the document alone", {"use_client_metadata_document": True}, True),
        ("the document with an empty client_id", {"use_client_metadata_document": True, "client_id": ""}, True),
        ("the document with an empty client_id object", {"use_client_metadata_document": True, "client_id": {"value": ""}}, True),
        ("the document with a client_id and an empty ref", {"use_client_metadata_document": True, "client_id": {"value": "app", "ref": ""}}, False),
        ("the document with a client_id", {"use_client_metadata_document": True, "client_id": "app"}, False),
        ("the document with a client_id reference", {"use_client_metadata_document": True, "client_id": {"type": "env", "ref": "env.APP_ID"}}, False),
        ("a client_id without the document", {"use_client_metadata_document": False, "client_id": "app"}, True),
    ]
    wrong = [
        f"{name}: OpenAPI says {'valid' if validator.is_valid(body) else 'invalid'}, server says {'valid' if want else 'invalid'}"
        for name, body, want in cases
        if validator.is_valid(body) != want
    ]
    assert not wrong, "AgentPerUserOAuthConfig drifted from the server:\n    " + "\n    ".join(wrong)


def test_agent_requests_match_server_validation():
    """The agent request rules core/agent/manager.go enforces: ValidateCallerBoundAuth refuses
    forward_accepted_credential_overrides_auth true with token_exchange or per_user_oauth runtime
    auth; validatePerUserOAuth skips an empty URL and otherwise requires an absolute HTTP(S) URL
    without user info or fragment; the connect handler treats an empty origin as an omitted one."""
    try:
        import jsonschema
    except ImportError as exc:
        raise AssertionError("needs the jsonschema package: pip install jsonschema") from exc
    agents = load(HERE / "schemas" / "management" / "agents.yaml")
    wrong = []

    def expect(label, schema, body, want):
        got = jsonschema.Draft202012Validator(schema).is_valid(body)
        if got != want:
            wrong.append(f"{label}: OpenAPI says {'valid' if got else 'invalid'}, server says {'valid' if want else 'invalid'}")

    override_cases = [
        ("overrides with per_user_oauth", {"forward_accepted_credential_overrides_auth": True, "runtime_auth": {"type": "per_user_oauth"}}, False),
        ("overrides with token_exchange", {"forward_accepted_credential_overrides_auth": True, "runtime_auth": {"type": "token_exchange"}}, False),
        ("overrides with headers", {"forward_accepted_credential_overrides_auth": True, "runtime_auth": {"type": "headers"}}, True),
        ("overrides without runtime_auth", {"forward_accepted_credential_overrides_auth": True}, True),
        ("false with per_user_oauth", {"forward_accepted_credential_overrides_auth": False, "runtime_auth": {"type": "per_user_oauth"}}, True),
        ("omitted with token_exchange", {"runtime_auth": {"type": "token_exchange"}}, True),
    ]
    for request in ("AgentCreateRequest", "AgentUpdateRequest"):
        rule = agents[request].get("not")
        if rule is None:
            wrong.append(f"{request} has no forward_accepted_credential_overrides_auth rule")
            continue
        for name, body, want in override_cases:
            expect(f"{request} {name}", {"not": rule}, body, want)

    url_cases = [
        ("empty", "", True),
        ("https", "https://as.example.com/token", True),
        ("http with port and query", "http://as.example.com:8080/token?tenant=a", True),
        ("host only", "https://as.example.com", True),
        ("user info", "https://user@as.example.com/token", False),
        ("fragment", "https://as.example.com/token#x", False),
        ("another scheme", "ftp://as.example.com/token", False),
        ("relative", "/token", False),
        ("valid escape in the path", "https://as.example.com/a%2Fb", True),
        ("malformed escape in the path", "https://as.example.com/%zz", False),
        ("escape the server does not check in the query", "https://as.example.com/token?x=%zz", True),
        ("non-numeric port", "https://as.example.com:abc/token", False),
        ("IPv6 host with port", "https://[::1]:8080/token", True),
        ("uppercase scheme", "HTTPS://as.example.com/token", True),
        ("bracketed host that is not IPv6", "https://[abc]/token", False),
        ("IPv6 host with an IPv4 suffix", "https://[::ffff:192.0.2.1]/token", True),
        ("IPv6 host with a zone identifier", "https://[fe80::1%25eth0]/token", True),
        ("escaped separator in a zone identifier", "https://[fe80::1%25eth0%2F]/token", False),
        ("control character in the path", "https://as.example.com/token\x01", False),
        ("control character in the query", "https://as.example.com/token?x=\x7f", False),
    ]
    fields = agents["AgentPerUserOAuthConfig"]["properties"]
    for field in ("authorization_server_metadata_url", "authorize_url", "token_url", "registration_url", "resource"):
        for name, value, want in url_cases:
            expect(f"per_user_oauth.{field} {name}", fields[field], value, want)

    origin = agents["AgentConnectRequest"]["properties"]["origin"]
    for value, want in (("", True), ("home", True), ("elsewhere", False)):
        expect(f"origin {value!r}", origin, value, want)

    assert not wrong, "agent requests drifted from the server:\n    " + "\n    ".join(wrong)


def test_token_exchange_client_ids_must_be_set():
    """TokenExchangeConfig.Validate (core/schemas/tokenexchange.go) refuses an empty client_id
    unless the exchange runs as the SSO application, and an empty resource_client_id for id_jag."""
    import copy

    import jsonschema

    exchange = load(HERE / "schemas" / "management" / "tokenexchange.yaml")
    mcp = load(HERE / "schemas" / "management" / "mcp.yaml")
    common = load(HERE / "schemas" / "management" / "common.yaml")

    def inline(node):
        if isinstance(node, dict):
            ref = node.get("$ref", "")
            if ref.endswith("common.yaml#/EnvVar"):
                return inline(copy.deepcopy(common["EnvVar"]))
            if ref.startswith("./mcp.yaml#/"):
                return inline(copy.deepcopy(mcp[ref.split("#/")[1]]))
            return {key: inline(value) for key, value in node.items()}
        if isinstance(node, list):
            return [inline(value) for value in node]
        return node

    validator = jsonschema.Draft202012Validator(inline(exchange["TokenExchangeConfig"]))
    cases = [
        ("an empty client_id", {"audience": "a", "client_id": ""}, False),
        ("a client_id", {"audience": "a", "client_id": "app"}, True),
        ("a client_id reference", {"audience": "a", "client_id": {"type": "env", "ref": "env.APP_ID"}}, True),
        ("the SSO application without a client_id", {"audience": "a", "use_idp_credentials": True}, True),
        ("id_jag with an empty resource_client_id", {"audience": "a", "profile": "id_jag", "resource_client_id": "", "resource_client_secret": "s"}, False),
        ("id_jag with a resource_client_id", {"audience": "a", "profile": "id_jag", "resource_client_id": "app", "resource_client_secret": "s"}, True),
        # An untyped object with a value field takes its type from its ref (SecretVar.UnmarshalJSON).
        ("a client_id env reference without a type", {"audience": "a", "client_id": {"value": "", "ref": "env.APP_ID"}}, True),
        ("id_jag with a resource_client_id vault reference without a type", {"audience": "a", "profile": "id_jag", "resource_client_id": {"value": "", "ref": "vault.app"}, "resource_client_secret": "s"}, True),
        ("a client_id with an empty value and a plain ref", {"audience": "a", "client_id": {"value": "", "ref": "app"}}, False),
        ("a client_id with a value and a plain ref", {"audience": "a", "client_id": {"value": "app", "ref": "other"}}, True),
    ]
    wrong = [
        f"{name}: OpenAPI says {'valid' if validator.is_valid(body) else 'invalid'}, server says {'valid' if want else 'invalid'}"
        for name, body, want in cases
        if validator.is_valid(body) != want
    ]
    assert not wrong, "TokenExchangeConfig drifted from the server:\n    " + "\n    ".join(wrong)


def test_calling_agent_client_id_is_a_repeated_array():
    """calling_agent_client_id is read with PeekMulti in parseAgentHistoryRepeatedValue, each
    value taken whole, so every route that takes it declares an exploded form array."""
    want = {"style": "form", "explode": True, "schema": {"type": "array", "items": {"type": "string"}}}
    source = load(PATHS_DIR / "agents.yaml")
    problems = []
    for where, document in (
        ("paths/management/agents.yaml", source),
        ("openapi.json", json.loads((HERE / "openapi.json").read_text(encoding="utf-8"))["paths"]),
        ("openapi-oss.json", json.loads((HERE / "openapi-oss.json").read_text(encoding="utf-8"))["paths"]),
    ):
        found = 0
        for path, item in document.items():
            for method, operation in (item or {}).items():
                if not isinstance(operation, dict):
                    continue
                for param in operation.get("parameters") or []:
                    if param.get("name") != "calling_agent_client_id":
                        continue
                    found += 1
                    got = {key: param.get(key) for key in want}
                    if got != want:
                        problems.append(f"{where} {method} {path}: {got}")
        if found != 4:
            problems.append(f"{where} declares calling_agent_client_id on {found} operations, want 4")
    assert not problems, "calling_agent_client_id drift:\n    " + "\n    ".join(problems)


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


check("legacy aliases are mounted and their successors documented", test_legacy_aliases_mount_legacy_fragments)
check("secret-capable values accept bare strings (EnvVar oneOf)", test_secret_capable_values_accept_bare_strings)
check("vertex aws_workload_identity matches config.schema.json", test_vertex_aws_workload_identity_contract)
check("vk_rotation_cooldown bounds match config.schema.json", test_vk_rotation_cooldown_bounds_match_config_schema)
check("bulk rotate ids schema rejects empty arrays", test_bulk_rotate_ids_requires_min_items)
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
check("agent per_user_oauth refuses only a set client_id with the client metadata document", test_agent_per_user_oauth_client_metadata_document_rule)
check("agent requests: overrides_auth with caller-bound runtime auth, per_user_oauth URLs and connect origin match the server", test_agent_requests_match_server_validation)
def test_agent_idp_client_id_matches_the_normalizer():
    """NormalizeIdPClientID (core/agent/manager.go) trims unicode.IsSpace and refuses any space or
    control character left inside, so the request schemas accept and refuse the same values."""
    agents = load(HERE / "schemas" / "management" / "agents.yaml")
    wrong = []
    cases = [
        ("plain", "planner", True),
        ("empty", "", True),
        ("ASCII padding", "  planner\t", True),
        ("NEL padding", "\x85planner\x85", True),
        ("no-break space padding", "\xa0planner\u3000", True),
        ("BOM inside, not a Go space", "plan\ufeffner", True),
        ("space inside", "plan ner", False),
        ("NEL inside", "plan\x85ner", False),
        ("control character inside", "plan\x01ner", False),
        ("256 characters", "a" * 256, False),
    ]
    for request in ("AgentCreateRequest", "AgentUpdateRequest"):
        field = agents[request]["properties"]["idp_client_id"]
        for name, value, want in cases:
            if (re.search(field["pattern"], value) is not None) != want:
                wrong.append(f"{request} idp_client_id {name}: want {'accepted' if want else 'refused'}")
    assert not wrong, "idp_client_id drifted from the server:\n    " + "\n    ".join(wrong)


check("agent idp_client_id accepts and refuses what NormalizeIdPClientID does", test_agent_idp_client_id_matches_the_normalizer)
check("calling_agent_client_id is an exploded form array on every agent history route", test_calling_agent_client_id_is_a_repeated_array)
check("token exchange client IDs must be set, as Validate requires", test_token_exchange_client_ids_must_be_set)
check("oauth token_url descriptions state the loopback and URL-part rules", test_oauth_token_url_descriptions_state_the_server_rules)
check("adaptive routing legacy alias declares Link and Warning on every response", test_adaptive_routing_legacy_alias_declares_deprecation_headers_on_every_response)
check("adaptive routing PUT descriptions state that an empty reroute_target is stored as pool", test_adaptive_routing_put_descriptions_state_the_empty_reroute_target)

check("pricing patch OpenAI 12h cache-creation rates are non-negative numbers in source and bundle", test_pricing_patch_above_12hr_fields)
check("clamped list endpoints document limit maximum 100 and default 25", test_clamped_list_endpoints_document_the_page_bounds)
check("genai interactions input types match the decoder", test_genai_interactions_input_types_match_the_decoder)
check("access_programs schema: cyber programs, forwarded unknown members, one component on every Responses body", test_access_programs_contract)
check("users: email required unless is_service_account, list filters by user type, role, team and business unit", test_users_service_account_contract)
print(f"\n{passed} passed, {failed} failed")
sys.exit(0 if failed == 0 else 1)

