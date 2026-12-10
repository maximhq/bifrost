#!/usr/bin/env python3
"""Provider preflight for tests/nested_plan.test.sh.

A provider configured inside a nested module cannot be replaced by a
mock_provider, and a provider with no mock would be configured for real. This
script reads the Terraform files the tests will load, block by block, and
refuses both before any plan starts.

Usage:
  nested_plan_preflight.py strip <dir>
      Removes every provider block from the .tf files of <dir> (the scratch
      copy of the root module) and prints how many it removed.
  nested_plan_preflight.py check --declared <a,b,...> <dir> <test file>...
      <dir> is the directory `terraform test` runs in. For each test file it
      follows the module calls from <dir> and from every run block's module
      source, and fails (exit 1) when a module reached through a module call
      configures a provider, when a provider the modules use has no
      mock_provider in that test file, when a mock_provider has an alias or a
      run block sets providers (either can leave runs on a provider
      configuration no mock replaced), or when a used provider is not among
      the --declared ones (the providers the scratch override declares).
Exit codes: 0 safe to plan, 1 refused, 2 usage or unreadable input.
"""
import os
import re
import sys


def blocks(text):
    """Yields (type, labels, start, end, body) for every top-level block of an
    HCL document. Comments, strings and heredocs are skipped, so a block header
    is found whatever its indentation and never inside quoted text."""
    i, n, depth = 0, len(text), 0
    header_start = None
    words = []
    body_start = None
    while i < n:
        c = text[i]
        two = text[i : i + 2]
        if c == "#" or two == "//":
            i = text.find("\n", i)
            i = n if i < 0 else i
            continue
        if two == "/*":
            j = text.find("*/", i + 2)
            i = n if j < 0 else j + 2
            continue
        if two == "<<":
            m = re.match(r"<<-?\s*([A-Za-z_][A-Za-z0-9_]*)[ \t]*\n", text[i:])
            if m:
                end = re.search(r"\n[ \t]*" + re.escape(m.group(1)) + r"[ \t]*(?=\n|$)", text[i + m.end() - 1 :])
                i = n if not end else i + m.end() - 1 + end.end()
                continue
        if c == '"':
            j, interpolation = i + 1, 0
            while j < n:
                if text[j] == "\\":
                    j += 2
                    continue
                if text[j : j + 2] in ("${", "%{"):
                    interpolation += 1
                    j += 2
                    continue
                if interpolation and text[j] == "}":
                    interpolation -= 1
                elif not interpolation and text[j] == '"':
                    break
                j += 1
            if depth == 0 and header_start is not None:
                words.append(("label", text[i + 1 : j]))
            i = j + 1
            continue
        if depth == 0:
            m = re.match(r"[A-Za-z_][A-Za-z0-9_-]*", text[i:])
            if m:
                if header_start is None or (words and words[-1][0] == "newline"):
                    header_start, words = i, []
                words.append(("word", m.group(0)))
                i += m.end()
                continue
            if c == "\n" and header_start is not None:
                words.append(("newline", ""))
            elif c == "{" and header_start is not None and words and words[0][0] == "word":
                body_start = i + 1
            elif c not in " \t\r\n{":
                header_start, words = None, []
        if c in "{[(":
            depth += 1
        elif c in "}])":
            depth -= 1
            if depth == 0 and c == "}" and body_start is not None:
                kinds = [w for w in words if w[0] != "newline"]
                yield kinds[0][1], [w[1] for w in kinds[1:]], header_start, i + 1, text[body_start:i]
                header_start, words, body_start = None, [], None
        i += 1


def assigns(body, name):
    """Reports whether a block body sets the argument <name> itself (not inside
    a nested block, a comment or a string)."""
    stripped, i, n, depth = [], 0, len(body), 0
    while i < n:
        c, two = body[i], body[i : i + 2]
        if c == "#" or two == "//":
            j = body.find("\n", i)
            i = n if j < 0 else j
            continue
        if two == "/*":
            j = body.find("*/", i + 2)
            i = n if j < 0 else j + 2
            continue
        if c == '"':
            j = i + 1
            while j < n and body[j] != '"':
                j += 2 if body[j] == "\\" else 1
            i = j + 1
            continue
        if c in "{[(":
            depth += 1
        elif c in "}])":
            depth -= 1
        elif depth == 0:
            stripped.append(c)
        i += 1
    return re.search(r"(?m)^\s*" + re.escape(name) + r"\s*=", "".join(stripped)) is not None


def tf_files(directory):
    """Returns the Terraform files of one module directory."""
    try:
        names = sorted(os.listdir(directory))
    except OSError as err:
        raise SystemExit(f"ERROR: cannot read {directory}: {err}")
    json_files = [f for f in names if f.endswith(".tf.json")]
    if json_files:
        raise SystemExit(f"ERROR: {directory} holds JSON configuration ({json_files[0]}), which this check does not read")
    return [os.path.join(directory, f) for f in names if f.endswith(".tf")]


def read(path):
    """Returns the text of a file, or stops with a setup error."""
    try:
        with open(path) as handle:
            return handle.read()
    except OSError as err:
        raise SystemExit(f"ERROR: cannot read {path}: {err}")


def module_facts(directory):
    """Returns (provider blocks, providers used, module sources) of a module."""
    configured, used, sources = [], set(), []
    for path in tf_files(directory):
        for kind, labels, _, _, body in blocks(read(path)):
            if kind == "provider" and labels:
                configured.append((labels[0], path))
                used.add(labels[0])
            elif kind in ("resource", "data", "ephemeral") and labels:
                if labels[0] != "terraform_data":
                    used.add(labels[0].split("_", 1)[0])
            elif kind == "module":
                m = re.search(r'(?m)^\s*source\s*=\s*"([^"]*)"', body)
                if not m:
                    raise SystemExit(f"ERROR: a module block in {path} has no literal source")
                sources.append((m.group(1), path))
    return configured, used, sources


def strip(directory):
    """Removes the provider blocks of one module directory."""
    removed = 0
    for path in tf_files(directory):
        text = read(path)
        spans = [(start, end) for kind, _, start, end, _ in blocks(text) if kind == "provider"]
        for start, end in reversed(spans):
            line_start = text.rfind("\n", 0, start) + 1
            if end < len(text) and text[end] == "\n":
                end += 1
            text = text[:line_start] + text[end:]
            removed += 1
        if spans:
            with open(path, "w") as handle:
                handle.write(text)
    print(removed)
    return 0


def check(declared, directory, test_files):
    """Checks every test file against the modules its runs load."""
    problems = []
    for test_file in test_files:
        mocks, targets = set(), {os.path.normpath(directory)}
        for kind, labels, _, _, body in blocks(read(test_file)):
            if kind == "mock_provider" and labels:
                if assigns(body, "alias"):
                    problems.append(
                        f"{test_file}: mock_provider \"{labels[0]}\" has an alias; an aliased mock does not replace the "
                        "default provider configuration the runs use, so it is not accepted"
                    )
                    continue
                mocks.add(labels[0])
            elif kind == "provider":
                problems.append(f"{test_file} configures provider {labels[0] if labels else '?'}; only mock_provider is allowed")
            elif kind == "run":
                if assigns(body, "providers"):
                    name = labels[0] if labels else "?"
                    problems.append(
                        f"{test_file}: run \"{name}\" sets providers; a run that remaps providers can leave the "
                        "mocked default configuration, so it is not accepted"
                    )
                for inner, _, _, _, inner_body in blocks(body):
                    if inner == "module":
                        m = re.search(r'(?m)^\s*source\s*=\s*"([^"]*)"', inner_body)
                        if not m or not m.group(1).startswith("."):
                            problems.append(f"{test_file}: a run block's module source is not a local path")
                        else:
                            targets.add(os.path.normpath(os.path.join(directory, m.group(1))))
        used, seen, todo = set(), set(), [(t, False) for t in sorted(targets)]
        while todo:
            module_dir, nested = todo.pop()
            if (module_dir, nested) in seen:
                continue
            seen.add((module_dir, nested))
            configured, module_used, sources = module_facts(module_dir)
            used |= module_used
            if nested:
                for name, path in configured:
                    problems.append(
                        f"{path} configures provider {name} inside a module that is loaded through a module call; "
                        "a mock cannot replace it, so a plan would configure the real provider"
                    )
            for source, path in sources:
                if not source.startswith("."):
                    problems.append(f"{path}: module source {source!r} is not a local path")
                    continue
                todo.append((os.path.normpath(os.path.join(module_dir, source)), True))
        for name in sorted(used - mocks):
            problems.append(f"{test_file} has no mock_provider \"{name}\", which the modules it loads use")
        for name in sorted(used - declared):
            problems.append(f"provider {name} is used by the modules {test_file} loads but the scratch override does not declare it")
    for problem in sorted(set(problems)):
        print(f"REFUSED: {problem}", file=sys.stderr)
    return 1 if problems else 0


def main(argv):
    """Runs one subcommand."""
    if len(argv) == 3 and argv[1] == "strip":
        return strip(argv[2])
    if len(argv) >= 6 and argv[1] == "check" and argv[2] == "--declared":
        return check(set(argv[3].split(",")), argv[4], argv[5:])
    print(__doc__, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv))
