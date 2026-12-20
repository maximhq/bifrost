#!/usr/bin/env bash
# Picks the commit a release writer job starts from: the release commit of the
# latest earlier writer that ran, or the commit the run was approved for when
# none did. A writer that was skipped has an empty output and is passed over.
#
# Usage: release-start-commit.sh <candidate>... <approved-sha>
#   Candidates come latest writer first; the approved commit is last. A
#   candidate written "<result>:<sha>" carries the writer job's result: a skipped
#   writer is passed over, a successful one must have a full commit SHA (an empty
#   output is an error, never a reason to fall back to an earlier commit), and
#   any other result is an error.
#
# Prints the chosen commit. Fails when every argument is empty or the chosen one
# is not a full 40-hex commit SHA, so a job never starts from a branch name or
# from whatever the branch holds now.
set -euo pipefail

if [[ $# -lt 1 ]]; then
  echo "::error::usage: $0 <candidate>... <approved-sha>" >&2
  exit 2
fi

# Every argument is checked before the choice: a writer that succeeded without an
# output fails the job wherever it stands in the list.
chosen=""
for candidate in "$@"; do
  if [[ "$candidate" == *:* ]]; then
    result="${candidate%%:*}"
    candidate="${candidate#*:}"
    case "$result" in
      skipped) continue ;;
      success)
        if [[ -z "$candidate" ]]; then
          echo "::error::a release writer succeeded but recorded no release commit" >&2
          exit 1
        fi
        ;;
      *)
        echo "::error::a release writer ended with '${result}'" >&2
        exit 1
        ;;
    esac
  fi
  [[ -n "$candidate" ]] || continue
  if [[ ! "$candidate" =~ ^[0-9a-f]{40}$ ]]; then
    echo "::error::release start commit '${candidate}' is not a full commit SHA" >&2
    exit 1
  fi
  [[ -n "$chosen" ]] || chosen="$candidate"
done

if [[ -n "$chosen" ]]; then
  printf '%s\n' "$chosen"
  exit 0
fi

echo "::error::no release start commit: every writer output and the approved commit are empty" >&2
exit 1
