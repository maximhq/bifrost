#!/usr/bin/env bash
set -euo pipefail

# Checks the written acceptances of the Terraform and deploy misconfiguration
# findings against the pinned trivy release, offline:
#   - every accepted finding is absent from the scan of the example roots and
#     deploy/ (the acceptance is in place and the scanner honors it), and the
#     scan of an accepted root reports no other critical or high finding;
#   - the same problem in a caller that carries no acceptance is still reported
#     (the acceptance is no wider than the place it was written for);
#   - a scan that evaluated nothing, or a scanner error, fails the case instead
#     of passing it.
#
# Cases live in testdata/trivy-acceptances/cases-*.sh, one file per area. Each
# defines functions named case_<name>; this script sources every case file (or
# only the ones named as arguments) and runs every case_ function it finds.
#
# Usage: TRIVY=/path/to/trivy trivy-acceptances.test.sh [cases-<area>.sh ...]
#   TRIVY            required: the trivy binary (pinned release, 0.77.0)
#   TRIVY_CACHE_DIR  optional: trivy cache directory; a temporary one is used
#                    when unset. The scan needs no vulnerability database: the
#                    misconfiguration checks embedded in the binary are used
#                    (--skip-check-update), so no network access is needed.
# Exit codes: 0 every case passed, 1 a case failed, 2 usage or setup error.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
TESTDATA="$SCRIPT_DIR/testdata/trivy-acceptances"

if [[ -z "${TRIVY:-}" ]]; then
  echo "ERROR: set TRIVY to the pinned trivy binary" >&2
  exit 2
fi
if [[ ! -x "$TRIVY" ]]; then
  echo "ERROR: TRIVY=$TRIVY is not an executable file" >&2
  exit 2
fi

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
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

# copy_tree <dest> <path...> copies repository paths into <dest>, keeping their
# layout, so a case can scan a modified copy without touching the checkout.
copy_tree() {
  local dest=$1
  shift
  mkdir -p "$dest"
  (cd "$ROOT" && tar -cf - "$@") | tar -xf - -C "$dest"
}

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
