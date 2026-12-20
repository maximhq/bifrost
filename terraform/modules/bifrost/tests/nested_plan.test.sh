#!/usr/bin/env bash
set -euo pipefail

# Checks resources planned inside nested modules, which a terraform test run
# block cannot read. It copies the terraform/ tree to a scratch directory, runs
# tests/nested_plan.tftest.hcl there with `terraform test -json -verbose`
# against mocked providers, and compares the planned resources of every run
# with tests/nested_plan.expect (nested_plan_check.py). Each
# tests/examples/<example>.tftest.hcl is run the same way inside the scratch
# copy of terraform/examples/<example>. tests/nested_apply.tftest.hcl, when
# present, holds runs that apply one after another on shared mocked state; the
# order Terraform starts their resource actions in is read from its debug log.
#
# No run may configure a real provider:
#   - the root module declares no required_providers (callers configure only
#     the cloud they use) and mock_provider replaces only declared providers,
#     so each scratch directory gets an override file that declares them;
#   - the root module's own provider block is removed from the scratch copy,
#     because a provider configured inside a nested module cannot be mocked;
#   - nested_plan_preflight.py then reads every module the runs load and stops
#     the script before any plan if a nested module configures a provider or a
#     used provider has no mock;
#   - terraform runs with an empty environment (its own HOME, a PATH that holds
#     terraform only), and after init with a proxy that refuses every
#     connection, inside a network namespace without interfaces where the
#     platform allows one.
#
# Usage: nested_plan.test.sh [--preflight-only]
#   --preflight-only  stop after the provider preflight, before any init
#   TERRAFORM         optional: the terraform binary (default: terraform on PATH)
#   NESTED_PLAN_TREE  optional: the terraform/ tree to test (default: this one)
# Passed through to terraform init only: TF_CLI_CONFIG_FILE, TF_PLUGIN_CACHE_DIR,
# TF_PLUGIN_CACHE_MAY_BREAK_DEPENDENCY_LOCK_FILE and the proxy variables.
# Exit codes: 0 every expectation holds, 1 a run or an expectation failed,
# 2 setup error or refused by the preflight.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TERRAFORM_TREE="${NESTED_PLAN_TREE:-$(cd "$SCRIPT_DIR/../../.." && pwd)}"
TESTS_DIR="$TERRAFORM_TREE/modules/bifrost/tests"
PREFLIGHT_ONLY=0
if [[ "${1:-}" == "--preflight-only" ]]; then
  PREFLIGHT_ONLY=1
fi

TERRAFORM_BIN="$(command -v "${TERRAFORM:-terraform}" || true)"
# A relative path names the binary from the caller's directory; link it by
# its absolute path, so the private PATH below still reaches it.
if [[ -n "$TERRAFORM_BIN" && "$TERRAFORM_BIN" != /* ]]; then
  TERRAFORM_BIN="$(cd "$(dirname "$TERRAFORM_BIN")" && pwd)/$(basename "$TERRAFORM_BIN")"
fi
if [[ -z "$TERRAFORM_BIN" && $PREFLIGHT_ONLY -eq 0 ]]; then
  echo "ERROR: terraform binary '${TERRAFORM:-terraform}' not found" >&2
  exit 2
fi

DECLARED_PROVIDERS="aws,google,azurerm,kubernetes,random,tls"

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT
# The resolved path, so the tree check below sees no symlink in its ancestors.
WORK="$(cd "$WORK" && pwd -P)"
mkdir "$WORK/terraform" "$WORK/home" "$WORK/bin"
(cd "$TERRAFORM_TREE" && tar -cf - --exclude=.terraform --exclude=.terraform.lock.hcl .) | tar -xf - -C "$WORK/terraform"
# The one-click examples read the shared config from deploy/. It sits outside
# the copied tree, so it is opened from the source tree's parent one
# component at a time without following a link (a linked deploy/ directory
# is refused too), and only a regular file is copied.
SOURCE_ROOT="$(cd "$TERRAFORM_TREE/.." && pwd -P)"
SHARED_CONFIG="$SOURCE_ROOT/deploy/config.postgres.json"
if [[ -e "$SHARED_CONFIG" || -L "$SHARED_CONFIG" || -L "$SOURCE_ROOT/deploy" ]]; then
  mkdir "$WORK/deploy"
  if ! python3 -I "$SCRIPT_DIR/nested_plan_preflight.py" copy "$SOURCE_ROOT" deploy/config.postgres.json "$WORK/deploy/config.postgres.json"; then
    echo "ERROR: refusing deploy/config.postgres.json: it is a symlink or not a regular file" >&2
    exit 2
  fi
fi
SCRATCH_MODULE="$WORK/terraform/modules/bifrost"

# Before anything is written into the copy: the scratch tree is private and
# holds only directories and regular files, so a symlink carried over from
# the source tree cannot send a generated file anywhere else.
if ! python3 -I "$SCRIPT_DIR/nested_plan_preflight.py" tree "$WORK"; then
  echo "ERROR: refusing to write into the scratch copy: it holds a symlink or a special file" >&2
  exit 2
fi

# fresh_write <path> writes stdin to a new file at <path>, never through an
# existing entry.
fresh_write() {
  rm -f -- "$1"
  (set -o noclobber && cat >"$1")
}

# write_provider_override <dir> declares every provider the mocks replace.
write_provider_override() {
  local name
  {
    echo "terraform {"
    echo "  required_providers {"
    for name in ${DECLARED_PROVIDERS//,/ }; do
      echo "    $name = { source = \"hashicorp/$name\" }"
    done
    echo "  }"
    echo "}"
  } | fresh_write "$1/nested_plan_override.tf"
}

python3 -I "$SCRIPT_DIR/nested_plan_preflight.py" strip "$SCRATCH_MODULE" >/dev/null

# Suites: "<directory terraform test runs in>|<report name>|<test file>".
suites=("$SCRATCH_MODULE|module|tests/nested_plan.tftest.hcl")
# Test files are read from the checked copy, not the source tree.
if [[ -f "$SCRATCH_MODULE/tests/nested_apply.tftest.hcl" ]]; then
  suites+=("$SCRATCH_MODULE|apply|tests/nested_apply.tftest.hcl")
fi
for example_test in "$SCRATCH_MODULE"/tests/examples/*.tftest.hcl; do
  [[ -f "$example_test" ]] || continue
  example="$(basename "$example_test" .tftest.hcl)"
  example_dir="$WORK/terraform/examples/$example"
  if [[ ! -d "$example_dir" ]]; then
    echo "ERROR: tests/examples/$example.tftest.hcl names no directory under terraform/examples" >&2
    exit 2
  fi
  mkdir -p "$example_dir/tests"
  fresh_write "$example_dir/tests/nested_plan.tftest.hcl" <"$example_test"
  suites+=("$example_dir|example-$example|tests/nested_plan.tftest.hcl")
done

for suite in "${suites[@]}"; do
  IFS='|' read -r dir name test_file <<<"$suite"
  write_provider_override "$dir"
  if ! python3 -I "$SCRIPT_DIR/nested_plan_preflight.py" check --declared "$DECLARED_PROVIDERS" "$dir" "$dir/$test_file"; then
    echo "ERROR: refusing to plan $name: the preflight above found a provider that would not be mocked" >&2
    exit 2
  fi
done
if [[ $PREFLIGHT_ONLY -eq 1 ]]; then
  echo "PASS: provider preflight (${#suites[@]} suites)"
  exit 0
fi

ln -s "$TERRAFORM_BIN" "$WORK/bin/terraform"
BASE_ENV=(HOME="$WORK/home" PATH="$WORK/bin" TF_IN_AUTOMATION=1 CHECKPOINT_DISABLE=1 AWS_EC2_METADATA_DISABLED=true)
INIT_ENV=()
for name in TF_CLI_CONFIG_FILE TF_PLUGIN_CACHE_DIR TF_PLUGIN_CACHE_MAY_BREAK_DEPENDENCY_LOCK_FILE HTTP_PROXY HTTPS_PROXY NO_PROXY http_proxy https_proxy no_proxy; do
  if [[ -n "${!name:-}" ]]; then
    INIT_ENV+=("$name=${!name}")
  fi
done
# After init nothing may leave the machine: every proxy variable points at a
# port that refuses connections, and where an unprivileged network namespace
# is available terraform runs inside one that has no interface at all.
OFFLINE_ENV=(HTTP_PROXY=http://127.0.0.1:9 HTTPS_PROXY=http://127.0.0.1:9 ALL_PROXY=http://127.0.0.1:9 NO_PROXY=)
OFFLINE=()
UNSHARE="$(command -v unshare || true)"
if [[ -n "$UNSHARE" ]] && "$UNSHARE" -rn true 2>/dev/null; then
  OFFLINE=("$UNSHARE" -rn)
fi

# tf_init <dir> <name> downloads providers; the only step that uses the network.
tf_init() {
  if ! (cd "$1" && env -i "${BASE_ENV[@]}" "${INIT_ENV[@]}" terraform init -backend=false -input=false) >"$WORK/$2.init.log" 2>&1; then
    echo "ERROR: terraform init failed in $2" >&2
    tail -20 "$WORK/$2.init.log" >&2
    exit 2
  fi
}

# tf_offline <dir> <terraform args...> runs terraform with no credentials and
# no network. Extra environment comes from TF_EXTRA_ENV.
TF_EXTRA_ENV=()
tf_offline() {
  local dir=$1
  shift
  (cd "$dir" && env -i "${BASE_ENV[@]}" "${OFFLINE_ENV[@]}" "${TF_EXTRA_ENV[@]}" "${OFFLINE[@]}" terraform "$@")
}

status=0
reports=()
inited=""
for suite in "${suites[@]}"; do
  IFS='|' read -r dir name test_file <<<"$suite"
  if [[ "$inited" != *"|$dir|"* ]]; then
    tf_init "$dir" "$name"
    inited="$inited|$dir|"
  fi
  TF_EXTRA_ENV=()
  if [[ "$name" == "apply" ]]; then
    TF_EXTRA_ENV=(TF_LOG_CORE=DEBUG TF_LOG_PATH="$WORK/apply.log")
  fi
  tf_offline "$dir" test -json -verbose -filter="$test_file" >"$WORK/$name.json" 2>"$WORK/$name.err" || status=$?
  reports+=("$WORK/$name.json")
done
TF_EXTRA_ENV=()

# The dependency graph of the root module, from configuration alone. It shows
# the order Terraform applies resources in, which a plan does not.
if ! tf_offline "$SCRATCH_MODULE" graph >"$WORK/graph.dot" 2>"$WORK/graph.err"; then
  echo "ERROR: terraform graph failed" >&2
  tail -20 "$WORK/graph.err" >&2
  exit 2
fi

check_args=(--expect "$TESTS_DIR/nested_plan.expect" --status "$status" --graph "$WORK/graph.dot")
if [[ -f "$WORK/apply.log" ]]; then
  check_args+=(--apply-log "$WORK/apply.log")
fi
python3 -I "$SCRIPT_DIR/nested_plan_check.py" "${check_args[@]}" "${reports[@]}"
