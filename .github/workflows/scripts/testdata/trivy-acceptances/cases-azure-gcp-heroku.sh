# shellcheck shell=bash
# Azure, GCP and Heroku findings:
#   - Key Vault ACL (AZU-0013) and open subnet ingress (AZU-0047): accepted for
#     the example roots that set them (azure-aci-postgres, azure-aks-postgres,
#     azure-aks) as exact lines in terraform/trivy-accepted-findings.txt. They
#     stay reported by the scanner, each scan must equal its lines, and another
#     caller, another rule or another vault is still reported;
#   - AKS network policy (AZU-0043): opt-in network_policy, accepted on the
#     cluster resource in terraform/modules/bifrost/azure/services/aks/main.tf;
#   - Cloud SQL public IP and SSL (GCP-0015, GCP-0017): accepted on the
#     instance only when it has a public address (Cloud Run mode), so GKE mode
#     is still checked;
#   - Heroku root user (DS-0002): trivy 0.77.0 ignores inline comments in a
#     Dockerfile, so the acceptance is a path-scoped entry in
#     deploy/.trivyignore.yaml, whose paths are relative to the scan target
#     deploy/.

AZURE_FILE="modules/bifrost/azure/main.tf"
AKS_FILE="modules/bifrost/azure/services/aks/main.tf"
GCP_FILE="modules/bifrost/gcp/main.tf"

# case_azure_aci_postgres_example_findings_accepted: the ACI example root
# reports exactly its listed findings.
case_azure_aci_postgres_example_findings_accepted() {
  scan aci-example terraform/examples/azure-aci-postgres
  expect_only_accepted aci-example terraform/examples/azure-aci-postgres
}

# case_azure_aks_postgres_example_findings_accepted: the AKS Postgres example
# root reports exactly its listed findings, and no AKS cluster finding.
case_azure_aks_postgres_example_findings_accepted() {
  scan aks-pg-example terraform/examples/azure-aks-postgres
  expect_absent aks-pg-example AZU-0043 "$AKS_FILE"
  expect_only_accepted aks-pg-example terraform/examples/azure-aks-postgres
}

# case_azure_aks_example_findings_accepted: the AKS example through the root
# module reports exactly its listed finding, and no AKS cluster finding.
case_azure_aks_example_findings_accepted() {
  scan aks-example terraform/examples/azure-aks
  expect_absent aks-example AZU-0043 "$AKS_FILE"
  expect_only_accepted aks-example terraform/examples/azure-aks
}

# case_azure_accepted_caller_other_findings_still_reported: inside an accepted
# caller, a second inbound rule on another port and a second vault with an open
# ACL are not covered by that caller's lines.
case_azure_accepted_caller_other_findings_still_reported() {
  local dir="$WORK/azure-accepted-caller"
  copy_tree "$dir" terraform/modules terraform/examples/azure-aci-postgres deploy/config.postgres.json
  python3 -I - "$dir/terraform/modules/bifrost/azure/main.tf" "$dir/terraform/examples/azure-aci-postgres/main.tf" <<'PY'
import sys

module_file, example_file = sys.argv[1], sys.argv[2]
text = open(module_file).read()
marker = '  security_rule {\n    name                       = "allow-bifrost-inbound"'
second_rule = """  security_rule {
    name                       = "allow-second-port"
    priority                   = 120
    direction                  = "Inbound"
    access                     = "Allow"
    protocol                   = "Tcp"
    source_port_range          = "*"
    destination_port_range     = "8443"
    source_address_prefix      = "*"
    destination_address_prefix = "*"
  }

"""
if marker in text:
    open(module_file, "w").write(text.replace(marker, second_rule + marker, 1))
open(example_file, "a").write("""
resource "azurerm_key_vault" "second" {
  name                = "secondvault"
  location            = "eastus"
  resource_group_name = "other-rg"
  tenant_id           = "00000000-0000-0000-0000-000000000000"
  sku_name            = "standard"

  network_acls {
    default_action = "Allow"
    bypass         = "AzureServices"
  }
}
""")
PY
  if ! grep -q 'allow-second-port' "$dir/terraform/modules/bifrost/azure/main.tf"; then
    fail "could not add a second inbound rule to the module copy; update this case to the module's first security_rule"
    return 0
  fi
  scan azure-accepted-caller "$dir/terraform/examples/azure-aci-postgres"
  local differences status=0
  differences=$(compare_with_accepted azure-accepted-caller "$dir/terraform/examples/azure-aci-postgres" terraform/examples/azure-aci-postgres) || status=$?
  if [[ $status -ne 1 ]]; then
    fail "the comparison must end with status 1 (differences found), got $status"
  fi
  differences=$(sort <<<"$differences")
  local expected
  expected=$(printf '%s\n' \
    "unlisted AZU-0013 main.tf azurerm_key_vault.second" \
    "unlisted AZU-0047 ../../modules/bifrost/azure/main.tf azurerm_network_security_group.this" | sort)
  if [[ "$differences" != "$expected" ]]; then
    fail "an accepted caller with a second rule and a second vault must report exactly those two as unlisted; got: ${differences:-nothing}"
  fi
}

# case_azure_accepted_rule_renamed_is_reported: the accepted inbound rule under
# another name is a different rule, also when its description still holds the
# accepted name. The scan reports it as unlisted and the line as stale.
case_azure_accepted_rule_renamed_is_reported() {
  local dir="$WORK/azure-renamed-rule"
  copy_tree "$dir" terraform/modules terraform/examples/azure-aci-postgres deploy/config.postgres.json
  python3 -I - "$dir/terraform/modules/bifrost/azure/main.tf" <<'PY'
import sys

path = sys.argv[1]
text = open(path).read()
old = '    name                       = "allow-bifrost-inbound"\n'
new = '    name                       = "other-rule"\n    description                = "allow-bifrost-inbound"\n'
if old in text:
    open(path, "w").write(text.replace(old, new, 1))
PY
  if ! grep -q '"other-rule"' "$dir/terraform/modules/bifrost/azure/main.tf"; then
    fail "could not rename the accepted rule in the module copy; update this case to the module's first security_rule"
    return 0
  fi
  scan azure-renamed-rule "$dir/terraform/examples/azure-aci-postgres"
  local differences status=0
  differences=$(compare_with_accepted azure-renamed-rule "$dir/terraform/examples/azure-aci-postgres" terraform/examples/azure-aci-postgres) || status=$?
  differences=$(sort <<<"$differences")
  local expected
  expected=$(printf '%s\n' \
    'stale AZU-0047 modules/bifrost/azure/main.tf azurerm_network_security_group.this name = "allow-bifrost-inbound"' \
    "unlisted AZU-0047 ../../modules/bifrost/azure/main.tf azurerm_network_security_group.this" | sort)
  if [[ $status -ne 1 || "$differences" != "$expected" ]]; then
    fail "a renamed rule that keeps the accepted name in its description must be unlisted and leave its line stale (status 1); got status $status: ${differences:-nothing}"
  fi
}

# case_accepted_list_comparison_that_cannot_run_fails: a comparison that cannot
# read its list, its report or a source file ends with status 2, the check of
# a case fails on it, and --root answers 2 for it, never a pass.
case_accepted_list_comparison_that_cannot_run_fails() {
  scan aci-unreadable terraform/examples/azure-aci-postgres
  local real_list="$ACCEPTED_LIST" status

  status=0
  (ACCEPTED_LIST="$WORK/no-such-list.txt"; compare_with_accepted aci-unreadable terraform/examples/azure-aci-postgres terraform/examples/azure-aci-postgres) >/dev/null 2>&1 || status=$?
  [[ $status -eq 2 ]] || fail "a missing list must end the comparison with status 2, got $status"

  status=0
  (ACCEPTED_LIST="$WORK/no-such-list.txt"; CASE_FAILED=0; expect_only_accepted aci-unreadable terraform/examples/azure-aci-postgres; exit "$CASE_FAILED") >/dev/null 2>&1 || status=$?
  [[ $status -eq 1 ]] || fail "expect_only_accepted must fail its case when the list cannot be read, got $status"

  printf '%s\n' 'terraform/examples/azure-aci-postgres | AZU-0047 | modules/bifrost/azure/main.tf | "allow-bifrost-inbound"' >"$WORK/malformed-list.txt"
  status=0
  (ACCEPTED_LIST="$WORK/malformed-list.txt"; compare_with_accepted aci-unreadable terraform/examples/azure-aci-postgres terraform/examples/azure-aci-postgres) >/dev/null 2>&1 || status=$?
  [[ $status -eq 2 ]] || fail "a malformed list line must end the comparison with status 2, got $status"

  status=0
  compare_with_accepted aci-unreadable "$WORK/no-such-scanned-dir" terraform/examples/azure-aci-postgres >/dev/null 2>&1 || status=$?
  [[ $status -eq 2 ]] || fail "an unreadable source file must end the comparison with status 2, got $status"

  printf '%s\n' 'not json' >"$WORK/broken-report.json"
  status=0
  compare_with_accepted broken-report terraform/examples/azure-aci-postgres terraform/examples/azure-aci-postgres >/dev/null 2>&1 || status=$?
  [[ $status -eq 2 ]] || fail "an unreadable report must end the comparison with status 2, got $status"

  status=0
  TRIVY_ACCEPTED_LIST="$WORK/no-such-list.txt" bash "$SCRIPT_DIR/trivy-acceptances.test.sh" --root terraform/examples/azure-aci-postgres >/dev/null 2>&1 || status=$?
  [[ $status -eq 2 ]] || fail "--root must exit 2 when the list cannot be read, got $status"
  ACCEPTED_LIST="$real_list"
}

# check_every_listed_root runs check_root for every scan root $ACCEPTED_LIST
# names and prints what differs. It returns 0 only when every root exists and
# reports exactly its lines.
check_every_listed_root() {
  local roots root status worst=0
  roots=$(listed_roots) || return 2
  if [[ -z "$roots" ]]; then
    echo "ERROR: $ACCEPTED_LIST names no scan root" >&2
    return 2
  fi
  while IFS= read -r root; do
    status=0
    check_root "$root" || status=$?
    if [[ $status -gt $worst ]]; then
      worst=$status
    fi
  done <<<"$roots"
  return "$worst"
}

# case_accepted_list_every_root_is_compared: every scan root the list names is
# scanned and compared here, whatever the cases above name, so a line cannot
# sit in the list unchecked. A line for a root that does not exist, for a root
# that does not report it, or for a file or resource that does not exist fails.
case_accepted_list_every_root_is_compared() {
  local status=0 output
  output=$(check_every_listed_root 2>&1) || status=$?
  [[ $status -eq 0 ]] || fail "every root the list names must report exactly its lines; status $status: $output"

  local real_list="$ACCEPTED_LIST" variant line
  for variant in missing-root unreported-root missing-file missing-resource; do
    case $variant in
      missing-root) line='terraform/examples/no-such-example | AZU-0047 | modules/bifrost/azure/main.tf | azurerm_network_security_group.this | name = "allow-bifrost-inbound" | none' ;;
      unreported-root) line='terraform/examples/gcp-gke | AZU-0047 | modules/bifrost/azure/main.tf | azurerm_network_security_group.this | name = "allow-bifrost-inbound" | none' ;;
      missing-file) line='terraform/examples/azure-aks | AZU-0047 | modules/bifrost/azure/no-such-file.tf | azurerm_network_security_group.this | name = "allow-bifrost-inbound" | none' ;;
      missing-resource) line='terraform/examples/azure-aks | AZU-0047 | modules/bifrost/azure/main.tf | azurerm_network_security_group.no_such | name = "allow-bifrost-inbound" | none' ;;
    esac
    {
      cat "$real_list"
      printf '%s\n' "$line"
    } >"$WORK/list-$variant.txt"
    ACCEPTED_LIST="$WORK/list-$variant.txt"
    status=0
    output=$(check_every_listed_root 2>&1) || status=$?
    ACCEPTED_LIST="$real_list"
    if [[ $status -eq 0 ]]; then
      fail "a list with a line for a $variant must not pass the comparison of every listed root"
    fi
  done
}

# case_accepted_list_sibling_root_is_scanned_itself: two listed roots whose
# names differ only in punctuation are each scanned. An empty directory next to
# a real example, listed with the example's lines, cannot be checked (its scan
# evaluates nothing) and never passes on the example's report.
case_accepted_list_sibling_root_is_scanned_itself() {
  local dir="$WORK/sibling-roots"
  copy_tree "$dir" terraform/modules terraform/examples/azure-aci-postgres deploy/config.postgres.json
  mkdir "$dir/terraform/examples/azure_aci_postgres"
  grep '^terraform/examples/azure-aci-postgres ' "$ACCEPTED_LIST" >"$WORK/list-sibling.txt"
  sed 's|^terraform/examples/azure-aci-postgres |terraform/examples/azure_aci_postgres |' "$WORK/list-sibling.txt" >"$WORK/list-sibling-copy.txt"
  cat "$WORK/list-sibling-copy.txt" >>"$WORK/list-sibling.txt"
  local status=0 output
  output=$(ROOT="$dir" ACCEPTED_LIST="$WORK/list-sibling.txt" check_every_listed_root 2>&1) || status=$?
  if [[ $status -ne 2 ]]; then
    fail "an empty root listed next to its near namesake must leave the comparison unable to run (status 2), got $status: $output"
  fi
  status=0
  output=$(ROOT="$dir" ACCEPTED_LIST="$WORK/list-sibling.txt" check_root terraform/examples/azure-aci-postgres 2>&1) || status=$?
  [[ $status -eq 0 ]] || fail "the real example in the same tree must still report exactly its lines, got $status: $output"
}

# case_azure_keyvault_third_caller_still_reported: a caller of the Azure module
# that sets Key Vault Allow and an open subnet rule without its own acceptance
# is still reported.
case_azure_keyvault_third_caller_still_reported() {
  local dir="$WORK/azure-third-caller"
  copy_tree "$dir" terraform/modules
  mkdir -p "$dir/caller"
  cp "$TESTDATA/fixtures/azure-keyvault-allow-caller/main.tf" "$dir/caller/main.tf"
  scan azure-third "$dir/caller"
  expect_present azure-third AZU-0013 "$AZURE_FILE"
  expect_present azure-third AZU-0047 "$AZURE_FILE"
}

# case_azure_aks_acceptance_does_not_hide_other_clusters: an AKS cluster
# outside the module without a network policy is still reported.
case_azure_aks_acceptance_does_not_hide_other_clusters() {
  scan aks-other "$TESTDATA/fixtures/azure-aks-other-caller"
  expect_present aks-other AZU-0043 main.tf
}

# case_gcp_cloud_run_example_findings_accepted: the Cloud Run example root
# carries no unaccepted Cloud SQL finding.
case_gcp_cloud_run_example_findings_accepted() {
  scan cloud-run-example terraform/examples/gcp-cloud-run-postgres
  expect_absent cloud-run-example GCP-0015 "$GCP_FILE"
  expect_absent cloud-run-example GCP-0017 "$GCP_FILE"
  expect_no_other_findings cloud-run-example
}

# case_examples_without_acceptances_report_nothing: the example roots that
# carry no acceptance (both GKE examples and the generic Kubernetes one) report
# no critical or high finding at all.
case_examples_without_acceptances_report_nothing() {
  scan gke-example terraform/examples/gcp-gke
  expect_no_other_findings gke-example
  scan gke-pg-example terraform/examples/gcp-gke-postgres
  expect_no_other_findings gke-pg-example
  scan kubernetes-example terraform/examples/kubernetes
  expect_no_other_findings kubernetes-example
}

# case_gcp_gke_ssl_still_checked: the Cloud SQL acceptance covers only an
# instance with a public address. A copy of the module whose GKE instance
# stops enforcing SSL is reported for the GKE example.
case_gcp_gke_ssl_still_checked() {
  local dir="$WORK/gke-ssl-off"
  copy_tree "$dir" terraform/modules terraform/examples/gcp-gke-postgres
  sed -i 's/local.is_gke ? "ENCRYPTED_ONLY" : null/null/' "$dir/terraform/modules/bifrost/gcp/main.tf"
  if grep -q 'ENCRYPTED_ONLY' "$dir/terraform/modules/bifrost/gcp/main.tf"; then
    fail "could not remove SSL enforcement from the module copy; update this case to the module's ssl_mode line"
    return 0
  fi
  scan gke-ssl-off "$dir/terraform/examples/gcp-gke-postgres"
  expect_present gke-ssl-off GCP-0015 "$GCP_FILE"
}

# case_gcp_acceptance_does_not_hide_other_instances: a Cloud SQL instance
# outside the module with the same problems is still reported.
case_gcp_acceptance_does_not_hide_other_instances() {
  scan gcp-other "$TESTDATA/fixtures/gcp-sql-other-caller"
  expect_present gcp-other GCP-0015 main.tf
  expect_present gcp-other GCP-0017 main.tf
}

# case_heroku_root_user_accepted: deploy/ carries no unaccepted DS-0002 for the
# Heroku Dockerfile when scanned with deploy/.trivyignore.yaml.
case_heroku_root_user_accepted() {
  if [[ ! -f "$ROOT/deploy/.trivyignore.yaml" ]]; then
    fail "deploy/.trivyignore.yaml does not exist"
    return 0
  fi
  scan deploy-scan deploy --ignorefile "$ROOT/deploy/.trivyignore.yaml"
  expect_absent deploy-scan DS-0002 heroku/Dockerfile
  expect_no_other_findings deploy-scan
}

# case_heroku_acceptance_does_not_hide_other_dockerfiles: another Dockerfile
# under deploy/ that sets no USER is still reported with the same ignore file.
case_heroku_acceptance_does_not_hide_other_dockerfiles() {
  local dir="$WORK/deploy-copy"
  copy_tree "$dir" deploy
  mkdir -p "$dir/deploy/otherimage"
  cp "$TESTDATA/fixtures/dockerfile-root-other-caller/Dockerfile" "$dir/deploy/otherimage/Dockerfile"
  local ignore_args=()
  if [[ -f "$ROOT/deploy/.trivyignore.yaml" ]]; then
    ignore_args=(--ignorefile "$ROOT/deploy/.trivyignore.yaml")
  fi
  scan deploy-other "$dir/deploy" "${ignore_args[@]}"
  expect_present deploy-other DS-0002 otherimage/Dockerfile
}
