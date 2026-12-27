#!/usr/bin/env bash
set -euo pipefail

# Checks the checks of tests/nested_plan.test.sh on small fixtures, without
# running terraform: the provider preflight (nested_plan_preflight.py), the
# report comparison (nested_plan_check.py) and the environment the script gives
# terraform. Needs python3 only.
# Exit codes: 0 every case passed, 1 a case failed.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PREFLIGHT="$SCRIPT_DIR/nested_plan_preflight.py"
CHECK="$SCRIPT_DIR/nested_plan_check.py"

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT
FAILED=0
fail() {
  echo "FAIL: $*" >&2
  FAILED=1
}

# expect_status <want> <name> <output must contain, or ""> <command...>
expect_status() {
  local want=$1 name=$2 text=$3 got=0
  shift 3
  "$@" >"$WORK/out.log" 2>&1 || got=$?
  if [[ $got -ne $want ]]; then
    fail "$name: exit $got, expected $want: $(tail -3 "$WORK/out.log" | tr '\n' ' ')"
  elif [[ -n "$text" ]] && ! grep -qF -- "$text" "$WORK/out.log"; then
    fail "$name: output lacks '$text': $(tail -3 "$WORK/out.log" | tr '\n' ' ')"
  else
    echo "PASS: $name"
  fi
}

# --- Provider preflight ------------------------------------------------------

# tree <name> builds a root module that calls ./child, with a test file that
# mocks aws, and prints its directory.
tree() {
  local dir="$WORK/$1"
  mkdir -p "$dir/child" "$dir/tests"
  cat >"$dir/main.tf" <<'TF'
# provider "google" {} in a comment is not a provider block
locals {
  text = "provider \"google\" {}"
  doc  = <<-EOT
    provider "google" {
    }
  EOT
}

module "child" {
  source = "./child"
}
TF
  cat >"$dir/child/main.tf" <<'TF'
resource "aws_s3_bucket" "this" {
  bucket = "example"
}
TF
  cat >"$dir/tests/suite.tftest.hcl" <<'TF'
mock_provider "aws" {}

run "plan" {
  command = plan
}
TF
  echo "$dir"
}
preflight() {
  python3 -I "$PREFLIGHT" check --declared aws,google "$1" "$1/tests/suite.tftest.hcl"
}

dir="$(tree clean)"
expect_status 0 "preflight accepts a mocked tree and ignores provider text in comments, strings and heredocs" "" preflight "$dir"

dir="$(tree indented)"
printf '\n  provider "aws" {\n    region = "us-east-1"\n  }\n' >>"$dir/child/main.tf"
expect_status 1 "preflight refuses an indented provider block in a nested module" "configures provider aws inside a module" preflight "$dir"

dir="$(tree compact)"
printf '\nprovider"aws"{region="us-east-1"}\n' >>"$dir/child/main.tf"
expect_status 1 "preflight refuses a provider block written without spaces" "configures provider aws inside a module" preflight "$dir"

dir="$(tree otherfile)"
printf '\t provider "aws" {\n}\n' >"$dir/child/providers.tf"
expect_status 1 "preflight refuses a provider block in another file of a nested module" "child/providers.tf configures provider aws" preflight "$dir"

dir="$(tree nomock)"
printf '\nresource "google_storage_bucket" "this" {\n  name = "example"\n}\n' >>"$dir/child/main.tf"
expect_status 1 "preflight refuses a used provider that has no mock" 'no mock_provider "google"' preflight "$dir"

dir="$(tree undeclared)"
printf '\nresource "azurerm_resource_group" "this" {\n  name = "example"\n}\n' >>"$dir/child/main.tf"
printf '\nmock_provider "azurerm" {}\n' >>"$dir/tests/suite.tftest.hcl"
expect_status 1 "preflight refuses a provider the scratch override does not declare" "does not declare it" preflight "$dir"

dir="$(tree runtarget)"
mkdir "$dir/other"
printf 'resource "google_storage_bucket" "this" {\n  name = "example"\n}\n' >"$dir/other/main.tf"
printf '\nrun "other" {\n  command = plan\n  module {\n    source = "./other"\n  }\n}\n' >>"$dir/tests/suite.tftest.hcl"
expect_status 1 "preflight follows the module a run block targets" 'no mock_provider "google"' preflight "$dir"

dir="$(tree remote)"
printf '\nmodule "remote" {\n  source = "hashicorp/consul/aws"\n}\n' >>"$dir/main.tf"
expect_status 1 "preflight refuses a module it cannot read" "is not a local path" preflight "$dir"

dir="$(tree aliased)"
printf 'mock_provider "aws" {\n  alias = "other"\n}\n\nrun "plan" {\n  command = plan\n}\n' >"$dir/tests/suite.tftest.hcl"
expect_status 1 "preflight refuses an aliased mock, which leaves the default configuration unmocked" 'mock_provider "aws" has an alias' preflight "$dir"

dir="$(tree aliasedextra)"
printf '\nmock_provider "aws" {\n  alias = "other"\n}\n' >>"$dir/tests/suite.tftest.hcl"
expect_status 1 "preflight refuses an aliased mock next to a default one" 'mock_provider "aws" has an alias' preflight "$dir"

dir="$(tree remapped)"
printf 'mock_provider "aws" {}\n\nrun "plan" {\n  command = plan\n  providers = {\n    aws = aws\n  }\n}\n' >"$dir/tests/suite.tftest.hcl"
expect_status 1 "preflight refuses a run block that remaps providers" 'run "plan" sets providers' preflight "$dir"

dir="$(tree aliasword)"
printf 'mock_provider "aws" {\n  # alias = "in a comment"\n  mock_data "aws_region" {\n    defaults = { name = "alias = x" }\n  }\n}\n\nrun "plan" {\n  command = plan\n  variables {\n    providers = "a variable of that name"\n  }\n}\n' >"$dir/tests/suite.tftest.hcl"
expect_status 0 "preflight accepts the words alias and providers in comments, strings and nested blocks" "" preflight "$dir"

dir="$(tree strip)"
printf '\n  provider "aws" {\n    region = "us-east-1"\n  }\n' >>"$dir/child/main.tf"
removed="$(python3 -I "$PREFLIGHT" strip "$dir/child")"
if [[ "$removed" != "1" ]] || grep -q 'provider "aws"' "$dir/child/main.tf"; then
  fail "strip must remove the indented provider block (removed: $removed)"
else
  expect_status 0 "strip removes an indented provider block, after which the tree is accepted" "" preflight "$dir"
fi

# --- Report comparison -------------------------------------------------------

# report <file> <run> [<run>...] writes a report in which every run plans one
# resource aws_s3_bucket.this with bucket = "example".
report() {
  local file=$1
  shift
  python3 -I - "$file" "$@" <<'PY'
import json
import sys

runs = sys.argv[2:]
with open(sys.argv[1], "w") as out:
    out.write(json.dumps({"type": "test_abstract", "test_abstract": {"tests/suite.tftest.hcl": runs}}) + "\n")
    for run in runs:
        change = {"address": "aws_s3_bucket.this", "change": {"actions": ["create"], "after": {"bucket": "example"}, "after_unknown": {}}}
        out.write(json.dumps({"type": "test_plan", "@testrun": run, "test_plan": {"resource_changes": [change]}}) + "\n")
        out.write(json.dumps({"type": "test_run", "@testrun": run, "test_run": {"status": "pass"}}) + "\n")
PY
}
compare() {
  python3 -I "$CHECK" --expect "$1" --status 0 "${@:2}"
}

report "$WORK/a.json" first second refused
report "$WORK/b.json" third
report "$WORK/dup.json" first

cat >"$WORK/good.expect" <<'TXT'
first | aws_s3_bucket.this | bucket | "example"
second | aws_s3_bucket.this | - | <present>
refused | - | - | <validation only>
third | aws_s3_bucket.this | bucket | "example"
TXT
expect_status 0 "comparison passes when every run has an expectation or is named validation only" "4 expectations in 4 runs" compare "$WORK/good.expect" "$WORK/a.json" "$WORK/b.json"

grep -v '^second ' "$WORK/good.expect" >"$WORK/dropped.expect"
expect_status 1 "comparison fails when the last expectation of a planning run is dropped" "second: the run has no expectation" compare "$WORK/dropped.expect" "$WORK/a.json" "$WORK/b.json"

grep -v '^refused ' "$WORK/good.expect" >"$WORK/unnamed.expect"
expect_status 1 "comparison fails when a validation-only run is not named" "refused: the run has no expectation" compare "$WORK/unnamed.expect" "$WORK/a.json" "$WORK/b.json"

{
  cat "$WORK/good.expect"
  echo 'refused | aws_s3_bucket.this | - | <present>'
} >"$WORK/both.expect"
expect_status 1 "comparison fails when a run is validation only and also has expectations" "marked validation only, but it also has expectations" compare "$WORK/both.expect" "$WORK/a.json" "$WORK/b.json"

{
  cat "$WORK/good.expect"
  echo 'gone | - | - | <validation only>'
} >"$WORK/gone.expect"
expect_status 1 "comparison fails when a validation-only line names no run" "no suite has this run" compare "$WORK/gone.expect" "$WORK/a.json" "$WORK/b.json"

expect_status 1 "comparison fails when two suites use the same run name" "run name first is used in" compare "$WORK/good.expect" "$WORK/a.json" "$WORK/b.json" "$WORK/dup.json"

sed 's/"example"/"other"/' "$WORK/good.expect" >"$WORK/wrong.expect"
expect_status 1 "comparison fails on a different planned value" 'bucket is "example", expected "other"' compare "$WORK/wrong.expect" "$WORK/a.json" "$WORK/b.json"

# Apply order: a log in which run "off" deletes the HTTPS listener before it
# updates port 80, and run "on" creates it before the update. The last three
# lines are the teardown of the file, logged under the last run's name; it is
# not part of that run.
cat >"$WORK/apply.log" <<'TXT'
2026-01-01T00:00:00.000Z [DEBUG] TestFileRunner: starting apply for on
2026-01-01T00:00:00.001Z [DEBUG] aws_lb_listener.https[0]: applying the planned Create change
2026-01-01T00:00:00.002Z [DEBUG] aws_lb_listener.http[0]: applying the planned Update change
2026-01-01T00:00:00.003Z [DEBUG] TestFileRunner: completed apply for on
2026-01-01T00:00:00.004Z [DEBUG] TestFileRunner: starting apply for off
2026-01-01T00:00:00.005Z [DEBUG] aws_lb_listener.https[0]: applying the planned Delete change
2026-01-01T00:00:00.006Z [DEBUG] aws_lb_listener.http[0]: applying the planned Update change
2026-01-01T00:00:00.007Z [DEBUG] TestFileRunner: completed apply for off
2026-01-01T00:00:00.008Z [DEBUG] TestFileRunner: starting apply for off
2026-01-01T00:00:00.009Z [DEBUG] aws_s3_bucket.this: applying the planned Delete change
2026-01-01T00:00:00.010Z [DEBUG] TestFileRunner: completed apply for off
TXT
report "$WORK/apply.json" on off
compare_apply() {
  python3 -I "$CHECK" --expect "$1" --status 0 --apply-log "$WORK/apply.log" "$WORK/apply.json"
}
cat >"$WORK/order.expect" <<'TXT'
apply:on | aws_lb_listener.https[0] Create | before | aws_lb_listener.http[0] Update
apply:off | aws_lb_listener.https[0] | action | "Delete"
apply:off | aws_s3_bucket.this | action | <none>
TXT
expect_status 0 "apply order: an order the log shows is accepted" "" compare_apply "$WORK/order.expect"
cat >"$WORK/unsafe.expect" <<'TXT'
apply:on | aws_lb_listener.https[0] Create | before | aws_lb_listener.http[0] Update
apply:off | aws_lb_listener.http[0] Update | before | aws_lb_listener.https[0] Delete
TXT
expect_status 1 "apply order: an action that starts after the one it must precede is reported" "must start before" compare_apply "$WORK/unsafe.expect"
cat >"$WORK/noaction.expect" <<'TXT'
apply:on | aws_lb_listener.https[0] | action | <none>
apply:off | aws_lb_listener.https[0] | action | "Delete"
TXT
expect_status 1 "apply order: an action on a resource that must stay untouched is reported" "expected <none>" compare_apply "$WORK/noaction.expect"

# --- The environment terraform gets ------------------------------------------

# A stand-in for the terraform binary that records its environment and fails,
# so no plan runs. The script must hand it no credential, an own HOME, a PATH
# without the caller's directories and, after init, proxies that refuse.
mkdir "$WORK/fake" "$WORK/env"
cat >"$WORK/fake/terraform" <<FAKE
#!/bin/bash
/usr/bin/env >"$WORK/env/\$1.env"
case "\$1" in
  init | graph) exit 0 ;;
  *) exit 1 ;;
esac
FAKE
chmod +x "$WORK/fake/terraform"
mkdir -p "$WORK/minitree/modules/bifrost/tests"
printf 'resource "aws_s3_bucket" "this" {\n  bucket = "example"\n}\n' >"$WORK/minitree/modules/bifrost/main.tf"
printf 'mock_provider "aws" {}\n\nrun "plan" {\n  command = plan\n}\n' >"$WORK/minitree/modules/bifrost/tests/nested_plan.tftest.hcl"
printf 'plan | aws_s3_bucket.this | - | <present>\n' >"$WORK/minitree/modules/bifrost/tests/nested_plan.expect"
status=0
AWS_ACCESS_KEY_ID=canary ARM_CLIENT_SECRET=canary GOOGLE_APPLICATION_CREDENTIALS=/canary \
  NESTED_PLAN_TREE="$WORK/minitree" TERRAFORM="$WORK/fake/terraform" \
  bash "$SCRIPT_DIR/nested_plan.test.sh" >"$WORK/out.log" 2>&1 || status=$?
if [[ $status -ne 1 ]]; then
  fail "environment: the script must fail on the stand-in's failed test run with exit 1, got $status: $(tail -3 "$WORK/out.log" | tr '\n' ' ')"
fi
for phase in init test; do
  file="$WORK/env/$phase.env"
  if [[ ! -f "$file" ]]; then
    fail "environment: terraform $phase was not run"
    continue
  fi
  if grep -qE '^(AWS_ACCESS_KEY_ID|ARM_CLIENT_SECRET|GOOGLE_APPLICATION_CREDENTIALS)=' "$file"; then
    fail "environment: terraform $phase received a cloud credential variable"
  elif grep -qxF "HOME=$HOME" "$file" || grep -qxF "PATH=$PATH" "$file"; then
    fail "environment: terraform $phase received the caller's HOME or PATH"
  else
    echo "PASS: environment: terraform $phase gets no credential variable, its own HOME and its own PATH"
  fi
done
if [[ -f "$WORK/env/test.env" ]] && grep -qxF 'HTTPS_PROXY=http://127.0.0.1:9' "$WORK/env/test.env"; then
  echo "PASS: environment: terraform test runs behind a proxy that refuses connections"
else
  fail "environment: terraform test did not get the refusing proxy"
fi

if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: nested plan self-test"
