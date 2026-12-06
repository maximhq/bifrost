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
AWS_MAIN="$SCRIPT_DIR/aws/main.tf"
EKS_MAIN="$SCRIPT_DIR/aws/services/eks/main.tf"
AKS_MAIN="$SCRIPT_DIR/azure/services/aks/main.tf"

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
EKS_MAIN="$SCRIPT_DIR/aws/services/eks/main.tf"
AKS_MAIN="$SCRIPT_DIR/azure/services/aks/main.tf"
KUBE_TEST="$SCRIPT_DIR/tests/kubernetes_services.tftest.hcl"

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

# 9. AWS child module must have a precondition validating service for create_database.
#    Direct callers of ./aws bypass the root validate_service_combination
#    precondition; without a child-module precondition, create_database silently
#    becomes a no-op for unsupported service types.
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
preconds = list(re.finditer(r'precondition', tf))
for m in preconds:
    snippet = tf[m.start():m.start()+400]
    if 'create_database' in snippet:
        sys.exit(0)
print('FAIL: aws/main.tf must have a precondition validating service for create_database (direct callers bypass root validation)')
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

# 17. EKS for_each must not use locally-computed subnet IDs as keys.
#     When existing_subnet_ids is null, local.subnet_ids resolves to
#     aws_subnet.public[*].id, which is unknown until apply.  Terraform
#     rejects an unknown for_each key.  The data source must guard on
#     !local.create_subnets so the lookup only runs when the IDs are known.
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
# Find the data \"aws_subnet\" \"selected\" block.
m = re.search(r'data\s+\"aws_subnet\"\s+\"selected\"\s*\{(.*?)\n\}', tf, re.DOTALL)
if not m:
    print('FAIL: data.aws_subnet.selected not found in aws/main.tf')
    sys.exit(1)
block = m.group(1)
# The for_each must guard on !create_subnets (the negation matters: the lookup
# runs ONLY for existing subnets, whose IDs are known at plan time).  A guard
# on create_subnets without the negation would use unknown IDs as for_each keys.
for_each_m = re.search(r'for_each\s*=\s*([^\n]+)', block)
for_each_expr = for_each_m.group(1) if for_each_m else ''
if '!local.create_subnets' not in for_each_expr:
    print('FAIL: data.aws_subnet.selected for_each must guard on !local.create_subnets (negated); a guard without the negation would use unknown IDs as for_each keys when subnets are managed')
    sys.exit(1)
# Verify branch polarity: in `COND ? TRUE_BRANCH : FALSE_BRANCH`, the guard
# that includes !create_subnets must be in the condition part (before ?), the
# true branch must reference subnet_ids (existing-subnet path), and the false
# branch must be an empty set (managed-subnet path that skips the lookup).
ternary_m = re.search(r'\?\s*(toset\([^)]*\))\s*:\s*(toset\([^)]*\))', for_each_expr)
if not ternary_m:
    print('FAIL: data.aws_subnet.selected for_each must use a ternary ? toset(...) : toset([]) pattern')
    sys.exit(1)
true_branch  = ternary_m.group(1)   # taken when !create_subnets is true (existing subnets)
false_branch = ternary_m.group(2)   # taken when !create_subnets is false (managed subnets)
if 'subnet_ids' not in true_branch:
    print('FAIL: data.aws_subnet.selected for_each true branch (taken when !create_subnets) must supply the existing subnet IDs; got: ' + true_branch)
    sys.exit(1)
if false_branch.strip() != 'toset([])':
    print('FAIL: data.aws_subnet.selected for_each false branch (taken when create_subnets, i.e. managed subnets) must be toset([]) to skip the lookup; got: ' + false_branch)
    sys.exit(1)
" "$AWS_MAIN" || FAILED=1

# 18. EBS CSI addon must set service_account_role_arn (IRSA).
#     AL2023 managed nodes set IMDSv2 hop limit = 1, so pods cannot use the
#     node instance profile.  Without IRSA the EBS CSI driver has no credentials
#     and gp3 PersistentVolumeClaims never bind.
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
m = re.search(r'resource\s+\"aws_eks_addon\"\s+\"ebs_csi_driver\"\s*\{(.*?)\n\}', tf, re.DOTALL)
if not m:
    print('FAIL: aws_eks_addon.ebs_csi_driver not found in aws/services/eks/main.tf')
    sys.exit(1)
block = m.group(1)
if 'service_account_role_arn' not in block:
    print('FAIL: aws_eks_addon.ebs_csi_driver must set service_account_role_arn for IRSA; on AL2023 nodes with IMDSv2 hop limit = 1 the EBS CSI driver cannot assume the node role and gp3 PVCs stay Pending')
    sys.exit(1)
" "$EKS_MAIN" || FAILED=1

# 19. AKS cluster must depend on the subnet network-contributor role assignment.
#     Without depends_on the two resources can be provisioned concurrently, and
#     AKS fails to program network routes because the identity lacks the role.
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
m = re.search(r'resource\s+\"azurerm_kubernetes_cluster\"\s+\"this\"\s*\{(.*?)\n\}', tf, re.DOTALL)
if not m:
    print('FAIL: azurerm_kubernetes_cluster.this not found in azure/services/aks/main.tf')
    sys.exit(1)
block = m.group(1)
if 'aks_subnet_network_contributor' not in block:
    print('FAIL: azurerm_kubernetes_cluster.this must have depends_on = [azurerm_role_assignment.aks_subnet_network_contributor]; without it the cluster may be created before the Network Contributor role is in place')
    sys.exit(1)
" "$AKS_MAIN" || FAILED=1

# 20a. AKS role assignment count must not use a computed subnet ID.
#      try(var.subnet_ids[0], null) != null is unknown when subnets are created by
#      the module (IDs are known only after apply).  Terraform rejects an unknown
#      count.  The count must use a plan-time-known variable instead.
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
m = re.search(r'resource\s+\"azurerm_role_assignment\"\s+\"aks_subnet_network_contributor\"\s*\{(.*?)\n\}', tf, re.DOTALL)
if not m:
    print('FAIL: azurerm_role_assignment.aks_subnet_network_contributor not found in azure/services/aks/main.tf')
    sys.exit(1)
block = m.group(1)
# Extract the full count expression even when it spans multiple lines
# (same multiline-continuation logic as test 14).
count_expr = ''
in_count = False
for line in block.splitlines():
    stripped = line.strip()
    if re.match(r'count\s*=', stripped):
        count_expr = stripped
        in_count = not stripped.endswith('0') and not stripped.endswith('1')
    elif in_count:
        count_expr += ' ' + stripped
        in_count = not stripped.endswith('0') and not stripped.endswith('1')
# Must NOT use subnet_ids in the count expression (the value is unknown at plan time).
if 'subnet_ids' in count_expr:
    print('FAIL: azurerm_role_assignment.aks_subnet_network_contributor count must not use subnet_ids (unknown at plan time); use a plan-time-known bool variable instead')
    sys.exit(1)
" "$AKS_MAIN" || FAILED=1

# 20. AKS role assignment principal_id must reference a UUID (principal_id attribute),
#     not an ARM resource ID (id attribute).  azurerm_role_assignment requires the
#     Object ID, not the full resource path.
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
m = re.search(r'resource\s+\"azurerm_role_assignment\"\s+\"aks_subnet_network_contributor\"\s*\{(.*?)\n\}', tf, re.DOTALL)
if not m:
    print('FAIL: azurerm_role_assignment.aks_subnet_network_contributor not found in azure/services/aks/main.tf')
    sys.exit(1)
block = m.group(1)
# principal_id must come from a variable named identity_principal_id (not identity_id,
# which is the ARM resource path and causes provider-side 400 errors).
if 'identity_principal_id' not in block:
    print('FAIL: azurerm_role_assignment.aks_subnet_network_contributor must use var.identity_principal_id (the Object ID); var.identity_id is the ARM resource ID and azurerm rejects it as the principal_id')
    sys.exit(1)
" "$AKS_MAIN" || FAILED=1

# 21. The kubernetes services tftest shared variables must include identity_principal_id.
#     Adding identity_principal_id as a required (no-default) AKS module variable means
#     every direct AKS run in the .tftest.hcl file must supply it.  Without it,
#     'terraform test' rejects those runs before evaluating their assertions.
grep -q 'identity_principal_id' "$KUBE_TEST" \
  || fail "tests/kubernetes_services.tftest.hcl: shared variables block must include identity_principal_id; it has no default and all AKS runs omit it, so 'terraform test' fails before evaluating their assertions"

# 22. The database_from_vpc fallback security-group rule must guard on both
#     local.create_subnets AND local.create_vpc.  When existing_vpc_id is set
#     (create_vpc=false) but existing_subnet_ids is not (create_subnets=true),
#     aws_vpc.this has count=0; indexing [0] for cidr_block fails at plan time.
#     The same pattern is used by subnet route-table associations (line 98).
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
m = re.search(r'resource\s+\"aws_vpc_security_group_ingress_rule\"\s+\"database_from_vpc\"\s*\{(.*?)\n\}', tf, re.DOTALL)
if not m:
    print('FAIL: aws_vpc_security_group_ingress_rule.database_from_vpc not found in aws/main.tf')
    sys.exit(1)
block = m.group(1)
# Extract the full count expression even if it spans multiple lines
# (multiline expressions start at a 'count' line and end at the next
# non-continuation line).  We collect lines starting at 'count =' until
# we see a line that is not a continuation (not blank, not pure operators,
# not a trailing parenthesis) — erring on the side of collecting more.
count_expr = ''
in_count = False
for line in block.splitlines():
    stripped = line.strip()
    if re.match(r'count\s*=', stripped):
        count_expr = stripped
        in_count = not stripped.endswith('0') and not stripped.endswith('1')
    elif in_count:
        count_expr += ' ' + stripped
        in_count = not stripped.endswith('0') and not stripped.endswith('1')
if 'create_vpc' not in count_expr:
    print('FAIL: aws_vpc_security_group_ingress_rule.database_from_vpc count must guard on local.create_vpc; without it a plan with existing_vpc_id + no existing_subnet_ids fails because aws_vpc.this[0] does not exist')
    sys.exit(1)
import re as _re
if _re.search(r'!\s*local\.create_vpc', count_expr):
    print('FAIL: database_from_vpc count guard must be positive local.create_vpc (count=1 when creating the VPC), not !local.create_vpc; an inverted guard would create the rule when aws_vpc.this[0] does not exist')
    sys.exit(1)
" "$AWS_MAIN" || FAILED=1

# 14b. The database_from_existing_vpc security-group rule must exist and guard on
#      create_subnets && !create_vpc.  It covers the case where the caller supplies
#      an existing VPC (create_vpc=false) but lets the module create subnets
#      (create_subnets=true).  At plan time the new subnet IDs are unknown so
#      per-subnet lookups are not possible; a VPC-CIDR rule fills the gap.
#      A missing resource leaves no ingress when create_vpc=false; an inverted
#      create_vpc guard would fire when aws_vpc.this[0] exists and data.aws_vpc.existing
#      has count=0, causing a plan-time index error.
python3 -c "
import re as _re, sys
tf = open(sys.argv[1]).read()
m = _re.search(r'resource\s+\"aws_vpc_security_group_ingress_rule\"\s+\"database_from_existing_vpc\"\s*\{(.*?)\n\}', tf, _re.DOTALL)
if not m:
    print('FAIL: aws_vpc_security_group_ingress_rule.database_from_existing_vpc not found in aws/main.tf; it must exist for the case where create_vpc=false and create_subnets=true')
    sys.exit(1)
block = m.group(1)
count_expr = ''
in_count = False
for line in block.splitlines():
    stripped = line.strip()
    if _re.match(r'count\s*=', stripped):
        count_expr = stripped
        in_count = not stripped.endswith('0') and not stripped.endswith('1')
    elif in_count:
        count_expr += ' ' + stripped
        in_count = not stripped.endswith('0') and not stripped.endswith('1')
if 'create_subnets' not in count_expr:
    print('FAIL: database_from_existing_vpc count must guard on local.create_subnets; without it the rule fires even when subnets are pre-existing (per-subnet rules already handle that case)')
    sys.exit(1)
if 'create_vpc' not in count_expr:
    print('FAIL: database_from_existing_vpc count must guard on local.create_vpc; without it the resource may reference data.aws_vpc.existing[0] when that data source has count=0')
    sys.exit(1)
if not _re.search(r'!\s*local\.create_vpc', count_expr):
    print('FAIL: database_from_existing_vpc count must use !local.create_vpc (the resource is for the existing-VPC case, not the module-created-VPC case)')
    sys.exit(1)
" "$AWS_MAIN" || FAILED=1

# 15. Root module must forward create_private_services_connection to the GCP sub-module.
#     The variable exists in gcp/variables.tf with default=true; callers that share an
#     existing servicenetworking peering must pass false to avoid "already exists" errors.
#     If the root module "gcp" block omits the argument, those callers have no way to set
#     it and every GKE+database plan on a pre-peered VPC fails.
ROOT_MAIN="$SCRIPT_DIR/main.tf"
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
m = re.search(r'module\s+\"gcp\"\s*\{(.*?)\n\}', tf, re.DOTALL)
if not m:
    print('FAIL: module \"gcp\" block not found in main.tf')
    sys.exit(1)
block = m.group(1)
if 'create_private_services_connection' not in block:
    print('FAIL: module \"gcp\" block in main.tf must forward create_private_services_connection; without it callers on a pre-peered VPC cannot set it to false and get a Cloud SQL plan error')
    sys.exit(1)
" "$ROOT_MAIN" || FAILED=1

# 16. The root module must compute effective_azure_volume_gb based on effective
#     store types (not simply local.manage_database), and pass it to the azure
#     submodule.  Zeroing the volume on manage_database alone removes the disk
#     when an explicit config_store or logs_store still uses SQLite.
python3 -c "
import re, sys
tf = open(sys.argv[1]).read()
# Local must exist
if 'effective_azure_volume_gb' not in tf:
    print('FAIL: main.tf must define effective_azure_volume_gb; zeroing volume_size_gb on manage_database alone removes the disk when an explicit store still uses SQLite')
    sys.exit(1)
# Azure module must receive it
m = re.search(r'module\s+\"azure\"\s*\{(.*?)\n\}', tf, re.DOTALL)
if not m:
    print('FAIL: module \"azure\" block not found in main.tf')
    sys.exit(1)
block = m.group(1)
# Must use the computed local, not the raw variable
if 'effective_azure_volume_gb' not in block:
    print('FAIL: module \"azure\" block in main.tf must pass volume_size_gb = local.effective_azure_volume_gb, not var.volume_size_gb directly')
    sys.exit(1)
" "$ROOT_MAIN" || FAILED=1

[ "$FAILED" -eq 0 ] && echo "PASS: terraform module structural checks" || exit 1
