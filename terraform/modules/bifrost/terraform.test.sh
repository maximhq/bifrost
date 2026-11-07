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
block_stripped = re.sub(r'#[^\n]*', '', block)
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

[ "$FAILED" -eq 0 ] && echo "PASS: terraform module structural checks" || exit 1
