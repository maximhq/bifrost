#!/usr/bin/env bash
set -euo pipefail

# Exercise deploy/gcp/deploy.sh offline with stubbed gcloud and Terraform:
# the tfvars file is written once and kept on rerun, and when Cloud Shell's
# Terraform is the stub that only prints install instructions, the script
# installs a pinned release into ~/.local/bin after verifying its checksum.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

mkdir -p "$WORK/repo/deploy/gcp" "$WORK/repo/terraform/examples/gcp-cloud-run-postgres" "$WORK/tools" "$WORK/tfbin" "$WORK/stubbin" "$WORK/home"
cp "$SCRIPT_DIR/deploy.sh" "$WORK/repo/deploy/gcp/deploy.sh"
EXAMPLE="$WORK/repo/terraform/examples/gcp-cloud-run-postgres"

cat > "$WORK/tools/gcloud" <<'STUB'
#!/usr/bin/env bash
echo "gcloud $*" >> "$TF_CALLS"
case "$*" in
  "config get-value account") echo dev@example.com ;;
  "config get-value project") echo test-project ;;
  "services enable"*) ;;
  "auth application-default print-access-token") echo token ;;
  *) echo "unexpected: gcloud $*" >&2; exit 1 ;;
esac
STUB
# A working Terraform.
cat > "$WORK/tfbin/terraform" <<'STUB'
#!/usr/bin/env bash
echo "terraform $*" >> "$TF_CALLS"
case "$1" in
  version) echo "Terraform v1.17.1" ;;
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
  output) case "${3:-}" in service_url) echo https://run.example ;; setup_token) echo tok-456 ;; esac ;;
  *) echo "unexpected: terraform $*" >&2; exit 1 ;;
esac
STUB
# Cloud Shell's placeholder: on PATH, exits 0 so plain exit-code checks are
# fooled into thinking it is a working binary.
cat > "$WORK/stubbin/terraform" <<'STUB'
#!/usr/bin/env bash
echo "Terraform is no longer installed by default in Cloud Shell." >&2
STUB
cat > "$WORK/stubbin/uname" <<'STUB'
#!/usr/bin/env bash
case "$1" in -s) echo Linux ;; -m) echo "$TEST_ARCH" ;; esac
STUB
# curl "downloads" a zip holding an executable terraform; sha256sum reports the pinned digest.
cat > "$WORK/stubbin/curl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
out=""; url=""
while [ $# -gt 0 ]; do case "$1" in -o) out="$2"; shift 2 ;; -*) shift ;; *) url="$1"; shift ;; esac; done
[[ "$url" == "https://releases.hashicorp.com/terraform/1.17.1/terraform_1.17.1_linux_${TEST_ARCH_SLUG}.zip" ]] || { echo "unexpected url $url" >&2; exit 1; }
python3 - "$out" <<'PY'
import sys, zipfile
with zipfile.ZipFile(sys.argv[1], "w") as z:
    z.writestr("terraform", "#!/usr/bin/env bash\ncase \"$1\" in version) echo 'Terraform v1.17.1' ;; init|apply) ;; output) case \"${3:-}\" in service_url) echo https://run.example ;; setup_token) echo tok-456 ;; esac ;; esac\n")
PY
STUB
cat > "$WORK/stubbin/sha256sum" <<'STUB'
#!/usr/bin/env bash
case "$TEST_ARCH_SLUG" in
  amd64) echo "4638628058e71a55212b1c563712eac03b902128f40740f3dc8174df12135061  $1" ;;
  arm64) echo "988e950a1c23058093b0e66ab2d5fb53fc18345ecfbd5871acf51dbac9325edd  $1" ;;
esac
STUB
chmod +x "$WORK/tools/"* "$WORK/tfbin/"* "$WORK/stubbin/"*

FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }

# run <path-prefix> [VAR=value ...]
run() {
  : > "$WORK/calls"
  env -u GOOGLE_CLOUD_PROJECT PATH="$1:$PATH" HOME="$WORK/home" TF_CALLS="$WORK/calls" BIFROST_AUTO_APPROVE=1 "${@:2}" \
    bash "$WORK/repo/deploy/gcp/deploy.sh" > "$WORK/log" 2>&1
}

# 1. First run writes terraform.tfvars and drives init, apply, outputs.
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q '^project_id *= *"test-project"' "$EXAMPLE/terraform.tfvars" || fail "first run: project_id missing from tfvars"
  grep -q '^terraform init -input=false$' "$WORK/calls" || fail "first run: init must run without -upgrade so the lock file pins providers"
  grep -q 'tok-456' "$WORK/log" || fail "first run: setup token not printed"
else
  cat "$WORK/log" >&2; fail "first run: script exited non-zero"
fi

# 2. A rerun keeps an edited terraform.tfvars.
printf 'database_deletion_protection = true\n' >> "$EXAMPLE/terraform.tfvars"
cp "$EXAMPLE/terraform.tfvars" "$WORK/tfvars.before"
if run "$WORK/tfbin:$WORK/tools"; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/tfvars.before" || fail "rerun: terraform.tfvars was rewritten, operator edits lost"
  grep -qi 'keeping existing' "$WORK/log" || fail "rerun: no notice that the existing tfvars is kept"
  grep -qi 'environment overrides.*ignored' "$WORK/log" || fail "rerun: no note that env overrides are ignored"
else
  cat "$WORK/log" >&2; fail "rerun: script exited non-zero"
fi

# 2b. A kept terraform.tfvars that targets another project drives the API
# preflight, and a trailing comment on that line does not leak into the value.
sed -i.bak 's/^project_id *=.*/project_id       = "other-project" # moved here/' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q '^gcloud services enable .*--project other-project$' "$WORK/calls" || fail "tfvars project: APIs must be enabled in the project terraform.tfvars targets, got: $(awk '/services enable/' "$WORK/calls")"
  grep -q 'targets project other-project' "$WORK/log" || fail "tfvars project: no notice that the kept file's project is used"
else
  cat "$WORK/log" >&2; fail "tfvars project: script exited non-zero"
fi

# 2c. An explicit GOOGLE_CLOUD_PROJECT that disagrees with the kept file is refused, not displayed and ignored.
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

# 2f. terraform.tfvars.json auto-loaded by Terraform would override
# terraform.tfvars for project_id, so the script must reject it too.
printf '{"project_id":"shadow-project"}\n' > "$EXAMPLE/terraform.tfvars.json"
if run "$WORK/tfbin:$WORK/tools"; then
  fail "terraform.tfvars.json: the script must refuse this override source"
else
  grep -q 'terraform.tfvars.json' "$WORK/log" || fail "terraform.tfvars.json: offending file must be named in the error, got: $(tail -2 "$WORK/log")"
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

# 3. Cloud Shell stub on PATH: install the pinned release into ~/.local/bin and use it.
for pair in x86_64:amd64 aarch64:arm64; do
  export TEST_ARCH="${pair%%:*}" TEST_ARCH_SLUG="${pair##*:}"
  rm -rf "$WORK/home/.local" "$EXAMPLE/terraform.tfvars"
  if run "$WORK/stubbin:$WORK/tools"; then
    [[ -x "$WORK/home/.local/bin/terraform" ]] || fail "$TEST_ARCH: terraform was not installed into ~/.local/bin"
    grep -q 'Installing Terraform 1.17.1' "$WORK/log" || fail "$TEST_ARCH: no install message"
    grep -q 'tok-456' "$WORK/log" || fail "$TEST_ARCH: the installed terraform did not run the deployment"
  else
    cat "$WORK/log" >&2; fail "$TEST_ARCH: script exited non-zero with the Cloud Shell stub"
  fi
done

# 2f. Block-comment safety: sed must not read project_id from inside a /* */
# block comment when a real assignment follows it.
rm -f "$EXAMPLE/terraform.tfvars"
cat > "$EXAMPLE/terraform.tfvars" <<'HCL'
/*
project_id = "commented-project"
*/
project_id = "test-project"
HCL
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q '^gcloud services enable .*--project commented-project$' "$WORK/calls" && fail "block comment: APIs must not target the commented project_id; sed must skip block comments"
  grep -q '^gcloud services enable .*--project test-project$' "$WORK/calls" || fail "block comment: APIs must target the active project_id (test-project), got: $(grep 'services enable' "$WORK/calls" || echo none)"
else
  cat "$WORK/log" >&2; fail "block comment: script exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars"

# 2g. Display guard: on a rerun the settings block must not show env-derived
# values that terraform.tfvars will silently ignore.
if run "$WORK/tfbin:$WORK/tools"; then :; else cat "$WORK/log" >&2; fail "display guard setup: first run failed"; fi
if run "$WORK/tfbin:$WORK/tools" GCP_REGION=asia-east1; then
  grep -q 'Region.*asia-east1' "$WORK/log" && fail "display guard: rerun should not show env-derived region (would display but Terraform ignores it)"
  :
else
  cat "$WORK/log" >&2; fail "display guard: script exited non-zero on rerun"
fi

# 2h. Directory quote: the teardown hint must quote the example directory path
# so it works when the path contains spaces.
grep -qF 'Tear down with: cd "$EXAMPLE_DIR"' "$WORK/repo/deploy/gcp/deploy.sh" || \
  fail 'dir quote: teardown hint must use cd "$EXAMPLE_DIR" (quoted) not unquoted cd $EXAMPLE_DIR'
rm -f "$EXAMPLE/terraform.tfvars"

# GOOGLE_CLOUD_PROJECT isolation: Cloud Shell sets this variable; run() must
# unset it so tests use gcloud's stub output (test-project), not the ambient value.
rm -f "$EXAMPLE/terraform.tfvars"
if GOOGLE_CLOUD_PROJECT=leaked-project run "$WORK/tfbin:$WORK/tools"; then
  grep -q '^project_id *= *"test-project"' "$EXAMPLE/terraform.tfvars" || {
    fail "run() isolation: GOOGLE_CLOUD_PROJECT leaked through, wrote: $(grep project_id "$EXAMPLE/terraform.tfvars" || echo none)"
  }
else
  cat "$WORK/log" >&2; fail "run() isolation: script exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars"

# Nested project_id: a project_id key inside a tags block must not be
# matched instead of the top-level project_id assignment.
cat > "$EXAMPLE/terraform.tfvars" <<'EOF'
tags = {
  project_id = "cost-center"
}
project_id = "real-project"
EOF
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q '^gcloud services enable .*--project real-project$' "$WORK/calls" || \
    fail "nested project_id: APIs must target top-level project_id (real-project), got: $(grep 'services enable' "$WORK/calls" || echo none)"
else
  cat "$WORK/log" >&2; fail "nested project_id: script exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars"

# --- Image for a first deploy ---------------------------------------------
# Order: an explicit BIFROST_IMAGE_TAG; on a rerun the terraform.tfvars the
# first run wrote, kept as it is; for a first deploy of the default public
# image (BIFROST_IMAGE_REPOSITORY unset, empty or maximhq/bifrost) the stable
# tag shipped in deploy/image-tag; a custom repository without a tag keeps
# latest. A missing or unreadable pin file falls back to latest
# with a warning that names deploy/image-tag. No online lookup.
# pin_run VAR=value ...: run the script with these overrides and no others.
pin_run() { run "$WORK/tfbin:$WORK/tools" "$@"; }
pin_reset() { rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"; }
pin_tfvar() { sed -n "s/^[[:space:]]*$1[[:space:]]*=[[:space:]]*\"\([^\"]*\)\".*/\1/p" "$EXAMPLE/terraform.tfvars" | head -n 1; }
PIN_FILE="$WORK/repo/deploy/image-tag"
printf 'v9.9.9\n' > "$PIN_FILE"

# GCP-PIN-1: first deploy of the default image takes the shipped pin.
pin_reset
if pin_run; then
  [[ "$(pin_tfvar image_repository)" == maximhq/bifrost ]] || fail "GCP-PIN-1: image_repository is '$(pin_tfvar image_repository)'"
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "GCP-PIN-1: first deploy must write image_tag = \"v9.9.9\" from deploy/image-tag, got '$(pin_tfvar image_tag)'"
  grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" || fail "GCP-PIN-1: the settings block must show maximhq/bifrost:v9.9.9"
else
  cat "$WORK/log" >&2; fail "GCP-PIN-1: script exited non-zero"
fi

# GCP-PIN-2: naming the default repository explicitly still takes the pin.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=maximhq/bifrost; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "GCP-PIN-2: explicit default repository without a tag must take the pin, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "GCP-PIN-2: script exited non-zero"
fi

# GCP-PIN-3: an explicit tag wins over the pin.
pin_reset
if pin_run BIFROST_IMAGE_TAG=v1.2.3; then
  [[ "$(pin_tfvar image_tag)" == v1.2.3 ]] || fail "GCP-PIN-3: explicit BIFROST_IMAGE_TAG must win, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "GCP-PIN-3: script exited non-zero"
fi

# GCP-PIN-4: a custom repository without a tag uses latest.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=registry.example/acme/bifrost; then
  [[ "$(pin_tfvar image_repository)" == registry.example/acme/bifrost ]] || fail "GCP-PIN-4: image_repository is '$(pin_tfvar image_repository)'"
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "GCP-PIN-4: custom repository without a tag must keep latest, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "GCP-PIN-4: script exited non-zero"
fi

# GCP-PIN-5: a rerun keeps the saved tag even after the pin file moved, and
# passes no image override to Terraform.
pin_reset
pin_run BIFROST_IMAGE_TAG=v2.7.0 || { cat "$WORK/log" >&2; fail "GCP-PIN-5: first run exited non-zero"; }
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
printf 'v9.9.10\n' > "$PIN_FILE"
if pin_run; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "GCP-PIN-5: a rerun rewrote terraform.tfvars"
  [[ "$(pin_tfvar image_tag)" == v2.7.0 ]] || fail "GCP-PIN-5: saved tag changed to '$(pin_tfvar image_tag)'"
  grep -q 'image_tag' "$WORK/calls" && fail "GCP-PIN-5: a rerun must not pass image_tag to Terraform: $(grep image_tag "$WORK/calls")"
  grep -q 'v9.9.10' "$WORK/log" && fail "GCP-PIN-5: a rerun must not mention the new pin as the image"
else
  cat "$WORK/log" >&2; fail "GCP-PIN-5: rerun exited non-zero"
fi

# GCP-PIN-6: on a rerun an explicit tag is still ignored, as documented: the
# kept terraform.tfvars decides the stack.
if pin_run BIFROST_IMAGE_TAG=v3.0.0; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "GCP-PIN-6: a rerun with BIFROST_IMAGE_TAG rewrote terraform.tfvars"
  grep -q 'image_tag' "$WORK/calls" && fail "GCP-PIN-6: a rerun must not pass image_tag to Terraform: $(grep image_tag "$WORK/calls")"
else
  cat "$WORK/log" >&2; fail "GCP-PIN-6: rerun exited non-zero"
fi
printf 'v9.9.9\n' > "$PIN_FILE"

# GCP-PIN-7: without the pin file a first deploy keeps latest and warns.
pin_reset
rm -f "$PIN_FILE"
if pin_run; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "GCP-PIN-7: missing pin file must fall back to latest, got '$(pin_tfvar image_tag)'"
  grep -qi 'warning.*deploy/image-tag' "$WORK/log" || fail "GCP-PIN-7: no warning naming deploy/image-tag"
else
  cat "$WORK/log" >&2; fail "GCP-PIN-7: script exited non-zero"
fi

# GCP-PIN-8: a pin file that is not one stable vX.Y.Z tag is not used.
for bad in latest v2.6.0-rc1 '' 'v1.2.3 v1.2.4'; do
  pin_reset
  printf '%s\n' "$bad" > "$PIN_FILE"
  if pin_run; then
    [[ "$(pin_tfvar image_tag)" == latest ]] || fail "GCP-PIN-8: pin file '$bad' must fall back to latest, got '$(pin_tfvar image_tag)'"
    grep -qi 'warning.*deploy/image-tag' "$WORK/log" || fail "GCP-PIN-8: no warning naming deploy/image-tag for pin file '$bad'"
  else
    cat "$WORK/log" >&2; fail "GCP-PIN-8: script exited non-zero for pin file '$bad'"
  fi
done
pin_reset
rm -f "$PIN_FILE"

# GCP-PIN-9: a stack whose terraform.tfvars says latest keeps latest on a
# rerun, with the pin file present.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
pin_run BIFROST_IMAGE_TAG=latest || { cat "$WORK/log" >&2; fail "GCP-PIN-9: first run exited non-zero"; }
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
if pin_run; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "GCP-PIN-9: a rerun rewrote terraform.tfvars"
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "GCP-PIN-9: saved latest changed to '$(pin_tfvar image_tag)'"
  grep -q 'image_tag' "$WORK/calls" && fail "GCP-PIN-9: a rerun must not pass image_tag to Terraform"
  grep -q 'v9.9.9' "$WORK/log" && fail "GCP-PIN-9: a rerun must not mention the pin"
else
  cat "$WORK/log" >&2; fail "GCP-PIN-9: rerun exited non-zero"
fi

# GCP-PIN-10: a rerun whose terraform.tfvars has no image_tag line (the
# operator removed it) keeps the file and passes no image_tag either.
sed -i.bak '/^image_tag/d' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
if pin_run; then
  cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "GCP-PIN-10: a rerun rewrote terraform.tfvars"
  grep -q 'image_tag' "$WORK/calls" && fail "GCP-PIN-10: a rerun must not pass image_tag to Terraform"
else
  cat "$WORK/log" >&2; fail "GCP-PIN-10: rerun exited non-zero"
fi

# GCP-PIN-11: a custom repository with an explicit tag writes both as given.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=registry.example/acme/bifrost BIFROST_IMAGE_TAG=ent-7; then
  [[ "$(pin_tfvar image_repository)/$(pin_tfvar image_tag)" == registry.example/acme/bifrost/ent-7 ]] \
    || fail "GCP-PIN-11: wrote '$(pin_tfvar image_repository)' '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "GCP-PIN-11: script exited non-zero"
fi

# GCP-PIN-12: an empty BIFROST_IMAGE_TAG counts as unset; with a custom
# repository that is latest.
pin_reset
if pin_run BIFROST_IMAGE_REPOSITORY=registry.example/acme/bifrost BIFROST_IMAGE_TAG=; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "GCP-PIN-12: empty tag with a custom repository wrote '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "GCP-PIN-12: script exited non-zero"
fi

# GCP-PIN-13: an explicit latest still runs latest for the default image.
pin_reset
if pin_run BIFROST_IMAGE_TAG=latest; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "GCP-PIN-13: explicit latest wrote '$(pin_tfvar image_tag)'"
  grep -qi 'warning.*deploy/image-tag' "$WORK/log" && fail "GCP-PIN-13: an explicit tag must not warn about the pin file"
else
  cat "$WORK/log" >&2; fail "GCP-PIN-13: script exited non-zero"
fi

# GCP-PIN-14: a rerun does not read the pin file: one that holds no usable
# tag draws no warning, since the kept terraform.tfvars decides the image.
pin_reset
pin_run || { cat "$WORK/log" >&2; fail "GCP-PIN-14: first run exited non-zero"; }
for bad in latest v2.6.0-rc1 missing; do
  if [ "$bad" = missing ]; then rm -f "$PIN_FILE"; else printf '%s\n' "$bad" > "$PIN_FILE"; fi
  if pin_run; then
    grep -qi 'deploy/image-tag' "$WORK/log" && fail "GCP-PIN-14 ($bad): a rerun must not warn about deploy/image-tag: $(grep -i 'deploy/image-tag' "$WORK/log")"
    [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "GCP-PIN-14 ($bad): the saved tag changed to '$(pin_tfvar image_tag)'"
  else
    cat "$WORK/log" >&2; fail "GCP-PIN-14 ($bad): rerun exited non-zero"
  fi
done
# GCP-PIN-15: a Terraform state that holds resources with no
# terraform.tfvars next to it is a deployed stack, not a first deploy: the
# shipped tag is not written or shown for it, whether the script goes on or
# stops, and the run warns that terraform.tfvars is missing. A state without
# resources (a destroyed stack) is a first deploy again.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
printf '{\n  "version": 4,\n  "resources": [\n    {"mode": "managed", "type": "random_id", "name": "suffix", "instances": []}\n  ]\n}\n' > "$EXAMPLE/terraform.tfstate"
state_rc=0
pin_run || state_rc=$?
[[ "$(pin_tfvar image_tag)" != v9.9.9 ]] || fail "GCP-PIN-15: the shipped tag was written for a stack that is already deployed"
grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" && fail "GCP-PIN-15: the shipped tag was shown for a stack that is already deployed"
grep -q 'image_tag=v9.9.9\|image_tag = "v9.9.9"' "$WORK/calls" 2>/dev/null && fail "GCP-PIN-15: the shipped tag was passed to Terraform"
grep -qi 'warning: the Terraform state holds a deployed stack but terraform.tfvars is missing' "$WORK/log" || fail "GCP-PIN-15: no warning that terraform.tfvars is missing: $(tail -2 "$WORK/log" | tr '\n' ' ')"
if [ "$state_rc" -eq 0 ]; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "GCP-PIN-15: the run went on with image_tag '$(pin_tfvar image_tag)', expected latest"
fi
# An explicit tag is still used for it.
pin_reset
printf '{\n  "version": 4,\n  "resources": [\n    {"mode": "managed", "type": "random_id", "name": "suffix", "instances": []}\n  ]\n}\n' > "$EXAMPLE/terraform.tfstate"
if pin_run BIFROST_IMAGE_TAG=v2.7.0; then
  [[ "$(pin_tfvar image_tag)" == v2.7.0 ]] || fail "GCP-PIN-15: an explicit tag wrote '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "GCP-PIN-15: the explicit-tag deploy exited non-zero"
fi
grep -qi 'warning: the Terraform state holds' "$WORK/log" && fail "GCP-PIN-15: an explicit tag must not draw the missing tfvars warning"
# A state without resources is a first deploy.
pin_reset
printf '{\n  "version": 4,\n  "resources": []\n}\n' > "$EXAMPLE/terraform.tfstate"
if pin_run; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "GCP-PIN-15: a state without resources must take the shipped tag, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "GCP-PIN-15: a state without resources exited non-zero"
fi
pin_reset
rm -f "$PIN_FILE"

# GCP-PIN-16: the deployed check reads the state through Terraform, so a
# remote backend that holds resources, with no local terraform.tfstate, is a
# deployed stack too. A state Terraform cannot read is not taken as empty:
# the run keeps latest and warns. A remote state without resources is a first
# deploy.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
state_rc=0
pin_run TF_REMOTE_STATE=module.bifrost.random_id.suffix || state_rc=$?
[[ "$(pin_tfvar image_tag)" != v9.9.9 ]] || fail "GCP-PIN-16: the shipped tag was written for a stack deployed on a remote backend"
grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" && fail "GCP-PIN-16: the shipped tag was shown for a stack deployed on a remote backend"
grep -qi 'warning: the Terraform state holds a deployed stack but terraform.tfvars is missing' "$WORK/log" || fail "GCP-PIN-16: no deployed-stack warning for a remote backend: $(tail -2 "$WORK/log" | tr '\n' ' ')"
grep -q '^terraform state pull$' "$WORK/calls" || fail "GCP-PIN-16: the state was not read with terraform state pull"
if [ "$state_rc" -eq 0 ]; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "GCP-PIN-16: a remote deployed stack went on with image_tag '$(pin_tfvar image_tag)', expected latest"
fi
pin_reset
state_rc=0
pin_run TF_STATE_FAIL=1 || state_rc=$?
[[ "$(pin_tfvar image_tag)" != v9.9.9 ]] || fail "GCP-PIN-16: the shipped tag was written when the state could not be read"
grep -q 'maximhq/bifrost:v9.9.9' "$WORK/log" && fail "GCP-PIN-16: the shipped tag was shown when the state could not be read"
grep -qi 'warning: could not read the Terraform state' "$WORK/log" || fail "GCP-PIN-16: no warning for a state that could not be read: $(tail -2 "$WORK/log" | tr '\n' ' ')"
if [ "$state_rc" -eq 0 ]; then
  [[ "$(pin_tfvar image_tag)" == latest ]] || fail "GCP-PIN-16: an unreadable state went on with image_tag '$(pin_tfvar image_tag)', expected latest"
fi
pin_reset
if pin_run TF_REMOTE_STATE=; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "GCP-PIN-16: an empty remote state must take the shipped tag, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "GCP-PIN-16: an empty remote state exited non-zero"
fi
pin_reset
rm -f "$PIN_FILE"

# GCP-PIN-17: a first deploy whose terraform init fails stops before it
# writes terraform.tfvars, so a retry still takes the shipped tag; a failing
# init on a rerun leaves the kept terraform.tfvars as it was.
printf 'v9.9.9\n' > "$PIN_FILE"
pin_reset
pin_run TF_INIT_FAIL=1 && fail "GCP-PIN-17: a failing terraform init must stop the first deploy"
[ ! -f "$EXAMPLE/terraform.tfvars" ] || fail "GCP-PIN-17: terraform.tfvars was written although terraform init failed (image_tag '$(pin_tfvar image_tag)')"
grep -q 'terraform init failed' "$WORK/log" || fail "GCP-PIN-17: no error naming the failed terraform init: $(tail -2 "$WORK/log" | tr '\n' ' ')"
if pin_run; then
  [[ "$(pin_tfvar image_tag)" == v9.9.9 ]] || fail "GCP-PIN-17: the retry after a failed init must take the shipped tag, got '$(pin_tfvar image_tag)'"
else
  cat "$WORK/log" >&2; fail "GCP-PIN-17: the retry after a failed init exited non-zero"
fi
cp "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before"
pin_run TF_INIT_FAIL=1 && fail "GCP-PIN-17: a failing terraform init must stop a rerun"
cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/pin-tfvars.before" || fail "GCP-PIN-17: a rerun whose terraform init failed changed terraform.tfvars"
pin_reset
rm -f "$PIN_FILE"

# GCP-ANON-1: the one-click Cloud Run deploy opts in to unauthenticated
# invocation on purpose (Cloud Run serves HTTPS and Bifrost authenticates its
# callers): the flag is set by the written tfvars or by the example itself,
# and the script names the setting and says why.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run "$WORK/tfbin:$WORK/tools"; then
  if ! grep -Eq '^[[:space:]]*cloud_run_allow_unauthenticated[[:space:]]*=[[:space:]]*true' "$EXAMPLE/terraform.tfvars" \
    && ! grep -Eq '^[[:space:]]*cloud_run_allow_unauthenticated[[:space:]]*=[[:space:]]*true' "$SCRIPT_DIR/../../terraform/examples/gcp-cloud-run-postgres/main.tf"; then
    fail "GCP-ANON-1: neither the written tfvars nor the example sets cloud_run_allow_unauthenticated = true"
  fi
  grep -q 'cloud_run_allow_unauthenticated' "$WORK/log" || fail "GCP-ANON-1: the script must name cloud_run_allow_unauthenticated when it makes the service public"
  grep -q 'HTTPS' "$WORK/log" || fail "GCP-ANON-1: the script must say the public service is served over HTTPS"
  # Unchanged: the Cloud Run URL and the setup token are printed.
  grep -q 'https://run.example' "$WORK/log" || fail "GCP-ANON-1: the Cloud Run URL must still be printed"
  grep -q 'tok-456' "$WORK/log" || fail "GCP-ANON-1: the setup token must still be printed"
else
  cat "$WORK/log" >&2; fail "GCP-ANON-1: script exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# GCP-DIGEST-1: BIFROST_IMAGE_DIGEST pins the image: a new terraform.tfvars
# gets image_digest, and the settings show <repository>@<digest>.
DIGEST="sha256:$(printf 'ab%.0s' $(seq 1 32))"
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
export BIFROST_IMAGE_DIGEST="$DIGEST"
if run "$WORK/tfbin:$WORK/tools"; then
  grep -qxF "image_digest     = \"$DIGEST\"" "$EXAMPLE/terraform.tfvars" || fail "GCP-DIGEST-1: terraform.tfvars lacks image_digest = \"$DIGEST\""
  grep -qF "@$DIGEST" "$WORK/log" || fail "GCP-DIGEST-1: the settings must show the image pinned by digest"
else
  cat "$WORK/log" >&2; fail "GCP-DIGEST-1: script exited non-zero"
fi

# GCP-DIGEST-2: a malformed digest stops the script before it writes
# terraform.tfvars.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
export BIFROST_IMAGE_DIGEST="latest"
if run "$WORK/tfbin:$WORK/tools"; then
  fail "GCP-DIGEST-2: a malformed BIFROST_IMAGE_DIGEST must stop the script"
fi
[ ! -f "$EXAMPLE/terraform.tfvars" ] || fail "GCP-DIGEST-2: terraform.tfvars was written for a malformed digest"
grep -q 'BIFROST_IMAGE_DIGEST must be' "$WORK/log" || fail "GCP-DIGEST-2: the error must name BIFROST_IMAGE_DIGEST; log: $(tr '\n' ' ' < "$WORK/log")"
unset BIFROST_IMAGE_DIGEST

# GCP-DIGEST-3: without a digest the written terraform.tfvars has no
# image_digest, so the tag decides the image.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q 'image_digest' "$EXAMPLE/terraform.tfvars" && fail "GCP-DIGEST-3: terraform.tfvars must not set image_digest without BIFROST_IMAGE_DIGEST"
else
  cat "$WORK/log" >&2; fail "GCP-DIGEST-3: script exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# GCP-TFVARS-VALUE: a name prefix, region, repository or project id that would
# break out of its quotes in terraform.tfvars stops the script before the file
# is written.

rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run "$WORK/tfbin:$WORK/tools" BIFROST_NAME_PREFIX='bad"prefix'; then
  fail "GCP-TFVARS-VALUE (name prefix): a value with a quote must stop the script"
else
  grep -q 'name_prefix' "$WORK/log" || fail "GCP-TFVARS-VALUE (name prefix): the refusal must name name_prefix; log: $(tail -2 "$WORK/log" | tr '\n' ' ')"
  [ ! -e "$EXAMPLE/terraform.tfvars" ] || fail "GCP-TFVARS-VALUE (name prefix): terraform.tfvars was written: $(head -c 300 "$EXAMPLE/terraform.tfvars")"
fi

rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run "$WORK/tfbin:$WORK/tools" BIFROST_IMAGE_REPOSITORY='evil"repo'; then
  fail "GCP-TFVARS-VALUE (repository): a value with a quote must stop the script"
else
  grep -q 'image_repository' "$WORK/log" || fail "GCP-TFVARS-VALUE (repository): the refusal must name image_repository; log: $(tail -2 "$WORK/log" | tr '\n' ' ')"
  [ ! -e "$EXAMPLE/terraform.tfvars" ] || fail "GCP-TFVARS-VALUE (repository): terraform.tfvars was written: $(head -c 300 "$EXAMPLE/terraform.tfvars")"
fi

rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run "$WORK/tfbin:$WORK/tools" GCP_REGION='us-east-1"x'; then
  fail "GCP-TFVARS-VALUE (region): a value with a quote must stop the script"
else
  grep -q 'region' "$WORK/log" || fail "GCP-TFVARS-VALUE (region): the refusal must name region; log: $(tail -2 "$WORK/log" | tr '\n' ' ')"
  [ ! -e "$EXAMPLE/terraform.tfvars" ] || fail "GCP-TFVARS-VALUE (region): terraform.tfvars was written: $(head -c 300 "$EXAMPLE/terraform.tfvars")"
fi

rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run "$WORK/tfbin:$WORK/tools" GOOGLE_CLOUD_PROJECT='bad"project'; then
  fail "GCP-TFVARS-VALUE (project id): a value with a quote must stop the script"
else
  grep -q 'project_id' "$WORK/log" || fail "GCP-TFVARS-VALUE (project id): the refusal must name project_id; log: $(tail -2 "$WORK/log" | tr '\n' ' ')"
  [ ! -e "$EXAMPLE/terraform.tfvars" ] || fail "GCP-TFVARS-VALUE (project id): terraform.tfvars was written: $(head -c 300 "$EXAMPLE/terraform.tfvars")"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# GCP-TFVARS-TAG: an image tag from BIFROST_IMAGE_TAG outside OCI tag syntax
# stops the script before terraform.tfvars is written; a valid custom tag is
# written as given.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run "$WORK/tfbin:$WORK/tools" BIFROST_IMAGE_TAG='v1"x'; then
  fail "GCP-TFVARS-TAG: an image tag with a quote must stop the script"
else
  grep -q 'image_tag' "$WORK/log" || fail "GCP-TFVARS-TAG: the refusal must name image_tag; log: $(tail -2 "$WORK/log" | tr '\n' ' ')"
  [ ! -e "$EXAMPLE/terraform.tfvars" ] || fail "GCP-TFVARS-TAG: terraform.tfvars was written: $(head -c 300 "$EXAMPLE/terraform.tfvars")"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run "$WORK/tfbin:$WORK/tools" BIFROST_IMAGE_TAG=my_build-1.2.3; then
  grep -q '^image_tag *= *"my_build-1.2.3"' "$EXAMPLE/terraform.tfvars" \
    || fail "GCP-TFVARS-TAG: a valid custom tag must be written as given: $(grep image_tag "$EXAMPLE/terraform.tfvars")"
else
  cat "$WORK/log" >&2; fail "GCP-TFVARS-TAG: a valid custom tag must not stop the script"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# GCP-ANON-2: a kept terraform.tfvars that turns anonymous access off is
# reported as such; the closing text does not call the URL public.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
run "$WORK/tfbin:$WORK/tools" >/dev/null 2>&1 || true
sed -i.bak 's/^cloud_run_allow_unauthenticated *= *true/cloud_run_allow_unauthenticated = false/' "$EXAMPLE/terraform.tfvars" && rm -f "$EXAMPLE/terraform.tfvars.bak"
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q 'The URL is public' "$WORK/log" && fail "GCP-ANON-2: the closing text calls the URL public while terraform.tfvars turns anonymous access off"
  grep -q 'cloud_run_invoker_members' "$WORK/log" || fail "GCP-ANON-2: the closing text must say only invokers reach the URL; log: $(tail -8 "$WORK/log" | tr '\n' ' ')"
else
  cat "$WORK/log" >&2; fail "GCP-ANON-2: script exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# GCP-ANON-3: a cloud_run_allow_unauthenticated = false inside a /* */ block
# comment is not read, as Terraform does not read it, so the closing text
# still calls the URL public and names the setting that turns it off.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
run "$WORK/tfbin:$WORK/tools" >/dev/null 2>&1 || true
printf '/*\ncloud_run_allow_unauthenticated = false\n*/\n' >> "$EXAMPLE/terraform.tfvars"
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q 'The URL is public' "$WORK/log" || fail "GCP-ANON-3: a block-commented setting must not change the closing text; log: $(tail -8 "$WORK/log" | tr '\n' ' ')"
  grep -q '^cloud_run_allow_unauthenticated = false in ' "$WORK/log" || fail "GCP-ANON-3: the closing text must name cloud_run_allow_unauthenticated = false as the way to turn anonymous access off; log: $(tail -8 "$WORK/log" | tr '\n' ' ')"
else
  cat "$WORK/log" >&2; fail "GCP-ANON-3: script exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# GCP-IMG-3: a digest that comes only from TF_VAR_image_digest is shown, since
# Terraform applies it, and is never written to the new terraform.tfvars; a
# rerun without it shows no digest.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
env_digest="sha256:$(printf 'ef%.0s' $(seq 1 32))"
if run "$WORK/tfbin:$WORK/tools" TF_VAR_image_digest="$env_digest"; then
  grep -q 'image_digest' "$EXAMPLE/terraform.tfvars" && fail "GCP-IMG-3: TF_VAR_image_digest must not be written to terraform.tfvars"
  grep -q "Image: .*@$env_digest" "$WORK/log" || fail "GCP-IMG-3: the settings must show the digest Terraform takes from TF_VAR_image_digest; log: $(grep 'Image:' "$WORK/log")"
else
  cat "$WORK/log" >&2; fail "GCP-IMG-3: first run exited non-zero"
fi
if run "$WORK/tfbin:$WORK/tools"; then
  grep -q "$env_digest" "$WORK/log" && fail "GCP-IMG-3: a rerun without the variable must not show its digest"
else
  cat "$WORK/log" >&2; fail "GCP-IMG-3: rerun exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

# GCP-DIGEST-RERUN: a rerun keeps terraform.tfvars, which decides the image, so
# an inherited malformed BIFROST_IMAGE_DIGEST is not read and does not stop it;
# a new deployment still refuses it.
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"
if run "$WORK/tfbin:$WORK/tools"; then
  cp "$EXAMPLE/terraform.tfvars" "$WORK/rerun-kept.tfvars"
  if BIFROST_IMAGE_DIGEST=latest run "$WORK/tfbin:$WORK/tools"; then
    cmp -s "$EXAMPLE/terraform.tfvars" "$WORK/rerun-kept.tfvars" || fail "GCP-DIGEST-RERUN: the rerun must keep terraform.tfvars as it was"
  else
    fail "GCP-DIGEST-RERUN: a rerun with a kept terraform.tfvars must ignore BIFROST_IMAGE_DIGEST; log: $(tr '\n' ' ' < "$WORK/log" | cut -c1-400)"
  fi
else
  cat "$WORK/log" >&2; fail "GCP-DIGEST-RERUN: first run exited non-zero"
fi
rm -f "$EXAMPLE/terraform.tfvars" "$EXAMPLE/terraform.tfstate"

if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: deploy/gcp/deploy.sh"
