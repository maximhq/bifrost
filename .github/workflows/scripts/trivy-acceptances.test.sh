#!/usr/bin/env bash
set -euo pipefail

# Checks the written acceptances of the Terraform and deploy misconfiguration
# findings against the pinned trivy release, offline:
#   - every accepted finding is absent from the scan of the example roots and
#     deploy/ (the acceptance is in place and the scanner honors it), and the
#     scan of an accepted root reports no other critical or high finding;
#   - the same problem in a caller that carries no acceptance is still reported
#     (the acceptance is no wider than the place it was written for);
#   - findings accepted for one caller only stay reported and must equal the
#     lines terraform/trivy-accepted-findings.txt holds for that caller, so a
#     second problem under the same rule in that caller is not accepted with it;
#   - a scan that evaluated nothing, or a scanner error, fails the case instead
#     of passing it.
#
# Cases live in testdata/trivy-acceptances/cases-*.sh, one file per area. Each
# defines functions named case_<name>; this script sources every case file (or
# only the ones named as arguments) and runs every case_ function it finds.
#
# Usage: TRIVY=/path/to/trivy trivy-acceptances.test.sh [cases-<area>.sh ...]
#        TRIVY=/path/to/trivy trivy-acceptances.test.sh --root <scan root>
#   --root <scan root>  scan one root (a directory relative to the repository
#                    root) and compare the scan with the lines the acceptance
#                    list holds for it. Exit 0: the scan reports exactly the
#                    listed findings (none when the list has no line for the
#                    root). Exit 1: an unlisted finding or a stale line, named
#                    on stdout. Exit 2: the check could not be made (scanner
#                    error, a scan that evaluated nothing, an unreadable or
#                    malformed list, an unreadable source file). This is the
#                    command a scanner gate calls for each listed root.
#   TRIVY_ACCEPTED_LIST  optional: the acceptance list (default:
#                    terraform/trivy-accepted-findings.txt)
#   TRIVY            required: the trivy binary (pinned release, 0.77.0)
#   TRIVY_CACHE_DIR  optional: trivy cache directory; a temporary one is used
#                    when unset. The scan needs no vulnerability database: the
#                    misconfiguration checks embedded in the binary are used
#                    (--skip-check-update), so no network access is needed.
# Exit codes: 0 every case passed, 1 a case failed, 2 usage or setup error.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
TESTDATA="$SCRIPT_DIR/testdata/trivy-acceptances"
ACCEPTED_LIST="${TRIVY_ACCEPTED_LIST:-$ROOT/terraform/trivy-accepted-findings.txt}"

if [[ -z "${TRIVY:-}" ]]; then
  echo "ERROR: set TRIVY to the pinned trivy binary" >&2
  exit 2
fi
if [[ ! -x "$TRIVY" ]]; then
  echo "ERROR: TRIVY=$TRIVY is not an executable file" >&2
  exit 2
fi

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT
CACHE_DIR="${TRIVY_CACHE_DIR:-$WORK/cache}"
mkdir -p "$CACHE_DIR" "$WORK/home"

FAILED=0
CASE_FAILED=0

# fail records a failed expectation of the running case.
fail() {
  echo "  FAIL: $*" >&2
  CASE_FAILED=1
}

# scan <name> <target> [extra trivy args...] runs the pinned trivy config scan
# of <target> (relative to the repository root, or absolute) and stores the
# JSON report as $WORK/<name>.json. A scanner error fails the case and leaves
# no report, so expectations on it fail too.
scan() {
  local name=$1 target=$2
  shift 2
  local log="$WORK/$name.log"
  if ! (cd "$ROOT" && env -i HOME="$WORK/home" PATH=/usr/bin:/bin \
    TRIVY_CACHE_DIR="$CACHE_DIR" TRIVY_SKIP_VERSION_CHECK=true TRIVY_DISABLE_TELEMETRY=true \
    "$TRIVY" config --skip-check-update --quiet --severity CRITICAL,HIGH \
    --format json --output "$WORK/$name.json" "$@" "$target") >"$log" 2>&1; then
    fail "scanner error on $target (not a finding): $(tail -3 "$log" | tr '\n' ' ')"
    rm -f "$WORK/$name.json"
    return 0
  fi
  local evaluated
  evaluated=$(python3 -I - "$WORK/$name.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
n = 0
for r in d.get("Results") or []:
    s = r.get("MisconfSummary") or {}
    n += s.get("Successes", 0) + s.get("Failures", 0)
print(n)
PY
)
  if [[ "$evaluated" -eq 0 ]]; then
    fail "scan of $target evaluated no checks; an empty scan proves nothing"
    rm -f "$WORK/$name.json"
  fi
}

# findings <name> prints one line per critical or high finding of a stored
# report: "<target file>\t<ID>".
findings() {
  local report="$WORK/$1.json"
  [[ -f "$report" ]] || return 0
  python3 -I - "$report" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
for r in d.get("Results") or []:
    for m in r.get("Misconfigurations") or []:
        print(f"{r['Target']}\t{m['ID']}")
PY
}

# expect_present <name> <ID> <file suffix> fails unless the report holds a
# finding <ID> in a file whose path ends with <file suffix>.
expect_present() {
  local name=$1 id=$2 file=$3
  if [[ ! -f "$WORK/$name.json" ]]; then
    fail "$name: no report, cannot find $id in $file"
    return 0
  fi
  if ! findings "$name" | awk -F'\t' -v id="$id" -v f="$file" '$2 == id && substr($1, length($1) - length(f) + 1) == f { found = 1 } END { exit !found }'; then
    fail "$name: expected $id in $file to be reported, it was not"
  fi
}

# expect_absent <name> <ID> <file suffix> fails if the report holds a finding
# <ID> in a file whose path ends with <file suffix>, or if there is no report.
expect_absent() {
  local name=$1 id=$2 file=$3
  if [[ ! -f "$WORK/$name.json" ]]; then
    fail "$name: no report, cannot show $id in $file is accepted"
    return 0
  fi
  if findings "$name" | awk -F'\t' -v id="$id" -v f="$file" '$2 == id && substr($1, length($1) - length(f) + 1) == f { found = 1 } END { exit !found }'; then
    fail "$name: $id in $file is still reported; it needs its written acceptance"
  fi
}

# expect_no_other_findings <name> [ID...] fails if the report holds a critical
# or high finding whose ID is not one of the listed IDs, in any file, or if
# there is no report. An "accepted" case ends with it, so the case cannot pass
# by looking for its findings under a file name the scan no longer reports.
expect_no_other_findings() {
  local name=$1
  shift
  if [[ ! -f "$WORK/$name.json" ]]; then
    fail "$name: no report, cannot show the scan is free of other findings"
    return 0
  fi
  local id file allowed known
  while IFS=$'\t' read -r file id; do
    [[ -n "$id" ]] || continue
    known=0
    for allowed in "$@"; do
      if [[ "$id" == "$allowed" ]]; then
        known=1
      fi
    done
    if [[ $known -eq 0 ]]; then
      fail "$name: $id in $file is reported and no acceptance covers it"
    fi
  done < <(findings "$name")
}

# compare_with_accepted <name> <scanned dir> <scan root> compares the stored
# report of a scan of <scanned dir> (absolute, or relative to the repository
# root) with the lines $ACCEPTED_LIST holds for <scan root>. It prints one
# line per difference: "unlisted <ID> <file> <resource>" for a reported finding
# no line matches, and "stale <ID> <file> <resource> <argument>" for a line no
# finding matches. A finding matches a line when the ID is equal, the file
# ends with the line's file, the line's resource is one of the blocks the
# finding sits in, and the innermost block the finding points at sets the
# line's argument to the line's value (the NSG rule's own name, or the vault
# ACL's default_action); the same text in a description or a comment does not
# count. Each line matches one finding at most.
# Returns 0 when there is no difference, 1 when there is one, and 2 when the
# comparison could not be made: the report, the list or a source file is
# missing or unreadable, or a list line is malformed. Errors go to stderr.
compare_with_accepted() {
  local name=$1 dir=$2 root_key=$3
  (cd "$ROOT" && python3 -I - "$WORK/$name.json" "$dir" "$root_key" "$ACCEPTED_LIST") <<'PY'
import json
import os
import re
import sys

report, scanned, root_key, accepted_file = sys.argv[1:5]


def stop(message):
    """Ends the comparison as failed to run."""
    print(f"ERROR: {message}", file=sys.stderr)
    sys.exit(2)


def read_lines(path, what):
    """Returns the lines of a text file, or stops."""
    try:
        with open(path) as handle:
            return handle.read().splitlines()
    except OSError as err:
        stop(f"cannot read {what} {path}: {err}")


def arguments(block_lines):
    """Returns the arguments a block sets itself (not its nested blocks), as
    (name, value text) pairs with comments removed and spacing normalized."""
    found, depth = [], 0
    for line in block_lines:
        code = re.sub(r"\s+(#|//).*$", "", line).strip()
        if code.startswith("#") or code.startswith("//"):
            continue
        m = re.match(r"([A-Za-z_][A-Za-z0-9_-]*)\s*=\s*(.+)$", code)
        if m and depth == 1:
            found.append((m.group(1), " ".join(m.group(2).split())))
        depth += code.count("{") - code.count("}")
    return found


accepted = []
for number, raw in enumerate(read_lines(accepted_file, "the acceptance list"), 1):
    line = raw.strip()
    if not line or line.startswith("#"):
        continue
    parts = [p.strip() for p in line.split(" | ")]
    m = re.match(r"([A-Za-z_][A-Za-z0-9_-]*)\s*=\s*(.+)$", parts[4]) if len(parts) == 6 else None
    if not m or not all(parts):
        stop(f"{accepted_file}:{number}: expected '<scan root> | <ID> | <file> | <resource> | <argument> = <value> | <reason>'")
    if parts[0] == root_key:
        accepted.append({"id": parts[1], "file": parts[2], "resource": parts[3], "argument": (m.group(1), " ".join(m.group(2).split())), "text": parts[4], "used": False})

try:
    with open(report) as handle:
        results = json.load(handle).get("Results") or []
except (OSError, ValueError) as err:
    stop(f"cannot read the scan report {report}: {err}")

differences = []
for result in results:
    for finding in result.get("Misconfigurations") or []:
        cause = finding.get("CauseMetadata") or {}
        occurrences = cause.get("Occurrences") or []
        resources = [o.get("Resource") for o in occurrences] + [cause.get("Resource")]
        candidates = [e for e in accepted if not e["used"] and e["id"] == finding["ID"] and result["Target"].endswith(e["file"]) and e["resource"] in resources]
        set_here = []
        if candidates:
            if not occurrences:
                stop(f"{finding['ID']} in {result['Target']} names no block, so it cannot be compared with the list")
            inner = occurrences[0]
            path = os.path.normpath(os.path.join(scanned, inner.get("Filename", "")))
            lines = read_lines(path, "the source file")
            set_here = arguments(lines[inner["Location"]["StartLine"] - 1 : inner["Location"]["EndLine"]])
        match = next((e for e in candidates if e["argument"] in set_here), None)
        if match:
            match["used"] = True
        else:
            named = [r for r in resources if r and not r.startswith("module.")]
            differences.append(f"unlisted {finding['ID']} {result['Target']} {named[-1] if named else cause.get('Resource')}")

for entry in accepted:
    if not entry["used"]:
        differences.append(f"stale {entry['id']} {entry['file']} {entry['resource']} {entry['text']}")
for difference in differences:
    print(difference)
sys.exit(1 if differences else 0)
PY
}

# expect_only_accepted <name> <scan root> fails unless the report of a scan of
# <scan root> holds exactly the findings $ACCEPTED_LIST lists for it: no other
# critical or high finding, and no line without its finding. A comparison that
# could not be made fails the case too.
expect_only_accepted() {
  local name=$1 root_key=$2
  if [[ ! -f "$WORK/$name.json" ]]; then
    fail "$name: no report, cannot compare it with the accepted findings"
    return 0
  fi
  local differences status=0 difference
  differences=$(compare_with_accepted "$name" "$root_key" "$root_key" 2>"$WORK/$name.compare.err") || status=$?
  if [[ $status -ne 0 && $status -ne 1 ]]; then
    fail "$name: the comparison with $ACCEPTED_LIST could not be made (exit $status): $(tail -2 "$WORK/$name.compare.err" | tr '\n' ' ')"
    return 0
  fi
  if [[ $status -eq 1 && -z "$differences" ]]; then
    fail "$name: the comparison reported a difference without naming it"
  fi
  while IFS= read -r difference; do
    [[ -n "$difference" ]] || continue
    case "$difference" in
      unlisted*) fail "$name: ${difference#unlisted } is reported and $ACCEPTED_LIST does not list it for $root_key" ;;
      stale*) fail "$name: $ACCEPTED_LIST lists ${difference#stale } for $root_key, but the scan does not report it" ;;
      *) fail "$name: $difference" ;;
    esac
  done <<<"$differences"
}

# listed_roots prints the distinct scan roots $ACCEPTED_LIST names, one per
# line. It returns 2 when the list cannot be read.
listed_roots() {
  if [[ ! -r "$ACCEPTED_LIST" ]]; then
    echo "ERROR: cannot read the acceptance list $ACCEPTED_LIST" >&2
    return 2
  fi
  awk -F' [|] ' '!/^[[:space:]]*(#|$)/ { print $1 }' "$ACCEPTED_LIST" | sed 's/^[[:space:]]*//; s/[[:space:]]*$//' | sort -u
}

# check_root <scan root> scans one root (a directory relative to the
# repository root) and compares the scan with the lines $ACCEPTED_LIST holds
# for it. It prints what differs and returns 0 when the scan reports exactly
# the listed findings, 1 when a finding is unlisted or a line is stale, and 2
# when the check could not be made: the root is not a directory, the scanner
# failed or evaluated nothing, or the comparison could not read its inputs.
check_root() {
  local root_key=$1
  # The stored report is named after a digest of the whole root path, so two
  # roots never share one, however alike their names are.
  local name
  name="root-$(printf '%s' "$root_key" | sha256sum | cut -c1-32)"
  if [[ ! -d "$ROOT/$root_key" ]]; then
    echo "ERROR: $root_key is not a directory of this repository" >&2
    return 2
  fi
  if [[ ! -f "$WORK/$name.json" ]]; then
    local before=$CASE_FAILED
    CASE_FAILED=0
    scan "$name" "$root_key"
    if [[ $CASE_FAILED -ne 0 ]]; then
      CASE_FAILED=$before
      return 2
    fi
    CASE_FAILED=$before
  fi
  local differences status=0
  differences=$(compare_with_accepted "$name" "$root_key" "$root_key") || status=$?
  if [[ -n "$differences" ]]; then
    echo "$differences" | sed "s|^|$root_key: |"
  fi
  if [[ $status -eq 1 && -z "$differences" ]]; then
    return 2
  fi
  return "$status"
}

# copy_tree <dest> <path...> copies repository paths into <dest>, keeping their
# layout, so a case can scan a modified copy without touching the checkout.
copy_tree() {
  local dest=$1
  shift
  mkdir -p "$dest"
  (cd "$ROOT" && tar -cf - "$@") | tar -xf - -C "$dest"
}

# --root <scan root>: the check a scanner gate calls for a root whose accepted
# findings are listed. No case file is run.
if [[ "${1:-}" == "--root" ]]; then
  if [[ $# -ne 2 || -z "$2" ]]; then
    echo "ERROR: --root takes one scan root, relative to the repository root" >&2
    exit 2
  fi
  status=0
  check_root "$2" || status=$?
  case $status in
    0) echo "PASS: $2 reports exactly its accepted findings" ;;
    1) echo "FAIL: $2 differs from $ACCEPTED_LIST (lines above)" >&2 ;;
    *) echo "ERROR: $2 could not be checked against $ACCEPTED_LIST" >&2 ;;
  esac
  exit "$status"
fi

case_files=()
if [[ $# -gt 0 ]]; then
  for f in "$@"; do
    case_files+=("$TESTDATA/$(basename "$f")")
  done
else
  for f in "$TESTDATA"/cases-*.sh; do
    case_files+=("$f")
  done
fi
if [[ ${#case_files[@]} -eq 0 ]]; then
  echo "ERROR: no case files under $TESTDATA" >&2
  exit 2
fi

for f in "${case_files[@]}"; do
  if [[ ! -f "$f" ]]; then
    echo "ERROR: case file $f does not exist" >&2
    exit 2
  fi
  # shellcheck source=/dev/null
  source "$f"
done

cases=$(declare -F | awk '{print $3}' | grep '^case_' | sort)
if [[ -z "$cases" ]]; then
  echo "ERROR: the case files define no case_ functions" >&2
  exit 2
fi

for c in $cases; do
  CASE_FAILED=0
  "$c"
  if [[ $CASE_FAILED -eq 0 ]]; then
    echo "PASS: ${c#case_}"
  else
    echo "FAIL: ${c#case_}"
    FAILED=1
  fi
done

if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: trivy acceptances"
