#!/usr/bin/env python3
"""Fail when a job of a pull request workflow would run for a fork pull request.

Pull request checks run for branches of this repository only. Every job of a workflow
that triggers on pull_request or pull_request_target carries an `if:` that is false for
a pull request from a fork, true for one from this repository, and true for every other
event the workflow triggers on (a push, a manual start). This evaluates each job's `if:`
under those events and names every job whose answer differs.

The evaluator covers the expression syntax these conditions use: the context paths in
MODELLED_PATHS, string literals, true, false, null, !, ==, !=, &&, || and parentheses. A
condition that needs more (a function, another context path, a comparison of two types)
fails the check by name, so the evaluator is extended with it; a path it has no value for
never reads as null, and no value is coerced to compare it.

Usage:
    check-fork-pr-skip.py [<workflows dir>]
"""

import re
import sys
from pathlib import Path

import yaml

REPO_ROOT = Path(__file__).resolve().parents[3]
PR_EVENTS = ("pull_request", "pull_request_target")
REPOSITORY_OWNER = "maximhq"
REPOSITORY = "maximhq/bifrost"
# The context paths event_context gives a value. The fork flag is absent, so null, on an
# event that is not a pull request; any other path has no modelled value and fails the check.
MODELLED_PATHS = {
    "github.event_name",
    "github.repository_owner",
    "github.repository",
    "github.event.pull_request.head.repo.fork",
}
TOKEN_RE = re.compile(r"\s*(?:(\(|\)|!=|==|&&|\|\||!)|'((?:[^']|'')*)'|([A-Za-z_][\w.-]*))")


class Unsupported(Exception):
    """The condition uses syntax the evaluator does not cover."""


def tokens(text):
    out, pos = [], 0
    text = text.rstrip()
    while pos < len(text):
        m = TOKEN_RE.match(text, pos)
        if not m:
            raise Unsupported(f"cannot read {text[pos:].strip()!r}")
        if m.group(1):
            out.append(("op", m.group(1)))
        elif m.group(2) is not None:
            out.append(("str", m.group(2).replace("''", "'")))
        else:
            out.append(("name", m.group(3)))
        pos = m.end()
    return out


def truthy(value):
    return value not in (None, False, 0, "")


def kind(value):
    return "null" if value is None else {bool: "a boolean", str: "a string"}[type(value)]


def equal(a, b):
    """== between two values of one type, where strings ignore case. GitHub coerces operands
    of two types to numbers by rules of its own, which this does not model, so it refuses them."""
    if type(a) is not type(b):
        raise Unsupported(f"comparison of {kind(a)} with {kind(b)}")
    if isinstance(a, str):
        return a.casefold() == b.casefold()
    return a == b


def evaluate(expression, context):
    """The value of a GitHub Actions expression (with or without ${{ }}) under context."""
    text = expression.strip()
    if text.startswith("${{") and text.endswith("}}"):
        text = text[3:-2]
    toks = tokens(text)
    pos = 0

    def peek():
        return toks[pos] if pos < len(toks) else (None, None)

    def take():
        nonlocal pos
        pos += 1
        return toks[pos - 1]

    def primary():
        kind, value = take() if pos < len(toks) else (None, None)
        if kind == "str":
            return value
        if kind == "op" and value == "(":
            inner = either()
            if take() != ("op", ")"):
                raise Unsupported("unbalanced parentheses")
            return inner
        if kind == "name":
            if peek() == ("op", "("):
                raise Unsupported(f"function {value}()")
            if value in ("true", "false"):
                return value == "true"
            if value == "null":
                return None
            if value.lower() not in MODELLED_PATHS:
                raise Unsupported(f"context path {value}")
            node = context
            for part in value.lower().split("."):
                node = node.get(part) if isinstance(node, dict) else None
            return node
        raise Unsupported(f"unexpected {value!r}")

    def unary():
        if peek() == ("op", "!"):
            take()
            return not truthy(unary())
        return primary()

    def comparison():
        left = unary()
        while peek() in (("op", "=="), ("op", "!=")):
            op = take()[1]
            right = unary()
            left = equal(left, right) if op == "==" else not equal(left, right)
        return left

    def both():
        left = comparison()
        while peek() == ("op", "&&"):
            take()
            right = comparison()
            left = right if truthy(left) else left
        return left

    def either():
        left = both()
        while peek() == ("op", "||"):
            take()
            right = both()
            left = left if truthy(left) else right
        return left

    value = either()
    if pos != len(toks):
        raise Unsupported(f"unexpected {toks[pos][1]!r}")
    return value


def event_context(event, fork=None):
    """The github context of one event; fork is set for a pull request event only."""
    payload = {} if fork is None else {"pull_request": {"head": {"repo": {"fork": fork}}}}
    return {"github": {"event_name": event, "repository_owner": REPOSITORY_OWNER, "repository": REPOSITORY, "event": payload}}


def workflow_events(workflow):
    # YAML 1.1 reads the bare key `on` as the boolean true.
    on = workflow.get("on", workflow.get(True))
    if isinstance(on, str):
        return [on]
    return list(on or [])


def job_failures(condition, events):
    """What is wrong with one job's `if:` in a workflow that triggers on events."""
    if condition is None:
        return ["has no `if:`, so it runs for a fork pull request"]
    out = []
    for event in events:
        cases = [(True, False, "runs for a fork pull request"), (False, True, "is skipped for a pull request from this repository")] if event in PR_EVENTS else [(None, True, f"is skipped on {event}")]
        for fork, want, problem in cases:
            try:
                got = truthy(evaluate(str(condition), event_context(event, fork)))
            except Unsupported as err:
                return [f"has an `if:` this check cannot evaluate ({err}); extend check-fork-pr-skip.py"]
            if got != want:
                out.append(problem if fork is None else f"{problem} ({event})")
    return out


def check(workflows_dir):
    """(failure lines, names of the pull request workflows read) for a workflows directory."""
    failures, checked = [], []
    for path in sorted(p for pattern in ("*.yml", "*.yaml") for p in Path(workflows_dir).glob(pattern)):
        workflow = yaml.safe_load(path.read_text()) or {}
        events = workflow_events(workflow)
        if not any(e in PR_EVENTS for e in events):
            continue
        checked.append(path.name)
        for job, body in (workflow.get("jobs") or {}).items():
            for problem in job_failures((body or {}).get("if"), events):
                failures.append(f"FAIL {path.name} job '{job}' {problem}")
    return failures, checked


def main(argv):
    workflows_dir = argv[1] if len(argv) > 1 else REPO_ROOT / ".github/workflows"
    failures, checked = check(workflows_dir)
    for line in failures:
        print(line, file=sys.stderr)
    if failures:
        print(
            "::error::A pull request workflow job would run for a fork pull request, or no longer runs "
            "where it should. Give the job the fork guard the other pull request workflows carry.",
            file=sys.stderr,
        )
        return 1
    print(f"OK   every job of {len(checked)} pull request workflow(s) skips fork pull requests")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
