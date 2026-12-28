#!/usr/bin/env bash
set -euo pipefail

# Exercise deploy/azure/deploy.sh offline with a stubbed az CLI and Terraform:
# the tfvars file is written on the first run with a generated prefix, kept
# with the operator's edits (and that prefix) on a rerun, and the
# init/apply/output flow runs in order.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

mkdir -p "$WORK/repo/deploy/azure" "$WORK/repo/terraform/examples/azure-aci-postgres" "$WORK/bin"
cp "$SCRIPT_DIR/deploy.sh" "$WORK/repo/deploy/azure/deploy.sh"
EXAMPLE="$WORK/repo/terraform/examples/azure-aci-postgres"

cat > "$WORK/bin/az" <<'STUB'
#!/usr/bin/env bash
case "$*" in
  "account show --query id -o tsv") echo 00000000-0000-0000-0000-000000000000 ;;
  "account show --query name -o tsv") echo "Test Subscription" ;;
  "account set --subscription "*) ;;
  "provider register "*) ;;
  *) echo "unexpected: az $*" >&2; exit 1 ;;
esac
STUB
cat > "$WORK/bin/terraform" <<'STUB'
#!/usr/bin/env bash
echo "terraform $*" >> "$TF_CALLS"
case "$1" in
  version) echo '{"terraform_version":"1.17.1"}' ;;
  init) [ "${TF_INIT_FAIL:-0}" != 1 ] || { echo "Error: Failed to query available provider packages" >&2; exit 1; } ;;
  init|plan|apply) ;;
  state) [ "${TF_STATE_FAIL:-0}" = 1 ] && exit 1
    # Like Terraform: with no state snapshot, list fails and pull prints nothing.
    if [ -n "${TF_REMOTE_STATE:-}" ]; then S='{"version": 4, "resources": [{"mode": "managed", "type": "random_id", "name": "suffix"}]}'
    elif [ -n "${TF_REMOTE_STATE+x}" ]; then S='{"version": 4, "resources": []}'
    elif [ -f terraform.tfstate ]; then S=$(cat terraform.tfstate)
    elif [ "$2" = pull ]; then exit 0
    else echo "No state file was found!" >&2; exit 1; fi
    if [ "$2" = pull ]; then printf '%s\n' "$S"; elif ! grep -qE '"resources":[[:space:]]*\[[[:space:]]*\]' <<<"$S"; then echo "${TF_REMOTE_STATE:-random_id.suffix}"; fi ;;
  show)
    if [ "${TEST_DB_REPLACEMENT:-0}" = "1" ]; then
      echo '{"resource_changes":[{"address":"azurerm_postgresql_flexible_server.bifrost[0]","type":"azurerm_postgresql_flexible_server","change":{"actions":["delete","create"]}}]}'
    else
      echo '{"resource_changes":[]}'
    fi ;;
  output) case "${3:-}" in service_url) echo http://aci.example ;; setup_token) echo tok-789 ;; esac ;;
  *) echo "unexpected: terraform $*" >&2; exit 1 ;;
esac
STUB
chmod +x "$WORK/bin/"*

FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }

# run [VAR=value ...]
run() {
  : > "$WORK/calls"
  env PATH="$WORK/bin:$PATH" TF_CALLS="$WORK/calls" BIFROST_AUTO_APPROVE=1 "$@" \
    bash "$WORK/repo/deploy/azure/deploy.sh" > "$WORK/log" 2>&1
}

# 1. First run writes terraform.tfvars with a generated prefix and drives init, apply, outputs.
if run; then
  grep -q '^region *= *"eastus"' "$EXAMPLE/terraform.tfvars" || fail "first run: region missing from tfvars"
  grep -qE '^name_prefix *= *"bifrost-[0-9a-f]{4}"' "$EXAMPLE/terraform.tfvars" || fail "first run: generated prefix missing from tfvars"
  grep -q '^terraform init -input=false$' "$WORK/calls" || fail "first run: init must run without -upgrade so the lock file pins providers"
  grep -q '^terraform apply -input=false -auto-approve' "$WORK/calls" || fail "first run: apply not auto-approved"
  grep -q 'tok-789' "$WORK/log" || fail "first run: setup token not printed"
else
  cat "$WORK/log" >&2; fail "first run: script exited non-zero"
fi

# 2. A rerun keeps the edited terraform.tfvars, including the first run's prefix, and reports it.
PREFIX="$(sed -n 's/^name_prefix *= *"\(.*\)"/\1/p' "$EXAMPLE/terraform.tfvars")"
printf 'database_deletion_protection = true\n' >> "$EXAMPLE/terraform.tfvars"
cp "$EXAMPLE/terraform.tfvars" "$WORK/tfvars.before"
if run; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/tfvars.before" || fail "rerun: terraform.tfvars was rewritten, operator edits lost"
  grep -qi 'keeping existing' "$WORK/log" || fail "rerun: no notice that the existing tfvars is kept"
  grep -q "Name prefix: *$PREFIX" "$WORK/log" || fail "rerun: settings do not show the kept prefix $PREFIX"
else
  cat "$WORK/log" >&2; fail "rerun: script exited non-zero"
fi

# 3. A tab-separated assignment with a trailing comment in the kept file is read back as just the value.
printf 'name_prefix\t= "tabbed-prefix" # chosen on the first run\nregion = "eastus"\n' > "$EXAMPLE/terraform.tfvars"
if run; then
  grep -q "^Name prefix: *tabbed-prefix$" "$WORK/log" || fail "tab case: settings must show exactly the kept prefix from a tab-separated, commented assignment, got: $(awk '/Name prefix/' "$WORK/log")"
else
  cat "$WORK/log" >&2; fail "tab case: entrypoint exited non-zero"
fi

# 4. An explicit prefix that disagrees with the kept file is refused, not silently ignored.
if run BIFROST_NAME_PREFIX=other-prefix; then
  fail "conflict case: the script must refuse a BIFROST_NAME_PREFIX that differs from the kept terraform.tfvars"
else
  grep -q 'differs from name_prefix="tabbed-prefix"' "$WORK/log" || fail "conflict case: no explanation of the prefix conflict in the output"
  grep -q '^terraform apply' "$WORK/calls" && fail "conflict case: apply must not run on a prefix conflict"
fi
# The same prefix given explicitly is fine.
if run BIFROST_NAME_PREFIX=tabbed-prefix; then
  grep -q "Name prefix: *tabbed-prefix" "$WORK/log" || fail "matching case: prefix should be shown"
else
  cat "$WORK/log" >&2; fail "matching case: entrypoint exited non-zero"
fi

# 5. The kept terraform.tfvars records the subscription that created the stack;
# another subscription must not reuse its state (azurerm would recreate the
# resource group there and orphan the originals).
rm -f "$EXAMPLE/terraform.tfvars"
run || { cat "$WORK/log" >&2; fail "fresh first run for the subscription case exited non-zero"; }
grep -q '^# deployed_to_subscription = "00000000-0000-0000-0000-000000000000"' "$EXAMPLE/terraform.tfvars" || fail "first run must record the subscription in terraform.tfvars"
if run AZURE_SUBSCRIPTION_ID=11111111-1111-1111-1111-111111111111; then
  fail "subscription mismatch: the script must refuse to reuse state created in another subscription"
else
  grep -q 'created for subscription 00000000-0000-0000-0000-000000000000' "$WORK/log" || fail "subscription mismatch: no explanation in the output, got: $(tail -2 "$WORK/log")"
  grep -q '^terraform apply' "$WORK/calls" && fail "subscription mismatch: apply must not run"
  grep -q '^terraform init' "$WORK/calls" && fail "subscription mismatch: the check must come before init"
fi

# 5b. A marker edited to a different comment shape is still read.
sed -i.bak 's/^# deployed_to_subscription = /#deployed_to_subscription= /' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
if run AZURE_SUBSCRIPTION_ID=11111111-1111-1111-1111-111111111111; then
  fail "tampered marker: a marker without the space after # must still bind the state"
else
  grep -q 'created for subscription 00000000-0000-0000-0000-000000000000' "$WORK/log" || fail "tampered marker: no explanation in the output, got: $(tail -2 "$WORK/log")"
fi

# 5c. No marker at all (a file from before the marker existed): every azurerm
# resource ID in the state names the subscription, so it still binds.
sed -i.bak '/deployed_to_subscription/d' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
printf '{"version":4,"resources":[{"instances":[{"attributes":{"id":"/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/bifrost-rg"}}]}]}\n' > "$EXAMPLE/terraform.tfstate"
if run AZURE_SUBSCRIPTION_ID=11111111-1111-1111-1111-111111111111; then
  fail "marker-less state: the subscription in the state file must bind it"
else
  grep -q 'created for subscription 00000000-0000-0000-0000-000000000000' "$WORK/log" || fail "marker-less state: no explanation in the output, got: $(tail -2 "$WORK/log")"
  grep -q '^terraform apply' "$WORK/calls" && fail "marker-less state: apply must not run"
fi
if run; then
  grep -q '^terraform apply' "$WORK/calls" || fail "marker-less state, same subscription: apply should run"
else
  cat "$WORK/log" >&2; fail "marker-less state, same subscription: script exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfstate"

# 6. A pre-created terraform.tfvars that only holds the Enterprise image values
# (the documented way to supply registry credentials before the first run) is
# kept as-is for name_prefix so the operator controls it.  The script must add
# the missing region but must NOT append a random name_prefix: doing so could
# change the effective prefix from the module default on the next apply, forcing
# replacement of all name-prefixed resources (ForceNew in AzureRM 4.30+).
rm -f "$EXAMPLE/terraform.tfvars"
printf 'image_repository = "myorg.azurecr.io/bifrost-enterprise"\nimage_tag = "v1"\n' > "$EXAMPLE/terraform.tfvars"
if run AZURE_LOCATION=westeurope; then
  grep -q '^region[[:space:]]*=[[:space:]]*"eastus"' "$EXAMPLE/terraform.tfvars" || fail "pre-created tfvars: the default region must be written into the kept file (AZURE_LOCATION is ignored for existing stacks to prevent accidental region changes)"
  grep -q '^image_repository = "myorg.azurecr.io/bifrost-enterprise"' "$EXAMPLE/terraform.tfvars" || fail "pre-created tfvars: the operator's values must be kept"
  grep -q 'name_prefix' "$EXAMPLE/terraform.tfvars" && fail "pre-created tfvars: must NOT append a random name_prefix to an existing user-created file (risks renaming existing resources)"
else
  cat "$WORK/log" >&2; fail "pre-created tfvars: script exited non-zero"
fi

# 7. Without BIFROST_AUTO_APPROVE, the script runs terraform apply without -input=false.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
: > "$WORK/calls"
if env -u BIFROST_AUTO_APPROVE PATH="$WORK/bin:$PATH" TF_CALLS="$WORK/calls" \
     bash "$WORK/repo/deploy/azure/deploy.sh" > "$WORK/log" 2>&1; then
  grep -q '^terraform apply$' "$WORK/calls" \
    || fail "interactive mode: apply must not pass -input=false (got: $(grep '^terraform apply' "$WORK/calls" || echo 'no apply line'))"
else
  cat "$WORK/log" >&2; fail "interactive mode: script exited non-zero"
fi

# 8. An indented name_prefix in an existing terraform.tfvars is read without appending a duplicate.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
printf '  name_prefix = "indented-prefix"\nregion = "eastus"\n' > "$EXAMPLE/terraform.tfvars"
if run; then
  grep -q "Name prefix: *indented-prefix" "$WORK/log" \
    || fail "indented prefix: should show the indented prefix, got: $(awk '/Name prefix/' "$WORK/log")"
  [[ "$(grep -c 'name_prefix' "$EXAMPLE/terraform.tfvars")" == "1" ]] \
    || fail "indented prefix: a second name_prefix must not be appended to the file"
else
  cat "$WORK/log" >&2; fail "indented prefix: script exited non-zero"
fi

# 9. A pre-created terraform.tfvars with no trailing newline has the region
#    appended on its own line (printf adds the leading newline).
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
printf 'image_tag = "v1"' > "$EXAMPLE/terraform.tfvars"  # intentionally no trailing newline
if run AZURE_LOCATION=westeurope; then
  grep -q '^region[[:space:]]*=' "$EXAMPLE/terraform.tfvars" \
    || fail "no-trailing-newline: region must appear on its own line, got: $(cat "$EXAMPLE/terraform.tfvars")"
else
  cat "$WORK/log" >&2; fail "no-trailing-newline: script exited non-zero"
fi

# 10. A markerless state file with empty resources[] does not kill the script under set -e.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
run || { cat "$WORK/log" >&2; fail "empty state setup run failed"; }
sed -i.bak '/deployed_to_subscription/d' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
printf '{"version":4,"resources":[]}\n' > "$EXAMPLE/terraform.tfstate"
if run; then
  grep -q '^terraform apply' "$WORK/calls" || fail "empty state: apply should run when resources is empty"
else
  cat "$WORK/log" >&2; fail "empty state: script exited non-zero on empty-resources state"
fi
rm -f "$EXAMPLE/terraform.tfstate"

# 11. The managed_environment in terraform config uses verify-full for server cert authentication.
grep -q 'PG_SSL_MODE.*=.*"verify-full"' "$SCRIPT_DIR/../../terraform/modules/bifrost/azure/main.tf" \
  || fail "verify-full: PG_SSL_MODE must be verify-full in terraform/modules/bifrost/azure/main.tf"

# 12. A pre-created tfvars without name_prefix must NOT get a new random prefix appended when state
#     already exists (the deployment may be using the example default "bifrost"; appending would force
#     a name change and replacement of all name-prefixed resources).
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
printf 'image_repository = "myorg.azurecr.io/bifrost-enterprise"\nimage_tag = "v1"\n' > "$EXAMPLE/terraform.tfvars"
printf '{"version":4,"resources":[{"instances":[{"attributes":{"id":"/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/bifrost-rg"}}]}]}\n' > "$EXAMPLE/terraform.tfstate"
if run; then
    grep -q 'name_prefix' "$EXAMPLE/terraform.tfvars" \
        && fail "prefix-with-state: appended a random name_prefix when state already exists (would force rename); got: $(cat "$EXAMPLE/terraform.tfvars")" \
        || true
else
    cat "$WORK/log" >&2; fail "prefix-with-state: script exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfstate"

# 13. A region assignment inside a block comment must not prevent the script from writing region.
#     grep does not understand HCL block comment syntax; lines inside /* ... */ must be excluded.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
printf '/*\nregion = "eastus"\n*/\nimage_tag = "v1"\n' > "$EXAMPLE/terraform.tfvars"
if run AZURE_LOCATION=westeurope; then
    tail -n 1 "$EXAMPLE/terraform.tfvars" | grep -q '^region[[:space:]]*=[[:space:]]*"eastus"' \
        || fail "commented-region: region not written when only commented assignment exists; got: $(cat "$EXAMPLE/terraform.tfvars")"
else
    cat "$WORK/log" >&2; fail "commented-region: script exited non-zero"
fi

# 14. storage_mb must NOT be in ignore_changes so that intentional increases to
#     database_storage_gb take effect on the next apply.  When Azure auto-grows the
#     disk, the operator should update terraform.tfvars to match; silently ignoring
#     all storage_mb drift means a deliberate increase is also ignored.
#     A lifecycle precondition on the flexible server must guard against setting
#     storage_mb below the Azure minimum (32 GiB), since AzureRM 4.30+ treats a
#     decrease as ForceNew and would replace the populated server.
AZURE_MAIN="$SCRIPT_DIR/../../terraform/modules/bifrost/azure/main.tf"
grep -A5 'ignore_changes' "$AZURE_MAIN" | grep -q 'storage_mb' \
  && fail "storage_mb: storage_mb must NOT be in lifecycle ignore_changes; intentional increases to database_storage_gb would be silently ignored"
python3 -c "
import sys
content = open(sys.argv[1]).read()
idx = content.find('resource \"azurerm_postgresql_flexible_server\" \"bifrost\"')
if idx == -1:
    print('FAIL: resource azurerm_postgresql_flexible_server.bifrost not found')
    sys.exit(1)
# Find the opening brace of this resource and walk to its matching close
start = content.index('{', idx)
depth = 0
for i in range(start, len(content)):
    if content[i] == '{': depth += 1
    elif content[i] == '}':
        depth -= 1
        if depth == 0:
            block = content[start:i+1]
            break
if 'precondition' not in block:
    print('FAIL: azurerm_postgresql_flexible_server.bifrost lifecycle must include a precondition to reject storage_mb below the Azure minimum and prevent ForceNew replacements')
    sys.exit(1)
" "$AZURE_MAIN" || FAILED=1

# 15. If terraform.tfstate exists but terraform.tfvars is missing, the script must
#     refuse to create fresh settings with a new random name_prefix.  Applying new
#     settings would rename name-prefixed resources and trigger ForceNew replacements.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
printf '{"version":4,"resources":[{"instances":[{"attributes":{"id":"/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/bifrost-rg"}}]}]}\n' > "$EXAMPLE/terraform.tfstate"
if run; then
  fail "tfstate-no-tfvars: script must refuse to create fresh settings when tfstate exists but tfvars is missing"
else
  grep -qi 'tfvars\|state' "$WORK/log" || fail "tfstate-no-tfvars: no explanation in the error output"
  grep -q '^terraform apply' "$WORK/calls" && fail "tfstate-no-tfvars: apply must not run"
fi
rm -f "$EXAMPLE/terraform.tfstate"

# 16. On a rerun, the displayed image must come from terraform.tfvars, not env-var overrides.
#     Setting BIFROST_IMAGE_TAG=v9.9.9 on a rerun must not cause the script to display
#     that tag, since Terraform will continue to use the saved value from terraform.tfvars.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
run || { cat "$WORK/log" >&2; fail "rerun-display-setup: first run failed"; }
run BIFROST_IMAGE_TAG=v9.9.9 || { cat "$WORK/log" >&2; fail "rerun-display: script exited non-zero"; }
grep -q 'v9.9.9' "$WORK/log" \
  && fail "rerun-display: displayed env-var BIFROST_IMAGE_TAG instead of saved tfvars value (Terraform ignores the env var on a rerun)"

# 17. A pre-existing tfvars without name_prefix must NOT have a random prefix appended
#     (even when no tfstate exists, e.g. remote backend or first deploy.sh run after
#     a manual terraform apply).  Appending a random prefix changes the effective
#     name_prefix from the module default and forces replacement of name-prefixed resources.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
printf 'image_repository = "myorg.azurecr.io/bifrost-enterprise"\nimage_tag = "v1"\n' > "$EXAMPLE/terraform.tfvars"
run || { cat "$WORK/log" >&2; fail "pre-existing-no-prefix: script exited non-zero"; }
grep -q '^name_prefix' "$EXAMPLE/terraform.tfvars" \
  && fail "pre-existing-no-prefix: appended a random name_prefix to an existing user-created tfvars; risks renaming resources on the next apply"

# 18. When python3 is unavailable and tfstate has resources the script must die
#     (not fall through and write fresh tfvars, which would rename resources).
#     Static check: deploy.sh must guard with 'command -v python3' before the
#     inspection so the shell resolves the absence before the python3 invocation.
grep -q 'command -v python3' "$SCRIPT_DIR/deploy.sh" \
  || fail "python3-guard: deploy.sh must check 'command -v python3' before inspecting terraform.tfstate; without it a missing python3 bypasses the state guard and writes fresh tfvars"

# 19. On a rerun the displayed Location must match the region in terraform.tfvars,
#     not the AZURE_LOCATION env var or the default.  If the stack was deployed to
#     westeurope and the operator reruns without AZURE_LOCATION, the display must
#     show westeurope (what Terraform will actually use), not eastus (the default).
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
run AZURE_LOCATION=westeurope || { cat "$WORK/log" >&2; fail "region-display setup: first run failed"; }
if run; then
  grep -q 'Location:.*westeurope' "$WORK/log" \
    || fail "region-display: rerun without AZURE_LOCATION must show the saved region (westeurope), not the env default; got: $(grep 'Location' "$WORK/log" || echo none)"
else
  cat "$WORK/log" >&2; fail "region-display: rerun exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars"

# 20. TF_VAR_region is preserved when the missing region is written to a kept tfvars.
#     An older version of this script (or a manual terraform apply) may have deployed
#     with TF_VAR_region set but no region line in terraform.tfvars. Writing "eastus"
#     unconditionally would override TF_VAR_region (tfvars has higher precedence) and
#     trigger ForceNew replacements on all regional resources. The script must write
#     the effective region instead.
printf 'name_prefix = "my-deploy"\nimage_repository = "maximhq/bifrost"\n' > "$EXAMPLE/terraform.tfvars"
if run TF_VAR_region=westeurope; then
  grep -q '^region[[:space:]]*=[[:space:]]*"westeurope"' "$EXAMPLE/terraform.tfvars" || \
    fail "TF_VAR_region: when TF_VAR_region is set and region is absent from kept tfvars, the effective region (westeurope) must be written, not eastus; got: $(grep region "$EXAMPLE/terraform.tfvars" || echo none)"
else
  cat "$WORK/log" >&2; fail "TF_VAR_region: script exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars"

# 21. BIFROST_AUTO_APPROVE=1 must stop before applying when the plan would replace
#     the Flexible Server (e.g. after AzureRM auto-growth increases storage above
#     the configured size).  A non-replacement plan must still succeed.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if TEST_DB_REPLACEMENT=1 run; then
  fail "auto-grow: script should exit non-zero when plan shows Flexible Server replacement"
else
  grep -qiE "replace|storage|auto.?grow|destroy" "$WORK/log" \
    || fail "auto-grow: log must explain the Flexible Server would be replaced; got: $(cat "$WORK/log")"
fi
rm -f "$EXAMPLE/terraform.tfvars"
if run; then : ; else
  cat "$WORK/log" >&2; fail "auto-grow: normal (no-replacement) plan must succeed"
fi
rm -f "$EXAMPLE/terraform.tfvars"

# 22. When a kept tfvars has no region and TF_VAR_region is set, the displayed
#     Location must reflect what was written to tfvars, not the AZURE_LOCATION default.
#     Scenario: a manual first deploy wrote no 'region =' line in tfvars; a rerun with
#     TF_VAR_region=westeurope should display westeurope (not eastus).
printf 'name_prefix = "my-deploy"\nimage_repository = "maximhq/bifrost"\n' > "$EXAMPLE/terraform.tfvars"
if TF_VAR_region=westeurope run; then
  grep -q 'Location:.*westeurope' "$WORK/log" \
    || fail "location-var: when TF_VAR_region=westeurope fills a missing region, displayed Location must be westeurope, not eastus; got: $(grep 'Location' "$WORK/log" || echo none)"
else
  cat "$WORK/log" >&2; fail "location-var: script exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars"

# 23. The terraform plan file (tfplan) must not be left behind in the example dir
#     after a successful auto-approve run: it is not gitignored and can expose
#     sensitive plan values (e.g. registry_password) if committed.  An exit trap
#     must clean it up unconditionally.
cat > "$WORK/bin/terraform" <<'PLAN_FILE_STUB'
#!/usr/bin/env bash
echo "terraform $*" >> "$TF_CALLS"
case "$1" in
  version) echo '{"terraform_version":"1.17.1"}' ;;
  init) [ "${TF_INIT_FAIL:-0}" != 1 ] || { echo "Error: Failed to query available provider packages" >&2; exit 1; } ;;
  init) ;;
  state) [ "${TF_STATE_FAIL:-0}" = 1 ] && exit 1
    # Like Terraform: with no state snapshot, list fails and pull prints nothing.
    if [ -n "${TF_REMOTE_STATE:-}" ]; then S='{"version": 4, "resources": [{"mode": "managed", "type": "random_id", "name": "suffix"}]}'
    elif [ -n "${TF_REMOTE_STATE+x}" ]; then S='{"version": 4, "resources": []}'
    elif [ -f terraform.tfstate ]; then S=$(cat terraform.tfstate)
    elif [ "$2" = pull ]; then exit 0
    else echo "No state file was found!" >&2; exit 1; fi
    if [ "$2" = pull ]; then printf '%s\n' "$S"; elif ! grep -qE '"resources":[[:space:]]*\[[[:space:]]*\]' <<<"$S"; then echo "${TF_REMOTE_STATE:-random_id.suffix}"; fi ;;
  plan)
    # Simulate the binary plan file that terraform plan -out=<path> creates.
    # Extract the -out= argument so the file lands wherever the script asked.
    for arg in "$@"; do
      case "$arg" in -out=*) touch "${arg#-out=}" ;; esac
    done
    ;;
  apply) ;;
  show) echo '{"resource_changes":[]}' ;;
  output) case "${3:-}" in service_url) echo http://aci.example ;; setup_token) echo tok-789 ;; esac ;;
  *) echo "unexpected: terraform $*" >&2; exit 1 ;;
esac
PLAN_FILE_STUB
chmod +x "$WORK/bin/terraform"
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run; then
  [ -f "$EXAMPLE/tfplan" ] \
    && fail "tfplan-cleanup: tfplan must not exist in the example dir after a successful run (use a temp file + exit trap)"
else
  cat "$WORK/log" >&2; fail "tfplan-cleanup: script exited non-zero on a normal run"
fi
rm -f "$EXAMPLE/terraform.tfvars"
# Restore normal terraform stub
cat > "$WORK/bin/terraform" <<'STUB'
#!/usr/bin/env bash
echo "terraform $*" >> "$TF_CALLS"
case "$1" in
  version) echo '{"terraform_version":"1.17.1"}' ;;
  init) [ "${TF_INIT_FAIL:-0}" != 1 ] || { echo "Error: Failed to query available provider packages" >&2; exit 1; } ;;
  init|plan|apply) ;;
  state) [ "${TF_STATE_FAIL:-0}" = 1 ] && exit 1
    # Like Terraform: with no state snapshot, list fails and pull prints nothing.
    if [ -n "${TF_REMOTE_STATE:-}" ]; then S='{"version": 4, "resources": [{"mode": "managed", "type": "random_id", "name": "suffix"}]}'
    elif [ -n "${TF_REMOTE_STATE+x}" ]; then S='{"version": 4, "resources": []}'
    elif [ -f terraform.tfstate ]; then S=$(cat terraform.tfstate)
    elif [ "$2" = pull ]; then exit 0
    else echo "No state file was found!" >&2; exit 1; fi
    if [ "$2" = pull ]; then printf '%s\n' "$S"; elif ! grep -qE '"resources":[[:space:]]*\[[[:space:]]*\]' <<<"$S"; then echo "${TF_REMOTE_STATE:-random_id.suffix}"; fi ;;
  show)
    if [ "${TEST_DB_REPLACEMENT:-0}" = "1" ]; then
      echo '{"resource_changes":[{"address":"azurerm_postgresql_flexible_server.bifrost[0]","type":"azurerm_postgresql_flexible_server","change":{"actions":["delete","create"]}}]}'
    else
      echo '{"resource_changes":[]}'
    fi ;;
  output) case "${3:-}" in service_url) echo http://aci.example ;; setup_token) echo tok-789 ;; esac ;;
  *) echo "unexpected: terraform $*" >&2; exit 1 ;;
esac
STUB
chmod +x "$WORK/bin/terraform"

# 24. When terraform show or Python fails (not a replacement, just an inspection error),
#     the script must report the inspection failure and exit non-zero, NOT tell the
#     operator to update storage_mb.  The 2>/dev/null redirect must not hide parse errors.
cat > "$WORK/bin/terraform" <<'BAD_SHOW_STUB'
#!/usr/bin/env bash
echo "terraform $*" >> "$TF_CALLS"
case "$1" in
  version) echo '{"terraform_version":"1.17.1"}' ;;
  init) [ "${TF_INIT_FAIL:-0}" != 1 ] || { echo "Error: Failed to query available provider packages" >&2; exit 1; } ;;
  init|plan|apply) ;;
  state) [ "${TF_STATE_FAIL:-0}" = 1 ] && exit 1
    # Like Terraform: with no state snapshot, list fails and pull prints nothing.
    if [ -n "${TF_REMOTE_STATE:-}" ]; then S='{"version": 4, "resources": [{"mode": "managed", "type": "random_id", "name": "suffix"}]}'
    elif [ -n "${TF_REMOTE_STATE+x}" ]; then S='{"version": 4, "resources": []}'
    elif [ -f terraform.tfstate ]; then S=$(cat terraform.tfstate)
    elif [ "$2" = pull ]; then exit 0
    else echo "No state file was found!" >&2; exit 1; fi
    if [ "$2" = pull ]; then printf '%s\n' "$S"; elif ! grep -qE '"resources":[[:space:]]*\[[[:space:]]*\]' <<<"$S"; then echo "${TF_REMOTE_STATE:-random_id.suffix}"; fi ;;
  show) echo 'not-valid-json' ;;
  output) case "${3:-}" in service_url) echo http://aci.example ;; setup_token) echo tok-789 ;; esac ;;
  *) echo "unexpected: terraform $*" >&2; exit 1 ;;
esac
BAD_SHOW_STUB
chmod +x "$WORK/bin/terraform"
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run; then
  fail "inspection-error: script must exit non-zero when terraform show output is not valid JSON"
else
  grep -qiE "storage.?mb|database_storage_gb|storage_gb|storage in|azure portal|auto.?grow" "$WORK/log" \
    && fail "inspection-error: script must NOT show storage replacement instructions on a JSON parse failure; got: $(cat "$WORK/log")"
fi
rm -f "$EXAMPLE/terraform.tfvars"
# Restore normal terraform stub
cat > "$WORK/bin/terraform" <<'STUB'
#!/usr/bin/env bash
echo "terraform $*" >> "$TF_CALLS"
case "$1" in
  version) echo '{"terraform_version":"1.17.1"}' ;;
  init) [ "${TF_INIT_FAIL:-0}" != 1 ] || { echo "Error: Failed to query available provider packages" >&2; exit 1; } ;;
  init|plan|apply) ;;
  state) [ "${TF_STATE_FAIL:-0}" = 1 ] && exit 1
    # Like Terraform: with no state snapshot, list fails and pull prints nothing.
    if [ -n "${TF_REMOTE_STATE:-}" ]; then S='{"version": 4, "resources": [{"mode": "managed", "type": "random_id", "name": "suffix"}]}'
    elif [ -n "${TF_REMOTE_STATE+x}" ]; then S='{"version": 4, "resources": []}'
    elif [ -f terraform.tfstate ]; then S=$(cat terraform.tfstate)
    elif [ "$2" = pull ]; then exit 0
    else echo "No state file was found!" >&2; exit 1; fi
    if [ "$2" = pull ]; then printf '%s\n' "$S"; elif ! grep -qE '"resources":[[:space:]]*\[[[:space:]]*\]' <<<"$S"; then echo "${TF_REMOTE_STATE:-random_id.suffix}"; fi ;;
  show)
    if [ "${TEST_DB_REPLACEMENT:-0}" = "1" ]; then
      echo '{"resource_changes":[{"address":"azurerm_postgresql_flexible_server.bifrost[0]","type":"azurerm_postgresql_flexible_server","change":{"actions":["delete","create"]}}]}'
    else
      echo '{"resource_changes":[]}'
    fi ;;
  output) case "${3:-}" in service_url) echo http://aci.example ;; setup_token) echo tok-789 ;; esac ;;
  *) echo "unexpected: terraform $*" >&2; exit 1 ;;
esac
STUB
chmod +x "$WORK/bin/terraform"

# 25. When BIFROST_AUTO_APPROVE is blocked because the plan would replace the
#     Flexible Server, the error message must tell the operator to update
#     database_storage_gb (the actual variable in the example), not storage_mb
#     (which is not a variable in the azure-aci-postgres example).
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if TEST_DB_REPLACEMENT=1 run; then
  fail "storage-variable: script should exit non-zero when plan shows Flexible Server replacement"
else
  grep -q 'database_storage_gb' "$WORK/log" \
    || fail "storage-variable: recovery message must mention database_storage_gb (the terraform variable), not storage_mb; got: $(cat "$WORK/log")"
  grep -qF 'storage_mb' "$WORK/log" \
    && fail "storage-variable: recovery message must not say storage_mb; it is not a variable in the azure-aci-postgres example; got: $(cat "$WORK/log")"
fi
rm -f "$EXAMPLE/terraform.tfvars"

# --- Image for a first deploy ---------------------------------------------
# Order: an explicit BIFROST_IMAGE_TAG; on a rerun the terraform.tfvars the
# first run wrote, kept as it is; for a first deploy of the default public
# image (BIFROST_IMAGE_REPOSITORY unset, empty or maximhq/bifrost) the stable
# tag shipped in deploy/image-tag; a custom repository without a tag keeps
# latest. A missing or unreadable pin file falls back to latest
# with a warning that names deploy/image-tag. No online lookup.
# pin_run VAR=value ...: run the script with these overrides and no others.
pin_run() { run "$@"; }
pin_reset() { rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"; }
pin_tfvar() { sed -n "s/^[[:space:]]*$1[[:space:]]*=[[:space:]]*\"\([^\"]*\)\".*/\1/p" "$EXAMPLE/terraform.tfvars" | head -n 1; }
PIN_FILE="$WORK/repo/deploy/image-tag"
printf 'v9.9.9\n' > "$PIN_FILE"

# AZURE-PIN-1: first deploy of the default image takes the shipped pin.
pin_reset
if pin_run; then
  [[ "$(pin_tfvar image_repository)" == maximhq/bifrost ]] || fail "AZURE-PIN-1: image_repository is '$(pin_tfvar image_repository)'"
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "AZURE-PIN-1: first deploy must write image_tag = \"v9.9.9\" from deploy/image-tag, got '$(pin_tfvar image_tag)'"
  grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" || fail "AZURE-PIN-1: the settings block must show maximhq/bifrost:v9.9.9"
else
  cat "$WORK/log" >&2; fail "AZURE-PIN-1: script exited non-zero"
fi

# AZURE-PIN-2: naming the default repository explicitly still takes the pin.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=maximhq/bifrost; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "AZURE-PIN-2: explicit default repository without a tag must take the pin, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AZURE-PIN-2: script exited non-zero"
fi

# AZURE-PIN-3: an explicit tag wins over the pin.
pin_reset
if pin_run BIFROST_IMAGE_TAG=v1.2.3; then
  [[ "$(pin_tfvar image_tag)" == v1.2.3 ]] || fail "AZURE-PIN-3: explicit BIFROST_IMAGE_TAG must win, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AZURE-PIN-3: script exited non-zero"
fi

# AZURE-PIN-4: a custom repository without a tag uses latest.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=registry.example/acme/bifrost; then
  [[ "$(pin_tfvar image_repository)" == registry.example/acme/bifrost ]] || fail "AZURE-PIN-4: image_repository is '$(pin_tfvar image_repository)'"
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AZURE-PIN-4: custom repository without a tag must keep latest, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AZURE-PIN-4: script exited non-zero"
fi

# AZURE-PIN-5: a rerun keeps the saved tag even after the pin file moved, and
# passes no image override to Terraform.
pin_reset
pin_run BIFROST_IMAGE_TAG=v2.7.0 || { cat "$WORK/log" >&2; fail "AZURE-PIN-5: first run exited non-zero"; }
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
printf 'v9.9.10\n' > "$PIN_FILE"
if pin_run; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "AZURE-PIN-5: a rerun rewrote terraform.tfvars"
  [[ "$(pin_tfvar image_tag)" == v2.7.0 ]] || fail "AZURE-PIN-5: saved tag changed to '$(pin_tfvar image_tag)'"
  grep -q 'image_tag' "$WORK/calls" && fail "AZURE-PIN-5: a rerun must not pass image_tag to Terraform: $(grep image_tag "$WORK/calls")"
  grep -q 'v9.9.10' "$WORK/log" && fail "AZURE-PIN-5: a rerun must not mention the new pin as the image"
else
  cat "$WORK/log" >&2; fail "AZURE-PIN-5: rerun exited non-zero"
fi

# AZURE-PIN-6: on a rerun an explicit tag is still ignored, as documented: the
# kept terraform.tfvars decides the stack.
if pin_run BIFROST_IMAGE_TAG=v3.0.0; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "AZURE-PIN-6: a rerun with BIFROST_IMAGE_TAG rewrote terraform.tfvars"
  grep -q 'image_tag' "$WORK/calls" && fail "AZURE-PIN-6: a rerun must not pass image_tag to Terraform: $(grep image_tag "$WORK/calls")"
else
  cat "$WORK/log" >&2; fail "AZURE-PIN-6: rerun exited non-zero"
fi
printf 'v9.9.9\n' > "$PIN_FILE"

# AZURE-PIN-7: without the pin file a first deploy keeps latest and warns.
pin_reset
rm -f "$PIN_FILE"
if pin_run; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AZURE-PIN-7: missing pin file must fall back to latest, got '$(pin_tfvar image_tag)'"
  grep -qi 'warning.*deploy/image-tag' "$WORK/log" || fail "AZURE-PIN-7: no warning naming deploy/image-tag"
else
  cat "$WORK/log" >&2; fail "AZURE-PIN-7: script exited non-zero"
fi

# AZURE-PIN-8: a pin file that is not one stable vX.Y.Z tag is not used.
for bad in latest v2.6.0-rc1 '' 'v1.2.3 v1.2.4'; do
  pin_reset
  printf '%s\n' "$bad" > "$PIN_FILE"
  if pin_run; then
    [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AZURE-PIN-8: pin file '$bad' must fall back to latest, got '$(pin_tfvar image_tag)'"
    grep -qi 'warning.*deploy/image-tag' "$WORK/log" || fail "AZURE-PIN-8: no warning naming deploy/image-tag for pin file '$bad'"
  else
    cat "$WORK/log" >&2; fail "AZURE-PIN-8: script exited non-zero for pin file '$bad'"
  fi
done
pin_reset
rm -f "$PIN_FILE"

# AZURE-PIN-9: a stack whose terraform.tfvars says latest keeps latest on a
# rerun, with the pin file present.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
pin_run BIFROST_IMAGE_TAG=latest || { cat "$WORK/log" >&2; fail "AZURE-PIN-9: first run exited non-zero"; }
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
if pin_run; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "AZURE-PIN-9: a rerun rewrote terraform.tfvars"
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AZURE-PIN-9: saved latest changed to '$(pin_tfvar image_tag)'"
  grep -q 'image_tag' "$WORK/calls" && fail "AZURE-PIN-9: a rerun must not pass image_tag to Terraform"
  grep -q 'v9.9.9' "$WORK/log" && fail "AZURE-PIN-9: a rerun must not mention the pin"
else
  cat "$WORK/log" >&2; fail "AZURE-PIN-9: rerun exited non-zero"
fi

# AZURE-PIN-10: a rerun whose terraform.tfvars has no image_tag line (the
# operator removed it) keeps the file and passes no image_tag either.
sed -i.bak '/^image_tag/d' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
if pin_run; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "AZURE-PIN-10: a rerun rewrote terraform.tfvars"
  grep -q 'image_tag' "$WORK/calls" && fail "AZURE-PIN-10: a rerun must not pass image_tag to Terraform"
else
  cat "$WORK/log" >&2; fail "AZURE-PIN-10: rerun exited non-zero"
fi

# AZURE-PIN-11: a custom repository with an explicit tag writes both as given.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=registry.example/acme/bifrost BIFROST_IMAGE_TAG=ent-7; then
  [[ "$(pin_tfvar image_repository)/$(pin_tfvar image_tag)" == registry.example/acme/bifrost/ent-7 ]] \
    || fail "AZURE-PIN-11: wrote '$(pin_tfvar image_repository)' '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AZURE-PIN-11: script exited non-zero"
fi

# AZURE-PIN-12: an empty BIFROST_IMAGE_TAG counts as unset; with a custom
# repository that is latest.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=registry.example/acme/bifrost BIFROST_IMAGE_TAG=; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AZURE-PIN-12: empty tag with a custom repository wrote '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AZURE-PIN-12: script exited non-zero"
fi

# AZURE-PIN-13: an explicit latest still runs latest for the default image.
pin_reset
if pin_run BIFROST_IMAGE_TAG=latest; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AZURE-PIN-13: explicit latest wrote '$(pin_tfvar image_tag)'"
  grep -qi 'warning.*deploy/image-tag' "$WORK/log" && fail "AZURE-PIN-13: an explicit tag must not warn about the pin file"
else
  cat "$WORK/log" >&2; fail "AZURE-PIN-13: script exited non-zero"
fi

# AZURE-PIN-14: a rerun does not read the pin file: one that holds no usable
# tag draws no warning, since the kept terraform.tfvars decides the image.
pin_reset
pin_run || { cat "$WORK/log" >&2; fail "AZURE-PIN-14: first run exited non-zero"; }
for bad in latest v2.6.0-rc1 missing; do
  if [ "$bad" = missing ]; then rm -f "$PIN_FILE"; else printf '%s\n' "$bad" > "$PIN_FILE"; fi
  if pin_run; then
    grep -qi 'deploy/image-tag' "$WORK/log" && fail "AZURE-PIN-14 ($bad): a rerun must not warn about deploy/image-tag: $(grep -i 'deploy/image-tag' "$WORK/log")"
    [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "AZURE-PIN-14 ($bad): the saved tag changed to '$(pin_tfvar image_tag)'"
  else
    cat "$WORK/log" >&2; fail "AZURE-PIN-14 ($bad): rerun exited non-zero"
  fi
done
# AZURE-PIN-15: a Terraform state that holds resources with no
# terraform.tfvars next to it is a deployed stack, not a first deploy: the
# shipped tag is not written or shown for it, whether the script goes on or
# stops, and the run warns that terraform.tfvars is missing. A state without
# resources (a destroyed stack) is a first deploy again.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
printf '{\n  "version": 4,\n  "resources": [\n    {"mode": "managed", "type": "random_id", "name": "suffix", "instances": []}\n  ]\n}\n' > "$EXAMPLE/terraform.tfstate"
state_rc=0
pin_run || state_rc=$?
[[ "$(pin_tfvar image_tag)" != v9.9.9 ]] || fail "AZURE-PIN-15: the shipped tag was written for a stack that is already deployed"
grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" && fail "AZURE-PIN-15: the shipped tag was shown for a stack that is already deployed"
grep -q 'image_tag=v9.9.9\|image_tag = "v9.9.9"' "$WORK/calls" 2>/dev/null && fail "AZURE-PIN-15: the shipped tag was passed to Terraform"
grep -qi 'warning: the Terraform state holds a deployed stack but terraform.tfvars is missing' "$WORK/log" || fail "AZURE-PIN-15: no warning that terraform.tfvars is missing: $(tail -2 "$WORK/log" | tr '\n' ' ')"
if [ "$state_rc" -eq 0 ]; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AZURE-PIN-15: the run went on with image_tag '$(pin_tfvar image_tag)', expected latest"
fi
# An explicit tag is still used for it.
pin_reset
printf '{\n  "version": 4,\n  "resources": [\n    {"mode": "managed", "type": "random_id", "name": "suffix", "instances": []}\n  ]\n}\n' > "$EXAMPLE/terraform.tfstate"
if pin_run BIFROST_IMAGE_TAG=v2.7.0; then
  fail "AZURE-PIN-15: an explicit tag must still stop on a local terraform.tfstate without terraform.tfvars"
else
  grep -q 'terraform.tfstate exists but terraform.tfvars is missing' "$WORK/log" || { cat "$WORK/log" >&2; fail "AZURE-PIN-15: the explicit-tag deploy failed for another reason"; }
fi
grep -qi 'warning: the Terraform state holds' "$WORK/log" && fail "AZURE-PIN-15: an explicit tag must not draw the missing tfvars warning"
# A state without resources is a first deploy.
pin_reset
printf '{\n  "version": 4,\n  "resources": []\n}\n' > "$EXAMPLE/terraform.tfstate"
if pin_run; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "AZURE-PIN-15: a state without resources must take the shipped tag, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AZURE-PIN-15: a state without resources exited non-zero"
fi
pin_reset
rm -f "$PIN_FILE"

# AZURE-PIN-16: the deployed check reads the state through Terraform, so a
# remote backend that holds resources, with no local terraform.tfstate, is a
# deployed stack too. A state Terraform cannot read is not taken as empty:
# the run keeps latest and warns. A remote state without resources is a first
# deploy.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
state_rc=0
pin_run TF_REMOTE_STATE=module.bifrost.random_id.suffix || state_rc=$?
[[ "$(pin_tfvar image_tag)" != v9.9.9 ]] || fail "AZURE-PIN-16: the shipped tag was written for a stack deployed on a remote backend"
grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" && fail "AZURE-PIN-16: the shipped tag was shown for a stack deployed on a remote backend"
grep -qi 'warning: the Terraform state holds a deployed stack but terraform.tfvars is missing' "$WORK/log" || fail "AZURE-PIN-16: no deployed-stack warning for a remote backend: $(tail -2 "$WORK/log" | tr '\n' ' ')"
grep -q '^terraform state pull$' "$WORK/calls" || fail "AZURE-PIN-16: the state was not read with terraform state pull"
if [ "$state_rc" -eq 0 ]; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AZURE-PIN-16: a remote deployed stack went on with image_tag '$(pin_tfvar image_tag)', expected latest"
fi
pin_reset
state_rc=0
pin_run TF_STATE_FAIL=1 || state_rc=$?
[[ "$(pin_tfvar image_tag)" != v9.9.9 ]] || fail "AZURE-PIN-16: the shipped tag was written when the state could not be read"
grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" && fail "AZURE-PIN-16: the shipped tag was shown when the state could not be read"
grep -qi 'warning: could not read the Terraform state' "$WORK/log" || fail "AZURE-PIN-16: no warning for a state that could not be read: $(tail -2 "$WORK/log" | tr '\n' ' ')"
if [ "$state_rc" -eq 0 ]; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AZURE-PIN-16: an unreadable state went on with image_tag '$(pin_tfvar image_tag)', expected latest"
fi
pin_reset
if pin_run TF_REMOTE_STATE=; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "AZURE-PIN-16: an empty remote state must take the shipped tag, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AZURE-PIN-16: an empty remote state exited non-zero"
fi
pin_reset
rm -f "$PIN_FILE"

# AZURE-PIN-17: a first deploy whose terraform init fails stops before it
# writes terraform.tfvars, so a retry still takes the shipped tag; a failing
# init on a rerun leaves the kept terraform.tfvars as it was.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
pin_run TF_INIT_FAIL=1 && fail "AZURE-PIN-17: a failing terraform init must stop the first deploy"
[ ! -f "$EXAMPLE/terraform.tfvars" ] || fail "AZURE-PIN-17: terraform.tfvars was written although terraform init failed (image_tag '$(pin_tfvar image_tag)')"
grep -q 'terraform init failed' "$WORK/log" || fail "AZURE-PIN-17: no error naming the failed terraform init: $(tail -2 "$WORK/log" | tr '\n' ' ')"
if pin_run; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "AZURE-PIN-17: the retry after a failed init must take the shipped tag, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AZURE-PIN-17: the retry after a failed init exited non-zero"
fi
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
pin_run TF_INIT_FAIL=1 && fail "AZURE-PIN-17: a failing terraform init must stop a rerun"
cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "AZURE-PIN-17: a rerun whose terraform init failed changed terraform.tfvars"
pin_reset
rm -f "$PIN_FILE"

# AZURE-DIGEST-1: BIFROST_IMAGE_DIGEST pins the image: a new terraform.tfvars
# gets image_digest, and the settings show <repository>@<digest>.
DIGEST="sha256:$(printf 'ab%.0s' $(seq 1 32))"
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
export BIFROST_IMAGE_DIGEST="$DIGEST"
if run; then
  grep -qxF "image_digest     = \"$DIGEST\"" "$EXAMPLE/terraform.tfvars" || fail "AZURE-DIGEST-1: terraform.tfvars lacks image_digest = \"$DIGEST\""
  grep -qF "@$DIGEST" "$WORK/log" || fail "AZURE-DIGEST-1: the settings must show the image pinned by digest"
else
  cat "$WORK/log" >&2; fail "AZURE-DIGEST-1: script exited non-zero"
fi

# AZURE-DIGEST-2: a malformed digest stops the script before it writes
# terraform.tfvars.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
export BIFROST_IMAGE_DIGEST="latest"
if run; then
  fail "AZURE-DIGEST-2: a malformed BIFROST_IMAGE_DIGEST must stop the script"
fi
[ ! -f "$EXAMPLE/terraform.tfvars" ] || fail "AZURE-DIGEST-2: terraform.tfvars was written for a malformed digest"
grep -q 'BIFROST_IMAGE_DIGEST must be' "$WORK/log" || fail "AZURE-DIGEST-2: the error must name BIFROST_IMAGE_DIGEST; log: $(tr '\n' ' ' < "$WORK/log")"
unset BIFROST_IMAGE_DIGEST

# AZURE-DIGEST-3: without a digest the written terraform.tfvars has no
# image_digest, so the tag decides the image.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run; then
  grep -q 'image_digest' "$EXAMPLE/terraform.tfvars" && fail "AZURE-DIGEST-3: terraform.tfvars must not set image_digest without BIFROST_IMAGE_DIGEST"
else
  cat "$WORK/log" >&2; fail "AZURE-DIGEST-3: script exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AZURE-TFVARS-VALUE: a name prefix, region, repository or project id that would
# break out of its quotes in terraform.tfvars stops the script before the file
# is written.

rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run BIFROST_NAME_PREFIX='bad"prefix'; then
  fail "AZURE-TFVARS-VALUE (name prefix): a value with a quote must stop the script"
else
  grep -q 'name_prefix' "$WORK/log" || fail "AZURE-TFVARS-VALUE (name prefix): the refusal must name name_prefix; log: $(tail -2 "$WORK/log" | tr '\n' ' ')"
  [ ! -e "$EXAMPLE/terraform.tfvars" ] || fail "AZURE-TFVARS-VALUE (name prefix): terraform.tfvars was written: $(head -c 300 "$EXAMPLE/terraform.tfvars")"
fi

rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run BIFROST_IMAGE_REPOSITORY='evil"repo'; then
  fail "AZURE-TFVARS-VALUE (repository): a value with a quote must stop the script"
else
  grep -q 'image_repository' "$WORK/log" || fail "AZURE-TFVARS-VALUE (repository): the refusal must name image_repository; log: $(tail -2 "$WORK/log" | tr '\n' ' ')"
  [ ! -e "$EXAMPLE/terraform.tfvars" ] || fail "AZURE-TFVARS-VALUE (repository): terraform.tfvars was written: $(head -c 300 "$EXAMPLE/terraform.tfvars")"
fi

rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run AZURE_LOCATION='us-east-1"x'; then
  fail "AZURE-TFVARS-VALUE (region): a value with a quote must stop the script"
else
  grep -q 'region' "$WORK/log" || fail "AZURE-TFVARS-VALUE (region): the refusal must name region; log: $(tail -2 "$WORK/log" | tr '\n' ' ')"
  [ ! -e "$EXAMPLE/terraform.tfvars" ] || fail "AZURE-TFVARS-VALUE (region): terraform.tfvars was written: $(head -c 300 "$EXAMPLE/terraform.tfvars")"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AZURE-TFVARS-TAG: an image tag from BIFROST_IMAGE_TAG outside OCI tag syntax
# stops the script before terraform.tfvars is written; a valid custom tag is
# written as given.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run BIFROST_IMAGE_TAG='v1"x'; then
  fail "AZURE-TFVARS-TAG: an image tag with a quote must stop the script"
else
  grep -q 'image_tag' "$WORK/log" || fail "AZURE-TFVARS-TAG: the refusal must name image_tag; log: $(tail -2 "$WORK/log" | tr '\n' ' ')"
  [ ! -e "$EXAMPLE/terraform.tfvars" ] || fail "AZURE-TFVARS-TAG: terraform.tfvars was written: $(head -c 300 "$EXAMPLE/terraform.tfvars")"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run BIFROST_IMAGE_TAG=my_build-1.2.3; then
  grep -q '^image_tag *= *"my_build-1.2.3"' "$EXAMPLE/terraform.tfvars" \
    || fail "AZURE-TFVARS-TAG: a valid custom tag must be written as given: $(grep image_tag "$EXAMPLE/terraform.tfvars")"
else
  cat "$WORK/log" >&2; fail "AZURE-TFVARS-TAG: a valid custom tag must not stop the script"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AZURE-IMG-3: a digest that comes only from TF_VAR_image_digest is shown, since
# Terraform applies it, and is never written to the new terraform.tfvars; a
# rerun without it shows no digest.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
env_digest="sha256:$(printf 'ef%.0s' $(seq 1 32))"
if run TF_VAR_image_digest="$env_digest"; then
  grep -q 'image_digest' "$EXAMPLE/terraform.tfvars" && fail "AZURE-IMG-3: TF_VAR_image_digest must not be written to terraform.tfvars"
  grep -q "Image: .*@$env_digest" "$WORK/log" || fail "AZURE-IMG-3: the settings must show the digest Terraform takes from TF_VAR_image_digest; log: $(grep 'Image:' "$WORK/log")"
else
  cat "$WORK/log" >&2; fail "AZURE-IMG-3: first run exited non-zero"
fi
if run; then
  grep -q "$env_digest" "$WORK/log" && fail "AZURE-IMG-3: a rerun without the variable must not show its digest"
else
  cat "$WORK/log" >&2; fail "AZURE-IMG-3: rerun exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AZURE-DIGEST-RERUN: a rerun keeps terraform.tfvars, which decides the image, so
# an inherited malformed BIFROST_IMAGE_DIGEST is not read and does not stop it;
# a new deployment still refuses it.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run; then
  cp "$EXAMPLE/terraform.tfvars" "$WORK/rerun-kept.tfvars"
  if BIFROST_IMAGE_DIGEST=latest run; then
    cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/rerun-kept.tfvars" || fail "AZURE-DIGEST-RERUN: the rerun must keep terraform.tfvars as it was"
  else
    fail "AZURE-DIGEST-RERUN: a rerun with a kept terraform.tfvars must ignore BIFROST_IMAGE_DIGEST; log: $(tr '\n' ' ' < "$WORK/log" | cut -c1-400)"
  fi
else
  cat "$WORK/log" >&2; fail "AZURE-DIGEST-RERUN: first run exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AZURE-IMG-NULL: on a rerun the kept file decides the image. An explicit
# image_digest = null keeps the tag even with TF_VAR_image_digest set (the
# file wins over the environment), an explicit image_tag = null shows the
# example's default tag, and only a name the file leaves out falls back to
# TF_VAR_*.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
null_digest="sha256:$(printf '12%.0s' $(seq 1 32))"
if run; then
  printf 'image_digest     = null\n' >> "$EXAMPLE/terraform.tfvars"
  if run TF_VAR_image_digest="$null_digest"; then
    grep -q "$null_digest" "$WORK/log" && fail "AZURE-IMG-NULL: an explicit image_digest = null must not show TF_VAR_image_digest; log: $(grep 'Image:' "$WORK/log")"
    grep -q 'Image: *maximhq/bifrost:' "$WORK/log" || fail "AZURE-IMG-NULL: the settings must show the tag; log: $(grep 'Image:' "$WORK/log")"
  else
    cat "$WORK/log" >&2; fail "AZURE-IMG-NULL: rerun with image_digest = null exited non-zero"
  fi
  sed -i.bak -e '/^image_digest/d' -e 's/^image_tag .*/image_tag        = null/' "$EXAMPLE/terraform.tfvars"
  if run TF_VAR_image_tag=v9.9.9 TF_VAR_image_digest="$null_digest"; then
    grep -q 'Image: *maximhq/bifrost@'"$null_digest" "$WORK/log" || fail "AZURE-IMG-NULL: a digest the file leaves out comes from TF_VAR_image_digest; log: $(grep 'Image:' "$WORK/log")"
  else
    cat "$WORK/log" >&2; fail "AZURE-IMG-NULL: rerun without image_digest exited non-zero"
  fi
  # Without a digest Terraform builds <repository>:<tag> and a null tag fails
  # the plan, so the settings report it instead of a tag.
  if run TF_VAR_image_tag=v9.9.9; then
    grep -q 'Image: *none: terraform.tfvars sets image_tag to null' "$WORK/log" || fail "AZURE-IMG-NULL: an explicit image_tag = null without a digest must be reported; log: $(grep 'Image:' "$WORK/log")"
    grep -qE 'Image: .*(latest|v9\.9\.9)' "$WORK/log" && fail "AZURE-IMG-NULL: an explicit image_tag = null must not show a tag; log: $(grep 'Image:' "$WORK/log")"
  else
    cat "$WORK/log" >&2; fail "AZURE-IMG-NULL: rerun with image_tag = null exited non-zero"
  fi
  # A null repository fails the plan with or without a digest.
  sed -i.bak 's/^image_repository .*/image_repository = null/' "$EXAMPLE/terraform.tfvars"
  printf 'image_digest     = "%s"\n' "$null_digest" >> "$EXAMPLE/terraform.tfvars"
  if run; then
    grep -q 'Image: *none: terraform.tfvars sets image_repository to null' "$WORK/log" || fail "AZURE-IMG-NULL: an explicit image_repository = null must be reported; log: $(grep 'Image:' "$WORK/log")"
  else
    cat "$WORK/log" >&2; fail "AZURE-IMG-NULL: rerun with image_repository = null exited non-zero"
  fi
else
  cat "$WORK/log" >&2; fail "AZURE-IMG-NULL: first run exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfvars.bak" "$EXAMPLE/terraform.tfstate"

# AZURE-IMG-COMMENT: a /* */ block comment in the kept terraform.tfvars is not
# read as a setting, as Terraform does not read it: a commented digest is not
# shown, and a commented tag before the active one does not replace it.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
comment_digest="sha256:$(printf '34%.0s' $(seq 1 32))"
if run; then
  { printf '/*\nimage_tag = "v0.0.1"\n*/\n'; cat "$EXAMPLE/terraform.tfvars"; printf '/*\nimage_digest = "%s"\n*/\n' "$comment_digest"; } > "$WORK/commented.tfvars"
  cp "$WORK/commented.tfvars" "$EXAMPLE/terraform.tfvars"
  if run; then
    grep -q "$comment_digest" "$WORK/log" && fail "AZURE-IMG-COMMENT: a block-commented image_digest must not be shown; log: $(grep 'Image:' "$WORK/log")"
    grep -qx 'Image: *maximhq/bifrost:latest' "$WORK/log" || fail "AZURE-IMG-COMMENT: the settings must show the active tag; log: $(grep 'Image:' "$WORK/log")"
  else
    cat "$WORK/log" >&2; fail "AZURE-IMG-COMMENT: rerun exited non-zero"
  fi
else
  cat "$WORK/log" >&2; fail "AZURE-IMG-COMMENT: first run exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AZURE-IMG-UNREAD: an image value that is not a plain string is reported, not
# guessed, and a *.auto.tfvars file, which outranks terraform.tfvars, is named.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run; then
  printf 'image_digest     = var.other\n' >> "$EXAMPLE/terraform.tfvars"
  run || true
  grep -q 'Image: *decided by terraform.tfvars (its image_digest value' "$WORK/log" || fail "AZURE-IMG-UNREAD: an unreadable image_digest must be reported; log: $(grep 'Image:' "$WORK/log")"
  sed -i.bak '/^image_digest/d' "$EXAMPLE/terraform.tfvars"
  printf 'image_tag = "v7.7.7"\n' > "$EXAMPLE/override.auto.tfvars"
  if run; then
    grep -q 'Image: *set by override.auto.tfvars' "$WORK/log" || fail "AZURE-IMG-UNREAD: an auto tfvars file decides the image and must be named; log: $(grep 'Image:' "$WORK/log")"
  else
    cat "$WORK/log" >&2; fail "AZURE-IMG-UNREAD: rerun with an auto tfvars file exited non-zero"
  fi
else
  cat "$WORK/log" >&2; fail "AZURE-IMG-UNREAD: first run exited non-zero"
fi
rm -f "$EXAMPLE/override.auto.tfvars" "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfvars.bak" "$EXAMPLE/terraform.tfstate"

if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: deploy/azure/deploy.sh"
