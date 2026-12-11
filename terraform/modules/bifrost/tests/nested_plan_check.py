#!/usr/bin/env python3
"""Compares `terraform test -json -verbose` reports with nested_plan.expect.

Usage:
  nested_plan_check.py --expect <file> --status <exit status of terraform test>
      [--graph <terraform graph output>] [--apply-log <terraform debug log>]
      <report.json>...

Every run of every report must have at least one expectation line, or the
line "<run> | - | - | <validation only>" for a run that only checks that
inputs are refused. A run name may appear in one report only. Line formats
are described at the top of nested_plan.expect.
Exit codes: 0 every expectation holds, 1 otherwise, 2 usage or unreadable input.
"""
import json
import re
import sys


def parse_args(argv):
    """Returns the options and the report paths."""
    options, reports, i = {}, [], 1
    while i < len(argv):
        if argv[i] in ("--expect", "--status", "--graph", "--apply-log") and i + 1 < len(argv):
            options[argv[i][2:]] = argv[i + 1]
            i += 2
        else:
            reports.append(argv[i])
            i += 1
    if "expect" not in options or "status" not in options or not reports:
        print(__doc__, file=sys.stderr)
        raise SystemExit(2)
    return options, reports


def lookup(tree, path):
    """Returns (found, value) for a dotted path into a planned value."""
    node = tree
    for part in path.split("."):
        if isinstance(node, list):
            if not part.isdigit() or int(part) >= len(node):
                return False, None
            node = node[int(part)]
        elif isinstance(node, dict):
            if part not in node:
                return False, None
            node = node[part]
        else:
            return False, None
    return True, node


def same(got, want):
    """Compares two JSON values; lists compare without order."""
    if isinstance(got, list) and isinstance(want, list):
        key = lambda v: json.dumps(v, sort_keys=True)
        return sorted(got, key=key) == sorted(want, key=key)
    return got == want


def read_reports(reports, failures):
    """Returns (plans by run, run names in order, failed runs, error summaries)."""
    plans, runs, failed, errors, owner = {}, [], [], [], {}
    for report in reports:
        seen_here = []
        for line in open(report):
            try:
                msg = json.loads(line)
            except ValueError:
                continue
            kind = msg.get("type")
            if kind == "test_abstract":
                for names in (msg.get("test_abstract") or {}).values():
                    seen_here.extend(names)
            elif kind == "test_plan":
                plan = {rc["address"]: rc for rc in msg["test_plan"].get("resource_changes") or []}
                for name, change in (msg["test_plan"].get("output_changes") or {}).items():
                    plan[f"output.{name}"] = {"change": change}
                plans[msg.get("@testrun")] = plan
            elif kind == "test_run":
                name = msg.get("@testrun")
                if name not in seen_here:
                    seen_here.append(name)
                if msg.get("test_run", {}).get("status") in ("fail", "error"):
                    failed.append(name)
            elif kind == "diagnostic" and msg.get("@level") == "error":
                errors.append(msg.get("diagnostic", {}).get("summary", msg.get("@message", "")))
        for name in seen_here:
            if name in owner:
                failures.append(f"run name {name} is used in {owner[name]} and in {report}; run names must be unique across the suites")
            else:
                owner[name] = report
                runs.append(name)
    return plans, runs, failed, errors


def read_graph(path):
    """Returns the edges of a `terraform graph` document."""
    edges = {}
    if path:
        for src, dst in re.findall(r'"([^"]+)" -> "([^"]+)"', open(path).read()):
            edges.setdefault(src, set()).add(dst)
    return edges


def reachable(edges, src, dst):
    """Reports whether dst is reachable from src."""
    seen, todo = set(), [src]
    while todo:
        node = todo.pop()
        for nxt in edges.get(node, ()):
            if nxt == dst:
                return True
            if nxt not in seen:
                seen.add(nxt)
                todo.append(nxt)
    return False


def read_apply_log(path):
    """Returns, per run, the resource actions of its apply in the order
    Terraform started them: a list of (address, action)."""
    applies, current = {}, None
    if not path:
        return applies
    start = re.compile(r"TestFileRunner: starting apply for (\S+)")
    done = re.compile(r"TestFileRunner: completed apply for (\S+)")
    action = re.compile(r"\] (\S+): applying the planned (\w+) change")
    for line in open(path, errors="replace"):
        m = start.search(line)
        if m:
            # The first apply of a run is the run itself. A later one under the
            # same name is the teardown that destroys the state after the file.
            current = m.group(1) if m.group(1) not in applies else None
            if current is not None:
                applies[current] = []
            continue
        if done.search(line):
            current = None
            continue
        m = action.search(line)
        if m and current is not None:
            applies[current].append((m.group(1), m.group(2)))
    return applies


def check_apply(applies, run, first, relation, second, failures):
    """Checks one line about the order of an apply."""
    where = f"apply:{run}"
    if run not in applies:
        failures.append(f"{where}: the apply log holds no apply for this run")
        return
    steps = applies[run]
    if relation == "action":
        got = [a for addr, a in steps if addr == first]
        want = [] if second == "<none>" else [json.loads(second)]
        if got != want:
            failures.append(f"{where}: {first} was applied as {got or 'nothing'}, expected {second}")
        return
    if relation != "before":
        failures.append(f"{where}: unknown relation {relation!r}")
        return
    positions = []
    for item in (first, second):
        address, _, act = item.rpartition(" ")
        index = next((i for i, step in enumerate(steps) if step == (address, act)), None)
        if index is None:
            failures.append(f"{where}: {item} did not happen; the apply did {steps}")
            return
        positions.append(index)
    if positions[0] >= positions[1]:
        failures.append(f"{where}: {first} must start before {second}, but the apply order was {steps}")


def main(argv):
    """Runs the comparison and prints its result."""
    options, reports = parse_args(argv)
    failures = []
    plans, runs, failed_runs, errors = read_reports(reports, failures)
    status = int(options["status"])
    if status != 0 or failed_runs:
        failures.append(f"terraform test exited {status}; failed runs: {failed_runs or 'none reported'}; errors: {errors[:5]}")
    edges = read_graph(options.get("graph"))
    applies = read_apply_log(options.get("apply-log"))

    checked, per_run, validation_only = 0, {}, set()
    for number, raw in enumerate(open(options["expect"]), 1):
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        parts = [p.strip() for p in line.split(" | ", 3)]
        if len(parts) != 4:
            failures.append(f"nested_plan.expect:{number}: expected 4 fields separated by ' | '")
            continue
        run, address, path, expected = parts
        checked += 1
        if run == "graph":
            if not reachable(edges, address, expected):
                failures.append(f"graph: {address} does not depend on {expected}, so it can be applied first")
            continue
        if run.startswith("apply:"):
            name = run[len("apply:") :]
            per_run[name] = per_run.get(name, 0) + 1
            check_apply(applies, name, address, path, expected, failures)
            continue
        if expected == "<validation only>":
            validation_only.add(run)
            if run not in runs:
                failures.append(f"{run}: marked validation only, but no suite has this run")
            continue
        per_run[run] = per_run.get(run, 0) + 1
        where = f"{run}: {address}"
        if run not in plans:
            failures.append(f"{where}: the run produced no plan")
            continue
        change = plans[run].get(address)
        planned = change is not None and change["change"]["actions"] != ["no-op"]
        if expected == "<absent>":
            if planned:
                failures.append(f"{where}: planned, expected no such resource")
            continue
        if not planned:
            failures.append(f"{where}: not planned")
            continue
        if expected == "<present>":
            continue
        if path == "-":
            found, value = True, change["change"].get("after")
            is_unknown = change["change"].get("after_unknown") is True
        else:
            found, value = lookup(change["change"].get("after") or {}, path)
            unknown_found, unknown = lookup(change["change"].get("after_unknown") or {}, path)
            is_unknown = unknown_found and unknown is True
        if expected == "<unknown>":
            if not is_unknown:
                failures.append(f"{where}: {path} is {json.dumps(value)}, expected a value known only after apply")
        elif expected == "<unset>":
            if is_unknown or (found and value is not None):
                got = "known only after apply" if is_unknown else json.dumps(value)
                failures.append(f"{where}: {path} is {got}, expected it unset")
        else:
            want = json.loads(expected)
            if is_unknown or not found or not same(value, want):
                got = "known only after apply" if is_unknown else (json.dumps(value) if found else "missing")
                failures.append(f"{where}: {path} is {got}, expected {expected}")

    if checked == 0:
        failures.append("nested_plan.expect holds no expectation; an empty check proves nothing")
    for run in runs:
        if run in validation_only and per_run.get(run):
            failures.append(f"{run}: marked validation only, but it also has expectations; remove the marker")
        elif run not in validation_only and not per_run.get(run):
            failures.append(
                f"{run}: the run has no expectation; add one, or the line '{run} | - | - | <validation only>' "
                "if it only checks that inputs are refused"
            )

    for failure in failures:
        print(f"FAIL: {failure}", file=sys.stderr)
    if failures:
        return 1
    print(f"PASS: nested planned resources ({checked} expectations in {len(runs)} runs)")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
