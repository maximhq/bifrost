#!/usr/bin/env bash
# Prints one line for the release notification about the signatures of a run.
#
# Usage: release-signature-summary.sh "<label>=<job result>:<signature output>" ...
#
# A signing job that did not run (result skipped or empty) is left out. A job
# that ran counts as signed only with the output "signed", and as skipped with
# "skipped"; anything else, a failed or timed-out job included, is missing.
set -euo pipefail

missing=() skipped=() signed=0
for item in "$@"; do
  label="${item%%=*}"; state="${item#*=}"
  result="${state%%:*}"; signature="${state#*:}"
  [[ -n "$result" && "$result" != "skipped" ]] || continue
  case "$signature" in
    signed) signed=$((signed + 1)) ;;
    skipped) skipped+=("$label") ;;
    *) missing+=("$label") ;;
  esac
done
join() { local IFS=,; echo "$*" | sed 's/,/, /g'; }
if [[ ${#missing[@]} -gt 0 ]]; then
  echo "⚠️ Missing: $(join "${missing[@]}")"
elif [[ ${#skipped[@]} -gt 0 ]]; then
  echo "⏭️ Signing skipped: $(join "${skipped[@]}")"
elif [[ "$signed" -gt 0 ]]; then
  echo "✅ All signed"
else
  echo "⏭️ Nothing to sign"
fi
