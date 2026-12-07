#!/usr/bin/env bash
set -euo pipefail

# Exercise deploy/aws/deploy.sh offline with a stubbed aws CLI and Terraform:
# the tfvars file is written on the first run, kept with the operator's edits
# on a rerun, and the init/apply/output flow runs in order.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# The script resolves the example directory relative to itself, so give it a
# throwaway repository layout instead of the real one.
mkdir -p "$WORK/repo/deploy/aws" "$WORK/repo/terraform/examples/aws-ecs-postgres" "$WORK/bin"
cp "$SCRIPT_DIR/deploy.sh" "$WORK/repo/deploy/aws/deploy.sh"
EXAMPLE="$WORK/repo/terraform/examples/aws-ecs-postgres"

cat > "$WORK/bin/aws" <<'STUB'
#!/usr/bin/env bash
case "$1 $2" in
  "sts get-caller-identity") echo "${TEST_ACCOUNT:-123456789012}" ;;
  "configure get") exit 1 ;;
  *) echo "unexpected: aws $*" >&2; exit 1 ;;
esac
STUB
cat > "$WORK/bin/terraform" <<'STUB'
#!/usr/bin/env bash
echo "terraform $*" >> "$TF_CALLS"
case "$1" in
  version) echo '{"terraform_version":"1.17.1"}' ;;
  init|apply) ;;
  output) case "${3:-}" in service_url) echo http://alb.example ;; setup_token) echo tok-123 ;; esac ;;
  *) echo "unexpected: terraform $*" >&2; exit 1 ;;
esac
STUB
chmod +x "$WORK/bin/"*

FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }

# run [VAR=value ...]
run() {
  : > "$WORK/calls"
  env PATH="$WORK/bin:$PATH" TF_CALLS="$WORK/calls" AWS_REGION=eu-west-1 BIFROST_AUTO_APPROVE=1 \
    BIFROST_IMAGE_REPOSITORY= BIFROST_IMAGE_TAG= BIFROST_NAME_PREFIX= TEST_ACCOUNT= "$@" \
    bash "$WORK/repo/deploy/aws/deploy.sh" > "$WORK/log" 2>&1
}

# 1. First run writes terraform.tfvars and drives init, apply, outputs.
if run; then
  grep -q '^region *= *"eu-west-1"' "$EXAMPLE/terraform.tfvars" || fail "first run: region missing from tfvars"
  grep -q '^image_repository *= *"maximhq/bifrost"' "$EXAMPLE/terraform.tfvars" || fail "first run: image_repository missing"
  grep -q '^terraform init -input=false$' "$WORK/calls" || fail "first run: init must run without -upgrade so the lock file pins providers"
  grep -q '^terraform apply -input=false -auto-approve' "$WORK/calls" || fail "first run: apply not auto-approved"
  grep -q 'tok-123' "$WORK/log" || fail "first run: setup token not printed"
else
  cat "$WORK/log" >&2; fail "first run: script exited non-zero"
fi

# 2. A rerun keeps an edited terraform.tfvars instead of overwriting it.
printf 'allowed_cidr = "203.0.113.0/24"\n' >> "$EXAMPLE/terraform.tfvars"
cp "$EXAMPLE/terraform.tfvars" "$WORK/tfvars.before"
if run; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/tfvars.before" || fail "rerun: terraform.tfvars was rewritten, operator edits lost"
  grep -qi 'keeping existing' "$WORK/log" || fail "rerun: no notice that the existing tfvars is kept"
  grep -qi 'environment overrides.*ignored' "$WORK/log" || fail "rerun: no note that env overrides are ignored"
  grep -q '^terraform apply' "$WORK/calls" || fail "rerun: apply not called"
else
  cat "$WORK/log" >&2; fail "rerun: script exited non-zero"
fi

# 3. The kept terraform.tfvars records the account that created the stack; other
# credentials must not reuse its state (Terraform would recreate the resources
# in the new account and orphan the originals).
grep -q '^# deployed_to_account = "123456789012"' "$EXAMPLE/terraform.tfvars" || fail "first run must record the AWS account in terraform.tfvars"
if run TEST_ACCOUNT=999999999999; then
  fail "account mismatch: the script must refuse to reuse state created in another AWS account"
else
  grep -q 'created for AWS account 123456789012' "$WORK/log" || fail "account mismatch: no explanation in the output, got: $(tail -2 "$WORK/log")"
  grep -q '^terraform apply' "$WORK/calls" && fail "account mismatch: apply must not run"
  grep -q '^terraform init' "$WORK/calls" && fail "account mismatch: the check must come before init"
fi
# The original account still works.
if run; then
  grep -q '^terraform apply' "$WORK/calls" || fail "same account: apply should run"
else
  cat "$WORK/log" >&2; fail "same account: script exited non-zero"
fi

# 3b. A marker edited to a different comment shape is still read.
sed -i.bak 's/^# deployed_to_account = /#deployed_to_account= /' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
if run TEST_ACCOUNT=999999999999; then
  fail "tampered marker: a marker without the space after # must still bind the state"
else
  grep -q 'created for AWS account 123456789012' "$WORK/log" || fail "tampered marker: no explanation in the output, got: $(tail -2 "$WORK/log")"
fi

# 3c. No marker at all (a file from before the marker existed): the state itself
# names the account in every ARN, so it still binds.
sed -i.bak '/deployed_to_account/d' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
printf '{"version":4,"resources":[{"instances":[{"attributes":{"arn":"arn:aws:rds:eu-west-1:123456789012:db:bifrost-db"}}]}]}\n' > "$EXAMPLE/terraform.tfstate"
if run TEST_ACCOUNT=999999999999; then
  fail "marker-less state: the account in the state file must bind it"
else
  grep -q 'created for AWS account 123456789012' "$WORK/log" || fail "marker-less state: no explanation in the output, got: $(tail -2 "$WORK/log")"
  grep -q '^terraform apply' "$WORK/calls" && fail "marker-less state: apply must not run"
fi
if run; then
  grep -q '^terraform apply' "$WORK/calls" || fail "marker-less state, same account: apply should run"
else
  cat "$WORK/log" >&2; fail "marker-less state, same account: script exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfstate"

# 3d. tfstate exists but tfvars was deleted: a cross-account state must be refused
# even on a first-run code path.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
printf '{"version":4,"resources":[{"instances":[{"attributes":{"arn":"arn:aws:rds:eu-west-1:123456789012:db:bifrost-db"}}]}]}\n' > "$EXAMPLE/terraform.tfstate"
if run TEST_ACCOUNT=999999999999; then
  fail "tfvars-missing state: cross-account state must be refused when tfvars is gone"
else
  grep -q 'created for AWS account 123456789012' "$WORK/log" || fail "tfvars-missing state: no account explanation, got: $(tail -2 "$WORK/log")"
  grep -q '^terraform apply' "$WORK/calls" && fail "tfvars-missing state: apply must not run"
fi
rm -f "$EXAMPLE/terraform.tfstate"

# 3e. An empty tfstate (no ARNs) must not crash the script with set -euo pipefail.
rm -f "$EXAMPLE/terraform.tfvars"
printf '{"version":4,"resources":[]}\n' > "$EXAMPLE/terraform.tfstate"
if run; then
  grep -q '^terraform apply' "$WORK/calls" || fail "empty-state case: apply must run"
else
  cat "$WORK/log" >&2; fail "empty-state case: script must not abort when tfstate has no ARNs"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# 2a. Display guard: on a rerun the settings block must not show env-derived
# values that terraform.tfvars will silently ignore.
printf '{"version":4,"resources":[]}\n' > "$EXAMPLE/terraform.tfstate"
rm -f "$EXAMPLE/terraform.tfvars"
run  # first run with eu-west-1 writes the tfvars
if run AWS_REGION=ap-southeast-1; then
  grep -q 'Region.*ap-southeast-1' "$WORK/log" && fail "display guard: rerun should not show env-derived region (would display but Terraform ignores it)"
  :
else
  cat "$WORK/log" >&2; fail "display guard: script exited non-zero on rerun"
fi
rm -f "$EXAMPLE/terraform.tfstate"

# 2b. Region prompt gate: when retained tfvars supplies the region, the script
# must not prompt even when no region env var is set (stdin is closed in CI).
printf '{"version":4,"resources":[]}\n' > "$EXAMPLE/terraform.tfstate"
rm -f "$EXAMPLE/terraform.tfvars"
run  # write tfvars with eu-west-1
: > "$WORK/calls"
if env -u AWS_REGION -u AWS_DEFAULT_REGION PATH="$WORK/bin:$PATH" TF_CALLS="$WORK/calls" BIFROST_AUTO_APPROVE=1 \
   bash "$WORK/repo/deploy/aws/deploy.sh" > "$WORK/log" 2>&1 < /dev/null; then
  grep -q '^terraform apply' "$WORK/calls" || fail "region gate: apply should run when tfvars has the region"
else
  cat "$WORK/log" >&2; fail "region gate: script must not abort when tfvars has the region and no region env is set"
fi
rm -f "$EXAMPLE/terraform.tfstate"

# 4. Without BIFROST_AUTO_APPROVE, apply omits -input=false so the operator
# can type 'yes' at Terraform's confirmation prompt in Cloud Shell.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
: > "$WORK/calls"
if env -u BIFROST_AUTO_APPROVE PATH="$WORK/bin:$PATH" TF_CALLS="$WORK/calls" AWS_REGION=eu-west-1 \
     bash "$WORK/repo/deploy/aws/deploy.sh" > "$WORK/log" 2>&1; then
  grep -q '^terraform apply$' "$WORK/calls" \
    || fail "interactive mode: apply must not pass -input=false (got: $(grep '^terraform apply' "$WORK/calls" || echo 'no apply line'))"
else
  cat "$WORK/log" >&2; fail "interactive mode: script exited non-zero"
fi

# 5. Deployment-override env vars must not leak from the calling shell into the
# test harness. If BIFROST_IMAGE_REPOSITORY etc. are exported, run() passes them
# to deploy.sh and assertions against the default maximhq/bifrost values fail.
export BIFROST_IMAGE_REPOSITORY=registry.example/bifrost BIFROST_IMAGE_TAG=custom-tag BIFROST_NAME_PREFIX=leaked
rm -f "$EXAMPLE/terraform.tfvars"
if run; then
  grep -q '^image_repository *= *"maximhq/bifrost"' "$EXAMPLE/terraform.tfvars" \
    || fail "env isolation: inherited BIFROST_IMAGE_REPOSITORY leaked into tfvars, got: $(grep image_repository "$EXAMPLE/terraform.tfvars" || echo none)"
else
  cat "$WORK/log" >&2; fail "env isolation: script exited non-zero"
fi
unset BIFROST_IMAGE_REPOSITORY BIFROST_IMAGE_TAG BIFROST_NAME_PREFIX
rm -f "$EXAMPLE/terraform.tfvars"

if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: deploy/aws/deploy.sh"
