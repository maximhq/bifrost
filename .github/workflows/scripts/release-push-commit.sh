#!/usr/bin/env bash
# Publishes a release writer job's commit on the release branch, and only on top
# of the commit the job started from, so nothing pushed to the branch after the
# approval ever gets a release commit on top of it.
#
# Usage: release-push-commit.sh <start-sha> <branch> [--continued]
#        release-push-commit.sh --trailer
#
# Every release commit carries the trailer --trailer prints,
# "Release-Run: <GITHUB_RUN_ID>/<GITHUB_JOB>", which only this job of this run
# writes; reruns of the job keep the same run id.
#
# Runs in the job's checkout, where HEAD is <start-sha> (nothing to release) or
# the job's own commits on top of it. With origin's <branch>:
#   - at <start-sha>: HEAD is pushed as a plain fast-forward (nothing is pushed
#     when HEAD is <start-sha>);
#   - a linear chain above <start-sha> written by this job (an earlier attempt
#     pushed it and the job stopped before recording it): the commits at HEAD's
#     depth must match HEAD's commits one by one, same full message (trailer
#     included) and same tree. Commits above them are accepted only with
#     --continued, which the caller passes when more of this job's commits
#     follow in the same checkout (the plugin loop, for every plugin but the
#     last): each of those later calls must identify its own commit in turn, and
#     the last call accepts none of this job's commits above its own, so the
#     whole chain above the start is identified, in order, or the job fails.
#     Above that chain, commits of later writers of this same run (this run's
#     trailer with another job's name, as when the plugin job reruns after
#     bifrost-http-prep pushed) are left for their own jobs. Nothing is pushed; HEAD
#     moves to the matching commit (or stays at <start-sha> when HEAD adds
#     nothing), so the next step builds on and tags what the branch holds;
#   - anywhere else: fails, and nothing is pushed.
# Writes sha=<the commit this job's release is at> to GITHUB_OUTPUT when set, and
# prints it.
set -euo pipefail

TRAILER="Release-Run: ${GITHUB_RUN_ID:-local}/${GITHUB_JOB:-local}"
# Any job of this run: the run id is digits (or "local"), a job id is [A-Za-z0-9_-].
RUN_TRAILER_RE="Release-Run: ${GITHUB_RUN_ID:-local}/[A-Za-z0-9_-]+"
if [[ "${1:-}" == "--trailer" ]]; then
  printf '%s\n' "$TRAILER"
  exit 0
fi

START="${1:-}"
BRANCH="${2:-}"
CONTINUED=0
if [[ "${3:-}" == "--continued" ]]; then
  CONTINUED=1
elif [[ -n "${3:-}" ]]; then
  echo "::error::unknown option '${3}'" >&2
  exit 1
fi

fail() {
  echo "::error::$*" >&2
  exit 1
}

[[ -n "$BRANCH" ]] || fail "usage: $0 <start-sha> <branch>"
[[ "$START" =~ ^[0-9a-f]{40}$ ]] || fail "release start commit '${START}' is not a full commit SHA"

head="$(git rev-parse HEAD)"
git merge-base --is-ancestor "$START" "$head" 2>/dev/null \
  || fail "HEAD ${head} does not descend from the release start commit ${START}"

git fetch --quiet origin "+refs/heads/${BRANCH}:refs/release-push/remote" \
  || fail "cannot read origin's ${BRANCH}"
remote="$(git rev-parse refs/release-push/remote)"
git update-ref -d refs/release-push/remote

# report <sha>: the job's release commit.
report() {
  if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
    printf 'sha=%s\n' "$1" >> "$GITHUB_OUTPUT"
  fi
  printf '%s\n' "$1"
}

if [[ "$remote" == "$START" ]]; then
  if [[ "$head" != "$START" ]]; then
    # No force: a branch that moved between the read above and this push is refused.
    git push --quiet origin "${head}:refs/heads/${BRANCH}" >&2 \
      || fail "push of ${head} to ${BRANCH} was refused; the branch moved after ${START}"
    echo "Pushed ${head} to ${BRANCH} on top of ${START}" >&2
  else
    echo "Nothing to release; ${BRANCH} stays at ${START}" >&2
  fi
  report "$head"
  exit 0
fi

# own_chain prints the commit this job's release is at when origin's branch holds
# this job's earlier commits above START (see the usage above); fails otherwise.
own_chain() {
  git merge-base --is-ancestor "$START" "$remote" 2>/dev/null || return 1
  local total first_parent
  total="$(git rev-list --count "${START}..${remote}")"
  first_parent="$(git rev-list --count --first-parent "${START}..${remote}")"
  [[ "$total" == "$first_parent" ]] || return 1
  local pushed=() mine=()
  mapfile -t pushed < <(git rev-list --reverse "${START}..${remote}")
  mapfile -t mine < <(git rev-list --reverse "${START}..${head}")
  [[ "${#pushed[@]}" -ge "${#mine[@]}" ]] || return 1
  local i
  for ((i = 0; i < ${#mine[@]}; i++)); do
    [[ "$(git log -1 --format=%B "${pushed[i]}")" == "$(git log -1 --format=%B "${mine[i]}")" ]] || return 1
    [[ "$(git rev-parse "${pushed[i]}^{tree}")" == "$(git rev-parse "${mine[i]}^{tree}")" ]] || return 1
  done
  # Above this job's own commits the branch may hold more of this job's commits,
  # which its later calls identify (only with --continued, and only before any
  # other job's commit), and then the commits of later writers of this same run,
  # each carrying this run's trailer with another job's name; each of those is
  # identified by its own job when that job runs again. Anything else fails.
  local msg later=0
  for ((i = ${#mine[@]}; i < ${#pushed[@]}; i++)); do
    msg="$(git log -1 --format=%B "${pushed[i]}")"
    if grep -qxF "$TRAILER" <<<"$msg"; then
      [[ "$CONTINUED" == 1 && "$later" == 0 ]] || return 1
    elif grep -qxE "${RUN_TRAILER_RE}" <<<"$msg"; then
      later=1
    else
      return 1
    fi
  done
  if [[ "${#mine[@]}" -eq 0 ]]; then
    printf '%s\n' "$START"
  else
    printf '%s\n' "${pushed[${#mine[@]} - 1]}"
  fi
}

if own="$(own_chain)"; then
  echo "${BRANCH} already holds this job's release up to ${own} (an earlier attempt pushed it)" >&2
  git checkout --quiet --detach "$own"
  report "$own"
  exit 0
fi

if git merge-base --is-ancestor "$START" "$remote" 2>/dev/null; then
  fail "${BRANCH} is at ${remote}, above the release start commit ${START}, and the commits above it are not this run's release commits in order (a push after the release was approved, or a release commit that does not match this job's). Nothing was pushed."
fi
fail "${BRANCH} is at ${remote}, not at the release start commit ${START}: something was pushed after the release was approved. Nothing was pushed; rerun the release."
