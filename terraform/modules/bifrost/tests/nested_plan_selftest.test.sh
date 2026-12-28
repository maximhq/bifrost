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
# The resolved path: the preflight refuses a path with a symlink component.
WORK="$(cd "$WORK" && pwd -P)"
FAILED=0
fail() {
  echo "FAIL: $*" >&2
  FAILED=1
}

# run_limited <seconds> <command...> runs the command and stops it after the
# given time with exit 124, so a call that blocks (a FIFO opened for reading)
# fails instead of hanging. Python does the timing, so the self-test needs no
# timeout command.
run_limited() {
  python3 -I -c 'import subprocess, sys
try:
    sys.exit(subprocess.run(sys.argv[2:], timeout=float(sys.argv[1])).returncode)
except subprocess.TimeoutExpired:
    sys.exit(124)' "$@"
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
if [[ "$removed" != "1" ]] || [[ ! -f "$dir/child/main.tf" ]] || grep -q 'provider "aws"' "$dir/child/main.tf"; then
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

# --- strip stays inside the tree --------------------------------------------
# strip rewrites files of a scratch copy. A link or a special file in that copy
# must not let it write anywhere else, so it refuses symlinked files, a
# symlinked module directory and non-regular files, and it writes each
# stripped file as a new file, so a hard link to a file outside the tree is
# left as it was. Each case holds a sentinel outside the tree.

# sentinel <name>: writes a file with a provider block outside every tree and
# prints its path.
sentinel() {
  mkdir -p "$WORK/outside"
  printf 'provider "aws" {\n  region = "us-east-1"\n}\n' >"$WORK/outside/$1.tf"
  cp "$WORK/outside/$1.tf" "$WORK/outside/$1.orig"
  printf '%s\n' "$WORK/outside/$1.tf"
}

# expect_untouched <case> <sentinel>: the sentinel still holds what it held.
expect_untouched() {
  if cmp -s "$2" "${2%.tf}.orig"; then
    echo "PASS: $1: the file outside the tree is unchanged"
  else
    fail "$1: strip rewrote $2, which is outside the tree"
  fi
}

# A symlinked .tf file is refused and its target is left alone.
dir="$(tree strip-symlink-file)"
target="$(sentinel symlink-file)"
ln -s "$target" "$dir/child/linked.tf"
expect_status 1 "strip refuses a symlinked file" "linked.tf" run_limited 20 python3 -I "$PREFLIGHT" strip "$dir/child"
expect_untouched "strip refuses a symlinked file" "$target"

# A module directory that is itself a symlink is refused.
dir="$(tree strip-symlink-dir)"
target="$(sentinel symlink-dir)"
mkdir -p "$WORK/outside/module"
mv "$target" "$WORK/outside/module/main.tf"
mv "${target%.tf}.orig" "$WORK/outside/module/main.orig"
ln -s "$WORK/outside/module" "$dir/linked-module"
expect_status 1 "strip refuses a symlinked module directory" "linked-module" run_limited 20 python3 -I "$PREFLIGHT" strip "$dir/linked-module"
expect_untouched "strip refuses a symlinked module directory" "$WORK/outside/module/main.tf"

# A .tf entry that is not a regular file is refused without being opened, so
# a named pipe cannot block the run.
dir="$(tree strip-fifo)"
mkfifo "$dir/child/pipe.tf"
expect_status 1 "strip refuses a .tf entry that is not a regular file" "pipe.tf" run_limited 20 python3 -I "$PREFLIGHT" strip "$dir/child"

# A hard link to a file outside the tree: the tree's copy is stripped and the
# outside file keeps its provider block.
dir="$(tree strip-hardlink)"
target="$(sentinel hardlink)"
ln "$target" "$dir/child/hardlinked.tf"
# The sentinel holds only a provider block, so the stripped copy is empty.
: >"$WORK/hardlink-expected.tf"
expect_status 0 "strip handles a hard-linked file" "" run_limited 20 python3 -I "$PREFLIGHT" strip "$dir/child"
expect_untouched "strip writes a new file for a hard-linked one" "$target"
if [[ ! -f "$dir/child/hardlinked.tf" || -L "$dir/child/hardlinked.tf" ]]; then
  fail "strip handles a hard-linked file: the copy inside the tree is missing or not a regular file"
elif [[ "$(stat -c %h "$dir/child/hardlinked.tf" 2>/dev/null || stat -f %l "$dir/child/hardlinked.tf")" != 1 ]]; then
  fail "strip handles a hard-linked file: the copy inside the tree is still linked to the outside file"
elif ! cmp -s "$dir/child/hardlinked.tf" "$WORK/hardlink-expected.tf"; then
  fail "strip handles a hard-linked file: the copy inside the tree is not the stripped file: $(tr '\n' ' ' <"$dir/child/hardlinked.tf")"
else
  echo "PASS: strip handles a hard-linked file: the copy inside the tree is stripped"
fi

# Unchanged: a plain regular file with a provider block is stripped in place
# and keeps its mode.
dir="$(tree strip-regular)"
printf 'provider "aws" {}\nlocals { x = 1 }\n' >"$dir/child/plain.tf"
chmod 0640 "$dir/child/plain.tf"
expect_status 0 "strip removes the provider block of a regular file" "" run_limited 20 python3 -I "$PREFLIGHT" strip "$dir/child"
if [[ ! -f "$dir/child/plain.tf" ]] || grep -q 'provider' "$dir/child/plain.tf" || ! grep -q 'locals' "$dir/child/plain.tf"; then
  fail "strip removes the provider block of a regular file: got $(tr '\n' ' ' <"$dir/child/plain.tf")"
fi
[[ "$(stat -c %a "$dir/child/plain.tf" 2>/dev/null || stat -f %Lp "$dir/child/plain.tf")" == 640 ]] \
  || fail "strip keeps the mode of a regular file it rewrites"

# --- the scratch tree is checked before anything is written ---------------
# The runner writes overrides and copies test files into its scratch copy, so
# the whole copy must hold only directories and regular files, the copy's path
# must not go through a symlink, and no other user may write its root.

mkdir -p "$WORK/private/a/b"
chmod 0700 "$WORK/private"
printf 'locals {}\n' >"$WORK/private/a/b/main.tf"
expect_status 0 "tree accepts a private tree of directories and regular files" "" python3 -I "$PREFLIGHT" tree "$WORK/private"

mkdir -p "$WORK/private-link/a" "$WORK/outside-tree"
chmod 0700 "$WORK/private-link"
ln -s "$WORK/outside-tree" "$WORK/private-link/a/linked"
expect_status 1 "tree refuses a symlinked directory below the root" "linked" python3 -I "$PREFLIGHT" tree "$WORK/private-link"

ln -s "$WORK/private" "$WORK/alias"
expect_status 1 "tree refuses a root reached through a symlinked ancestor" "symlink" python3 -I "$PREFLIGHT" tree "$WORK/alias/a"
expect_status 1 "strip refuses a directory reached through a symlinked ancestor" "symlink" python3 -I "$PREFLIGHT" strip "$WORK/alias/a/b"

mkdir -p "$WORK/shared-root"
chmod 0777 "$WORK/shared-root"
expect_status 1 "tree refuses a root other users can write" "other users" python3 -I "$PREFLIGHT" tree "$WORK/shared-root"

mkfifo "$WORK/private/a/pipe"
expect_status 1 "tree refuses a special file below the root" "pipe" python3 -I "$PREFLIGHT" tree "$WORK/private"
rm -f "$WORK/private/a/pipe"

# The runner itself refuses a source tree whose copy would hold a symlink,
# before it writes an override or copies a test file: the example tests
# directory here points outside, and nothing may land there.
mkdir -p "$WORK/linktree/modules/bifrost/tests" "$WORK/linktree/examples/demo" "$WORK/runner-outside"
cp "$WORK/minitree/modules/bifrost/main.tf" "$WORK/linktree/modules/bifrost/main.tf"
cp "$WORK/minitree/modules/bifrost/tests/nested_plan.tftest.hcl" "$WORK/linktree/modules/bifrost/tests/"
cp "$WORK/minitree/modules/bifrost/tests/nested_plan.expect" "$WORK/linktree/modules/bifrost/tests/"
printf 'demo | - | - | <validation only>\n' >>"$WORK/linktree/modules/bifrost/tests/nested_plan.expect"
mkdir -p "$WORK/linktree/modules/bifrost/tests/examples"
printf 'run "plan" {\n  command = plan\n}\n' >"$WORK/linktree/modules/bifrost/tests/examples/demo.tftest.hcl"
ln -s "$WORK/runner-outside" "$WORK/linktree/examples/demo/tests"
status=0
NESTED_PLAN_TREE="$WORK/linktree" TERRAFORM="$WORK/fake/terraform" \
  bash "$SCRIPT_DIR/nested_plan.test.sh" >"$WORK/out.log" 2>&1 || status=$?
if [[ -n "$(ls -A "$WORK/runner-outside")" ]]; then
  fail "runner: wrote into $WORK/runner-outside through a symlink in the copied tree"
elif [[ $status -ne 2 ]]; then
  fail "runner: a symlink in the copied tree must stop the run with exit 2, got $status: $(tail -3 "$WORK/out.log" | tr '\n' ' ')"
else
  echo "PASS: runner: a symlink in the copied tree stops the run before any write"
fi

# The shared config the one-click examples read sits outside the terraform/
# tree, so the copy above does not carry it: the runner opens it without
# following a link and refuses anything but a regular file.
mkdir -p "$WORK/cfgtree/deploy"
cp -R "$WORK/minitree" "$WORK/cfgtree/terraform"
printf '{"outside": "sentinel"}\n' >"$WORK/cfg-outside.json"
ln -s "$WORK/cfg-outside.json" "$WORK/cfgtree/deploy/config.postgres.json"
expect_status 2 "runner: a linked deploy/config.postgres.json stops the run before it is copied" "config.postgres.json" \
  env NESTED_PLAN_TREE="$WORK/cfgtree/terraform" TERRAFORM="$WORK/fake/terraform" bash "$SCRIPT_DIR/nested_plan.test.sh"
rm -f "$WORK/cfgtree/deploy/config.postgres.json"
printf '{"copied": "regular-config-sentinel"}\n' >"$WORK/cfgtree/deploy/config.postgres.json"
cp "$WORK/cfgtree/deploy/config.postgres.json" "$WORK/cfg-expected.json"
# This stand-in succeeds at init only when the scratch copy holds the same
# bytes as the source config (three levels above the module directory the
# runner plans in), so a skipped or empty copy stops the run at init (exit 2).
mkdir -p "$WORK/cfgfake"
cat >"$WORK/cfgfake/terraform" <<FAKE
#!/bin/bash
case "\$1" in
  init) /usr/bin/cmp -s ../../../deploy/config.postgres.json "$WORK/cfg-expected.json" ;;
  graph) exit 0 ;;
  *) exit 1 ;;
esac
FAKE
chmod +x "$WORK/cfgfake/terraform"
expect_status 1 "runner: a regular deploy/config.postgres.json is copied byte for byte and the run goes on" "" \
  env NESTED_PLAN_TREE="$WORK/cfgtree/terraform" TERRAFORM="$WORK/cfgfake/terraform" bash "$SCRIPT_DIR/nested_plan.test.sh"

# A linked directory on the way to the file is refused too: here deploy/
# itself points outside the source tree at a regular config.
mkdir -p "$WORK/cfgdir-outside"
printf '{"outside": "sentinel"}\n' >"$WORK/cfgdir-outside/config.postgres.json"
rm -rf "$WORK/cfgtree/deploy"
ln -s "$WORK/cfgdir-outside" "$WORK/cfgtree/deploy"
expect_status 2 "runner: a linked deploy directory stops the run before the config is copied" "config.postgres.json" \
  env NESTED_PLAN_TREE="$WORK/cfgtree/terraform" TERRAFORM="$WORK/fake/terraform" bash "$SCRIPT_DIR/nested_plan.test.sh"

# A relative TERRAFORM path names the binary from the caller's directory: the
# runner (nested_plan.test.sh) resolves it before linking it into its private PATH, so
# the stand-in still runs.
rm -f "$WORK/env/init.env"
( cd "$WORK" && env NESTED_PLAN_TREE="$WORK/minitree" TERRAFORM=./fake/terraform bash "$SCRIPT_DIR/nested_plan.test.sh" ) >"$WORK/out.log" 2>&1 || true
if [[ -f "$WORK/env/init.env" ]]; then
  echo "PASS: runner (nested_plan.test.sh): a relative TERRAFORM path still reaches the binary"
else
  fail "runner (nested_plan.test.sh): a relative TERRAFORM path does not reach the binary: $(tail -2 "$WORK/out.log" | tr '\n' ' ')"
fi

# A relative TERRAFORM path names the binary from the caller's directory: the
# runner (root_inputs.test.sh) resolves it before linking it into its private PATH, so
# the stand-in still runs.
rm -f "$WORK/env/init.env"
mkdir -p "$WORK/roottree"
cp -R "$WORK/minitree/modules" "$WORK/roottree/"
printf 'mock_provider "aws" {}\n\nrun "plan" {\n  command = plan\n}\n' >"$WORK/roottree/modules/bifrost/tests/root_access_inputs.tftest.hcl"
( cd "$WORK" && env NESTED_PLAN_TREE="$WORK/roottree" TERRAFORM=./fake/terraform bash "$SCRIPT_DIR/root_inputs.test.sh" ) >"$WORK/out.log" 2>&1 || true
if [[ -f "$WORK/env/init.env" ]]; then
  echo "PASS: runner (root_inputs.test.sh): a relative TERRAFORM path still reaches the binary"
else
  fail "runner (root_inputs.test.sh): a relative TERRAFORM path does not reach the binary: $(tail -2 "$WORK/out.log" | tr '\n' ' ')"
fi

if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: nested plan self-test"
