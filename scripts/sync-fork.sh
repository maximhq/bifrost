#!/usr/bin/env bash
# Replay the commits on your fork's default branch on top of upstream's default
# branch. Run from anywhere inside the worktree, including a worktree already
# on the carry branch.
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

worktree_has_branch() {
  git worktree list --porcelain | grep -q "^branch refs/heads/$1$"
}

git rev-parse --is-inside-work-tree >/dev/null 2>&1 || die "run this from inside a git repository"
[[ "$MY_BRANCH" != "$MIRROR_BRANCH" ]] || die "MY_BRANCH and MIRROR_BRANCH must be different"
[[ -z "$(git status --porcelain)" ]] || die "working tree is dirty — commit or stash first"

git fetch "$UPSTREAM_REMOTE"
git fetch "$ORIGIN_REMOTE"

current_branch="$(git symbolic-ref --quiet --short HEAD || true)"

# The mirror is a pristine copy of upstream. Never commit to it: the ff-only
# merge below refuses to advance if it has diverged. Update it without
# checking it out, so this script also runs from a worktree already on the
# carry branch or from one whose branches are in use elsewhere.
if [[ "$current_branch" == "$MIRROR_BRANCH" ]]; then
  git merge --ff-only "$UPSTREAM_REMOTE/$UPSTREAM_BRANCH"
elif ! git show-ref --verify --quiet "refs/heads/$MIRROR_BRANCH"; then
  git branch "$MIRROR_BRANCH" "$UPSTREAM_REMOTE/$UPSTREAM_BRANCH"
elif ! worktree_has_branch "$MIRROR_BRANCH"; then
  git merge-base --is-ancestor "refs/heads/$MIRROR_BRANCH" "$UPSTREAM_REMOTE/$UPSTREAM_BRANCH" \
    || die "local $MIRROR_BRANCH has diverged from $UPSTREAM_REMOTE/$UPSTREAM_BRANCH"
  git fetch "$UPSTREAM_REMOTE" "$UPSTREAM_BRANCH:$MIRROR_BRANCH"
fi
git push "$ORIGIN_REMOTE" "$UPSTREAM_REMOTE/$UPSTREAM_BRANCH:refs/heads/$MIRROR_BRANCH"

# Your branch carries your own commits on top of upstream. Rebase rewrites
# history, so force-push with a lease rather than --force.
if ! git show-ref --verify --quiet "refs/heads/$MY_BRANCH"; then
  if git show-ref --verify --quiet "refs/remotes/$ORIGIN_REMOTE/$MY_BRANCH"; then
    git branch "$MY_BRANCH" "$ORIGIN_REMOTE/$MY_BRANCH"
  else
    git branch "$MY_BRANCH" "$UPSTREAM_REMOTE/$UPSTREAM_BRANCH"
  fi
fi

if [[ "$current_branch" != "$MY_BRANCH" ]]; then
  if worktree_has_branch "$MY_BRANCH"; then
    die "'$MY_BRANCH' is checked out in another worktree — run this script from that worktree"
  fi
  git switch "$MY_BRANCH"
fi

# Commits pushed to the fork from another machine must be replayed too: a
# force-push from a stale local branch would silently drop them.
git pull --ff-only "$ORIGIN_REMOTE" "$MY_BRANCH"

if ! git rebase "$UPSTREAM_REMOTE/$UPSTREAM_BRANCH"; then
  die "rebase stopped on conflicts — resolve them, run 'git rebase --continue', then re-run this script"
fi
git push --force-with-lease "$ORIGIN_REMOTE" "$MY_BRANCH"
