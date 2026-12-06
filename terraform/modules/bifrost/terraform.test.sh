#!/usr/bin/env bash
# Structural assertions for the Bifrost Terraform modules.
# Run from the repo root or from within terraform/modules/bifrost/.
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }

# 1. AWS module must declare variable "setup_token".
#    aws/outputs.tf reads var.setup_token; an undeclared input makes terraform
#    validate (and plan) fail for every AWS deployment.
grep -q 'variable "setup_token"' "$SCRIPT_DIR/aws/variables.tf" \
  || fail 'aws/variables.tf: missing variable "setup_token" (aws/outputs.tf reads var.setup_token; Terraform rejects an undeclared input)'

# 2. GCP module must declare variable "setup_token" (same reason).
grep -q 'variable "setup_token"' "$SCRIPT_DIR/gcp/variables.tf" \
  || fail 'gcp/variables.tf: missing variable "setup_token" (gcp/outputs.tf reads var.setup_token; Terraform rejects an undeclared input)'

# 3. Cloud SQL destruction order: google_sql_database.bifrost must depend on
#    google_sql_user.bifrost so that terraform destroy drops the database before
#    deleting its owner.  Terraform reverses dependency edges on destroy; if the
#    user depends on the database, it deletes the user first, then Cloud SQL
#    refuses to drop the database because the user still owns tables.
GCP_MAIN="$SCRIPT_DIR/gcp/main.tf"
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
m = re.search(r'resource\s+\"google_sql_database\"\s+\"bifrost\"\s*\{(.*?)\n\}', tf, re.DOTALL)
if not m:
    print('FAIL: google_sql_database.bifrost not found in gcp/main.tf')
    sys.exit(1)
block = m.group(1)
# Strip comments before checking so a comment that mentions google_sql_user is
# not a false match; only the depends_on expression itself should count.
# HCL supports both # and // single-line comments.
block_stripped = re.sub(r'(#|//)([^\n]*)', '', block)
if 'google_sql_user' not in block_stripped:
    print('FAIL: google_sql_database.bifrost must have depends_on = [google_sql_user.bifrost] so terraform destroy drops the DB before deleting its owner')
    sys.exit(1)
" "$GCP_MAIN" || FAILED=1

ROOT_MAIN="$SCRIPT_DIR/main.tf"

# 4. Root module must forward setup_token to module "gcp".
#    Without this, the GCP sub-module's var.setup_token is always null, so the
#    gcp/outputs.tf setup_token output returns the generated token even when the
#    caller supplies an explicit token — causing terraform output to disagree with
#    the value embedded in config_json.
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
m = re.search(r'module\s+\"gcp\"\s*\{(.*?)\n\}', tf, re.DOTALL)
if not m:
    print('FAIL: module \"gcp\" block not found in main.tf')
    sys.exit(1)
block = m.group(1)
if 'setup_token' not in block:
    print('FAIL: module \"gcp\" in main.tf must pass setup_token = var.setup_token; without it gcp/outputs.tf always returns the generated token, not the caller-supplied one')
    sys.exit(1)
" "$ROOT_MAIN" || FAILED=1

# 5. GCP managed_environment local must include BIFROST_RUNTIME_SECRET_VERSION.
#    Cloud Run uses version="latest" for extra_secret_environment entries, so a
#    new google_secret_manager_secret_version (created when random_password.database
#    is replaced) does not trigger a new Cloud Run revision.  Including the version
#    name as a plain env var causes Cloud Run to create a new revision when the
#    password rotates, so containers always use the current credentials.
grep -q 'BIFROST_RUNTIME_SECRET_VERSION' "$GCP_MAIN" \
  || fail 'gcp/main.tf managed_environment must include BIFROST_RUNTIME_SECRET_VERSION so Cloud Run creates a new revision when the database password is rotated'

AWS_MAIN="$SCRIPT_DIR/aws/main.tf"

# 6. AWS random_password.setup_token must NOT be generated when var.setup_token is
#    already provided. Generating an unused token writes a conflicting
#    BIFROST_SETUP_TOKEN value to Secrets Manager while config_json has the explicit
#    one; the description then claims "no token is generated" which would be false.
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
m = re.search(r'resource\s+\"random_password\"\s+\"setup_token\"\s*\{(.*?)\n\}', tf, re.DOTALL)
if not m:
    print('FAIL: random_password.setup_token not found in aws/main.tf')
    sys.exit(1)
block = m.group(1)
count_m = re.search(r'count\s*=\s*([^\n]+)', block)
if not count_m or 'setup_token' not in count_m.group(1):
    print('FAIL: aws/main.tf random_password.setup_token count must be conditional on var.setup_token being null so no unused token is generated when an explicit one is provided')
    sys.exit(1)
" "$AWS_MAIN" || FAILED=1

# 7. GCP random_password.setup_token must similarly gate on var.setup_token being null.
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
m = re.search(r'resource\s+\"random_password\"\s+\"setup_token\"\s*\{(.*?)\n\}', tf, re.DOTALL)
if not m:
    print('FAIL: random_password.setup_token not found in gcp/main.tf')
    sys.exit(1)
block = m.group(1)
count_m = re.search(r'count\s*=\s*([^\n]+)', block)
if not count_m or 'setup_token' not in count_m.group(1):
    print('FAIL: gcp/main.tf random_password.setup_token count must be conditional on var.setup_token being null so no unused token is generated when an explicit one is provided')
    sys.exit(1)
" "$GCP_MAIN" || FAILED=1

# 8. Root module setup_token output must gate on local.base_has.setup_token.
#    When config_json already carries a setup_token, the root output must return
#    null rather than a generated token that belongs to a different secret version.
ROOT_OUTPUTS="$SCRIPT_DIR/outputs.tf"
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
m = re.search(r'output\s+\"setup_token\"\s*\{(.*?)\n\}', tf, re.DOTALL)
if not m:
    print('FAIL: setup_token output not found in outputs.tf')
    sys.exit(1)
block = m.group(1)
if 'base_has' not in block:
    print('FAIL: outputs.tf setup_token output must check local.base_has.setup_token to avoid returning a generated token when the base config_json already carries one')
    sys.exit(1)
" "$ROOT_OUTPUTS" || FAILED=1

# 9. AWS child module must reject create_database=true when service="eks".
#    Direct callers of ./aws bypass the root validate_service_combination
#    precondition; without a child-module precondition, create_database silently
#    becomes a no-op for EKS callers instead of reporting an error.
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
preconds = list(re.finditer(r'precondition', tf))
for m in preconds:
    snippet = tf[m.start():m.start()+400]
    if 'create_database' in snippet:
        sys.exit(0)
print('FAIL: aws/main.tf must have a precondition rejecting create_database for non-ecs services (direct callers bypass root validation)')
sys.exit(1)
" "$AWS_MAIN" || FAILED=1

# 10. AWS generate_setup_token local must use nonsensitive().
#     var.setup_token is sensitive=true; comparing it with null yields a sensitive
#     boolean that Terraform rejects as a resource count argument, causing plan
#     failures whenever generate_secrets is true.
grep -q 'nonsensitive' "$AWS_MAIN" \
  || { echo "FAIL: aws/main.tf generate_setup_token must wrap var.setup_token == null in nonsensitive() so the resulting bool can be used as a count" >&2; FAILED=1; }

# 11. GCP generate_setup_token local must use nonsensitive() for the same reason.
grep -q 'nonsensitive' "$GCP_MAIN" \
  || { echo "FAIL: gcp/main.tf generate_setup_token must wrap var.setup_token == null in nonsensitive() so the resulting bool can be used as a count" >&2; FAILED=1; }

# 12. AWS secret_recovery_window_days default must be >= 7.
#     A default of 0 means immediate deletion: when destroy runs with
#     database_skip_final_snapshot=false, the encryption-key secret is gone
#     before the snapshot is fully created, making it unreadable.
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
m = re.search(r'variable\s+\"secret_recovery_window_days\"\s*\{(.*?)\n\}', tf, re.DOTALL)
if not m:
    print('FAIL: secret_recovery_window_days variable not found in aws/variables.tf')
    sys.exit(1)
block = m.group(1)
dm = re.search(r'default\s*=\s*([0-9]+)', block)
if not dm:
    print('FAIL: secret_recovery_window_days has no numeric default')
    sys.exit(1)
if int(dm.group(1)) < 7:
    print(f'FAIL: aws/variables.tf secret_recovery_window_days default is {dm.group(1)}; must be >= 7 so the encryption key remains recoverable as long as a final RDS snapshot can be needed')
    sys.exit(1)
" "$SCRIPT_DIR/aws/variables.tf" || FAILED=1

# 13. GCP managed_environment must include a plain env var that tracks the
#     encryption_key secret VERSION NAME (not the secret value itself).
#     Replacing random_password.encryption_key creates a new Secret Manager
#     version; Cloud Run only reads the new version after a fresh revision.
#     Including the version name as a plain env var causes Cloud Run to create
#     a new revision on key rotation, so all running instances share one key.
#
#     Check strategy: BIFROST_ENCRYPTION_KEY_VERSION must appear as a 'name'
#     value in the locals block, and must NOT appear only in
#     managed_secret_environment (which is for secret values, not version names).
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
# The env var name must exist.
if 'BIFROST_ENCRYPTION_KEY_VERSION' not in tf:
    print('FAIL: gcp/main.tf must include the encryption_key secret version name as a plain (non-secret) Cloud Run env var (BIFROST_ENCRYPTION_KEY_VERSION) so a key rotation triggers a new revision')
    sys.exit(1)
# It must appear in a plain-value context (name=..., value=...) not secret context (name=..., secret=...).
# Find the BIFROST_ENCRYPTION_KEY_VERSION entry and check that 'value' follows it, not 'secret'.
m = re.search(r'BIFROST_ENCRYPTION_KEY_VERSION.*?(?:value|secret)', tf, re.DOTALL)
if not m or 'secret' in m.group(0).split('BIFROST_ENCRYPTION_KEY_VERSION')[1]:
    print('FAIL: gcp/main.tf encryption_key version must appear in managed_environment (plain env with value=), not in managed_secret_environment (secret=)')
    sys.exit(1)
" "$GCP_MAIN" || FAILED=1

# 14. GCP setup_token variable description must document the direct-caller limitation.
#     The root module inserts var.setup_token into config_json; the GCP sub-module
#     does not. A direct ./gcp caller that sets setup_token expects the token to
#     reach Bifrost via config_json, but that only happens when the caller includes
#     it themselves. The description must say so to avoid silent misconfiguration.
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
m = re.search(r'variable\s+\"setup_token\"\s*\{(.*?)\n\}', tf, re.DOTALL)
if not m:
    print('FAIL: setup_token variable not found in gcp/variables.tf')
    sys.exit(1)
block = m.group(1)
# 'direct' must appear: 'direct caller', 'directly', 'direct module caller' etc.
if 'direct' not in block.lower():
    print('FAIL: gcp/variables.tf setup_token description must mention direct callers (they must include the token in config_json themselves; only the root module inserts it)')
    sys.exit(1)
" "$SCRIPT_DIR/gcp/variables.tf" || FAILED=1

# 15. Root outputs.tf setup_token description and value must reflect the
#     effective-token contract: explicit token when provided, generated otherwise.
#     The old description said 'generated-only', and the value used && (only
#     short-circuits when BOTH base_has AND var.setup_token is null) instead of
#     || (short-circuit when EITHER base_has OR var.setup_token != null).
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
m = re.search(r'output\s+\"setup_token\"\s*\{(.*?)\n\}', tf, re.DOTALL)
if not m:
    print('FAIL: setup_token output not found in outputs.tf')
    sys.exit(1)
block = m.group(1)
# Description must mention 'explicit' or 'effective' to reflect the contract.
if 'explicit' not in block.lower() and 'effective' not in block.lower():
    print('FAIL: outputs.tf setup_token description must mention the explicit/effective token contract (not just describe it as generated-only)')
    sys.exit(1)
# The value expression must use || not && so it short-circuits when EITHER
# base_has is true OR var.setup_token is not null.
if '&&' in block and '==' in block:
    print('FAIL: outputs.tf setup_token value uses && which only short-circuits when both base_has AND var.setup_token==null; use || so an explicit var.setup_token also returns null correctly')
    sys.exit(1)
" "$ROOT_OUTPUTS" || FAILED=1

# 16. Root module must forward setup_token to module "aws".
#     Without this, the AWS sub-module's var.setup_token is always null:
#     generate_setup_token fires even when the caller provided an explicit token,
#     creating a conflicting Secrets Manager entry and returning the generated
#     token (not the explicit one) in the sub-module output.
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
m = re.search(r'module\s+\"aws\"\s*\{(.*?)\n\}', tf, re.DOTALL)
if not m:
    print('FAIL: module \"aws\" block not found in main.tf')
    sys.exit(1)
block = m.group(1)
if 'setup_token' not in block:
    print('FAIL: module \"aws\" in main.tf must pass setup_token = var.setup_token; without it aws/main.tf always generates a new token even when an explicit one is provided')
    sys.exit(1)
" "$ROOT_MAIN" || FAILED=1

[ "$FAILED" -eq 0 ] && echo "PASS: terraform module structural checks" || exit 1
