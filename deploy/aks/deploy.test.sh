#!/usr/bin/env bash
set -euo pipefail

# Exercise deploy/aks/deploy.sh offline with stubbed cloud CLIs, kubectl and
# Terraform: the tfvars file is written on the first run and kept with the
# operator's edits on a rerun, and the two-phase apply (cluster first, then the
# rest) runs in order.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

mkdir -p "$WORK/repo/deploy/aks" "$WORK/repo/terraform/examples/azure-aks-postgres" "$WORK/tools" "$WORK/tfbin" "$WORK/home"
cp "$SCRIPT_DIR/deploy.sh" "$WORK/repo/deploy/aks/deploy.sh"
EXAMPLE="$WORK/repo/terraform/examples/azure-aks-postgres"

cat > "$WORK/tools/az" <<'STUB'
#!/usr/bin/env bash
echo "az $*" >> "$TF_CALLS"
case "$*" in
  "account show --query id -o tsv") echo 00000000-0000-0000-0000-000000000000 ;;
  "account show --query name -o tsv") echo "Test Subscription" ;;
  "account set --subscription "*) ;;
  "provider register "*) ;;
  "aks get-credentials "*) ;;
  *) echo "unexpected: az $*" >&2; exit 1 ;;
esac
STUB
cat > "$WORK/tools/kubectl" <<'STUB'
#!/usr/bin/env bash
echo "kubectl $*" >> "$TF_CALLS"
case "$*" in
  "config current-context") echo "tf-cluster" ;;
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
  init) [ "${TF_INIT_FAIL:-0}" != 1 ] || { echo "Error: Failed to query available provider packages" >&2; exit 1; } ;;
  init|apply|refresh) ;;
  state) [ "${TF_STATE_FAIL:-0}" = 1 ] && exit 1
    # Like Terraform: with no state snapshot, list fails and pull prints nothing.
    if [ -n "${TF_REMOTE_STATE:-}" ]; then S='{"version": 4, "resources": [{"mode": "managed", "type": "random_id", "name": "suffix"}]}'
    elif [ -n "${TF_REMOTE_STATE+x}" ]; then S='{"version": 4, "resources": []}'
    elif [ -f terraform.tfstate ]; then S=$(cat terraform.tfstate)
    elif [ "$2" = pull ]; then exit 0
    else echo "No state file was found!" >&2; exit 1; fi
    if [ "$2" = pull ]; then printf '%s\n' "$S"; elif ! grep -qE '"resources":[[:space:]]*\[[[:space:]]*\]' <<<"$S"; then echo "${TF_REMOTE_STATE:-random_id.suffix}"; fi ;;
  # TF_SERVICE_TYPE stands for the example's service_type (ClusterIP, its
  # default, unless set): with ClusterIP the
  # example's service_url is null, which `terraform output -raw` refuses.
  output) case "${3:-}" in service_url) if [ "${TF_SERVICE_TYPE:-ClusterIP}" = LoadBalancer ]; then echo http://lb.example; else echo "Error: Unsupported value for raw output" >&2; exit 1; fi ;; service_type) if [ "${TF_SERVICE_TYPE_FAIL:-0}" = 1 ]; then echo "Error: Output \"service_type\" not found" >&2; exit 1; fi; echo "${TF_SERVICE_TYPE:-ClusterIP}" ;; kubernetes_namespace) echo bifrost ;; service_name) echo bifrost-service ;; setup_token) echo tok-k8s ;; cluster_name) echo tf-cluster ;; cluster_region) echo tf-region ;; cluster_project) echo tf-project ;; cluster_resource_group) echo tf-rg ;; esac ;;
  *) echo "unexpected: terraform $*" >&2; exit 1 ;;
esac
STUB
chmod +x "$WORK/tools/"* "$WORK/tfbin/"*

FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }

run() {
  : > "$WORK/calls"
  PATH="$1:$PATH" HOME="$WORK/home" TF_CALLS="$WORK/calls"  BIFROST_AUTO_APPROVE=1 \
    bash "$WORK/repo/deploy/aks/deploy.sh" > "$WORK/log" 2>&1
}

# 1. First run writes terraform.tfvars and drives init, the targeted cluster apply, kubeconfig, the full apply and outputs.
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q '^name_prefix *= *"bifrost"' "$EXAMPLE/terraform.tfvars" || fail "first run: name_prefix missing from tfvars"
  grep -q '^terraform init -input=false$' "$WORK/calls" || fail "first run: init must run without -upgrade so the lock file pins providers"
  grep -q '^terraform apply -input=false -auto-approve -target=' "$WORK/calls" || fail "first run: targeted cluster apply not called"
  grep -q '^az aks get-credentials --resource-group tf-rg --name tf-cluster ' "$WORK/calls" || fail "first run: credentials must use the cluster name and resource group Terraform reports, got: $(awk '/get-credentials/' "$WORK/calls")"
  grep -q '^kubeconfig_context=' "$WORK/calls" || fail "first run: TF_VAR_kubeconfig_context must be exported before the phase 2 apply; without it a stale kubeconfig_context in terraform.tfvars points the kubernetes provider at the wrong cluster"
  [[ "$(grep -c '^terraform apply ' "$WORK/calls")" == 2 ]] || fail "first run: expected two applies, got $(grep -c '^terraform apply ' "$WORK/calls")"
  grep -q 'tok-k8s' "$WORK/log" || fail "first run: setup token not printed"
  grep -q 'port-forward --address 127.0.0.1 svc/bifrost-service 8080:80' "$WORK/log" || fail "first run: the default ClusterIP deploy must print the loopback port-forward line"
  grep -q 'http://lb.example' "$WORK/log" && fail "first run: the default ClusterIP deploy must not print a public URL"
else
  cat "$WORK/log" >&2; fail "first run: script exited non-zero"
fi

# 2. A rerun keeps an edited terraform.tfvars instead of overwriting it.
printf 'database_deletion_protection = true\n' >> "$EXAMPLE/terraform.tfvars"
cp "$EXAMPLE/terraform.tfvars" "$WORK/tfvars.before"
if run "$WORK/tfbin:$WORK/tools"; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/tfvars.before" || fail "rerun: terraform.tfvars was rewritten, operator edits lost"
  grep -qi 'keeping existing' "$WORK/log" || fail "rerun: no notice that the existing tfvars is kept"
else
  cat "$WORK/log" >&2; fail "rerun: script exited non-zero"
fi

# 3. Without BIFROST_AUTO_APPROVE, runs terraform apply without -input=false.
rm -f "$EXAMPLE/terraform.tfvars"
: > "$WORK/calls"
if env -u BIFROST_AUTO_APPROVE PATH="$WORK/tfbin:$WORK/tools:$PATH" HOME="$WORK/home" TF_CALLS="$WORK/calls" \
     bash "$WORK/repo/deploy/aks/deploy.sh" > "$WORK/log" 2>&1; then
  grep -qE '^terraform apply -input=false' "$WORK/calls" \
    && fail "interactive mode: apply must not pass -input=false (got: $(grep '^terraform apply' "$WORK/calls" | head -1))" \
    || true
else
  cat "$WORK/log" >&2; fail "interactive mode: script exited non-zero"
fi

# 4. AKS module must assign Network Contributor on the subnet so the cluster
#    identity can create load balancers. Without it, AKS cannot program the
#    subnet routing rules and Service creation fails.
grep -q 'azurerm_role_assignment' "$SCRIPT_DIR/../../terraform/modules/bifrost/azure/services/aks/main.tf" \
  || fail "aks/services/aks/main.tf: add an azurerm_role_assignment giving the cluster identity Network Contributor on the subnet; without it AKS cannot create load balancers"

# --- Image for a first deploy ---------------------------------------------
# Order: an explicit BIFROST_IMAGE_TAG; on a rerun the terraform.tfvars the
# first run wrote, kept as it is; for a first deploy of the default public
# image (BIFROST_IMAGE_REPOSITORY unset, empty or maximhq/bifrost) the stable
# tag shipped in deploy/image-tag; a custom repository without a tag keeps
# latest. A missing or unreadable pin file falls back to latest
# with a warning that names deploy/image-tag. No online lookup.
# pin_run VAR=value ...: run the script with these overrides and no others.
pin_run() { (unset BIFROST_IMAGE_REPOSITORY BIFROST_IMAGE_TAG; for a in "$@"; do export "${a?}"; done; run "$WORK/tfbin:$WORK/tools"); }
pin_reset() { rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"; }
pin_tfvar() { sed -n "s/^[[:space:]]*$1[[:space:]]*=[[:space:]]*\"\([^\"]*\)\".*/\1/p" "$EXAMPLE/terraform.tfvars" | head -n 1; }
PIN_FILE="$WORK/repo/deploy/image-tag"
printf 'v9.9.9\n' > "$PIN_FILE"

# AKS-PIN-1: first deploy of the default image takes the shipped pin.
pin_reset
if pin_run; then
  [[ "$(pin_tfvar image_repository)" == maximhq/bifrost ]] || fail "AKS-PIN-1: image_repository is '$(pin_tfvar image_repository)'"
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "AKS-PIN-1: first deploy must write image_tag = \"v9.9.9\" from deploy/image-tag, got '$(pin_tfvar image_tag)'"
  grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" || fail "AKS-PIN-1: the settings block must show maximhq/bifrost:v9.9.9"
else
  cat "$WORK/log" >&2; fail "AKS-PIN-1: script exited non-zero"
fi

# AKS-PIN-2: naming the default repository explicitly still takes the pin.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=maximhq/bifrost; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "AKS-PIN-2: explicit default repository without a tag must take the pin, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AKS-PIN-2: script exited non-zero"
fi

# AKS-PIN-3: an explicit tag wins over the pin.
pin_reset
if pin_run BIFROST_IMAGE_TAG=v1.2.3; then
  [[ "$(pin_tfvar image_tag)" == v1.2.3 ]] || fail "AKS-PIN-3: explicit BIFROST_IMAGE_TAG must win, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AKS-PIN-3: script exited non-zero"
fi

# AKS-PIN-4: a custom repository without a tag uses latest.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=registry.example/acme/bifrost; then
  [[ "$(pin_tfvar image_repository)" == registry.example/acme/bifrost ]] || fail "AKS-PIN-4: image_repository is '$(pin_tfvar image_repository)'"
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AKS-PIN-4: custom repository without a tag must keep latest, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AKS-PIN-4: script exited non-zero"
fi

# AKS-PIN-5: a rerun keeps the saved tag even after the pin file moved, and
# passes no image override to Terraform.
pin_reset
pin_run BIFROST_IMAGE_TAG=v2.7.0 || { cat "$WORK/log" >&2; fail "AKS-PIN-5: first run exited non-zero"; }
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
printf 'v9.9.10\n' > "$PIN_FILE"
if pin_run; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "AKS-PIN-5: a rerun rewrote terraform.tfvars"
  [[ "$(pin_tfvar image_tag)" == v2.7.0 ]] || fail "AKS-PIN-5: saved tag changed to '$(pin_tfvar image_tag)'"
  grep -q 'image_tag' "$WORK/calls" && fail "AKS-PIN-5: a rerun must not pass image_tag to Terraform: $(grep image_tag "$WORK/calls")"
  grep -q 'v9.9.10' "$WORK/log" && fail "AKS-PIN-5: a rerun must not mention the new pin as the image"
else
  cat "$WORK/log" >&2; fail "AKS-PIN-5: rerun exited non-zero"
fi

# AKS-PIN-6: on a rerun an explicit tag is still ignored, as documented: the
# kept terraform.tfvars decides the stack.
if pin_run BIFROST_IMAGE_TAG=v3.0.0; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "AKS-PIN-6: a rerun with BIFROST_IMAGE_TAG rewrote terraform.tfvars"
  grep -q 'image_tag' "$WORK/calls" && fail "AKS-PIN-6: a rerun must not pass image_tag to Terraform: $(grep image_tag "$WORK/calls")"
else
  cat "$WORK/log" >&2; fail "AKS-PIN-6: rerun exited non-zero"
fi
printf 'v9.9.9\n' > "$PIN_FILE"

# AKS-PIN-7: without the pin file a first deploy keeps latest and warns.
pin_reset
rm -f "$PIN_FILE"
if pin_run; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AKS-PIN-7: missing pin file must fall back to latest, got '$(pin_tfvar image_tag)'"
  grep -qi 'warning.*deploy/image-tag' "$WORK/log" || fail "AKS-PIN-7: no warning naming deploy/image-tag"
else
  cat "$WORK/log" >&2; fail "AKS-PIN-7: script exited non-zero"
fi

# AKS-PIN-8: a pin file that is not one stable vX.Y.Z tag is not used.
for bad in latest v2.6.0-rc1 '' 'v1.2.3 v1.2.4'; do
  pin_reset
  printf '%s\n' "$bad" > "$PIN_FILE"
  if pin_run; then
    [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AKS-PIN-8: pin file '$bad' must fall back to latest, got '$(pin_tfvar image_tag)'"
    grep -qi 'warning.*deploy/image-tag' "$WORK/log" || fail "AKS-PIN-8: no warning naming deploy/image-tag for pin file '$bad'"
  else
    cat "$WORK/log" >&2; fail "AKS-PIN-8: script exited non-zero for pin file '$bad'"
  fi
done
pin_reset
rm -f "$PIN_FILE"

# AKS-PIN-9: a stack whose terraform.tfvars says latest keeps latest on a
# rerun, with the pin file present.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
pin_run BIFROST_IMAGE_TAG=latest || { cat "$WORK/log" >&2; fail "AKS-PIN-9: first run exited non-zero"; }
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
if pin_run; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "AKS-PIN-9: a rerun rewrote terraform.tfvars"
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AKS-PIN-9: saved latest changed to '$(pin_tfvar image_tag)'"
  grep -q 'image_tag' "$WORK/calls" && fail "AKS-PIN-9: a rerun must not pass image_tag to Terraform"
  grep -q 'v9.9.9' "$WORK/log" && fail "AKS-PIN-9: a rerun must not mention the pin"
else
  cat "$WORK/log" >&2; fail "AKS-PIN-9: rerun exited non-zero"
fi

# AKS-PIN-10: a rerun whose terraform.tfvars has no image_tag line (the
# operator removed it) keeps the file and passes no image_tag either.
sed -i.bak '/^image_tag/d' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
if pin_run; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "AKS-PIN-10: a rerun rewrote terraform.tfvars"
  grep -q 'image_tag' "$WORK/calls" && fail "AKS-PIN-10: a rerun must not pass image_tag to Terraform"
else
  cat "$WORK/log" >&2; fail "AKS-PIN-10: rerun exited non-zero"
fi

# AKS-PIN-11: a custom repository with an explicit tag writes both as given.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=registry.example/acme/bifrost BIFROST_IMAGE_TAG=ent-7; then
  [[ "$(pin_tfvar image_repository)/$(pin_tfvar image_tag)" == registry.example/acme/bifrost/ent-7 ]] \
    || fail "AKS-PIN-11: wrote '$(pin_tfvar image_repository)' '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AKS-PIN-11: script exited non-zero"
fi

# AKS-PIN-12: an empty BIFROST_IMAGE_TAG counts as unset; with a custom
# repository that is latest.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=registry.example/acme/bifrost BIFROST_IMAGE_TAG=; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AKS-PIN-12: empty tag with a custom repository wrote '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AKS-PIN-12: script exited non-zero"
fi

# AKS-PIN-13: an explicit latest still runs latest for the default image.
pin_reset
if pin_run BIFROST_IMAGE_TAG=latest; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AKS-PIN-13: explicit latest wrote '$(pin_tfvar image_tag)'"
  grep -qi 'warning.*deploy/image-tag' "$WORK/log" && fail "AKS-PIN-13: an explicit tag must not warn about the pin file"
else
  cat "$WORK/log" >&2; fail "AKS-PIN-13: script exited non-zero"
fi
# AKS-PIN-15: a Terraform state that holds resources with no
# terraform.tfvars next to it is a deployed stack, not a first deploy: the
# shipped tag is not written or shown for it, whether the script goes on or
# stops, and the run warns that terraform.tfvars is missing. A state without
# resources (a destroyed stack) is a first deploy again.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
printf '{\n  "version": 4,\n  "resources": [\n    {"mode": "managed", "type": "random_id", "name": "suffix", "instances": []}\n  ]\n}\n' > "$EXAMPLE/terraform.tfstate"
state_rc=0
pin_run || state_rc=$?
[[ "$(pin_tfvar image_tag)" != v9.9.9 ]] || fail "AKS-PIN-15: the shipped tag was written for a stack that is already deployed"
grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" && fail "AKS-PIN-15: the shipped tag was shown for a stack that is already deployed"
grep -q 'image_tag=v9.9.9\|image_tag = "v9.9.9"' "$WORK/calls" 2>/dev/null && fail "AKS-PIN-15: the shipped tag was passed to Terraform"
grep -qi 'warning: the Terraform state holds a deployed stack but terraform.tfvars is missing' "$WORK/log" || fail "AKS-PIN-15: no warning that terraform.tfvars is missing: $(tail -2 "$WORK/log" | tr '\n' ' ')"
if [ "$state_rc" -eq 0 ]; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AKS-PIN-15: the run went on with image_tag '$(pin_tfvar image_tag)', expected latest"
fi
# An explicit tag is still used for it.
pin_reset
printf '{\n  "version": 4,\n  "resources": [\n    {"mode": "managed", "type": "random_id", "name": "suffix", "instances": []}\n  ]\n}\n' > "$EXAMPLE/terraform.tfstate"
if pin_run BIFROST_IMAGE_TAG=v2.7.0; then
  [[ "$(pin_tfvar image_tag)" == v2.7.0 ]] || fail "AKS-PIN-15: an explicit tag wrote '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AKS-PIN-15: the explicit-tag deploy exited non-zero"
fi
grep -qi 'warning: the Terraform state holds' "$WORK/log" && fail "AKS-PIN-15: an explicit tag must not draw the missing tfvars warning"
# A state without resources is a first deploy.
pin_reset
printf '{\n  "version": 4,\n  "resources": []\n}\n' > "$EXAMPLE/terraform.tfstate"
if pin_run; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "AKS-PIN-15: a state without resources must take the shipped tag, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AKS-PIN-15: a state without resources exited non-zero"
fi
pin_reset
rm -f "$PIN_FILE"

# AKS-PIN-16: the deployed check reads the state through Terraform, so a
# remote backend that holds resources, with no local terraform.tfstate, is a
# deployed stack too. A state Terraform cannot read is not taken as empty:
# the run keeps latest and warns. A remote state without resources is a first
# deploy.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
state_rc=0
pin_run TF_REMOTE_STATE=module.bifrost.random_id.suffix || state_rc=$?
[[ "$(pin_tfvar image_tag)" != v9.9.9 ]] || fail "AKS-PIN-16: the shipped tag was written for a stack deployed on a remote backend"
grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" && fail "AKS-PIN-16: the shipped tag was shown for a stack deployed on a remote backend"
grep -qi 'warning: the Terraform state holds a deployed stack but terraform.tfvars is missing' "$WORK/log" || fail "AKS-PIN-16: no deployed-stack warning for a remote backend: $(tail -2 "$WORK/log" | tr '\n' ' ')"
grep -q '^terraform state pull$' "$WORK/calls" || fail "AKS-PIN-16: the state was not read with terraform state pull"
if [ "$state_rc" -eq 0 ]; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AKS-PIN-16: a remote deployed stack went on with image_tag '$(pin_tfvar image_tag)', expected latest"
fi
pin_reset
state_rc=0
pin_run TF_STATE_FAIL=1 || state_rc=$?
[[ "$(pin_tfvar image_tag)" != v9.9.9 ]] || fail "AKS-PIN-16: the shipped tag was written when the state could not be read"
grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" && fail "AKS-PIN-16: the shipped tag was shown when the state could not be read"
grep -qi 'warning: could not read the Terraform state' "$WORK/log" || fail "AKS-PIN-16: no warning for a state that could not be read: $(tail -2 "$WORK/log" | tr '\n' ' ')"
if [ "$state_rc" -eq 0 ]; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AKS-PIN-16: an unreadable state went on with image_tag '$(pin_tfvar image_tag)', expected latest"
fi
pin_reset
if pin_run TF_REMOTE_STATE=; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "AKS-PIN-16: an empty remote state must take the shipped tag, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AKS-PIN-16: an empty remote state exited non-zero"
fi
pin_reset
rm -f "$PIN_FILE"

# AKS-PIN-17: a first deploy whose terraform init fails stops before it
# writes terraform.tfvars, so a retry still takes the shipped tag; a failing
# init on a rerun leaves the kept terraform.tfvars as it was.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
pin_run TF_INIT_FAIL=1 && fail "AKS-PIN-17: a failing terraform init must stop the first deploy"
[ ! -f "$EXAMPLE/terraform.tfvars" ] || fail "AKS-PIN-17: terraform.tfvars was written although terraform init failed (image_tag '$(pin_tfvar image_tag)')"
grep -q 'terraform init failed' "$WORK/log" || fail "AKS-PIN-17: no error naming the failed terraform init: $(tail -2 "$WORK/log" | tr '\n' ' ')"
if pin_run; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "AKS-PIN-17: the retry after a failed init must take the shipped tag, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AKS-PIN-17: the retry after a failed init exited non-zero"
fi
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
pin_run TF_INIT_FAIL=1 && fail "AKS-PIN-17: a failing terraform init must stop a rerun"
cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "AKS-PIN-17: a rerun whose terraform init failed changed terraform.tfvars"
pin_reset
rm -f "$PIN_FILE"

# The exposure cases replace sleep so a script that still polls for a
# public address fails at once instead of after its full wait.
mkdir -p "$WORK/nosleep"
printf '#!/bin/sh\nexit 0\n' > "$WORK/nosleep/sleep"
chmod +x "$WORK/nosleep/sleep"

# AKS-EXPOSE-1: with the example's default ClusterIP Service the script does not
# wait for a public address and prints how to reach the dashboard through a
# loopback port-forward: the kube context, the namespace and the Service.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if TF_SERVICE_TYPE=ClusterIP run "$WORK/nosleep:$WORK/tfbin:$WORK/tools"; then
  grep -q 'Waiting for the public load balancer' "$WORK/log" && fail "AKS-EXPOSE-1: a ClusterIP deploy must not wait for a public load balancer address"
  grep -q '^terraform refresh' "$WORK/calls" && fail "AKS-EXPOSE-1: a ClusterIP deploy must not poll terraform refresh for a public address"
  grep -q 'http://lb.example' "$WORK/log" && fail "AKS-EXPOSE-1: a ClusterIP deploy must not print a public URL"
  pf="$(grep -E 'kubectl .*port-forward' "$WORK/log" | head -n 1 || true)"
  [ -n "$pf" ] || fail "AKS-EXPOSE-1: no kubectl port-forward line printed; log: $(tr '\n' ' ' < "$WORK/log")"
  grep -Eq -- '(-n|--namespace)[ =]+bifrost' <<<"$pf" || fail "AKS-EXPOSE-1: the port-forward line must name the namespace, got: $pf"
  grep -Eq 'svc/[A-Za-z0-9-]+' <<<"$pf" || fail "AKS-EXPOSE-1: the port-forward line must name the Service, got: $pf"
  grep -q '0\.0\.0\.0' <<<"$pf" && fail "AKS-EXPOSE-1: the port-forward line must bind loopback only, got: $pf"
  grep -q -- '--address' <<<"$pf" && ! grep -Eq -- '--address[ =](127\.0\.0\.1|localhost)' <<<"$pf" && fail "AKS-EXPOSE-1: --address must be loopback, got: $pf"
  grep -qF 'tf-cluster' "$WORK/log" || fail "AKS-EXPOSE-1: the kube context (tf-cluster) must be printed"
  grep -q 'tok-k8s' "$WORK/log" || fail "AKS-EXPOSE-1: the setup token must still be printed"
else
  cat "$WORK/log" >&2; fail "AKS-EXPOSE-1: a ClusterIP deploy exited non-zero"
fi

# AKS-EXPOSE-2: an operator who chose a LoadBalancer Service still gets the
# public URL, as today.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if TF_SERVICE_TYPE=LoadBalancer run "$WORK/nosleep:$WORK/tfbin:$WORK/tools"; then
  grep -q 'http://lb.example' "$WORK/log" || fail "AKS-EXPOSE-2: a LoadBalancer deploy must print the public URL"
  grep -q 'tok-k8s' "$WORK/log" || fail "AKS-EXPOSE-2: the setup token must be printed"
else
  cat "$WORK/log" >&2; fail "AKS-EXPOSE-2: a LoadBalancer deploy exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AKS-DIGEST-1: BIFROST_IMAGE_DIGEST pins the image: a new terraform.tfvars
# gets image_digest, and the settings show <repository>@<digest>.
DIGEST="sha256:$(printf 'ab%.0s' $(seq 1 32))"
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
export BIFROST_IMAGE_DIGEST="$DIGEST"
if run "$WORK/tfbin:$WORK/tools"; then
  grep -qxF "image_digest     = \"$DIGEST\"" "$EXAMPLE/terraform.tfvars" || fail "AKS-DIGEST-1: terraform.tfvars lacks image_digest = \"$DIGEST\""
  grep -qF "@$DIGEST" "$WORK/log" || fail "AKS-DIGEST-1: the settings must show the image pinned by digest"
else
  cat "$WORK/log" >&2; fail "AKS-DIGEST-1: script exited non-zero"
fi

# AKS-DIGEST-2: a malformed digest stops the script before it writes
# terraform.tfvars.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
export BIFROST_IMAGE_DIGEST="latest"
if run "$WORK/tfbin:$WORK/tools"; then
  fail "AKS-DIGEST-2: a malformed BIFROST_IMAGE_DIGEST must stop the script"
fi
[ ! -f "$EXAMPLE/terraform.tfvars" ] || fail "AKS-DIGEST-2: terraform.tfvars was written for a malformed digest"
grep -q 'BIFROST_IMAGE_DIGEST must be' "$WORK/log" || fail "AKS-DIGEST-2: the error must name BIFROST_IMAGE_DIGEST; log: $(tr '\n' ' ' < "$WORK/log")"
unset BIFROST_IMAGE_DIGEST

# AKS-DIGEST-3: without a digest the written terraform.tfvars has no
# image_digest, so the tag decides the image.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q 'image_digest' "$EXAMPLE/terraform.tfvars" && fail "AKS-DIGEST-3: terraform.tfvars must not set image_digest without BIFROST_IMAGE_DIGEST"
else
  cat "$WORK/log" >&2; fail "AKS-DIGEST-3: script exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AKS-KCTX-1: phase 2 applies to the context the script just wrote, through
# explicit -var flags, also when a kept terraform.tfvars names another
# context and kubeconfig file, and the port-forward line names the same ones.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
run "$WORK/tfbin:$WORK/tools" >/dev/null 2>&1 || true
printf 'kubeconfig_context = "stale-ctx"\nkubeconfig_path    = "/stale/kubeconfig"\n' >> "$EXAMPLE/terraform.tfvars"
if run "$WORK/tfbin:$WORK/tools"; then
  pf="$(grep -E 'kubectl .*port-forward' "$WORK/log" | head -n 1 || true)"
  ctx="$(sed -n 's/.*--context \([^ ]*\).*/\1/p' <<<"$pf")"
  cfg="$(sed -n 's/.*--kubeconfig \([^ ]*\).*/\1/p' <<<"$pf")"
  apply_line="$(grep '^terraform apply' "$WORK/calls" | grep -v -- '-target' | tail -n 1)"
  [ -n "$ctx" ] && [ -n "$cfg" ] || fail "AKS-KCTX-1: the port-forward line must name --context and --kubeconfig, got: $pf"
  grep -qF -- "kubeconfig_context=$ctx" <<<"$apply_line" || fail "AKS-KCTX-1: phase 2 must apply with -var kubeconfig_context=$ctx, got: $apply_line"
  grep -qF -- "kubeconfig_path=$cfg" <<<"$apply_line" || fail "AKS-KCTX-1: phase 2 must apply with -var kubeconfig_path=$cfg, got: $apply_line"
  grep -q 'stale' <<<"$pf" && fail "AKS-KCTX-1: the port-forward line must not name the stale context or file"
else
  cat "$WORK/log" >&2; fail "AKS-KCTX-1: script exited non-zero"
fi

# AKS-KCFG-REL: a relative KUBECONFIG names a file in the directory the script
# was started from. The credentials, the phase 2 apply, the port-forward line
# and the teardown line all name that file by its absolute path, so the printed
# commands work from any directory.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
mkdir -p "$WORK/operator"
want="$(cd "$WORK/operator" && pwd)/kubeconfig"
if (cd "$WORK/operator" && KUBECONFIG=./kubeconfig run "$WORK/tfbin:$WORK/tools"); then
  grep -qF -- "az aks get-credentials --resource-group tf-rg --name tf-cluster --overwrite-existing --file $want" "$WORK/calls" || fail "AKS-KCFG-REL: the credentials must be written to $want, got: $(grep get-credentials "$WORK/calls")"
  apply_line="$(grep '^terraform apply' "$WORK/calls" | grep -v -- '-target' | tail -n 1)"
  grep -qF -- "kubeconfig_path=$want " <<<"$apply_line " || fail "AKS-KCFG-REL: phase 2 must apply with -var kubeconfig_path=$want, got: $apply_line"
  pf="$(grep -E 'kubectl .*port-forward' "$WORK/log" | head -n 1 || true)"
  grep -qF -- "--kubeconfig $want " <<<"$pf" || fail "AKS-KCFG-REL: the port-forward line must name --kubeconfig $want, got: $pf"
  destroy_lines="$(grep 'terraform destroy' "$WORK/log" || true)"
  [ -n "$destroy_lines" ] || fail "AKS-KCFG-REL: no teardown line printed"
  while IFS= read -r line; do
    [ -n "$line" ] || continue
    grep -qF -- "kubeconfig_path=$want" <<<"$line" || fail "AKS-KCFG-REL: teardown must pass kubeconfig_path=$want, got: $line"
  done <<<"$destroy_lines"
else
  cat "$WORK/log" >&2; fail "AKS-KCFG-REL: script exited non-zero"
fi

# AKS-STYPE-1: an unreadable service_type stops the script with a message
# instead of entering the public address wait.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
export TF_SERVICE_TYPE_FAIL=1
if run "$WORK/nosleep:$WORK/tfbin:$WORK/tools"; then
  fail "AKS-STYPE-1: an unreadable service_type must fail the script"
fi
grep -q 'Could not read the service_type output' "$WORK/log" || fail "AKS-STYPE-1: the failure must say service_type could not be read; log: $(tail -3 "$WORK/log" | tr '\n' ' ')"
grep -q '^terraform refresh' "$WORK/calls" && fail "AKS-STYPE-1: no public address wait after an unreadable service_type"
unset TF_SERVICE_TYPE_FAIL

# AKS-IMG-1: on a rerun the settings show the image the kept terraform.tfvars
# deploys, not BIFROST_IMAGE_DIGEST.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
run "$WORK/tfbin:$WORK/tools" >/dev/null 2>&1 || true
sed -i.bak 's/^image_tag *=.*/image_tag        = "v1.2.3"/' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
export BIFROST_IMAGE_DIGEST="sha256:$(printf 'cd%.0s' $(seq 1 32))"
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q 'Image: *maximhq/bifrost:v1.2.3' "$WORK/log" || fail "AKS-IMG-1: the settings must show the kept image maximhq/bifrost:v1.2.3; log: $(grep 'Image:' "$WORK/log")"
  grep -q '@sha256:cdcd' "$WORK/log" && fail "AKS-IMG-1: the settings must not show a digest the kept file does not hold"
else
  cat "$WORK/log" >&2; fail "AKS-IMG-1: script exited non-zero"
fi
unset BIFROST_IMAGE_DIGEST
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AKS-DESTROY-1: every teardown line names the kubeconfig file and context
# phase 2 applied with, on the ClusterIP and the LoadBalancer exit, also when a
# kept terraform.tfvars names stale ones.
for stype in ClusterIP LoadBalancer; do
  rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
  run "$WORK/nosleep:$WORK/tfbin:$WORK/tools" >/dev/null 2>&1 || true
  printf 'kubeconfig_context = "stale-ctx"\nkubeconfig_path    = "/stale/kubeconfig"\n' >> "$EXAMPLE/terraform.tfvars"
  if TF_SERVICE_TYPE=$stype run "$WORK/nosleep:$WORK/tfbin:$WORK/tools"; then
    apply_line="$(grep '^terraform apply' "$WORK/calls" | grep -v -- '-target' | tail -n 1)"
    ctx="$(sed -n 's/.*kubeconfig_context=\([^ ]*\).*/\1/p' <<<"$apply_line")"
    cfg="$(sed -n 's/.*kubeconfig_path=\([^ ]*\).*/\1/p' <<<"$apply_line")"
    destroy_lines="$(grep 'terraform destroy' "$WORK/log" || true)"
    [ -n "$destroy_lines" ] || fail "AKS-DESTROY-1 ($stype): no teardown line printed"
    while IFS= read -r line; do
      [ -n "$line" ] || continue
      grep -qF -- "kubeconfig_context=$ctx" <<<"$line" || fail "AKS-DESTROY-1 ($stype): teardown must pass kubeconfig_context=$ctx, got: $line"
      grep -qF -- "kubeconfig_path=$cfg" <<<"$line" || fail "AKS-DESTROY-1 ($stype): teardown must pass kubeconfig_path=$cfg, got: $line"
      grep -q 'stale' <<<"$line" && fail "AKS-DESTROY-1 ($stype): teardown must not name the stale context or file: $line"
    done <<<"$destroy_lines"
  else
    cat "$WORK/log" >&2; fail "AKS-DESTROY-1 ($stype): script exited non-zero"
  fi
done

# AKS-IMG-2: the settings say where the image comes from: the saved
# terraform.tfvars, with TF_VAR_image_digest filling a value it omits; and a
# *.auto.tfvars file, which outranks terraform.tfvars, is named instead of a
# guess.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
run "$WORK/tfbin:$WORK/tools" >/dev/null 2>&1 || true
if TF_VAR_image_digest="sha256:$(printf 'ab%.0s' $(seq 1 32))" run "$WORK/tfbin:$WORK/tools"; then
  grep -q 'Image: *maximhq/bifrost@sha256:abab' "$WORK/log" || fail "AKS-IMG-2: TF_VAR_image_digest fills the digest the kept file omits; log: $(grep 'Image:' "$WORK/log")"
  grep -q 'saved terraform.tfvars' "$WORK/log" || fail "AKS-IMG-2: the settings must say the image is read from the saved terraform.tfvars; log: $(grep -A1 'Image:' "$WORK/log")"
else
  cat "$WORK/log" >&2; fail "AKS-IMG-2: script exited non-zero"
fi
printf 'image_tag = "v9.9.9"\n' > "$EXAMPLE/override.auto.tfvars"
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q 'Image: .*override.auto.tfvars' "$WORK/log" || fail "AKS-IMG-2: an auto tfvars file decides the image and must be named; log: $(grep 'Image:' "$WORK/log")"
else
  cat "$WORK/log" >&2; fail "AKS-IMG-2: script exited non-zero with an auto tfvars file"
fi
rm -f "$EXAMPLE/override.auto.tfvars" "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AKS-IMG-3: a digest that comes only from TF_VAR_image_digest is shown but
# never written to the new terraform.tfvars, so a rerun without it shows the
# tag again.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
env_digest="sha256:$(printf 'ef%.0s' $(seq 1 32))"
if TF_VAR_image_digest="$env_digest" run "$WORK/tfbin:$WORK/tools"; then
  grep -q 'image_digest' "$EXAMPLE/terraform.tfvars" && fail "AKS-IMG-3: TF_VAR_image_digest must not be written to terraform.tfvars: $(grep image_digest "$EXAMPLE/terraform.tfvars")"
  grep -q "Image: *maximhq/bifrost@$env_digest" "$WORK/log" || fail "AKS-IMG-3: the first run must show the digest Terraform takes from TF_VAR_image_digest; log: $(grep 'Image:' "$WORK/log")"
else
  cat "$WORK/log" >&2; fail "AKS-IMG-3: first run exited non-zero"
fi
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q 'Image: *maximhq/bifrost:latest' "$WORK/log" || fail "AKS-IMG-3: a rerun without the variable must show the tag; log: $(grep 'Image:' "$WORK/log")"
else
  cat "$WORK/log" >&2; fail "AKS-IMG-3: rerun exited non-zero"
fi

# AKS-IMG-4: an explicit image_digest = null in the kept file is set, not
# omitted, so TF_VAR_image_digest does not change what is shown.
printf 'image_digest = null\n' >> "$EXAMPLE/terraform.tfvars"
if TF_VAR_image_digest="$env_digest" run "$WORK/tfbin:$WORK/tools"; then
  grep -q 'Image: *maximhq/bifrost:latest' "$WORK/log" || fail "AKS-IMG-4: image_digest = null must win over TF_VAR_image_digest in the display; log: $(grep 'Image:' "$WORK/log")"
else
  cat "$WORK/log" >&2; fail "AKS-IMG-4: script exited non-zero"
fi
# An assignment the script cannot read is reported, not guessed.
sed -i.bak 's/^image_digest = null$/image_digest = var.other/' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q 'Image: *decided by terraform.tfvars' "$WORK/log" || fail "AKS-IMG-4: an unreadable image_digest must be reported, not guessed; log: $(grep 'Image:' "$WORK/log")"
else
  grep -q 'Image: *decided by terraform.tfvars' "$WORK/log" || { cat "$WORK/log" >&2; fail "AKS-IMG-4: an unreadable image_digest must be reported"; }
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AKS-IMG-COMMENT: a /* */ block comment in the kept terraform.tfvars is not
# read as a setting, as Terraform does not read it: a commented digest is not
# shown, and a commented tag before the active one does not replace it.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
comment_digest="sha256:$(printf '34%.0s' $(seq 1 32))"
run "$WORK/tfbin:$WORK/tools" >/dev/null 2>&1 || true
{ printf '/*\nimage_tag = "v0.0.1"\n*/\n'; cat "$EXAMPLE/terraform.tfvars"; printf '/*\nimage_digest = "%s"\n*/\n' "$comment_digest"; } > "$WORK/commented.tfvars"
cp "$WORK/commented.tfvars" "$EXAMPLE/terraform.tfvars"
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q "$comment_digest" "$WORK/log" && fail "AKS-IMG-COMMENT: a block-commented image_digest must not be shown; log: $(grep 'Image:' "$WORK/log")"
  grep -q 'Image: *maximhq/bifrost:latest ' "$WORK/log" || fail "AKS-IMG-COMMENT: the settings must show the active tag; log: $(grep 'Image:' "$WORK/log")"
else
  cat "$WORK/log" >&2; fail "AKS-IMG-COMMENT: script exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AKS-IMG-NULL: Terraform cannot build the image from a null image_repository,
# or from a null image_tag without a digest, and the plan fails; the settings
# say so instead of showing the example's default. A null tag next to a digest
# is fine, since the digest is used.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
null_digest="sha256:$(printf '56%.0s' $(seq 1 32))"
run "$WORK/tfbin:$WORK/tools" >/dev/null 2>&1 || true
sed -i.bak 's/^image_tag .*/image_tag        = null/' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
if TF_VAR_image_tag=v9.9.9 run "$WORK/tfbin:$WORK/tools"; then
  grep -q 'Image: *none: terraform.tfvars sets image_tag to null' "$WORK/log" || fail "AKS-IMG-NULL: a null image_tag without a digest must be reported; log: $(grep 'Image:' "$WORK/log")"
  grep -qE 'Image: .*(latest|v9\.9\.9)' "$WORK/log" && fail "AKS-IMG-NULL: a null image_tag must not show a tag; log: $(grep 'Image:' "$WORK/log")"
else
  cat "$WORK/log" >&2; fail "AKS-IMG-NULL: rerun with image_tag = null exited non-zero"
fi
printf 'image_digest     = "%s"\n' "$null_digest" >> "$EXAMPLE/terraform.tfvars"
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q "Image: *maximhq/bifrost@$null_digest" "$WORK/log" || fail "AKS-IMG-NULL: a null image_tag next to a digest shows the digest; log: $(grep 'Image:' "$WORK/log")"
else
  cat "$WORK/log" >&2; fail "AKS-IMG-NULL: rerun with a digest exited non-zero"
fi
sed -i.bak 's/^image_repository .*/image_repository = null/' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q 'Image: *none: terraform.tfvars sets image_repository to null' "$WORK/log" || fail "AKS-IMG-NULL: a null image_repository must be reported; log: $(grep 'Image:' "$WORK/log")"
else
  cat "$WORK/log" >&2; fail "AKS-IMG-NULL: rerun with image_repository = null exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AKS-TFVARS-VALUE: a name prefix, region, repository or project id that would
# break out of its quotes in terraform.tfvars stops the script before the file
# is written.

rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if BIFROST_NAME_PREFIX='bad"prefix' run "$WORK/tfbin:$WORK/tools"; then
  fail "AKS-TFVARS-VALUE (name prefix): a value with a quote must stop the script"
else
  grep -q 'name_prefix' "$WORK/log" || fail "AKS-TFVARS-VALUE (name prefix): the refusal must name name_prefix; log: $(tail -2 "$WORK/log" | tr '\n' ' ')"
  [ ! -e "$EXAMPLE/terraform.tfvars" ] || fail "AKS-TFVARS-VALUE (name prefix): terraform.tfvars was written: $(head -c 300 "$EXAMPLE/terraform.tfvars")"
fi

rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if BIFROST_IMAGE_REPOSITORY='evil"repo' run "$WORK/tfbin:$WORK/tools"; then
  fail "AKS-TFVARS-VALUE (repository): a value with a quote must stop the script"
else
  grep -q 'image_repository' "$WORK/log" || fail "AKS-TFVARS-VALUE (repository): the refusal must name image_repository; log: $(tail -2 "$WORK/log" | tr '\n' ' ')"
  [ ! -e "$EXAMPLE/terraform.tfvars" ] || fail "AKS-TFVARS-VALUE (repository): terraform.tfvars was written: $(head -c 300 "$EXAMPLE/terraform.tfvars")"
fi

rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if AZURE_LOCATION='us-east-1"x' run "$WORK/tfbin:$WORK/tools"; then
  fail "AKS-TFVARS-VALUE (region): a value with a quote must stop the script"
else
  grep -q 'region' "$WORK/log" || fail "AKS-TFVARS-VALUE (region): the refusal must name region; log: $(tail -2 "$WORK/log" | tr '\n' ' ')"
  [ ! -e "$EXAMPLE/terraform.tfvars" ] || fail "AKS-TFVARS-VALUE (region): terraform.tfvars was written: $(head -c 300 "$EXAMPLE/terraform.tfvars")"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AKS-TFVARS-TAG: an image tag from BIFROST_IMAGE_TAG outside OCI tag syntax
# stops the script before terraform.tfvars is written; a valid custom tag is
# written as given.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if BIFROST_IMAGE_TAG='v1"x' run "$WORK/tfbin:$WORK/tools"; then
  fail "AKS-TFVARS-TAG: an image tag with a quote must stop the script"
else
  grep -q 'image_tag' "$WORK/log" || fail "AKS-TFVARS-TAG: the refusal must name image_tag; log: $(tail -2 "$WORK/log" | tr '\n' ' ')"
  [ ! -e "$EXAMPLE/terraform.tfvars" ] || fail "AKS-TFVARS-TAG: terraform.tfvars was written: $(head -c 300 "$EXAMPLE/terraform.tfvars")"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if BIFROST_IMAGE_TAG=my_build-1.2.3 run "$WORK/tfbin:$WORK/tools"; then
  grep -q '^image_tag *= *"my_build-1.2.3"' "$EXAMPLE/terraform.tfvars" \
    || fail "AKS-TFVARS-TAG: a valid custom tag must be written as given: $(grep image_tag "$EXAMPLE/terraform.tfvars")"
else
  cat "$WORK/log" >&2; fail "AKS-TFVARS-TAG: a valid custom tag must not stop the script"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AKS-CLOUDSHELL: the dashboard steps say how a browser reaches the
# loopback port-forward when the script ran in a cloud shell, and how to run
# the port-forward on your own computer instead.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if TF_SERVICE_TYPE=ClusterIP run "$WORK/nosleep:$WORK/tfbin:$WORK/tools"; then
  grep -qF 'web preview' "$WORK/log" || fail "AKS-CLOUDSHELL: the dashboard steps must name web preview; log: $(grep -A3 'Dashboard:' "$WORK/log" | tr '\\n' ' ')"
  grep -qF 'az aks get-credentials' "$WORK/log" || fail "AKS-CLOUDSHELL: the dashboard steps must name az aks get-credentials; log: $(grep -A3 'Dashboard:' "$WORK/log" | tr '\\n' ' ')"
else
  cat "$WORK/log" >&2; fail "AKS-CLOUDSHELL: script exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AKS-DIGEST-RERUN: a rerun keeps terraform.tfvars, which decides the image, so
# an inherited malformed BIFROST_IMAGE_DIGEST is not read and does not stop it;
# a new deployment still refuses it.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run "$WORK/tfbin:$WORK/tools"; then
  cp "$EXAMPLE/terraform.tfvars" "$WORK/rerun-kept.tfvars"
  if BIFROST_IMAGE_DIGEST=latest run "$WORK/tfbin:$WORK/tools"; then
    cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/rerun-kept.tfvars" || fail "AKS-DIGEST-RERUN: the rerun must keep terraform.tfvars as it was"
  else
    fail "AKS-DIGEST-RERUN: a rerun with a kept terraform.tfvars must ignore BIFROST_IMAGE_DIGEST; log: $(tr '\n' ' ' < "$WORK/log" | cut -c1-400)"
  fi
else
  cat "$WORK/log" >&2; fail "AKS-DIGEST-RERUN: first run exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: deploy/aks/deploy.sh"
