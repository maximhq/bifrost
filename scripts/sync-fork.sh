#!/usr/bin/env bash
# Replay the commits on your fork's default branch on top of upstream's default
# branch. Run from anywhere inside the worktree.
set -euo pipefail

# Override any of these as environment variables, e.g.:
#   MY_BRANCH=main scripts/sync-fork.sh
UPSTREAM_REMOTE="${UPSTREAM_REMOTE:-upstream}"
ORIGIN_REMOTE="${ORIGIN_REMOTE:-origin}"
UPSTREAM_BRANCH="${UPSTREAM_BRANCH:-dev}"
MY_BRANCH="${MY_BRANCH:-mine}"
MIRROR_BRANCH="${MIRROR_BRANCH:-mirror}"

die() {
  printf 'sync-fork: %s\n' "$*" >&2
  exit 1
}

git rev-parse --is-inside-work-tree >/dev/null 2>&1 || die "run this from inside a git repository"
[[ "$MY_BRANCH" != "$MIRROR_BRANCH" ]] || die "MY_BRANCH and MIRROR_BRANCH must be different"
[[ -z "$(git status --porcelain)" ]] || die "working tree is dirty — commit or stash first"

git fetch "$UPSTREAM_REMOTE"
git fetch "$ORIGIN_REMOTE"

# The mirror is a pristine copy of upstream. Never commit to it: the ff-only
# merge below refuses to advance if it has diverged.
if git show-ref --verify --quiet "refs/heads/$MIRROR_BRANCH"; then
  git switch "$MIRROR_BRANCH"
  git merge --ff-only "$UPSTREAM_REMOTE/$UPSTREAM_BRANCH"
else
  git switch -c "$MIRROR_BRANCH" --track "$UPSTREAM_REMOTE/$UPSTREAM_BRANCH"
fi
git push "$ORIGIN_REMOTE" "$MIRROR_BRANCH"

# Your branch carries your own commits on top of the mirror. Rebase rewrites
# history, so force-push with a lease rather than --force.
if ! git show-ref --verify --quiet "refs/heads/$MY_BRANCH"; then
  git switch -c "$MY_BRANCH" "$MIRROR_BRANCH"
fi
git switch "$MY_BRANCH"
if ! git rebase "$MIRROR_BRANCH"; then
  die "rebase stopped on conflicts — resolve them, run 'git rebase --continue', then re-run this script"
fi
git push --force-with-lease "$ORIGIN_REMOTE" "$MY_BRANCH"
