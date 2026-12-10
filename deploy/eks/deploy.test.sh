#!/usr/bin/env bash
set -euo pipefail

# Exercise deploy/eks/deploy.sh offline with stubbed cloud CLIs, kubectl and
# Terraform: the tfvars file is written on the first run and kept with the
# operator's edits on a rerun, and the two-phase apply (cluster first, then the
# rest) runs in order.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

mkdir -p "$WORK/repo/deploy/eks" "$WORK/repo/terraform/examples/aws-eks-postgres" "$WORK/tools" "$WORK/tfbin" "$WORK/home"
cp "$SCRIPT_DIR/deploy.sh" "$WORK/repo/deploy/eks/deploy.sh"
EXAMPLE="$WORK/repo/terraform/examples/aws-eks-postgres"

cat > "$WORK/tools/aws" <<'STUB'
#!/usr/bin/env bash
echo "aws $*" >> "$TF_CALLS"
case "$1 $2" in
  "sts get-caller-identity") echo 123456789012 ;;
  "configure get") exit 1 ;;
  "eks update-kubeconfig") ;;
  *) echo "unexpected: aws $*" >&2; exit 1 ;;
esac
STUB
cat > "$WORK/tools/kubectl" <<'STUB'
#!/usr/bin/env bash
echo "kubectl $*" >> "$TF_CALLS"
case "$*" in
  "config current-context") echo "tf-cluster-ctx" ;;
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
  output) case "${3:-}" in service_url) echo http://lb.example ;; setup_token) echo tok-k8s ;; cluster_name) echo tf-cluster ;; cluster_region) echo tf-region ;; cluster_project) echo tf-project ;; cluster_resource_group) echo tf-rg ;; esac ;;
  *) echo "unexpected: terraform $*" >&2; exit 1 ;;
esac
STUB
chmod +x "$WORK/tools/"* "$WORK/tfbin/"*

FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }

run() {
  : > "$WORK/calls"
  PATH="$1:$PATH" HOME="$WORK/home" TF_CALLS="$WORK/calls" AWS_REGION=eu-west-1 BIFROST_AUTO_APPROVE=1 \
    bash "$WORK/repo/deploy/eks/deploy.sh" > "$WORK/log" 2>&1
}

# 1. First run writes terraform.tfvars and drives init, the targeted cluster apply, kubeconfig, the full apply and outputs.
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q '^name_prefix *= *"bifrost"' "$EXAMPLE/terraform.tfvars" || fail "first run: name_prefix missing from tfvars"
  grep -q '^terraform init -input=false$' "$WORK/calls" || fail "first run: init must run without -upgrade so the lock file pins providers"
  grep -q '^terraform apply -input=false -auto-approve -target=' "$WORK/calls" || fail "first run: targeted cluster apply not called"
  grep -q '^aws eks update-kubeconfig --region tf-region --name tf-cluster' "$WORK/calls" || fail "first run: kubeconfig must use the cluster name and region Terraform reports, got: $(awk '/update-kubeconfig/' "$WORK/calls")"
  grep -q '^kubeconfig_context=' "$WORK/calls" || fail "first run: TF_VAR_kubeconfig_context must be exported before the phase 2 apply; without it a stale kubeconfig_context in terraform.tfvars points the kubernetes provider at the wrong cluster"
  [[ "$(grep -c '^terraform apply ' "$WORK/calls")" == 2 ]] || fail "first run: expected two applies, got $(grep -c '^terraform apply ' "$WORK/calls")"
  grep -q 'tok-k8s' "$WORK/log" || fail "first run: setup token not printed"
  grep -q 'http://lb.example' "$WORK/log" || fail "first run: service URL not printed"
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
if env -u BIFROST_AUTO_APPROVE PATH="$WORK/tfbin:$WORK/tools:$PATH" HOME="$WORK/home" TF_CALLS="$WORK/calls" AWS_REGION=eu-west-1 \
     bash "$WORK/repo/deploy/eks/deploy.sh" > "$WORK/log" 2>&1; then
  grep -qE '^terraform apply -input=false' "$WORK/calls" \
    && fail "interactive mode: apply must not pass -input=false (got: $(grep '^terraform apply' "$WORK/calls" | head -1))" \
    || true
else
  cat "$WORK/log" >&2; fail "interactive mode: script exited non-zero"
fi

# 4. EKS database security group uses per-subnet CIDRs, not the VPC primary CIDR.
# aws_vpc.cidr_block returns only the primary IPv4 CIDR; nodes on secondary-range
# subnets cannot reach RDS through a rule that only allows the primary block.
grep -qE 'aws_subnet\.selected' "$SCRIPT_DIR/../../terraform/modules/bifrost/aws/main.tf" \
  || fail "EKS database ingress must use per-subnet CIDRs from an aws_subnet data source; aws_vpc.cidr_block only covers the primary CIDR range, missing nodes on secondary CIDRs"

# 5. EKS module installs the aws-ebs-csi-driver addon so gp3 PVCs can bind.
# EKS does not install the EBS CSI driver by default; without it gp3-class PVCs
# never bind and the Bifrost pod stays Pending.
grep -q 'aws-ebs-csi-driver' "$SCRIPT_DIR/../../terraform/modules/bifrost/aws/services/eks/main.tf" \
  || fail "EKS services module must add the aws-ebs-csi-driver addon; without it gp3 PVCs never bind and pods stay Pending"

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

# EKS-PIN-1: first deploy of the default image takes the shipped pin.
pin_reset
if pin_run; then
  [[ "$(pin_tfvar image_repository)" == maximhq/bifrost ]] || fail "EKS-PIN-1: image_repository is '$(pin_tfvar image_repository)'"
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "EKS-PIN-1: first deploy must write image_tag = \"v9.9.9\" from deploy/image-tag, got '$(pin_tfvar image_tag)'"
  grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" || fail "EKS-PIN-1: the settings block must show maximhq/bifrost:v9.9.9"
else
  cat "$WORK/log" >&2; fail "EKS-PIN-1: script exited non-zero"
fi

# EKS-PIN-2: naming the default repository explicitly still takes the pin.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=maximhq/bifrost; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "EKS-PIN-2: explicit default repository without a tag must take the pin, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "EKS-PIN-2: script exited non-zero"
fi

# EKS-PIN-3: an explicit tag wins over the pin.
pin_reset
if pin_run BIFROST_IMAGE_TAG=v1.2.3; then
  [[ "$(pin_tfvar image_tag)" == v1.2.3 ]] || fail "EKS-PIN-3: explicit BIFROST_IMAGE_TAG must win, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "EKS-PIN-3: script exited non-zero"
fi

# EKS-PIN-4: a custom repository without a tag uses latest.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=registry.example/acme/bifrost; then
  [[ "$(pin_tfvar image_repository)" == registry.example/acme/bifrost ]] || fail "EKS-PIN-4: image_repository is '$(pin_tfvar image_repository)'"
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "EKS-PIN-4: custom repository without a tag must keep latest, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "EKS-PIN-4: script exited non-zero"
fi

# EKS-PIN-5: a rerun keeps the saved tag even after the pin file moved, and
# passes no image override to Terraform.
pin_reset
pin_run BIFROST_IMAGE_TAG=v2.7.0 || { cat "$WORK/log" >&2; fail "EKS-PIN-5: first run exited non-zero"; }
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
printf 'v9.9.10\n' > "$PIN_FILE"
if pin_run; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "EKS-PIN-5: a rerun rewrote terraform.tfvars"
  [[ "$(pin_tfvar image_tag)" == v2.7.0 ]] || fail "EKS-PIN-5: saved tag changed to '$(pin_tfvar image_tag)'"
  grep -q 'image_tag' "$WORK/calls" && fail "EKS-PIN-5: a rerun must not pass image_tag to Terraform: $(grep image_tag "$WORK/calls")"
  grep -q 'v9.9.10' "$WORK/log" && fail "EKS-PIN-5: a rerun must not mention the new pin as the image"
else
  cat "$WORK/log" >&2; fail "EKS-PIN-5: rerun exited non-zero"
fi

# EKS-PIN-6: on a rerun an explicit tag is still ignored, as documented: the
# kept terraform.tfvars decides the stack.
if pin_run BIFROST_IMAGE_TAG=v3.0.0; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "EKS-PIN-6: a rerun with BIFROST_IMAGE_TAG rewrote terraform.tfvars"
  grep -q 'image_tag' "$WORK/calls" && fail "EKS-PIN-6: a rerun must not pass image_tag to Terraform: $(grep image_tag "$WORK/calls")"
else
  cat "$WORK/log" >&2; fail "EKS-PIN-6: rerun exited non-zero"
fi
printf 'v9.9.9\n' > "$PIN_FILE"

# EKS-PIN-7: without the pin file a first deploy keeps latest and warns.
pin_reset
rm -f "$PIN_FILE"
if pin_run; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "EKS-PIN-7: missing pin file must fall back to latest, got '$(pin_tfvar image_tag)'"
  grep -qi 'warning.*deploy/image-tag' "$WORK/log" || fail "EKS-PIN-7: no warning naming deploy/image-tag"
else
  cat "$WORK/log" >&2; fail "EKS-PIN-7: script exited non-zero"
fi

# EKS-PIN-8: a pin file that is not one stable vX.Y.Z tag is not used.
for bad in latest v2.6.0-rc1 '' 'v1.2.3 v1.2.4'; do
  pin_reset
  printf '%s\n' "$bad" > "$PIN_FILE"
  if pin_run; then
    [[ "$(pin_tfvar image_tag)" == latest ]] || fail "EKS-PIN-8: pin file '$bad' must fall back to latest, got '$(pin_tfvar image_tag)'"
    grep -qi 'warning.*deploy/image-tag' "$WORK/log" || fail "EKS-PIN-8: no warning naming deploy/image-tag for pin file '$bad'"
  else
    cat "$WORK/log" >&2; fail "EKS-PIN-8: script exited non-zero for pin file '$bad'"
  fi
done
pin_reset
rm -f "$PIN_FILE"

# EKS-PIN-9: a stack whose terraform.tfvars says latest keeps latest on a
# rerun, with the pin file present.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
pin_run BIFROST_IMAGE_TAG=latest || { cat "$WORK/log" >&2; fail "EKS-PIN-9: first run exited non-zero"; }
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
if pin_run; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "EKS-PIN-9: a rerun rewrote terraform.tfvars"
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "EKS-PIN-9: saved latest changed to '$(pin_tfvar image_tag)'"
  grep -q 'image_tag' "$WORK/calls" && fail "EKS-PIN-9: a rerun must not pass image_tag to Terraform"
  grep -q 'v9.9.9' "$WORK/log" && fail "EKS-PIN-9: a rerun must not mention the pin"
else
  cat "$WORK/log" >&2; fail "EKS-PIN-9: rerun exited non-zero"
fi

# EKS-PIN-10: a rerun whose terraform.tfvars has no image_tag line (the
# operator removed it) keeps the file and passes no image_tag either.
sed -i.bak '/^image_tag/d' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
if pin_run; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "EKS-PIN-10: a rerun rewrote terraform.tfvars"
  grep -q 'image_tag' "$WORK/calls" && fail "EKS-PIN-10: a rerun must not pass image_tag to Terraform"
else
  cat "$WORK/log" >&2; fail "EKS-PIN-10: rerun exited non-zero"
fi

# EKS-PIN-11: a custom repository with an explicit tag writes both as given.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=registry.example/acme/bifrost BIFROST_IMAGE_TAG=ent-7; then
  [[ "$(pin_tfvar image_repository)/$(pin_tfvar image_tag)" == registry.example/acme/bifrost/ent-7 ]] \
    || fail "EKS-PIN-11: wrote '$(pin_tfvar image_repository)' '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "EKS-PIN-11: script exited non-zero"
fi

# EKS-PIN-12: an empty BIFROST_IMAGE_TAG counts as unset; with a custom
# repository that is latest.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=registry.example/acme/bifrost BIFROST_IMAGE_TAG=; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "EKS-PIN-12: empty tag with a custom repository wrote '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "EKS-PIN-12: script exited non-zero"
fi

# EKS-PIN-13: an explicit latest still runs latest for the default image.
pin_reset
if pin_run BIFROST_IMAGE_TAG=latest; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "EKS-PIN-13: explicit latest wrote '$(pin_tfvar image_tag)'"
  grep -qi 'warning.*deploy/image-tag' "$WORK/log" && fail "EKS-PIN-13: an explicit tag must not warn about the pin file"
else
  cat "$WORK/log" >&2; fail "EKS-PIN-13: script exited non-zero"
fi
# EKS-PIN-15: a Terraform state that holds resources with no
# terraform.tfvars next to it is a deployed stack, not a first deploy: the
# shipped tag is not written or shown for it, whether the script goes on or
# stops, and the run warns that terraform.tfvars is missing. A state without
# resources (a destroyed stack) is a first deploy again.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
printf '{\n  "version": 4,\n  "resources": [\n    {"mode": "managed", "type": "random_id", "name": "suffix", "instances": []}\n  ]\n}\n' > "$EXAMPLE/terraform.tfstate"
state_rc=0
pin_run || state_rc=$?
[[ "$(pin_tfvar image_tag)" != v9.9.9 ]] || fail "EKS-PIN-15: the shipped tag was written for a stack that is already deployed"
grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" && fail "EKS-PIN-15: the shipped tag was shown for a stack that is already deployed"
grep -q 'image_tag=v9.9.9\|image_tag = "v9.9.9"' "$WORK/calls" 2>/dev/null && fail "EKS-PIN-15: the shipped tag was passed to Terraform"
grep -qi 'warning: the Terraform state holds a deployed stack but terraform.tfvars is missing' "$WORK/log" || fail "EKS-PIN-15: no warning that terraform.tfvars is missing: $(tail -2 "$WORK/log" | tr '\n' ' ')"
if [ "$state_rc" -eq 0 ]; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "EKS-PIN-15: the run went on with image_tag '$(pin_tfvar image_tag)', expected latest"
fi
# An explicit tag is still used for it.
pin_reset
printf '{\n  "version": 4,\n  "resources": [\n    {"mode": "managed", "type": "random_id", "name": "suffix", "instances": []}\n  ]\n}\n' > "$EXAMPLE/terraform.tfstate"
if pin_run BIFROST_IMAGE_TAG=v2.7.0; then
  [[ "$(pin_tfvar image_tag)" == v2.7.0 ]] || fail "EKS-PIN-15: an explicit tag wrote '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "EKS-PIN-15: the explicit-tag deploy exited non-zero"
fi
grep -qi 'warning: the Terraform state holds' "$WORK/log" && fail "EKS-PIN-15: an explicit tag must not draw the missing tfvars warning"
# A state without resources is a first deploy.
pin_reset
printf '{\n  "version": 4,\n  "resources": []\n}\n' > "$EXAMPLE/terraform.tfstate"
if pin_run; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "EKS-PIN-15: a state without resources must take the shipped tag, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "EKS-PIN-15: a state without resources exited non-zero"
fi
pin_reset
rm -f "$PIN_FILE"

# EKS-PIN-16: the deployed check reads the state through Terraform, so a
# remote backend that holds resources, with no local terraform.tfstate, is a
# deployed stack too. A state Terraform cannot read is not taken as empty:
# the run keeps latest and warns. A remote state without resources is a first
# deploy.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
state_rc=0
pin_run TF_REMOTE_STATE=module.bifrost.random_id.suffix || state_rc=$?
[[ "$(pin_tfvar image_tag)" != v9.9.9 ]] || fail "EKS-PIN-16: the shipped tag was written for a stack deployed on a remote backend"
grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" && fail "EKS-PIN-16: the shipped tag was shown for a stack deployed on a remote backend"
grep -qi 'warning: the Terraform state holds a deployed stack but terraform.tfvars is missing' "$WORK/log" || fail "EKS-PIN-16: no deployed-stack warning for a remote backend: $(tail -2 "$WORK/log" | tr '\n' ' ')"
grep -q '^terraform state pull$' "$WORK/calls" || fail "EKS-PIN-16: the state was not read with terraform state pull"
if [ "$state_rc" -eq 0 ]; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "EKS-PIN-16: a remote deployed stack went on with image_tag '$(pin_tfvar image_tag)', expected latest"
fi
pin_reset
state_rc=0
pin_run TF_STATE_FAIL=1 || state_rc=$?
[[ "$(pin_tfvar image_tag)" != v9.9.9 ]] || fail "EKS-PIN-16: the shipped tag was written when the state could not be read"
grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" && fail "EKS-PIN-16: the shipped tag was shown when the state could not be read"
grep -qi 'warning: could not read the Terraform state' "$WORK/log" || fail "EKS-PIN-16: no warning for a state that could not be read: $(tail -2 "$WORK/log" | tr '\n' ' ')"
if [ "$state_rc" -eq 0 ]; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "EKS-PIN-16: an unreadable state went on with image_tag '$(pin_tfvar image_tag)', expected latest"
fi
pin_reset
if pin_run TF_REMOTE_STATE=; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "EKS-PIN-16: an empty remote state must take the shipped tag, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "EKS-PIN-16: an empty remote state exited non-zero"
fi
pin_reset
rm -f "$PIN_FILE"

# EKS-PIN-17: a first deploy whose terraform init fails stops before it
# writes terraform.tfvars, so a retry still takes the shipped tag; a failing
# init on a rerun leaves the kept terraform.tfvars as it was.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
pin_run TF_INIT_FAIL=1 && fail "EKS-PIN-17: a failing terraform init must stop the first deploy"
[ ! -f "$EXAMPLE/terraform.tfvars" ] || fail "EKS-PIN-17: terraform.tfvars was written although terraform init failed (image_tag '$(pin_tfvar image_tag)')"
grep -q 'terraform init failed' "$WORK/log" || fail "EKS-PIN-17: no error naming the failed terraform init: $(tail -2 "$WORK/log" | tr '\n' ' ')"
if pin_run; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "EKS-PIN-17: the retry after a failed init must take the shipped tag, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "EKS-PIN-17: the retry after a failed init exited non-zero"
fi
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
pin_run TF_INIT_FAIL=1 && fail "EKS-PIN-17: a failing terraform init must stop a rerun"
cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "EKS-PIN-17: a rerun whose terraform init failed changed terraform.tfvars"
pin_reset
rm -f "$PIN_FILE"

if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: deploy/eks/deploy.sh"
