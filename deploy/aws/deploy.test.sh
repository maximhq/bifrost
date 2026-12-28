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
  init) [ "${TF_INIT_FAIL:-0}" != 1 ] || { echo "Error: Failed to query available provider packages" >&2; exit 1; } ;;
  init|apply) ;;
  state) [ "${TF_STATE_FAIL:-0}" = 1 ] && exit 1
    # Like Terraform: with no state snapshot, list fails and pull prints nothing.
    if [ -n "${TF_REMOTE_STATE:-}" ]; then S='{"version": 4, "resources": [{"mode": "managed", "type": "random_id", "name": "suffix"}]}'
    elif [ -n "${TF_REMOTE_STATE+x}" ]; then S='{"version": 4, "resources": []}'
    elif [ -f terraform.tfstate ]; then S=$(cat terraform.tfstate)
    elif [ "$2" = pull ]; then exit 0
    else echo "No state file was found!" >&2; exit 1; fi
    if [ "$2" = pull ]; then printf '%s\n' "$S"; elif ! grep -qE '"resources":[[:space:]]*\[[[:space:]]*\]' <<<"$S"; then echo "${TF_REMOTE_STATE:-random_id.suffix}"; fi ;;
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

# AWS-PIN-1: first deploy of the default image takes the shipped pin.
pin_reset
if pin_run; then
  [[ "$(pin_tfvar image_repository)" == maximhq/bifrost ]] || fail "AWS-PIN-1: image_repository is '$(pin_tfvar image_repository)'"
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "AWS-PIN-1: first deploy must write image_tag = \"v9.9.9\" from deploy/image-tag, got '$(pin_tfvar image_tag)'"
  grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" || fail "AWS-PIN-1: the settings block must show maximhq/bifrost:v9.9.9"
else
  cat "$WORK/log" >&2; fail "AWS-PIN-1: script exited non-zero"
fi

# AWS-PIN-2: naming the default repository explicitly still takes the pin.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=maximhq/bifrost; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "AWS-PIN-2: explicit default repository without a tag must take the pin, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AWS-PIN-2: script exited non-zero"
fi

# AWS-PIN-3: an explicit tag wins over the pin.
pin_reset
if pin_run BIFROST_IMAGE_TAG=v1.2.3; then
  [[ "$(pin_tfvar image_tag)" == v1.2.3 ]] || fail "AWS-PIN-3: explicit BIFROST_IMAGE_TAG must win, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AWS-PIN-3: script exited non-zero"
fi

# AWS-PIN-4: a custom repository without a tag uses latest.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=registry.example/acme/bifrost; then
  [[ "$(pin_tfvar image_repository)" == registry.example/acme/bifrost ]] || fail "AWS-PIN-4: image_repository is '$(pin_tfvar image_repository)'"
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AWS-PIN-4: custom repository without a tag must keep latest, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AWS-PIN-4: script exited non-zero"
fi

# AWS-PIN-5: a rerun keeps the saved tag even after the pin file moved, and
# passes no image override to Terraform.
pin_reset
pin_run BIFROST_IMAGE_TAG=v2.7.0 || { cat "$WORK/log" >&2; fail "AWS-PIN-5: first run exited non-zero"; }
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
printf 'v9.9.10\n' > "$PIN_FILE"
if pin_run; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "AWS-PIN-5: a rerun rewrote terraform.tfvars"
  [[ "$(pin_tfvar image_tag)" == v2.7.0 ]] || fail "AWS-PIN-5: saved tag changed to '$(pin_tfvar image_tag)'"
  grep -q 'image_tag' "$WORK/calls" && fail "AWS-PIN-5: a rerun must not pass image_tag to Terraform: $(grep image_tag "$WORK/calls")"
  grep -q 'v9.9.10' "$WORK/log" && fail "AWS-PIN-5: a rerun must not mention the new pin as the image"
else
  cat "$WORK/log" >&2; fail "AWS-PIN-5: rerun exited non-zero"
fi

# AWS-PIN-6: on a rerun an explicit tag is still ignored, as documented: the
# kept terraform.tfvars decides the stack.
if pin_run BIFROST_IMAGE_TAG=v3.0.0; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "AWS-PIN-6: a rerun with BIFROST_IMAGE_TAG rewrote terraform.tfvars"
  grep -q 'image_tag' "$WORK/calls" && fail "AWS-PIN-6: a rerun must not pass image_tag to Terraform: $(grep image_tag "$WORK/calls")"
else
  cat "$WORK/log" >&2; fail "AWS-PIN-6: rerun exited non-zero"
fi
printf 'v9.9.9\n' > "$PIN_FILE"

# AWS-PIN-7: without the pin file a first deploy keeps latest and warns.
pin_reset
rm -f "$PIN_FILE"
if pin_run; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AWS-PIN-7: missing pin file must fall back to latest, got '$(pin_tfvar image_tag)'"
  grep -qi 'warning.*deploy/image-tag' "$WORK/log" || fail "AWS-PIN-7: no warning naming deploy/image-tag"
else
  cat "$WORK/log" >&2; fail "AWS-PIN-7: script exited non-zero"
fi

# AWS-PIN-8: a pin file that is not one stable vX.Y.Z tag is not used.
for bad in latest v2.6.0-rc1 '' 'v1.2.3 v1.2.4'; do
  pin_reset
  printf '%s\n' "$bad" > "$PIN_FILE"
  if pin_run; then
    [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AWS-PIN-8: pin file '$bad' must fall back to latest, got '$(pin_tfvar image_tag)'"
    grep -qi 'warning.*deploy/image-tag' "$WORK/log" || fail "AWS-PIN-8: no warning naming deploy/image-tag for pin file '$bad'"
  else
    cat "$WORK/log" >&2; fail "AWS-PIN-8: script exited non-zero for pin file '$bad'"
  fi
done
pin_reset
rm -f "$PIN_FILE"

# AWS-PIN-9: a stack whose terraform.tfvars says latest keeps latest on a
# rerun, with the pin file present.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
pin_run BIFROST_IMAGE_TAG=latest || { cat "$WORK/log" >&2; fail "AWS-PIN-9: first run exited non-zero"; }
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
if pin_run; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "AWS-PIN-9: a rerun rewrote terraform.tfvars"
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AWS-PIN-9: saved latest changed to '$(pin_tfvar image_tag)'"
  grep -q 'image_tag' "$WORK/calls" && fail "AWS-PIN-9: a rerun must not pass image_tag to Terraform"
  grep -q 'v9.9.9' "$WORK/log" && fail "AWS-PIN-9: a rerun must not mention the pin"
else
  cat "$WORK/log" >&2; fail "AWS-PIN-9: rerun exited non-zero"
fi

# AWS-PIN-10: a rerun whose terraform.tfvars has no image_tag line (the
# operator removed it) keeps the file and passes no image_tag either.
sed -i.bak '/^image_tag/d' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
if pin_run; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "AWS-PIN-10: a rerun rewrote terraform.tfvars"
  grep -q 'image_tag' "$WORK/calls" && fail "AWS-PIN-10: a rerun must not pass image_tag to Terraform"
else
  cat "$WORK/log" >&2; fail "AWS-PIN-10: rerun exited non-zero"
fi

# AWS-PIN-11: a custom repository with an explicit tag writes both as given.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=registry.example/acme/bifrost BIFROST_IMAGE_TAG=ent-7; then
  [[ "$(pin_tfvar image_repository)/$(pin_tfvar image_tag)" == registry.example/acme/bifrost/ent-7 ]] \
    || fail "AWS-PIN-11: wrote '$(pin_tfvar image_repository)' '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AWS-PIN-11: script exited non-zero"
fi

# AWS-PIN-12: an empty BIFROST_IMAGE_TAG counts as unset; with a custom
# repository that is latest.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=registry.example/acme/bifrost BIFROST_IMAGE_TAG=; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AWS-PIN-12: empty tag with a custom repository wrote '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AWS-PIN-12: script exited non-zero"
fi

# AWS-PIN-13: an explicit latest still runs latest for the default image.
pin_reset
if pin_run BIFROST_IMAGE_TAG=latest; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AWS-PIN-13: explicit latest wrote '$(pin_tfvar image_tag)'"
  grep -qi 'warning.*deploy/image-tag' "$WORK/log" && fail "AWS-PIN-13: an explicit tag must not warn about the pin file"
else
  cat "$WORK/log" >&2; fail "AWS-PIN-13: script exited non-zero"
fi

# AWS-PIN-14: a rerun does not read the pin file: one that holds no usable
# tag draws no warning, since the kept terraform.tfvars decides the image.
pin_reset
pin_run || { cat "$WORK/log" >&2; fail "AWS-PIN-14: first run exited non-zero"; }
for bad in latest v2.6.0-rc1 missing; do
  if [ "$bad" = missing ]; then rm -f "$PIN_FILE"; else printf '%s\n' "$bad" > "$PIN_FILE"; fi
  if pin_run; then
    grep -qi 'deploy/image-tag' "$WORK/log" && fail "AWS-PIN-14 ($bad): a rerun must not warn about deploy/image-tag: $(grep -i 'deploy/image-tag' "$WORK/log")"
    [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "AWS-PIN-14 ($bad): the saved tag changed to '$(pin_tfvar image_tag)'"
  else
    cat "$WORK/log" >&2; fail "AWS-PIN-14 ($bad): rerun exited non-zero"
  fi
done
# AWS-PIN-15: a Terraform state that holds resources with no
# terraform.tfvars next to it is a deployed stack, not a first deploy: the
# shipped tag is not written or shown for it, whether the script goes on or
# stops, and the run warns that terraform.tfvars is missing. A state without
# resources (a destroyed stack) is a first deploy again.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
printf '{\n  "version": 4,\n  "resources": [\n    {"mode": "managed", "type": "random_id", "name": "suffix", "instances": []}\n  ]\n}\n' > "$EXAMPLE/terraform.tfstate"
state_rc=0
pin_run || state_rc=$?
[[ "$(pin_tfvar image_tag)" != v9.9.9 ]] || fail "AWS-PIN-15: the shipped tag was written for a stack that is already deployed"
grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" && fail "AWS-PIN-15: the shipped tag was shown for a stack that is already deployed"
grep -q 'image_tag=v9.9.9\|image_tag = "v9.9.9"' "$WORK/calls" 2>/dev/null && fail "AWS-PIN-15: the shipped tag was passed to Terraform"
grep -qi 'warning: the Terraform state holds a deployed stack but terraform.tfvars is missing' "$WORK/log" || fail "AWS-PIN-15: no warning that terraform.tfvars is missing: $(tail -2 "$WORK/log" | tr '\n' ' ')"
if [ "$state_rc" -eq 0 ]; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AWS-PIN-15: the run went on with image_tag '$(pin_tfvar image_tag)', expected latest"
fi
# An explicit tag is still used for it.
pin_reset
printf '{\n  "version": 4,\n  "resources": [\n    {"mode": "managed", "type": "random_id", "name": "suffix", "instances": []}\n  ]\n}\n' > "$EXAMPLE/terraform.tfstate"
if pin_run BIFROST_IMAGE_TAG=v2.7.0; then
  [[ "$(pin_tfvar image_tag)" == v2.7.0 ]] || fail "AWS-PIN-15: an explicit tag wrote '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AWS-PIN-15: the explicit-tag deploy exited non-zero"
fi
grep -qi 'warning: the Terraform state holds' "$WORK/log" && fail "AWS-PIN-15: an explicit tag must not draw the missing tfvars warning"
# A state without resources is a first deploy.
pin_reset
printf '{\n  "version": 4,\n  "resources": []\n}\n' > "$EXAMPLE/terraform.tfstate"
if pin_run; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "AWS-PIN-15: a state without resources must take the shipped tag, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AWS-PIN-15: a state without resources exited non-zero"
fi
pin_reset
rm -f "$PIN_FILE"

# AWS-PIN-16: the deployed check reads the state through Terraform, so a
# remote backend that holds resources, with no local terraform.tfstate, is a
# deployed stack too. A state Terraform cannot read is not taken as empty:
# the run keeps latest and warns. A remote state without resources is a first
# deploy.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
state_rc=0
pin_run TF_REMOTE_STATE=module.bifrost.random_id.suffix || state_rc=$?
[[ "$(pin_tfvar image_tag)" != v9.9.9 ]] || fail "AWS-PIN-16: the shipped tag was written for a stack deployed on a remote backend"
grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" && fail "AWS-PIN-16: the shipped tag was shown for a stack deployed on a remote backend"
grep -qi 'warning: the Terraform state holds a deployed stack but terraform.tfvars is missing' "$WORK/log" || fail "AWS-PIN-16: no deployed-stack warning for a remote backend: $(tail -2 "$WORK/log" | tr '\n' ' ')"
grep -q '^terraform state pull$' "$WORK/calls" || fail "AWS-PIN-16: the state was not read with terraform state pull"
if [ "$state_rc" -eq 0 ]; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AWS-PIN-16: a remote deployed stack went on with image_tag '$(pin_tfvar image_tag)', expected latest"
fi
pin_reset
state_rc=0
pin_run TF_STATE_FAIL=1 || state_rc=$?
[[ "$(pin_tfvar image_tag)" != v9.9.9 ]] || fail "AWS-PIN-16: the shipped tag was written when the state could not be read"
grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" && fail "AWS-PIN-16: the shipped tag was shown when the state could not be read"
grep -qi 'warning: could not read the Terraform state' "$WORK/log" || fail "AWS-PIN-16: no warning for a state that could not be read: $(tail -2 "$WORK/log" | tr '\n' ' ')"
if [ "$state_rc" -eq 0 ]; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "AWS-PIN-16: an unreadable state went on with image_tag '$(pin_tfvar image_tag)', expected latest"
fi
pin_reset
if pin_run TF_REMOTE_STATE=; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "AWS-PIN-16: an empty remote state must take the shipped tag, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AWS-PIN-16: an empty remote state exited non-zero"
fi
pin_reset
rm -f "$PIN_FILE"

# AWS-PIN-17: a first deploy whose terraform init fails stops before it
# writes terraform.tfvars, so a retry still takes the shipped tag; a failing
# init on a rerun leaves the kept terraform.tfvars as it was.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
pin_run TF_INIT_FAIL=1 && fail "AWS-PIN-17: a failing terraform init must stop the first deploy"
[ ! -f "$EXAMPLE/terraform.tfvars" ] || fail "AWS-PIN-17: terraform.tfvars was written although terraform init failed (image_tag '$(pin_tfvar image_tag)')"
grep -q 'terraform init failed' "$WORK/log" || fail "AWS-PIN-17: no error naming the failed terraform init: $(tail -2 "$WORK/log" | tr '\n' ' ')"
if pin_run; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "AWS-PIN-17: the retry after a failed init must take the shipped tag, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "AWS-PIN-17: the retry after a failed init exited non-zero"
fi
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
pin_run TF_INIT_FAIL=1 && fail "AWS-PIN-17: a failing terraform init must stop a rerun"
cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "AWS-PIN-17: a rerun whose terraform init failed changed terraform.tfvars"
pin_reset
rm -f "$PIN_FILE"

# AWS-DIGEST-1: BIFROST_IMAGE_DIGEST pins the image: a new terraform.tfvars
# gets image_digest, and the settings show <repository>@<digest>.
DIGEST="sha256:$(printf 'ab%.0s' $(seq 1 32))"
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
export BIFROST_IMAGE_DIGEST="$DIGEST"
if run; then
  grep -qxF "image_digest     = \"$DIGEST\"" "$EXAMPLE/terraform.tfvars" || fail "AWS-DIGEST-1: terraform.tfvars lacks image_digest = \"$DIGEST\""
  grep -qF "@$DIGEST" "$WORK/log" || fail "AWS-DIGEST-1: the settings must show the image pinned by digest"
else
  cat "$WORK/log" >&2; fail "AWS-DIGEST-1: script exited non-zero"
fi

# AWS-DIGEST-2: a malformed digest stops the script before it writes
# terraform.tfvars.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
export BIFROST_IMAGE_DIGEST="latest"
if run; then
  fail "AWS-DIGEST-2: a malformed BIFROST_IMAGE_DIGEST must stop the script"
fi
[ ! -f "$EXAMPLE/terraform.tfvars" ] || fail "AWS-DIGEST-2: terraform.tfvars was written for a malformed digest"
grep -q 'BIFROST_IMAGE_DIGEST must be' "$WORK/log" || fail "AWS-DIGEST-2: the error must name BIFROST_IMAGE_DIGEST; log: $(tr '\n' ' ' < "$WORK/log")"
unset BIFROST_IMAGE_DIGEST

# AWS-DIGEST-3: without a digest the written terraform.tfvars has no
# image_digest, so the tag decides the image.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run; then
  grep -q 'image_digest' "$EXAMPLE/terraform.tfvars" && fail "AWS-DIGEST-3: terraform.tfvars must not set image_digest without BIFROST_IMAGE_DIGEST"
else
  cat "$WORK/log" >&2; fail "AWS-DIGEST-3: script exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AWS-TFVARS-VALUE: a name prefix, region, repository or project id that would
# break out of its quotes in terraform.tfvars stops the script before the file
# is written.

rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run BIFROST_NAME_PREFIX='bad"prefix'; then
  fail "AWS-TFVARS-VALUE (name prefix): a value with a quote must stop the script"
else
  grep -q 'name_prefix' "$WORK/log" || fail "AWS-TFVARS-VALUE (name prefix): the refusal must name name_prefix; log: $(tail -2 "$WORK/log" | tr '\n' ' ')"
  [ ! -e "$EXAMPLE/terraform.tfvars" ] || fail "AWS-TFVARS-VALUE (name prefix): terraform.tfvars was written: $(head -c 300 "$EXAMPLE/terraform.tfvars")"
fi

rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run BIFROST_IMAGE_REPOSITORY='evil"repo'; then
  fail "AWS-TFVARS-VALUE (repository): a value with a quote must stop the script"
else
  grep -q 'image_repository' "$WORK/log" || fail "AWS-TFVARS-VALUE (repository): the refusal must name image_repository; log: $(tail -2 "$WORK/log" | tr '\n' ' ')"
  [ ! -e "$EXAMPLE/terraform.tfvars" ] || fail "AWS-TFVARS-VALUE (repository): terraform.tfvars was written: $(head -c 300 "$EXAMPLE/terraform.tfvars")"
fi

rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run AWS_REGION='us-east-1"x'; then
  fail "AWS-TFVARS-VALUE (region): a value with a quote must stop the script"
else
  grep -q 'region' "$WORK/log" || fail "AWS-TFVARS-VALUE (region): the refusal must name region; log: $(tail -2 "$WORK/log" | tr '\n' ' ')"
  [ ! -e "$EXAMPLE/terraform.tfvars" ] || fail "AWS-TFVARS-VALUE (region): terraform.tfvars was written: $(head -c 300 "$EXAMPLE/terraform.tfvars")"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AWS-TFVARS-TAG: an image tag from BIFROST_IMAGE_TAG outside OCI tag syntax
# stops the script before terraform.tfvars is written; a valid custom tag is
# written as given.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run BIFROST_IMAGE_TAG='v1"x'; then
  fail "AWS-TFVARS-TAG: an image tag with a quote must stop the script"
else
  grep -q 'image_tag' "$WORK/log" || fail "AWS-TFVARS-TAG: the refusal must name image_tag; log: $(tail -2 "$WORK/log" | tr '\n' ' ')"
  [ ! -e "$EXAMPLE/terraform.tfvars" ] || fail "AWS-TFVARS-TAG: terraform.tfvars was written: $(head -c 300 "$EXAMPLE/terraform.tfvars")"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run BIFROST_IMAGE_TAG=my_build-1.2.3; then
  grep -q '^image_tag *= *"my_build-1.2.3"' "$EXAMPLE/terraform.tfvars" \
    || fail "AWS-TFVARS-TAG: a valid custom tag must be written as given: $(grep image_tag "$EXAMPLE/terraform.tfvars")"
else
  cat "$WORK/log" >&2; fail "AWS-TFVARS-TAG: a valid custom tag must not stop the script"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AWS-IMG-3: a digest that comes only from TF_VAR_image_digest is shown, since
# Terraform applies it, and is never written to the new terraform.tfvars; a
# rerun without it shows no digest.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
env_digest="sha256:$(printf 'ef%.0s' $(seq 1 32))"
if run TF_VAR_image_digest="$env_digest"; then
  grep -q 'image_digest' "$EXAMPLE/terraform.tfvars" && fail "AWS-IMG-3: TF_VAR_image_digest must not be written to terraform.tfvars"
  grep -q "Image: .*@$env_digest" "$WORK/log" || fail "AWS-IMG-3: the settings must show the digest Terraform takes from TF_VAR_image_digest; log: $(grep 'Image:' "$WORK/log")"
else
  cat "$WORK/log" >&2; fail "AWS-IMG-3: first run exited non-zero"
fi
if run; then
  grep -q "$env_digest" "$WORK/log" && fail "AWS-IMG-3: a rerun without the variable must not show its digest"
else
  cat "$WORK/log" >&2; fail "AWS-IMG-3: rerun exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# AWS-DIGEST-RERUN: a rerun keeps terraform.tfvars, which decides the image, so
# an inherited malformed BIFROST_IMAGE_DIGEST is not read and does not stop it;
# a new deployment still refuses it.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run; then
  cp "$EXAMPLE/terraform.tfvars" "$WORK/rerun-kept.tfvars"
  if BIFROST_IMAGE_DIGEST=latest run; then
    cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/rerun-kept.tfvars" || fail "AWS-DIGEST-RERUN: the rerun must keep terraform.tfvars as it was"
  else
    fail "AWS-DIGEST-RERUN: a rerun with a kept terraform.tfvars must ignore BIFROST_IMAGE_DIGEST; log: $(tr '\n' ' ' < "$WORK/log" | cut -c1-400)"
  fi
else
  cat "$WORK/log" >&2; fail "AWS-DIGEST-RERUN: first run exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: deploy/aws/deploy.sh"
