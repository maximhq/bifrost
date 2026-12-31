#!/usr/bin/env python3
"""Tests for check-fork-pr-skip.py. Run: python3 check-fork-pr-skip.test.py"""

import importlib.util
import tempfile
import unittest
from pathlib import Path

_spec = importlib.util.spec_from_file_location("check_fork_pr_skip", Path(__file__).with_name("check-fork-pr-skip.py"))
check = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(check)

WORKFLOWS = Path(__file__).resolve().parents[1]
GUARD = "${{ github.event_name != 'pull_request' || !github.event.pull_request.head.repo.fork }}"
TARGET_GUARD = "${{ github.repository_owner == 'maximhq' && !github.event.pull_request.head.repo.fork }}"


def run(condition, event, fork=None):
    return check.truthy(check.evaluate(condition, check.event_context(event, fork)))


def failures_of(text, name="probe.yml"):
    with tempfile.TemporaryDirectory() as tmp:
        Path(tmp, name).write_text(text)
        return check.check(tmp)[0]


def workflow(on, condition):
    line = f"    if: {condition}\n" if condition else ""
    return f"on: {on}\njobs:\n  build:\n{line}    runs-on: ubuntu-latest\n    steps:\n      - run: true\n"


class Guards(unittest.TestCase):
    def test_fork_pull_request_is_skipped(self):
        self.assertFalse(run(GUARD, "pull_request", fork=True))
        self.assertFalse(run(TARGET_GUARD, "pull_request_target", fork=True))

    def test_same_repository_pull_request_runs(self):
        self.assertTrue(run(GUARD, "pull_request", fork=False))
        self.assertTrue(run(TARGET_GUARD, "pull_request_target", fork=False))

    def test_push_and_manual_start_run(self):
        for event in ("push", "workflow_dispatch"):
            self.assertTrue(run(GUARD, event), event)


class RepositoryWorkflows(unittest.TestCase):
    def test_every_pull_request_workflow_skips_forks(self):
        failures, checked = check.check(WORKFLOWS)
        self.assertEqual(failures, [])
        # The walk finds the workflows itself; these are the ones known to trigger on pull requests.
        known = {"codspeed.yml", "dependency-review.yml", "labeler.yml", "openapi-contract.yml", "terraform-ci.yml", "ui-i18n.yml", "workflow-lint.yml"}
        self.assertEqual(known - set(checked), set(), "a pull request workflow was not read")

    def test_codspeed_still_runs_on_push_and_manual_start(self):
        import yaml

        doc = yaml.safe_load((WORKFLOWS / "codspeed.yml").read_text())
        events = check.workflow_events(doc)
        self.assertIn("push", events)
        self.assertIn("workflow_dispatch", events)
        for event in ("push", "workflow_dispatch"):
            self.assertTrue(run(doc["jobs"]["benchmarks"]["if"], event), event)


class Failures(unittest.TestCase):
    def test_job_without_a_guard_fails_by_name(self):
        for on in ("[pull_request]", "\n  - pull_request_target", "\n  pull_request:\n    paths: ['ui/**']"):
            got = failures_of(workflow(on, None))
            self.assertEqual(len(got), 1, on)
            self.assertIn("probe.yml job 'build' has no `if:`", got[0])

    def test_inverted_guard_fails(self):
        got = failures_of(workflow("[pull_request]", "${{ github.event_name != 'pull_request' || github.event.pull_request.head.repo.fork }}"))
        self.assertEqual(got, [
            "FAIL probe.yml job 'build' runs for a fork pull request (pull_request)",
            "FAIL probe.yml job 'build' is skipped for a pull request from this repository (pull_request)",
        ])

    def test_guard_copied_for_the_wrong_event_fails(self):
        # pull_request_target is not 'pull_request', so the first operand is true for every fork.
        got = failures_of(workflow("[pull_request_target]", GUARD))
        self.assertEqual(got, ["FAIL probe.yml job 'build' runs for a fork pull request (pull_request_target)"])

    def test_guard_that_blocks_other_events_fails(self):
        got = failures_of(workflow("[push, pull_request, workflow_dispatch]", "${{ github.event_name == 'pull_request' && !github.event.pull_request.head.repo.fork }}"))
        self.assertEqual(got, ["FAIL probe.yml job 'build' is skipped on push", "FAIL probe.yml job 'build' is skipped on workflow_dispatch"])

    def test_every_job_is_checked(self):
        text = workflow("[pull_request]", GUARD) + "  second:\n    runs-on: ubuntu-latest\n    steps:\n      - run: true\n"
        self.assertEqual(failures_of(text), ["FAIL probe.yml job 'second' has no `if:`, so it runs for a fork pull request"])

    def test_workflow_without_a_pull_request_trigger_is_left_alone(self):
        self.assertEqual(failures_of(workflow("[push]", None)), [])

    def test_guard_another_operand_overrides_fails(self):
        got = failures_of(workflow("[pull_request]", "${{ !github.event.pull_request.head.repo.fork || github.repository == 'maximhq/bifrost' }}"))
        self.assertEqual(got, ["FAIL probe.yml job 'build' runs for a fork pull request (pull_request)"])

    def test_context_path_the_check_does_not_model_fails(self):
        # A path with no modelled value never reads as null, on either side of an operator.
        for path in ("github.actor", "github.head_ref", "github.event.sender.login", "github.event.pull_request.user.login", "vars.RUN_FORKS", "inputs.force", "env.CI"):
            for condition in (f"{GUARD[:-3]} || {path} == 'x' }}}}", f"${{{{ {path} == 'x' && !github.event.pull_request.head.repo.fork }}}}"):
                got = failures_of(workflow("[pull_request]", condition))
                self.assertEqual(len(got), 1, condition)
                self.assertIn(f"cannot evaluate (context path {path})", got[0], condition)

    def test_comparison_of_two_types_fails(self):
        # GitHub coerces mismatched operands to numbers by its own rules; the check models none of them.
        fork = "github.event.pull_request.head.repo.fork"
        for operand in ("true == '0x1'", "true == '0o1'", "true == ' 1 '", "false != 'Infinity'", "null == ''", f"{fork} == 'true'", f"'1' == {fork}"):
            got = failures_of(workflow("[pull_request]", f"${{{{ !{fork} || {operand} }}}}"))
            self.assertEqual(len(got), 1, operand)
            self.assertIn("cannot evaluate (comparison of ", got[0], operand)

    def test_comparison_of_one_type_is_evaluated(self):
        self.assertTrue(run("github.event_name == 'PULL_REQUEST'", "pull_request", fork=False))
        self.assertFalse(run("github.event.pull_request.head.repo.fork == false", "pull_request", fork=True))
        self.assertTrue(run("true != false && null == null", "push"))

    def test_condition_the_evaluator_cannot_read_fails(self):
        got = failures_of(workflow("[pull_request]", "${{ contains(github.event.pull_request.labels.*.name, 'ci') }}"))
        self.assertEqual(len(got), 1)
        self.assertIn("cannot evaluate", got[0])


if __name__ == "__main__":
    unittest.main()
