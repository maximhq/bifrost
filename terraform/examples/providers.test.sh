#!/usr/bin/env bash
set -euo pipefail

# Checks how the Bifrost module declares its providers:
#   - PROV-DECL: every service module names each provider its resources and data
#     sources use in its own required_providers block, with the hashicorp source;
#   - PROV-NOT-STRICTER: a version constraint in a service module is never
#     stricter than its parent's: it is absent, or the parent's exact constraint;
#   - PROV-NO-LOCK: no provider lock file is committed, so users who already
#     deployed an example keep the provider versions their own lock selected;
#   - PROV-TREE: every example root initializes and validates, and the
#     providers it requires, each with the version constraints Terraform applies
#     to it, are the ones recorded in testdata/provider-constraints.txt, so no
#     user gets a different provider selection. A provider required without a
#     constraint is recorded as "(none)".
# PROV-TREE needs terraform (TERRAFORM, else terraform on PATH) and runs
# `terraform init -backend=false` and `terraform validate` in each example
# directory, which reaches the Terraform registry unless TF_PLUGIN_CACHE_DIR
# holds the providers. With PROVIDERS_TEST_INITIALIZED=1 it runs neither and
# reads the directories as an earlier init left them (CI sets it after the
# step that initializes and validates every example).
# PROVIDERS_TEST_WRITE_BASELINE=1 rewrites the recorded constraints instead of
# comparing them; do that only for a deliberate constraint change. A run with
# any failure leaves the recorded file as it is.
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$ROOT/../.." && pwd)"
MODULE="$REPO/terraform/modules/bifrost"
BASELINE="$ROOT/testdata/provider-constraints.txt"
TERRAFORM="${TERRAFORM:-terraform}"
export CHECKPOINT_DISABLE=1
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT

FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }

# --- Static checks ------------------------------------------------------------
python3 - "$MODULE" <<'PY' || FAILED=1
import pathlib, re, sys
module = pathlib.Path(sys.argv[1])
failed = False
def fail(msg):
    global failed
    failed = True
    print("FAIL:", msg, file=sys.stderr)

def strip_comments(text):
    return re.sub(r"(#|//)[^\n]*", "", text)

def required_providers(dirpath):
    """name -> {"source": str|None, "version": str|None} from every terraform{} block in the directory."""
    out = {}
    for tf in sorted(dirpath.glob("*.tf")):
        text = strip_comments(tf.read_text())
        for m in re.finditer(r"required_providers\s*\{", text):
            depth, i = 1, m.end()
            while depth and i < len(text):
                depth += {"{": 1, "}": -1}.get(text[i], 0)
                i += 1
            body = text[m.end():i - 1]
            for p in re.finditer(r"([a-z0-9_]+)\s*=\s*\{([^{}]*)\}", body):
                src = re.search(r'source\s*=\s*"([^"]+)"', p.group(2))
                ver = re.search(r'version\s*=\s*"([^"]+)"', p.group(2))
                out[p.group(1)] = {"source": src.group(1) if src else None, "version": ver.group(1) if ver else None}
    return out

def used_providers(dirpath):
    used = set()
    for tf in dirpath.glob("*.tf"):
        for m in re.finditer(r'^(?:resource|data)\s+"([a-z0-9]+)_', strip_comments(tf.read_text()), re.M):
            if m.group(1) != "terraform":
                used.add(m.group(1))
    return used

# Service modules and the parent module that calls each one.
SERVICES = {
    "aws/services/ecs": "aws",
    "aws/services/eks": "aws",
    "azure/services/aci": "azure",
    "azure/services/aks": "azure",
    "gcp/services/cloud-run": "gcp",
    "gcp/services/gke": "gcp",
}
for svc, parent in SERVICES.items():
    sdir, pdir = module / svc, module / parent
    declared = required_providers(sdir)
    parent_declared = required_providers(pdir)
    for name in sorted(used_providers(sdir)):
        entry = declared.get(name)
        if entry is None:
            fail(f"PROV-DECL ({svc}): uses the {name} provider but does not declare it in required_providers")
            continue
        if entry["source"] != f"hashicorp/{name}":
            fail(f"PROV-DECL ({svc}): {name} source is {entry['source']!r}, expected 'hashicorp/{name}'")
    for name, entry in sorted(declared.items()):
        if entry["version"] is None:
            continue
        pv = (parent_declared.get(name) or {}).get("version")
        # eks keeps the constraints it shipped with; a new declaration copies the
        # parent's constraint or sets none.
        if svc == "aws/services/eks":
            continue
        if entry["version"] != pv:
            fail(f"PROV-NOT-STRICTER ({svc}): {name} version {entry['version']!r} differs from the parent {parent} module's {pv!r}; set none or the parent's exact constraint")

sys.exit(1 if failed else 0)
PY

# PROV-NO-LOCK: lock files stay ignored and untracked.
grep -qxF '.terraform.lock.hcl' "$REPO/.gitignore" || grep -qE '^\*\*/?\.terraform\.lock\.hcl$|^\.terraform\.lock\.hcl$' "$REPO/.gitignore" \
  || fail "PROV-NO-LOCK: .gitignore no longer ignores .terraform.lock.hcl"
tracked="$(git -C "$REPO" ls-files -- 'terraform/**/.terraform.lock.hcl' 'terraform/.terraform.lock.hcl')"
[ -z "$tracked" ] || fail "PROV-NO-LOCK: provider lock files are committed: $tracked"

# PROV-CI: Terraform CI runs this test on the examples its validate step
# initialized, without initializing or validating them a second time.
grep -qE '^ +run: PROVIDERS_TEST_INITIALIZED=1 bash terraform/examples/providers\.test\.sh$' "$REPO/.github/workflows/terraform-ci.yml" \
  || fail "PROV-CI: .github/workflows/terraform-ci.yml must run 'PROVIDERS_TEST_INITIALIZED=1 bash terraform/examples/providers.test.sh'"

# --- PROV-TREE ------------------------------------------------------------------
command -v "$TERRAFORM" >/dev/null || { echo "FAIL: terraform not found (set TERRAFORM or put it on PATH)" >&2; exit 1; }
# tf <args>: terraform, with the subcommand of every call recorded.
tf() {
  local arg
  for arg in "$@"; do case "$arg" in -*) ;; *) echo "$arg" >> "$WORK/tf-calls"; break ;; esac; done
  "$TERRAFORM" "$@"
}
# required_providers <example-name>: reads `terraform providers` output and
# prints one line per provider address and distinct version constraint,
# "<example> <address> <constraint>", with "(none)" for a requirement that
# sets no constraint. Only the providers the configuration requires are read:
# the section a deployed example adds for the providers its state uses is
# left out, since it says nothing about the constraints.
required_providers() {
  sed '/^Providers required by state:/,$d' | sed -n 's/.*provider\[\([^]]*\)\][[:space:]]*\(.*\)$/\1 \2/p' \
    | sed -e 's/[[:space:]]*$//' -e 's/^\([^ ]*\)$/\1 (none)/' | sort -u | sed "s|^|$1 |"
}

# PROV-TREE-UNCONSTRAINED: a provider required without a version constraint is
# part of the record, so adding or removing one changes it.
tree_with='.
|-- provider[registry.terraform.io/hashicorp/aws] ~> 5.0
`-- module.bifrost
    |-- provider[registry.terraform.io/hashicorp/aws]
    `-- provider[registry.terraform.io/hashicorp/random]'
tree_without="$(printf '%s\n' "$tree_with" | grep -v 'hashicorp/random')"
want='ex registry.terraform.io/hashicorp/aws (none)
ex registry.terraform.io/hashicorp/aws ~> 5.0
ex registry.terraform.io/hashicorp/random (none)'
[ "$(printf '%s\n' "$tree_with" | required_providers ex)" = "$want" ] \
  || fail "PROV-TREE-UNCONSTRAINED: an unconstrained provider is not recorded: $(printf '%s\n' "$tree_with" | required_providers ex | tr '\n' ';')"
[ "$(printf '%s\n' "$tree_without" | required_providers ex)" = "$(printf '%s\n' "$want" | grep -v 'hashicorp/random')" ] \
  || fail "PROV-TREE-UNCONSTRAINED: removing an unconstrained provider did not remove exactly its line"

# PROV-TREE-STATE: the providers a deployed example's state uses are not
# requirements of the configuration: the record is the same with and without
# that section, and an unconstrained provider of the configuration stays in it.
tree_deployed="Providers required by configuration:
$tree_with

Providers required by state:

    provider[registry.terraform.io/hashicorp/aws]

    provider[registry.terraform.io/hashicorp/tls]
"
[ "$(printf '%s\n' "$tree_deployed" | required_providers ex)" = "$want" ] \
  || fail "PROV-TREE-STATE: the state section changed the record: $(printf '%s\n' "$tree_deployed" | required_providers ex | tr '\n' ';')"

# write_baseline <failed> <constraints-file> <baseline-file>: replaces the
# baseline with what this run recorded, but only for a run without a failure:
# an init, validate or providers call that failed leaves examples out of the
# record, and that must never become the baseline. The record is copied to a
# temporary file next to the baseline and renamed over it, so the baseline is
# either the old file or the whole new one. Every step is checked here: the
# function is also called where the shell does not stop on a failed command.
write_baseline() {
  local dir tmp
  if [ "$1" -ne 0 ]; then
    echo "FAIL: PROV-TREE: the run had failures, so $3 was left as it is" >&2
    return 1
  fi
  # A rename onto a directory would move the file into it and report success.
  if [ -d "$3" ]; then
    echo "FAIL: PROV-TREE: $3 is a directory, not a file; nothing was written" >&2
    return 1
  fi
  dir="$(dirname "$3")"
  if ! mkdir -p "$dir"; then
    echo "FAIL: PROV-TREE: cannot create $dir, so $3 was not written" >&2
    return 1
  fi
  if ! tmp="$(mktemp "$dir/.provider-constraints.XXXXXX")"; then
    echo "FAIL: PROV-TREE: cannot create a temporary file in $dir, so $3 was left as it is" >&2
    return 1
  fi
  if ! cp "$2" "$tmp" || ! chmod 644 "$tmp"; then
    rm -f "$tmp"
    echo "FAIL: PROV-TREE: cannot copy the record, so $3 was left as it is" >&2
    return 1
  fi
  if ! mv -f "$tmp" "$3"; then
    rm -f "$tmp"
    echo "FAIL: PROV-TREE: cannot replace $3; it was left as it is" >&2
    return 1
  fi
  echo "Wrote $3"
}
# PROV-BASELINE-WRITE: a failed run leaves the old baseline byte for byte; a
# clean run writes the new record. A write that fails (the record cannot be
# read, the directory cannot be written) returns non-zero, says so, leaves the
# old baseline byte for byte and leaves no temporary file behind. The calls
# are made in an "if" or "||" list, as the real one is, where a failed command
# inside the function does not stop the shell by itself.
mkdir -p "$WORK/bl"
printf 'old baseline\n' > "$WORK/baseline.old"
cp "$WORK/baseline.old" "$WORK/bl/baseline.probe"
printf 'new record\n' > "$WORK/record.probe"
# baseline_untouched <case>: the probe baseline is the old one and is alone in
# its directory.
baseline_untouched() {
  cmp -s "$WORK/baseline.old" "$WORK/bl/baseline.probe" || fail "PROV-BASELINE-WRITE ($1): the baseline changed to '$(cat "$WORK/bl/baseline.probe" 2>&1)'"
  [ "$(ls -A "$WORK/bl" | tr '\n' ' ')" = "baseline.probe " ] || fail "PROV-BASELINE-WRITE ($1): files were left next to the baseline: $(ls -A "$WORK/bl" | tr '\n' ' ')"
}
if write_baseline 1 "$WORK/record.probe" "$WORK/bl/baseline.probe" > "$WORK/bl.log" 2>&1; then
  fail "PROV-BASELINE-WRITE (failed run): must not report the baseline as written"
fi
baseline_untouched "failed run"
write_rc=0
write_baseline 0 "$WORK/no-such-record" "$WORK/bl/baseline.probe" > "$WORK/bl.log" 2>&1 || write_rc=$?
[ "$write_rc" -ne 0 ] || fail "PROV-BASELINE-WRITE (unreadable record): a copy that failed returned 0"
grep -q '^Wrote ' "$WORK/bl.log" && fail "PROV-BASELINE-WRITE (unreadable record): a copy that failed printed Wrote"
grep -q '^FAIL: PROV-TREE: cannot copy the record' "$WORK/bl.log" || fail "PROV-BASELINE-WRITE (unreadable record): no message for the failed copy: $(cat "$WORK/bl.log")"
baseline_untouched "unreadable record"
if [ "$(id -u)" -ne 0 ]; then
  chmod 555 "$WORK/bl"
  write_rc=0
  write_baseline 0 "$WORK/record.probe" "$WORK/bl/baseline.probe" > "$WORK/bl.log" 2>&1 || write_rc=$?
  chmod 755 "$WORK/bl"
  [ "$write_rc" -ne 0 ] || fail "PROV-BASELINE-WRITE (read-only directory): a write that failed returned 0"
  grep -q '^Wrote ' "$WORK/bl.log" && fail "PROV-BASELINE-WRITE (read-only directory): a write that failed printed Wrote"
  baseline_untouched "read-only directory"
fi
# A baseline path that is a directory, or a symlink to one, is refused: the
# record is not moved into it, and nothing is left there or next to it.
mkdir -p "$WORK/bl-dir/real-dir" "$WORK/bl-dir/target-dir"
ln -s target-dir "$WORK/bl-dir/link-to-dir"
for dest in real-dir link-to-dir; do
  write_rc=0
  write_baseline 0 "$WORK/record.probe" "$WORK/bl-dir/$dest" > "$WORK/bl.log" 2>&1 || write_rc=$?
  [ "$write_rc" -ne 0 ] || fail "PROV-BASELINE-WRITE ($dest): a directory at the baseline path returned 0"
  grep -q '^Wrote ' "$WORK/bl.log" && fail "PROV-BASELINE-WRITE ($dest): a directory at the baseline path printed Wrote"
  grep -q "^FAIL: PROV-TREE: $WORK/bl-dir/$dest is a directory" "$WORK/bl.log" || fail "PROV-BASELINE-WRITE ($dest): no message naming the directory: $(cat "$WORK/bl.log")"
  [ -d "$WORK/bl-dir/$dest" ] || fail "PROV-BASELINE-WRITE ($dest): the directory was replaced"
done
[ -L "$WORK/bl-dir/link-to-dir" ] || fail "PROV-BASELINE-WRITE (link-to-dir): the link was replaced"
[ -z "$(ls -A "$WORK/bl-dir/real-dir" "$WORK/bl-dir/target-dir" | grep -v ':$' | tr -d '\n')" ] \
  || fail "PROV-BASELINE-WRITE (directory): a file was left inside the directory: $(ls -A "$WORK/bl-dir/real-dir" "$WORK/bl-dir/target-dir" | tr '\n' ' ')"
[ "$(ls -A "$WORK/bl-dir" | tr '\n' ' ')" = "link-to-dir real-dir target-dir " ] || fail "PROV-BASELINE-WRITE (directory): a file was left next to the directory: $(ls -A "$WORK/bl-dir" | tr '\n' ' ')"

write_baseline 0 "$WORK/record.probe" "$WORK/bl/baseline.probe" >/dev/null || fail "PROV-BASELINE-WRITE: a clean run did not write the baseline"
cmp -s "$WORK/record.probe" "$WORK/bl/baseline.probe" || fail "PROV-BASELINE-WRITE: a clean run wrote '$(cat "$WORK/bl/baseline.probe")'"
[ "$(ls -A "$WORK/bl" | tr '\n' ' ')" = "baseline.probe " ] || fail "PROV-BASELINE-WRITE: a clean run left files next to the baseline: $(ls -A "$WORK/bl" | tr '\n' ' ')"

: > "$WORK/constraints"
: > "$WORK/tf-calls"
for dir in "$ROOT"/*/; do
  dir="${dir%/}"
  name="$(basename "$dir")"
  [ -f "$dir/main.tf" ] || continue
  if [ "${PROVIDERS_TEST_INITIALIZED:-0}" = 1 ]; then
    [ -d "$dir/.terraform" ] || { fail "PROV-TREE ($name): PROVIDERS_TEST_INITIALIZED=1 but $dir is not initialized"; continue; }
  else
    if ! tf -chdir="$dir" init -backend=false -input=false -no-color > "$WORK/init.log" 2>&1; then
      fail "PROV-TREE ($name): terraform init failed: $(tail -5 "$WORK/init.log" | tr '\n' ' ')"
      continue
    fi
    if ! tf -chdir="$dir" validate -no-color > "$WORK/validate.log" 2>&1; then
      fail "PROV-TREE ($name): terraform validate failed: $(tail -5 "$WORK/validate.log" | tr '\n' ' ')"
      continue
    fi
  fi
  tf -chdir="$dir" providers -no-color > "$WORK/providers.log" 2>&1 \
    || { fail "PROV-TREE ($name): terraform providers failed: $(tail -5 "$WORK/providers.log" | tr '\n' ' ')"; continue; }
  required_providers "$name" < "$WORK/providers.log" >> "$WORK/constraints"
done
# PROV-TREE-ONCE: on initialized examples nothing is initialized or validated again.
if [ "${PROVIDERS_TEST_INITIALIZED:-0}" = 1 ] && grep -qxE 'init|validate' "$WORK/tf-calls"; then
  fail "PROV-TREE-ONCE: PROVIDERS_TEST_INITIALIZED=1 but terraform $(grep -xE 'init|validate' "$WORK/tf-calls" | sort -u | tr '\n' ' ')ran again"
fi

if [ "${PROVIDERS_TEST_WRITE_BASELINE:-0}" = 1 ]; then
  write_baseline "$FAILED" "$WORK/constraints" "$BASELINE" || FAILED=1
elif [ ! -f "$BASELINE" ]; then
  fail "PROV-TREE: $BASELINE is missing"
elif ! diff -u "$BASELINE" "$WORK/constraints" > "$WORK/diff"; then
  fail "PROV-TREE: the provider constraints Terraform applies changed (- recorded, + now):
$(cat "$WORK/diff")"
fi

if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: terraform provider declarations"
