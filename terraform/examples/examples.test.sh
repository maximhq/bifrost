#!/usr/bin/env bash
set -euo pipefail

# Checks the terraform.tfvars.example sample of every example:
#   - it does not set image_tag to latest; the line stays as a comment in the
#     pinned form (# image_tag = "vX.Y.Z") so a reader sees how to pin;
#   - it still parses, and the image_tag a run gets with it is the same as the
#     run without any tfvars file (the example's variables.tf default), so
#     copying the sample changes nothing about which image runs;
#   - the variables.tf default is latest: a run without a tfvars file runs
#     the latest image.
# Needs terraform (TERRAFORM, else terraform on PATH). TERRAFORM may be a
# command name, an absolute path or a path relative to the directory the test
# is started from. Runs offline: it only evaluates variables with `terraform
# console`, which needs no init.
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# absolute_tool <command-or-path>: a relative path with a directory part gets
# the physical starting directory in front of it, so it names the same file
# after a cd. The path itself is kept as written, since link/../x and x are
# different files when link is a symlink. A bare command name is left for PATH
# to find, and an absolute path is kept.
absolute_tool() {
  local start
  case "$1" in
    /*|"") printf '%s\n' "$1" ;;
    */*)
      start="$(pwd -P)" || return 1
      printf '%s/%s\n' "$start" "$1" ;;
    *) printf '%s\n' "$1" ;;
  esac
}
TERRAFORM_GIVEN="${TERRAFORM:-terraform}"
TERRAFORM="$(absolute_tool "$TERRAFORM_GIVEN")" || { echo "FAIL: cannot read the current directory to resolve TERRAFORM=$TERRAFORM_GIVEN" >&2; exit 1; }
case "$TERRAFORM" in
  */*)
    if [ ! -f "$TERRAFORM" ] || [ ! -x "$TERRAFORM" ]; then
      echo "FAIL: TERRAFORM=$TERRAFORM_GIVEN is not an executable file (looked for $TERRAFORM)" >&2
      exit 1
    fi ;;
  *) command -v "$TERRAFORM" >/dev/null || { echo "FAIL: $TERRAFORM not found on PATH (set TERRAFORM or put terraform on PATH)" >&2; exit 1; } ;;
esac
export CHECKPOINT_DISABLE=1
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT

FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }

# EX-TOOL-PATH: a relative path to the tool still runs it from another
# directory; an absolute path and a command name are kept as given.
mkdir -p "$WORK/tool/bin" "$WORK/tool/deep/inner" "$WORK/tool/deep/bin" "$WORK/elsewhere"
printf '#!/bin/sh\necho stub-ran\n' > "$WORK/tool/bin/tf-stub"
printf '#!/bin/sh\necho deep-stub-ran\n' > "$WORK/tool/deep/bin/tf-stub"
chmod +x "$WORK/tool/bin/tf-stub" "$WORK/tool/deep/bin/tf-stub"
# run_resolved <start-directory> <path>: resolves the path there and runs the
# result from another directory.
run_resolved() {
  local resolved
  resolved="$(cd "$1" && absolute_tool "$2")" || { echo "not resolved"; return; }
  (cd "$WORK/elsewhere" && "$resolved" 2>&1) || true
}
[[ "$(run_resolved "$WORK/tool" ./bin/tf-stub)" == stub-ran ]] || fail "EX-TOOL-PATH: ./bin/tf-stub does not run from another directory: $(run_resolved "$WORK/tool" ./bin/tf-stub)"
[[ "$(run_resolved "$WORK/tool/bin" ../bin/tf-stub)" == stub-ran ]] || fail "EX-TOOL-PATH: ../bin/tf-stub does not run from another directory"
[[ "$(absolute_tool "$WORK/tool/bin/tf-stub")" == "$WORK/tool/bin/tf-stub" ]] || fail "EX-TOOL-PATH: an absolute path was changed"
[[ "$(absolute_tool terraform)" == terraform ]] || fail "EX-TOOL-PATH: a command name was changed"
# A symlink followed by ..: link points into deep/, so link/../bin is deep/bin,
# the file the same path names when it is run directly, not tool/bin.
ln -s deep/inner "$WORK/tool/link"
[[ "$(cd "$WORK/tool" && link/../bin/tf-stub)" == deep-stub-ran ]] || fail "EX-TOOL-PATH: the fixture link does not lead to deep/bin"
[[ "$(run_resolved "$WORK/tool" link/../bin/tf-stub)" == deep-stub-ran ]] \
  || fail "EX-TOOL-PATH: link/../bin/tf-stub resolved to another file than the one it names: $(run_resolved "$WORK/tool" link/../bin/tf-stub)"
# A start directory reached through a symlink resolves to the physical one.
ln -s tool "$WORK/tool-link"
[[ "$(cd "$WORK/tool-link" && absolute_tool ./bin/tf-stub)" == "$(cd "$WORK/tool" && pwd -P)/./bin/tf-stub" ]] || fail "EX-TOOL-PATH: the starting directory is not the physical one"
# A path whose directory or file is missing stops the test at once with a
# message naming the value given and the file looked for.
for missing in ./no-such-dir/terraform ./bin/no-such-file; do
  if (cd "$WORK/tool" && TERRAFORM="$missing" bash "$ROOT/$(basename "${BASH_SOURCE[0]}")") > "$WORK/missing.log" 2>&1; then
    fail "EX-TOOL-PATH: TERRAFORM=$missing must stop the test"
  fi
  grep -qF "FAIL: TERRAFORM=$missing is not an executable file (looked for $(cd "$WORK/tool" && pwd -P)/$missing)" "$WORK/missing.log" \
    || fail "EX-TOOL-PATH: TERRAFORM=$missing gave no clear message: $(head -2 "$WORK/missing.log" | tr '\n' ' ')"
done

# eval_image_tag <example-dir> [tfvars-file]: var.image_tag as a run of that
# example sees it, from its variables.tf alone plus the optional tfvars file.
eval_image_tag() {
  local dir="$WORK/eval"
  rm -rf "${dir:?}"; mkdir -p "$dir"
  cp "$1/variables.tf" "$dir/"
  local args=(-input=false -no-color)
  if [ -n "${2:-}" ]; then cp "$2" "$dir/sample.tfvars"; args+=(-var-file=sample.tfvars); fi
  (cd "$dir" && echo 'var.image_tag' | "$TERRAFORM" console "${args[@]}")
}

EXAMPLES=0
for dir in "$ROOT"/*/; do
  dir="${dir%/}"
  name="$(basename "$dir")"
  sample="$dir/terraform.tfvars.example"
  [ -f "$sample" ] || continue
  EXAMPLES=$((EXAMPLES + 1))

  # EX-TFVARS-NO-LATEST: no active image_tag = "latest".
  if grep -qE '^[[:space:]]*image_tag[[:space:]]*=[[:space:]]*"latest"' "$sample"; then
    fail "EX-TFVARS-NO-LATEST ($name): terraform.tfvars.example sets image_tag = \"latest\"; leave it commented in the pinned form"
  fi
  # EX-TFVARS-NO-ACTIVE-TAG: the sample sets no image_tag at all, so copying it
  # keeps the variables.tf default.
  if grep -qE '^[[:space:]]*image_tag[[:space:]]*=' "$sample"; then
    fail "EX-TFVARS-NO-ACTIVE-TAG ($name): terraform.tfvars.example still assigns image_tag: $(grep -E '^[[:space:]]*image_tag[[:space:]]*=' "$sample")"
  fi
  # EX-TFVARS-PIN-HINT: the commented pinned form is there.
  if ! grep -qE '^#[[:space:]]*image_tag[[:space:]]*=[[:space:]]*"v[0-9]+\.[0-9]+\.[0-9]+"' "$sample"; then
    fail "EX-TFVARS-PIN-HINT ($name): terraform.tfvars.example must carry a commented '# image_tag = \"vX.Y.Z\"' line"
  fi

  # EX-TFVARS-PARSES and EX-TFVARS-SAME-IMAGE: the sample parses and gives the
  # same image_tag as a run without it.
  if ! with_sample="$(eval_image_tag "$dir" "$sample" 2>"$WORK/err")"; then
    fail "EX-TFVARS-PARSES ($name): terraform.tfvars.example does not parse: $(tr '\n' ' ' < "$WORK/err")"
    continue
  fi
  if ! without="$(eval_image_tag "$dir" 2>"$WORK/err")"; then
    fail "EX-TFVARS-PARSES ($name): variables.tf does not evaluate: $(tr '\n' ' ' < "$WORK/err")"
    continue
  fi
  [[ "$with_sample" == "$without" ]] \
    || fail "EX-TFVARS-SAME-IMAGE ($name): copying terraform.tfvars.example gives image_tag $with_sample, a run without tfvars gives $without"

  # EX-DEFAULT-LATEST: the example default is latest.
  [[ "$without" == '"latest"' ]] || fail "EX-DEFAULT-LATEST ($name): variables.tf image_tag default is $without, expected \"latest\""
done

# eval_var <example-dir> <variable>: the variable as a run of that example
# sees it with no tfvars file, from its variables.tf alone.
eval_var() {
  local dir="$WORK/evalvar"
  rm -rf "${dir:?}"; mkdir -p "$dir"
  cp "$1/variables.tf" "$dir/"
  (cd "$dir" && echo "var.$2" | "$TERRAFORM" console -input=false -no-color)
}

# EX-K8S-CLUSTERIP: the Kubernetes examples with a service_type input default
# to ClusterIP, so a run with the defaults has no public address.
for name in aws-eks-postgres azure-aks-postgres gcp-gke-postgres; do
  got="$(eval_var "$ROOT/$name" service_type 2>"$WORK/err")" \
    || { fail "EX-K8S-CLUSTERIP ($name): service_type does not evaluate: $(tr '\n' ' ' < "$WORK/err")"; continue; }
  [[ "$got" == '"ClusterIP"' ]] || fail "EX-K8S-CLUSTERIP ($name): service_type default is $got, expected \"ClusterIP\""
done

# EX-K8S-NO-INGRESS: the Kubernetes examples that go through the root module
# create no public ingress by default; the generic one already does not.
for name in azure-aks gcp-gke kubernetes; do
  got="$(eval_var "$ROOT/$name" create_load_balancer 2>"$WORK/err")" \
    || { fail "EX-K8S-NO-INGRESS ($name): create_load_balancer does not evaluate: $(tr '\n' ' ' < "$WORK/err")"; continue; }
  [[ "$got" == "false" ]] || fail "EX-K8S-NO-INGRESS ($name): create_load_balancer default is $got, expected false"
done

# EX-ACCESS-INPUTS: the aws-ecs and gcp-cloud-run-postgres examples expose the
# access inputs the other examples have, with defaults that keep their plan.
for spec in "aws-ecs allowed_cidr \"0.0.0.0/0\"" \
  "gcp-cloud-run-postgres allowed_cidr \"0.0.0.0/0\"" \
  "gcp-cloud-run-postgres cloud_run_allow_unauthenticated true" \
  "gcp-cloud-run-postgres cloud_run_ingress \"INGRESS_TRAFFIC_ALL\"" \
  "gcp-cloud-run-postgres cloud_run_invoker_members []"; do
  read -r name var want <<<"$spec"
  got="$(eval_var "$ROOT/$name" "$var" 2>"$WORK/err" | tr -d '\n' | tr -s ' ')" \
    || { fail "EX-ACCESS-INPUTS ($name): $var does not evaluate: $(tr '\n' ' ' < "$WORK/err")"; continue; }
  [[ "$got" == "$want" || "$got" == "tolist($want)" || "$got" == "tolist([])" && "$want" == "[]" ]] \
    || fail "EX-ACCESS-INPUTS ($name): $var default is $got, expected $want"
done

# EX-IMAGE-DIGEST: every example takes an image_digest, unset by default, so
# the tag decides the image unless the operator pins a digest.
for dir in "$ROOT"/*/; do
  dir="${dir%/}"
  [ -f "$dir/terraform.tfvars.example" ] || continue
  name="$(basename "$dir")"
  got="$(eval_var "$dir" image_digest 2>"$WORK/err")" \
    || { fail "EX-IMAGE-DIGEST ($name): image_digest does not evaluate: $(tr '\n' ' ' < "$WORK/err")"; continue; }
  # terraform console prints a typed null as tostring(null).
  [[ "$got" == "null" || "$got" == "tostring(null)" ]] || fail "EX-IMAGE-DIGEST ($name): image_digest default is $got, expected null"
done

[[ $EXAMPLES -eq 10 ]] || fail "EX-COUNT: expected 10 examples with a terraform.tfvars.example, found $EXAMPLES"

# EX-CI: Terraform CI runs this test.
grep -q 'terraform/examples/examples.test.sh' "$ROOT/../../.github/workflows/terraform-ci.yml" \
  || fail "EX-CI: .github/workflows/terraform-ci.yml does not run terraform/examples/examples.test.sh"

if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: terraform example tfvars samples"
