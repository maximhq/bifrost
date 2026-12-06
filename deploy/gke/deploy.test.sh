#!/usr/bin/env bash
set -euo pipefail

# Exercise deploy/gke/deploy.sh offline with stubbed cloud CLIs, kubectl and
# Terraform: the tfvars file is written on the first run and kept with the
# operator's edits on a rerun, and the two-phase apply (cluster first, then the
# rest) runs in order, and the pinned Terraform is installed when Cloud Shell only has its placeholder.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

mkdir -p "$WORK/repo/deploy/gke" "$WORK/repo/terraform/examples/gcp-gke-postgres" "$WORK/tools" "$WORK/tfbin" "$WORK/home"
cp "$SCRIPT_DIR/deploy.sh" "$WORK/repo/deploy/gke/deploy.sh"
EXAMPLE="$WORK/repo/terraform/examples/gcp-gke-postgres"

cat > "$WORK/tools/gcloud" <<'STUB'
#!/usr/bin/env bash
echo "gcloud $*" >> "$TF_CALLS"
case "$*" in
  "config get-value account") echo dev@example.com ;;
  "config get-value project") echo test-project ;;
  "services enable"*) ;;
  "auth application-default print-access-token") echo token ;;
  "container clusters get-credentials"*) ;;
  *) echo "unexpected: gcloud $*" >&2; exit 1 ;;
esac
STUB
# Cloud Shell's Terraform placeholder plus the download stubs the installer uses.
mkdir -p "$WORK/stubbin"
cat > "$WORK/stubbin/terraform" <<'STUB'
#!/usr/bin/env bash
echo "Terraform is no longer installed by default in Cloud Shell." >&2
exit 1
STUB
cat > "$WORK/stubbin/uname" <<'STUB'
#!/usr/bin/env bash
case "$1" in -s) echo Linux ;; -m) echo "$TEST_ARCH" ;; esac
STUB
cat > "$WORK/stubbin/curl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
out=""; url=""
while [ $# -gt 0 ]; do case "$1" in -o) out="$2"; shift 2 ;; -*) shift ;; *) url="$1"; shift ;; esac; done
[[ "$url" == "https://releases.hashicorp.com/terraform/1.17.1/terraform_1.17.1_linux_${TEST_ARCH_SLUG}.zip" ]] || { echo "unexpected url $url" >&2; exit 1; }
python3 - "$out" <<'PY'
import sys, zipfile
with zipfile.ZipFile(sys.argv[1], "w") as z:
    z.writestr("terraform", "#!/usr/bin/env bash\necho \"terraform $*\" >> \"$TF_CALLS\"\ncase \"$1\" in version) echo '{\"terraform_version\":\"1.17.1\"}' ;; init|apply|refresh) ;; output) case \"${3:-}\" in service_url) echo http://lb.example ;; setup_token) echo tok-k8s ;; cluster_name) echo tf-cluster ;; cluster_region) echo tf-region ;; cluster_project) echo tf-project ;; esac ;; esac\n")
PY
STUB
cat > "$WORK/stubbin/sha256sum" <<'STUB'
#!/usr/bin/env bash
case "$TEST_ARCH_SLUG" in
  amd64) echo "4638628058e71a55212b1c563712eac03b902128f40740f3dc8174df12135061  $1" ;;
  arm64) echo "988e950a1c23058093b0e66ab2d5fb53fc18345ecfbd5871acf51dbac9325edd  $1" ;;
esac
STUB
chmod +x "$WORK/stubbin/"*

cat > "$WORK/tools/kubectl" <<'STUB'
#!/usr/bin/env bash
echo "kubectl $*" >> "$TF_CALLS"
case "$*" in
  "config current-context") echo "gke_tf-project_tf-region_tf-cluster" ;;
esac
STUB
cat > "$WORK/tfbin/terraform" <<'STUB'
#!/usr/bin/env bash
echo "terraform $*" >> "$TF_CALLS"
# Log the kubeconfig context env var on phase 2 apply (no -target) so the
# test can assert it was exported before Terraform needs the kubernetes provider.
if [[ "$1" == "apply" ]] && ! echo "$*" | grep -q '\-target'; then
  [[ -n "${TF_VAR_kubeconfig_context:-}" ]] && echo "kubeconfig_context=$TF_VAR_kubeconfig_context" >> "$TF_CALLS"
fi
case "$1" in
  version) echo '{"terraform_version":"1.17.1"}' ;;
  init|apply|refresh) ;;
  output) case "${3:-}" in service_url) echo http://lb.example ;; setup_token) echo tok-k8s ;; cluster_name) echo tf-cluster ;; cluster_region) echo tf-region ;; cluster_project) echo tf-project ;; cluster_resource_group) echo tf-rg ;; esac ;;
  *) echo "unexpected: terraform $*" >&2; exit 1 ;;
esac
STUB
chmod +x "$WORK/tools/"* "$WORK/tfbin/"*

FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }

# run <path-prefix> [VAR=value ...]
run() {
  : > "$WORK/calls"
  env -u GOOGLE_CLOUD_PROJECT -u GCP_REGION -u BIFROST_NAME_PREFIX \
    PATH="$1:$PATH" HOME="$WORK/home" TF_CALLS="$WORK/calls" BIFROST_AUTO_APPROVE=1 "${@:2}" \
    bash "$WORK/repo/deploy/gke/deploy.sh" > "$WORK/log" 2>&1
}

# 1. First run writes terraform.tfvars and drives init, the targeted cluster apply, kubeconfig, the full apply and outputs.
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q '^name_prefix *= *"bifrost"' "$EXAMPLE/terraform.tfvars" || fail "first run: name_prefix missing from tfvars"
  grep -q '^terraform init -input=false$' "$WORK/calls" || fail "first run: init must run without -upgrade so the lock file pins providers"
  grep -q '^terraform apply -input=false -auto-approve -target=' "$WORK/calls" || fail "first run: targeted cluster apply not called"
  grep -q '^gcloud container clusters get-credentials tf-cluster --region tf-region --project tf-project' "$WORK/calls" || fail "first run: credentials must use the cluster name, region and project Terraform reports, got: $(awk '/get-credentials/' "$WORK/calls")"
  grep -q '^kubeconfig_context=' "$WORK/calls" || fail "first run: TF_VAR_kubeconfig_context must be exported before the phase 2 apply; without it a stale kubeconfig_context in terraform.tfvars points the kubernetes provider at the wrong cluster"
  [[ "$(grep -c '^terraform apply ' "$WORK/calls")" == 2 ]] || fail "first run: expected two applies, got $(grep -c '^terraform apply ' "$WORK/calls")"
  grep -q 'tok-k8s' "$WORK/log" || fail "first run: setup token not printed"
  grep -q 'http://lb.example' "$WORK/log" || fail "first run: service URL not printed"
else
  cat "$WORK/log" >&2; fail "first run: script exited non-zero"
fi

# 2. A rerun keeps an edited terraform.tfvars instead of overwriting it.
printf 'database_deletion_protection = true\n' >> "$EXAMPLE/terraform.tfvars"
# The trailing comment must not leak into the project the script enables APIs in.
sed -i.bak 's/^project_id *=.*/project_id       = "other-project" # moved here/' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
cp "$EXAMPLE/terraform.tfvars" "$WORK/tfvars.before"
if run "$WORK/tfbin:$WORK/tools"; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/tfvars.before" || fail "rerun: terraform.tfvars was rewritten, operator edits lost"
  grep -qi 'keeping existing' "$WORK/log" || fail "rerun: no notice that the existing tfvars is kept"
  grep -q '^gcloud services enable .*--project other-project$' "$WORK/calls" || fail "rerun: APIs must be enabled in exactly the project terraform.tfvars targets, got: $(awk '/services enable/' "$WORK/calls")"
else
  cat "$WORK/log" >&2; fail "rerun: script exited non-zero"
fi

# 2b. An explicit GOOGLE_CLOUD_PROJECT that disagrees with the kept file is refused, not displayed and ignored.
if run "$WORK/tfbin:$WORK/tools" GOOGLE_CLOUD_PROJECT=third-project; then
  fail "project conflict: the script must refuse a GOOGLE_CLOUD_PROJECT that differs from the kept terraform.tfvars"
else
  grep -q 'differs from project_id="other-project"' "$WORK/log" || fail "project conflict: no explanation of the conflict in the output, got: $(tail -2 "$WORK/log")"
  grep -q '^gcloud services enable' "$WORK/calls" && fail "project conflict: APIs must not be enabled on a project conflict"
  grep -q '^terraform apply' "$WORK/calls" && fail "project conflict: apply must not run on a project conflict"
fi
# The same project given explicitly is fine.
if run "$WORK/tfbin:$WORK/tools" GOOGLE_CLOUD_PROJECT=other-project; then
  grep -q '^gcloud services enable .*--project other-project$' "$WORK/calls" || fail "matching project: APIs should be enabled in other-project"
else
  cat "$WORK/log" >&2; fail "matching project: script exited non-zero"
fi

# 2d. Sources that outrank terraform.tfvars for project_id (TF_VAR_project_id,
# TF_CLI_ARGS*, *.auto.tfvars) would make the API preflight target the wrong
# project, so the script refuses them before touching anything.
if run "$WORK/tfbin:$WORK/tools" TF_VAR_project_id=shadow-project; then
  fail "TF_VAR_project_id: the script must refuse a project source it cannot follow"
else
  grep -q 'TF_VAR_project_id' "$WORK/log" || fail "TF_VAR_project_id: no explanation, got: $(tail -2 "$WORK/log")"
  grep -q '^gcloud services enable' "$WORK/calls" && fail "TF_VAR_project_id: APIs must not be enabled"
fi
if run "$WORK/tfbin:$WORK/tools" TF_CLI_ARGS_apply=-var=project_id=shadow-project; then
  fail "TF_CLI_ARGS_apply: the script must refuse a project source it cannot follow"
else
  grep -q 'TF_CLI_ARGS' "$WORK/log" || fail "TF_CLI_ARGS_apply: no explanation, got: $(tail -2 "$WORK/log")"
fi
printf 'project_id = "shadow-project"\n' > "$EXAMPLE/shadow.auto.tfvars"
if run "$WORK/tfbin:$WORK/tools"; then
  fail "auto.tfvars: the script must refuse a project source it cannot follow"
else
  grep -q 'shadow.auto.tfvars' "$WORK/log" || fail "auto.tfvars: the offending file must be named, got: $(tail -2 "$WORK/log")"
  grep -q '^gcloud services enable' "$WORK/calls" && fail "auto.tfvars: APIs must not be enabled"
fi
rm -f "$EXAMPLE/shadow.auto.tfvars"

# 2d2. terraform.tfvars.json must also be refused (Terraform loads it at the
#      same precedence as terraform.tfvars; the script reads only the HCL form
#      so a JSON file would silently shadow the project).
printf '{"project_id":"shadow-json-project"}\n' > "$EXAMPLE/terraform.tfvars.json"
if run "$WORK/tfbin:$WORK/tools"; then
  fail "terraform.tfvars.json: the script must refuse when terraform.tfvars.json is present"
else
  grep -q 'terraform.tfvars.json' "$WORK/log" || fail "terraform.tfvars.json: the offending file must be named, got: $(tail -2 "$WORK/log")"
  grep -q '^gcloud services enable' "$WORK/calls" && fail "terraform.tfvars.json: APIs must not be enabled"
fi
rm -f "$EXAMPLE/terraform.tfvars.json"

# 2e. An indented project_id assignment in the kept file is still read.
sed -i.bak 's/^project_id *=.*/  project_id = "other-project"/' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q '^gcloud services enable .*--project other-project$' "$WORK/calls" || fail "indented project_id: APIs must be enabled in the project the kept file targets, got: $(awk '/services enable/' "$WORK/calls")"
else
  cat "$WORK/log" >&2; fail "indented project_id: script exited non-zero"
fi

# 2f. A stale kubeconfig_context in the kept terraform.tfvars must NOT win over
#     the context written by get-credentials.  The script passes the selected
#     context as a -var flag on each phase-2 apply and refresh,
#     which outranks .tfvars in Terraform's variable precedence.
sed -i.bak "s/^project_id.*/project_id = \"other-project\"/" "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
printf 'kubeconfig_context = "old-stale-cluster"\n' >> "$EXAMPLE/terraform.tfvars"
: > "$WORK/calls"
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q 'kubeconfig_context=gke_tf-project_tf-region_tf-cluster' "$WORK/calls" \
    || fail "conflicting-context: phase-2 apply must pass kubeconfig_context as a -var flag so the new context overrides the stale value in terraform.tfvars"
else
  cat "$WORK/log" >&2; fail "conflicting-context: script exited non-zero"
fi
# Clean up the stale entry for subsequent tests.
sed -i.bak '/^kubeconfig_context /d' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"

# 2g. When the kubeconfig path contains spaces, the phase-2 apply and the
# printed teardown command must preserve the path as a single argument.
rm -f "$EXAMPLE/terraform.tfvars"
if run "$WORK/tfbin:$WORK/tools" KUBECONFIG="/tmp/kube path/gke_config"; then
  grep -qF '"kubeconfig_path=/tmp/kube path/gke_config"' "$WORK/log" \
    || fail "space in kubeconfig path: teardown hint must quote kubeconfig_path; without quotes the user pastes a path that splits, got: $(grep 'kubeconfig_path' "$WORK/log" | head -1)"
else
  cat "$WORK/log" >&2; fail "space in kubeconfig path: script exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars"

# 3. Cloud Shell stub on PATH: install the pinned release into ~/.local/bin and use it.
for pair in x86_64:amd64 aarch64:arm64; do
  export TEST_ARCH="${pair%%:*}" TEST_ARCH_SLUG="${pair##*:}"
  rm -rf "$WORK/home/.local" "$EXAMPLE/terraform.tfvars"
  if run "$WORK/stubbin:$WORK/tools"; then
    [[ -x "$WORK/home/.local/bin/terraform" ]] || fail "$TEST_ARCH: terraform was not installed into ~/.local/bin"
    grep -q 'Installing Terraform 1.17.1' "$WORK/log" || fail "$TEST_ARCH: no install message"
    grep -q 'tok-k8s' "$WORK/log" || fail "$TEST_ARCH: the installed terraform did not run the deployment"
  else
    cat "$WORK/log" >&2; fail "$TEST_ARCH: script exited non-zero with the Cloud Shell stub"
  fi
done

# 3c. run() must not inherit GOOGLE_CLOUD_PROJECT from the caller's environment.
# If a developer has GOOGLE_CLOUD_PROJECT set locally and it differs from the
# project_id in terraform.tfvars, the conflict guard fires and the test fails
# for an environmental reason, not a code defect.
(
  export GOOGLE_CLOUD_PROJECT=wrong-project
  if run "$WORK/tfbin:$WORK/tools"; then
    : # expected after fix
  else
    grep -q 'differs from project_id' "$WORK/log" \
      && { echo "FAIL: inherited GOOGLE_CLOUD_PROJECT conflicted with tfvars project; run() must unset it" >&2; exit 1; }
    cat "$WORK/log" >&2; exit 1
  fi
) || FAILED=1

# 4. Without BIFROST_AUTO_APPROVE, runs terraform apply without -input=false.
rm -f "$EXAMPLE/terraform.tfvars"
: > "$WORK/calls"
if env -u BIFROST_AUTO_APPROVE -u GOOGLE_CLOUD_PROJECT PATH="$WORK/tfbin:$WORK/tools:$PATH" HOME="$WORK/home" TF_CALLS="$WORK/calls" TEST_ARCH=amd64 TEST_ARCH_SLUG=amd64 \
     bash "$WORK/repo/deploy/gke/deploy.sh" > "$WORK/log" 2>&1; then
  grep -qE '^terraform apply -input=false' "$WORK/calls" \
    && fail "interactive mode: apply must not pass -input=false (got: $(grep '^terraform apply' "$WORK/calls" | head -1))" \
    || true
else
  cat "$WORK/log" >&2; fail "interactive mode: script exited non-zero"
fi

# 5. GKE cluster must have workload_identity_config for the node pool's GKE_METADATA mode.
# The node pool sets workload_metadata_config { mode = "GKE_METADATA" } which requires
# Workload Identity to be enabled on the cluster; without it node pool creation fails.
grep -q 'workload_identity_config' "$SCRIPT_DIR/../../terraform/modules/bifrost/gcp/services/gke/main.tf" \
  || fail "gke/services/gke/main.tf: google_container_cluster must have a workload_identity_config block; the node pool uses GKE_METADATA which requires it, and GKE rejects the node pool without it"

# 6. GCP main module has create_private_services_connection variable so an operator
#    with an existing peering connection can skip creating a duplicate (which GCP rejects).
grep -q 'create_private_services_connection' "$SCRIPT_DIR/../../terraform/modules/bifrost/gcp/main.tf" \
  || fail "gcp/main.tf: add a create_private_services_connection variable; applying with existing_vpc_id fails if the VPC already has a Cloud SQL private peering and a duplicate is created"

# 7. GKE cluster must set deletion_protection = false so that terraform destroy works.
# The google provider defaults deletion_protection to true; destroy fails with:
# "Error: cluster has deletion protection enabled" unless it is explicitly disabled.
# Match only an active assignment, not a comment that mentions the attribute name.
grep -Eq '^[[:space:]]*deletion_protection[[:space:]]*=[[:space:]]*false([[:space:]]|$)' \
  "$SCRIPT_DIR/../../terraform/modules/bifrost/gcp/services/gke/main.tf" \
  || fail "gke/services/gke/main.tf: google_container_cluster must set deletion_protection = false; the provider defaults to true and terraform destroy fails with 'cluster has deletion protection enabled'"

if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: deploy/gke/deploy.sh"
