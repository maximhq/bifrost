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
  init|apply|refresh) ;;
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

if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: deploy/eks/deploy.sh"
