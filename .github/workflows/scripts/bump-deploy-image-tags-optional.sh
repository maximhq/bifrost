#!/usr/bin/env bash
# Runs bump-deploy-image-tags.sh for a destination branch whose bump is
# optional: the release does not depend on it.
#
# Usage: bump-deploy-image-tags-optional.sh <version> <destination-branch>
#
# The bump runs with BUMP_ON_FAILURE=warn, so it annotates its own failure as a
# warning, and under a deadline of BUMP_DEADLINE seconds (default 480) for the
# whole run, on top of the bump's deadline for each fetch and push. Whatever
# happens to the bump (a refused push, a missing branch, a stalled connection,
# the deadline), this script reports it as a warning and exits 0, so the step
# and job that run it stay green and finish well inside their own time limit.
# It also writes result=bumped or result=skipped to GITHUB_OUTPUT and, when
# the bump did not complete, one line saying so and why to
# GITHUB_STEP_SUMMARY, where those are set. The warnings and the summary line
# say only what is known about the destination: it was not changed when the
# bump never attempted a push; once a push was attempted its state is unknown,
# since origin can accept a push whose answer never arrives.
set -uo pipefail

VERSION="${1:-}"
BRANCH="${2:-}"
if [ -z "$VERSION" ] || [ -z "$BRANCH" ]; then
  echo "Usage: $0 <version> <destination-branch>" >&2
  exit 1
fi

BUMP="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/bump-deploy-image-tags.sh"
DEADLINE="${BUMP_DEADLINE:-480}"
STATE_SAME="No push to $BRANCH was attempted, so $BRANCH was not changed."

# report <result> [<reason>]: the step output the release notification reads
# and, for a bump that did not complete, one line in the job summary.
report() {
  if [ -n "${GITHUB_OUTPUT:-}" ]; then
    echo "result=$1" >> "$GITHUB_OUTPUT"
  fi
  if [ "$1" = skipped ] && [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
    echo "The deploy pin bump for $BRANCH to v$VERSION did not complete: $2 $STATE The release is not affected." >> "$GITHUB_STEP_SUMMARY"
  fi
}

# The bump's output is kept in a file, because what is said about the
# destination afterwards is read from it. Without that file the bump is not
# started at all.
if ! LOG="$(mktemp)"; then
  STATE="$STATE_SAME"
  echo "::warning::The deploy pin bump for $BRANCH was not started: no file could be created to keep its output. $STATE The release and the pins on the release branch are not affected."
  report skipped "it was not started, because no file could be created to keep its output."
  exit 0
fi
trap 'rm -f "$LOG"' EXIT
if command -v timeout >/dev/null 2>&1; then
  BUMP_ON_FAILURE=warn timeout -k 15 "$DEADLINE" bash "$BUMP" "$VERSION" "$BRANCH" 2>&1 | tee "$LOG"
  STATUS=("${PIPESTATUS[@]}")
else
  BUMP_ON_FAILURE=warn bash "$BUMP" "$VERSION" "$BRANCH" 2>&1 | tee "$LOG"
  STATUS=("${PIPESTATUS[@]}")
fi
RC="${STATUS[0]}"

# What is known about the destination after a bump that did not complete. The
# bump prints a line before each push. With one, origin may have accepted the
# push whatever answer came back, so the state is unknown. Without one nothing
# was sent, so the branch was not changed, but only when the output was
# captured and read in full: a failed capture or a file that cannot be read
# says nothing about what the bump did, and the state is unknown.
MARKER_RC=0
grep -q '^Pushing the deploy pin commit to ' "$LOG" 2>/dev/null || MARKER_RC=$?
if [ "$MARKER_RC" -eq 0 ]; then
  STATE="Its commit may or may not have been pushed: $BRANCH may already be updated if a push was accepted."
elif [ "$MARKER_RC" -eq 1 ] && [ "${STATUS[1]}" -eq 0 ]; then
  STATE="$STATE_SAME"
else
  STATE="The bump's output could not be kept, so it is not known whether a push was attempted: $BRANCH may already be updated if a push was accepted."
fi

if [ "$RC" -eq 124 ] || [ "$RC" -eq 137 ]; then
  echo "::warning::The deploy pin bump for $BRANCH did not finish within ${DEADLINE}s and was stopped. $STATE The release and the pins on the release branch are not affected."
  report skipped "the bump did not finish within ${DEADLINE}s and was stopped."
elif [ "$RC" -ne 0 ]; then
  echo "::warning::The deploy pin bump for $BRANCH failed (exit $RC, reason above). $STATE The release and the pins on the release branch are not affected."
  # The bump's own warning is "<reason>; <state>"; the state is given here once.
  REASON="$(sed -n 's/^::warning:://p' "$LOG" | tail -n 1 | sed 's/; [^;]*$//')"
  report skipped "${REASON:-the bump exited $RC}."
else
  report bumped
fi
exit 0
