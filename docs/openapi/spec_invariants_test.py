#!/usr/bin/env python3
"""Structural invariants for the split OpenAPI sources. Run directly: `python3 spec_invariants_test.py`.

No test framework needed (docs/openapi has no test runner configured). These guard the
kinds of drift that survive a successful bundle: the bundler resolves whatever `$ref`s it
is handed and never checks that the path catalogue is coherent, so a duplicate template, a
null Path Item, an orphaned fragment, or a legacy URL mounted on the current spec all
produce a clean `openapi.json` that documents the wrong surface.
"""

from __future__ import annotations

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
KNOWN_ORPHANS = {
    "infrastructure.yaml": {"websocket-responses"},
}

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
                same_file = other == source and f"'#/{frag}/" in text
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



def test_provider_labels_contract():
    """Provider metadata and tags: the update request accepts null for both (null clears them),
    and the list endpoint documents its metadata_<key> filters in the description instead of
    declaring a literal `metadata_<key>` query parameter, which a client would send verbatim.
    Request tag patterns accept surrounding whitespace (the handler trims before validating, as
    config.schema.json does), while the response keeps the strict pattern of the stored form."""
    import json

    source = load(HERE / "schemas" / "management" / "providers.yaml")
    bundle_doc = json.loads((HERE / "openapi.json").read_text(encoding="utf-8"))
    bundle = bundle_doc["components"]["schemas"]
    problems = []

    for where, schema in (
        ("schemas/management/providers.yaml", source["UpdateProviderRequest"]),
        ("openapi.json", bundle["UpdateProviderRequest"]),
    ):
        for field, base in (("metadata", "object"), ("tags", "array")):
            types = schema["properties"][field].get("type")
            types = types if isinstance(types, list) else [types]
            if sorted(types) != sorted([base, "null"]):
                problems.append(f"{where} UpdateProviderRequest.{field}: type {types}, want [{base}, null]")

    trimmed_tag = r"^\s*[a-zA-Z0-9._-]{1,64}\s*$"
    stored_tag = r"^[a-zA-Z0-9._-]{1,64}$"

    def tags_schema(doc_schemas, name):
        tags = doc_schemas[name]["properties"]["tags"]
        if "$ref" in tags:
            tags = doc_schemas[tags["$ref"].split("/")[-1]]
        return tags

    for where, schemas in (("schemas/management/providers.yaml", source), ("openapi.json", bundle)):
        for name, want in (
            ("AddProviderRequest", trimmed_tag),
            ("UpdateProviderRequest", trimmed_tag),
            ("ProviderResponse", stored_tag),
        ):
            got = tags_schema(schemas, name).get("items", {}).get("pattern")
            if got != want:
                problems.append(f"{where} {name}.tags item pattern {got!r}, want {want!r}")

    source_list = load(PATHS_DIR / "providers.yaml")["providers"]["get"]
    bundle_list = bundle_doc["paths"]["/api/providers"]["get"]
    for where, operation in (("paths/management/providers.yaml", source_list), ("openapi.json", bundle_list)):
        names = [p.get("name", "") for p in operation.get("parameters", [])]
        if any("<" in name for name in names):
            problems.append(f"{where} listProviders: templated query parameter name in {names}")
        if "metadata_<key>" not in operation.get("description", ""):
            problems.append(f"{where} listProviders: description does not document metadata_<key> filters")

    assert not problems, "Provider labels contract drift:\n    " + "\n    ".join(problems)


def test_model_tags_contract():
    """PUT /api/models/tags: every error response carries a BifrostError body (the handler sends
    one for 404 and 503 too), and batch items are closed objects so a misspelled field such as
    `tag` is rejected instead of silently clearing the model's tags. Item tags accept surrounding
    whitespace (the handler trims them), and the model name carries no maxLength: the handler's
    255 limit counts UTF-8 bytes, which maxLength (characters) cannot express."""
    import json

    source_op = load(PATHS_DIR / "providers.yaml")["models-tags"]["put"]
    source_entry = load(HERE / "schemas" / "management" / "providers.yaml")["ModelTagsEntry"]
    bundle_op = json.loads((HERE / "openapi.json").read_text(encoding="utf-8"))["paths"]["/api/models/tags"]["put"]
    problems = []
    for where, op in (("paths/management/providers.yaml", source_op), ("openapi.json", bundle_op)):
        for status in ("404", "503"):
            if "application/json" not in op["responses"][status].get("content", {}):
                problems.append(f"{where} setModelTags {status}: no application/json error body")
    source_batch = source_op["requestBody"]["content"]["application/json"]["schema"]
    bundle_batch = bundle_op["requestBody"]["content"]["application/json"]["schema"]
    for where, batch in (("paths/management/providers.yaml", source_batch), ("openapi.json", bundle_batch)):
        # The handler answers 400 above 1000 entries, so schema validators must say so too.
        if (batch.get("minItems"), batch.get("maxItems")) != (1, 1000):
            problems.append(f"{where} setModelTags batch: minItems={batch.get('minItems')}, maxItems={batch.get('maxItems')}, want 1 and 1000")
    bundle_entry = bundle_batch["items"]
    for where, entry in (("schemas/management/providers.yaml", source_entry), ("openapi.json", bundle_entry)):
        if entry.get("additionalProperties") is not False:
            problems.append(f"{where} ModelTagsEntry: additionalProperties is not false")
        if "maxLength" in entry["properties"]["model"]:
            problems.append(f"{where} ModelTagsEntry.model: maxLength counts characters, the limit is 255 bytes")
    source_tags = source_entry["properties"]["tags"]
    if "$ref" in source_tags:
        source_tags = load(HERE / "schemas" / "management" / "providers.yaml")[source_tags["$ref"].split("/")[-1]]
    for where, tags in (("schemas/management/providers.yaml", source_tags), ("openapi.json", bundle_entry["properties"]["tags"])):
        pattern = tags.get("items", {}).get("pattern")
        if pattern != r"^\s*[a-zA-Z0-9._-]{1,64}\s*$":
            problems.append(f"{where} ModelTagsEntry.tags item pattern {pattern!r} rejects surrounding whitespace")
    assert not problems, "Model tags contract drift:\n    " + "\n    ".join(problems)


def test_warp_credential_contract_is_current():
    """Warp's settings API carries `api_key_id`, a reference to a configured provider key.
    There is no write-only `api_key` and no `api_key_set` presence flag, so no redaction
    step and no omitted-versus-empty rule. `base_url` overrides the provider's default
    endpoint; it does not default to this Bifrost's own origin. Guard the modular source
    and the published bundle against prose that still describes the abandoned design."""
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
    emitted = sorted({
        constants[name]
        for name in re.findall(r"Code:\s+(Err[A-Za-z]+)", agent)
        if name in constants
    })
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

        # base_url is optional, but a non-empty one must be an absolute http(s)
        # URL with no userinfo - the same rule ValidateConfigInput applies.
        #
        # Checked by behaviour, not just by presence: a pattern that exists but
        # admits whitespace in the authority, or a dropped `format`, is exactly
        # the drift a non-empty check cannot see.
        base_url = (schema.get("properties") or {}).get("base_url") or {}
        pattern = base_url.get("pattern")
        if not pattern:
            problems.append(f"{source}: base_url has no pattern constraining it to an absolute http(s) URL without userinfo")
        else:
            accepted = ("", "https://api.example.com", "http://localhost:8080", "https://a.com/v1")
            rejected = (
                "https://host name",  # whitespace in the authority
                "https://tok@a.com",  # userinfo
                "https://u:p@a.com",
                "api.example.com",  # not absolute
                "https://",  # scheme only
                "ftp://a.com",  # wrong scheme
            )
            for value in accepted:
                if not re.match(pattern, value):
                    problems.append(f"{source}: base_url pattern rejects {value!r}, which the server accepts")
            for value in rejected:
                if re.match(pattern, value):
                    problems.append(f"{source}: base_url pattern accepts {value!r}, which the server rejects")
        # url.Parse also rejects a malformed percent escape such as "https://%",
        # which a character-class pattern cannot express - format carries that.
        if base_url.get("format") != "uri-reference":
            problems.append(f"{source}: base_url has no `format: uri-reference`")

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

check("legacy aliases are mounted and their successors documented", test_legacy_aliases_mount_legacy_fragments)
check("secret-capable values accept bare strings (EnvVar oneOf)", test_secret_capable_values_accept_bare_strings)
check("vertex aws_workload_identity matches config.schema.json", test_vertex_aws_workload_identity_contract)
check("vk_rotation_cooldown bounds match config.schema.json", test_vk_rotation_cooldown_bounds_match_config_schema)
check("bulk rotate ids schema rejects empty arrays", test_bulk_rotate_ids_requires_min_items)
check("virtual key request contract uses budgets and provider-scoped key_ids", test_virtual_key_request_contract_is_current)
check("provider labels contract: nullable update, no templated filter param", test_provider_labels_contract)
check("model tags contract: error bodies, closed batch items", test_model_tags_contract)
check("warp credential contract uses api_key_id with no secret field", test_warp_credential_contract_is_current)
check("warp config input models its embedding contract", test_warp_config_input_models_the_embedding_contract)
check("warp chat response contract matches the agent", test_warp_chat_response_contract_is_current)
check("warp unconfigured response satisfies its own schema", test_warp_unconfigured_response_validates)
check("warp config input models its enabled-state contract", test_warp_config_input_models_the_enabled_contract)
check("every operation declares its own security", test_every_operation_declares_security)

print(f"\n{passed} passed, {failed} failed")
sys.exit(0 if failed == 0 else 1)
