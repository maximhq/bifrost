#!/usr/bin/env bash
set -euo pipefail
# Runs tests/root_access_inputs.tftest.hcl against the root module, offline,
# with mocked providers. The root module declares no required_providers and
# configures its own azurerm provider, so mock_provider cannot replace them in
# place. As tests/nested_plan.test.sh does, this copies the terraform/ tree to
# a private scratch directory, checks the copy holds only directories and
# regular files, declares every provider in an override file, removes the
# root provider block, and refuses to plan unless every provider the modules
# use has a mock in the test file. Terraform then runs with its own HOME and
# PATH, no cloud credential variables, and, after init, a proxy that refuses
# every connection.
#
# Usage: root_inputs.test.sh
#   TERRAFORM         optional: the terraform binary (default: terraform on PATH)
#   NESTED_PLAN_TREE  optional: the terraform/ tree to test (default: this one)
# Passed through to terraform init only: TF_CLI_CONFIG_FILE, TF_PLUGIN_CACHE_DIR,
# TF_PLUGIN_CACHE_MAY_BREAK_DEPENDENCY_LOCK_FILE and the proxy variables.
# Exit codes: 0 every run passed, 1 a run failed, 2 setup error or refused.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TERRAFORM_TREE="${NESTED_PLAN_TREE:-$(cd "$SCRIPT_DIR/../../.." && pwd)}"
TEST_FILE="tests/root_access_inputs.tftest.hcl"
DECLARED_PROVIDERS="aws,google,azurerm,kubernetes,random,tls"

TERRAFORM_BIN="$(command -v "${TERRAFORM:-terraform}" || true)"
# A relative path names the binary from the caller's directory; link it by
# its absolute path, so the private PATH below still reaches it.
if [[ -n "$TERRAFORM_BIN" && "$TERRAFORM_BIN" != /* ]]; then
  TERRAFORM_BIN="$(cd "$(dirname "$TERRAFORM_BIN")" && pwd)/$(basename "$TERRAFORM_BIN")"
fi
if [[ -z "$TERRAFORM_BIN" ]]; then
  echo "ERROR: terraform binary '${TERRAFORM:-terraform}' not found" >&2
  exit 2
fi

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT
WORK="$(cd "$WORK" && pwd -P)"
mkdir "$WORK/terraform" "$WORK/home" "$WORK/bin"
(cd "$TERRAFORM_TREE" && tar -cf - --exclude=.terraform --exclude=.terraform.lock.hcl .) | tar -xf - -C "$WORK/terraform"
SCRATCH_MODULE="$WORK/terraform/modules/bifrost"

if ! python3 -I "$SCRIPT_DIR/nested_plan_preflight.py" tree "$WORK"; then
  echo "ERROR: refusing to write into the scratch copy: it holds a symlink or a special file" >&2
  exit 2
fi

{
  echo "terraform {"
  echo "  required_providers {"
  for name in ${DECLARED_PROVIDERS//,/ }; do
    echo "    $name = { source = \"hashicorp/$name\" }"
  done
  echo "  }"
  echo "}"
} | (set -o noclobber && cat >"$SCRATCH_MODULE/root_inputs_override.tf")

python3 -I "$SCRIPT_DIR/nested_plan_preflight.py" strip "$SCRATCH_MODULE" >/dev/null
if ! python3 -I "$SCRIPT_DIR/nested_plan_preflight.py" check --declared "$DECLARED_PROVIDERS" "$SCRATCH_MODULE" "$SCRATCH_MODULE/$TEST_FILE"; then
  echo "ERROR: refusing to plan: the preflight above found a provider that would not be mocked" >&2
  exit 2
fi

ln -s "$TERRAFORM_BIN" "$WORK/bin/terraform"
BASE_ENV=(HOME="$WORK/home" PATH="$WORK/bin" TF_IN_AUTOMATION=1 CHECKPOINT_DISABLE=1 AWS_EC2_METADATA_DISABLED=true)
INIT_ENV=()
for name in TF_CLI_CONFIG_FILE TF_PLUGIN_CACHE_DIR TF_PLUGIN_CACHE_MAY_BREAK_DEPENDENCY_LOCK_FILE HTTP_PROXY HTTPS_PROXY NO_PROXY http_proxy https_proxy no_proxy; do
  if [[ -n "${!name:-}" ]]; then
    INIT_ENV+=("$name=${!name}")
  fi
done
OFFLINE_ENV=(HTTP_PROXY=http://127.0.0.1:9 HTTPS_PROXY=http://127.0.0.1:9 ALL_PROXY=http://127.0.0.1:9 NO_PROXY=)

if ! (cd "$SCRATCH_MODULE" && env -i "${BASE_ENV[@]}" "${INIT_ENV[@]}" terraform init -backend=false -input=false) >"$WORK/init.log" 2>&1; then
  echo "ERROR: terraform init failed" >&2
  tail -20 "$WORK/init.log" >&2
  exit 2
fi
if (cd "$SCRATCH_MODULE" && env -i "${BASE_ENV[@]}" "${OFFLINE_ENV[@]}" terraform test -no-color -filter="$TEST_FILE"); then
  echo "PASS: root module access inputs"
else
  exit 1
fi
