#!/usr/bin/env bash
# Pins the deploy templates and examples to a freshly released transport version.
#
# render.yaml (Render Blueprint), .do/deploy.template.yaml (DigitalOcean App
# Platform), deploy/heroku/Dockerfile (Heroku container build), deploy/image-tag
# (the tag the deploy scripts use for a first deploy), deploy/fly/fly.toml, the
# two Kubernetes ingress example values files, the nginx compose example and
# the commented `# image_tag = "vX.Y.Z"` line of the Terraform examples'
# terraform.tfvars.example files pin the tag. The Railway template and the
# Koyeb button track :latest and need nothing here. A listed file that does not
# exist on the branch the bump runs on is skipped with a notice.
#
# Only stable X.Y.Z versions are pinned, matching create-docker-manifest.sh
# which only moves the :latest tag for stable versions. A version with a
# suffix (X.Y.Z-rc1, X.Y.Z-beta.2, X.Y.Z-rc_1, X.Y.Z+build), in every form the
# release pipeline accepts, changes nothing and succeeds, with or without a
# leading v; a stable vX.Y.Z is skipped with a warning, since the manifest job
# publishes "v" + version (vvX.Y.Z) for it; any other value is refused
# before any work. Every pin is decided on
# its own: a pin that holds a prerelease or an older stable tag moves to the
# release, a pin that holds the release or a newer stable tag stays, so a file
# with several pins never keeps one behind and a release never moves a stable
# pin back.
#
# The pins are read from the tip of the destination branch on origin, fetched
# first, not from the revision the job checked out: a retried job of an older
# release finds the newer pins and commits nothing. When the push loses to
# another push, the tip is fetched again and the change is computed afresh.
#
# Every change is made in a temporary worktree detached at that tip, committed
# there and pushed to the destination ref; the worktree is removed on every
# exit, and so is the ref the tip was fetched into. The destination branch is
# always given by the caller (<version> <destination-branch>), never taken from
# the checkout, which may be a detached HEAD on a tag. The branch, index,
# configuration, files and other worktrees of the checkout the script is called
# from are never changed, and the script works from any directory inside it.
#
# A listed file is only rewritten when the fetched tree holds it as a regular
# file under real directories: a symlink, or anything else that is not a
# regular file or directory, at the file or at any directory above it stops
# the run with an error. The new content is written to a private temporary
# file and moved over the destination, keeping its mode.
#
# A pin that also names the image digest (maximhq/bifrost:vX.Y.Z@sha256:...,
# as deploy/heroku/Dockerfile does) gets the digest of the released index along
# with the tag: BUMP_IMAGE_DIGEST, the docker-manifest job's index-digest
# output. When such a pin has to move and BUMP_IMAGE_DIGEST is empty, the run
# stops before any push, so a tag never lands beside the previous release's
# digest. A pin that stays keeps its digest, and pins without one never get one.
#
# Usage: bump-deploy-image-tags.sh <version> <destination-branch>
# With BUMP_ON_FAILURE=warn a failure is annotated as a warning instead of an
# error; the exit status is non-zero either way. Each fetch and push is cut off after BUMP_NETWORK_TIMEOUT seconds
# (default 300) where the timeout command exists, so a stalled connection
# fails the run instead of holding it. A failure message ends with what is
# known about the destination: not changed when no push was attempted,
# possibly updated once one was.
set -euo pipefail

FILES=(render.yaml .do/deploy.template.yaml deploy/heroku/Dockerfile deploy/image-tag deploy/fly/fly.toml examples/k8s/examples/values-ingress-named.yaml examples/k8s/examples/values-ingress-legacy.yaml examples/configs/withnginxreverseproxy/docker-compose.yml terraform/examples/aws-ecs/terraform.tfvars.example terraform/examples/aws-ecs-postgres/terraform.tfvars.example terraform/examples/aws-eks-postgres/terraform.tfvars.example terraform/examples/azure-aci-postgres/terraform.tfvars.example terraform/examples/azure-aks/terraform.tfvars.example terraform/examples/azure-aks-postgres/terraform.tfvars.example terraform/examples/gcp-cloud-run-postgres/terraform.tfvars.example terraform/examples/gcp-gke/terraform.tfvars.example terraform/examples/gcp-gke-postgres/terraform.tfvars.example terraform/examples/kubernetes/terraform.tfvars.example)

# fail <reason>: annotates the failure, as an error or, with
# BUMP_ON_FAILURE=warn, as a warning, and stops the run. It adds what is known
# about the destination, and only that: before any push was attempted the
# destination was not changed; once one was attempted, whatever its answer,
# origin may have accepted it, so the destination's state is unknown.
fail() {
  local state
  if [ "${PUSH_TRIED:-0}" = 1 ]; then
    state="a push to $DEST was attempted and may have been accepted, so $DEST may already be updated"
  elif [ -n "${DEST:-}" ]; then
    state="no push was attempted, so $DEST was not changed"
  else
    state="no deploy pin was changed"
  fi
  if [ "${BUMP_ON_FAILURE:-}" = warn ]; then
    echo "::warning::$1; $state"
  else
    echo "::error::$1; $state"
  fi
  exit 1
}

# net <command...>: runs a command that talks to origin under the network
# deadline. It runs in the background and is waited for, so a signal that
# stops this script is handled at once and cleanup can stop the command.
net() {
  local rc=0
  if command -v timeout >/dev/null 2>&1; then
    timeout -k 10 "${BUMP_NETWORK_TIMEOUT:-300}" "$@" &
  else
    "$@" &
  fi
  NET_PID=$!
  wait "$NET_PID" || rc=$?
  NET_PID=""
  return "$rc"
}

# tree_mode <worktree> <path>: prints the mode the worktree's commit gives a
# path, or nothing when the commit does not hold it. The path is relative to
# the root of the repository, whatever directory the script was called from. A
# lookup that fails returns non-zero, so it is never read as an absent path.
tree_mode() {
  local entry
  entry="$(git -C "$1" ls-tree HEAD -- "$2")" || return 1
  printf '%s' "${entry%% *}"
}

# check_destinations <worktree>: stops the run unless every listed file the
# fetched tree holds is a regular file, each directory above it is a
# directory, and the worktree shows them the same way.
check_destinations() {
  local wt="$1" file dir part mode
  for file in "${FILES[@]}"; do
    dir=""
    while IFS= read -r part; do
      dir="${dir:+$dir/}$part"
      mode="$(tree_mode "$wt" "$dir")" \
        || fail "Could not read $dir from the destination branch"
      [ -n "$mode" ] || continue 2
      if [ "$dir" = "$file" ]; then
        case "$mode" in
          100644|100755) ;;
          *) fail "$file is not a regular file on the destination branch (mode $mode)" ;;
        esac
        if [ -L "$wt/$file" ] || [ ! -f "$wt/$file" ]; then
          fail "$file is not a regular file in the checked out tree"
        fi
      else
        if [ "$mode" != 040000 ]; then
          fail "$dir, above $file, is not a directory on the destination branch (mode $mode)"
        fi
        if [ -L "$wt/$dir" ] || [ ! -d "$wt/$dir" ]; then
          fail "$dir, above $file, is not a directory in the checked out tree"
        fi
      fi
    done < <(printf '%s\n' "$file" | tr '/' '\n')
  done
}

# apply_pins <version> <worktree> <private-dir>: moves every pin of the
# listed files in the worktree that the release is newer than, prints one line
# per file, and leaves the files it rewrote in CHANGED and the count of pins it
# left on a newer tag in KEPT_NEWER.
apply_pins() {
  local version="$1" tag="v$1" wt="$2" private="$3" file out mode stats seen changed kept nodigest kept_pins
  CHANGED=()
  KEPT_NEWER=0
  check_destinations "$wt"
  for file in "${FILES[@]}"; do
    if [ ! -e "$wt/$file" ]; then
      echo "::notice::$file does not exist on this branch; skipping"
      continue
    fi
    out="$(mktemp "$private/pin.XXXXXX")"
    # A pin has one of four forms: the image reference, the `tag:` field
    # (DigitalOcean, the Kubernetes values), the bare tag line of
    # deploy/image-tag and the commented image_tag line of the Terraform tfvars
    # samples. The tag is read to its end, with every character a version
    # suffix may hold (underscore included), so a pinned prerelease such as
    # v2.5.0-rc1 or v2.5.0-rc_1 does not count as v2.5.0 being pinned and is
    # replaced whole.
    # A digest after the image tag (@sha256:<hex>) is split off before the tag
    # is read, and replaced by BUMP_IMAGE_DIGEST when the tag moves.
    stats="$(awk -v ver="$version" -v dig="${BUMP_IMAGE_DIGEST:-}" -v out="$out" '
      # newer(cur): 1 when the release replaces the pinned version cur: cur is
      # a prerelease, or an older stable version.
      function newer(cur,   a, b, i) {
        if (cur ~ /-/) return 1
        split(cur, a, "."); split(ver, b, ".")
        for (i = 1; i <= 3; i++) {
          if (b[i] + 0 > a[i] + 0) return 1
          if (b[i] + 0 < a[i] + 0) return 0
        }
        return 0
      }
      # bump(re, once): decides every pin of the current line that matches re
      # (only the first when the pattern is anchored to the line).
      function bump(re, once,   done, rest, s, l, whole, at, d, p, cur) {
        done = ""; rest = line
        while (match(rest, re)) {
          s = RSTART; l = RLENGTH; whole = substr(rest, s, l)
          d = ""; at = index(whole, "@")
          if (at) { d = substr(whole, at); whole = substr(whole, 1, at - 1) }
          p = match(whole, /v[0-9][0-9A-Za-z.+_-]*$/)
          cur = substr(whole, p + 1)
          seen++
          if (cur != ver) {
            if (newer(cur)) {
              whole = substr(whole, 1, p - 1) "v" ver; changed++
              if (d != "") { if (dig == "") nodigest++; else d = "@" dig }
            }
            else { kept++; kept_pins = kept_pins " v" cur }
          }
          done = done substr(rest, 1, s - 1) whole d; rest = substr(rest, s + l)
          if (once) break
        }
        line = done rest
      }
      {
        line = $0
        bump("maximhq/bifrost:v[0-9][0-9A-Za-z.+_-]*(@sha256:[0-9a-f]+)?", 0)
        bump("^ *tag: v[0-9][0-9A-Za-z.+_-]*", 1)
        bump("^v[0-9][0-9A-Za-z.+_-]*$", 1)
        bump("^# *image_tag *= *\"v[0-9][0-9A-Za-z.+_-]*", 1)
        print line > out
      }
      END { print seen + 0, changed + 0, kept + 0, nodigest + 0, kept_pins }
    ' "$wt/$file")"
    read -r seen changed kept nodigest kept_pins <<< "$stats"
    if [ "$nodigest" -gt 0 ]; then
      rm -f "$out"
      fail "$file pins maximhq/bifrost by digest and BUMP_IMAGE_DIGEST is empty, so its digest cannot follow the tag to $tag"
    fi
    if [ "$changed" -gt 0 ]; then
      # The move replaces the file in one step; its mode is the tree's.
      mode="$(tree_mode "$wt" "$file")" \
        || fail "Could not read $file from the destination branch"
      case "$mode" in
        100755) chmod 755 "$out" ;;
        *) chmod 644 "$out" ;;
      esac
      mv -f "$out" "$wt/$file"
      CHANGED+=("$file")
      echo "Pinned $file to $tag"
    else
      rm -f "$out"
    fi
    KEPT_NEWER=$((KEPT_NEWER + kept))
    if [ "$seen" -eq 0 ]; then
      echo "::warning::$file has no pinned maximhq/bifrost tag; skipping"
    elif [ "$kept" -gt 0 ]; then
      echo "$tag is not newer than the current pin $kept_pins in $file; leaving it"
    elif [ "$changed" -eq 0 ]; then
      echo "$file already pins $tag"
    fi
  done
}

# pause <seconds>: waits in a way a signal can interrupt at once.
pause() {
  sleep "$1" &
  PAUSE_PID=$!
  wait "$PAUSE_PID" || true
  PAUSE_PID=""
}

# cleanup: stops a fetch, push or wait still running, and removes what this
# run made and nothing else: its worktree, its temporary directory and the ref
# it fetched into.
cleanup() {
  if [ -n "${NET_PID:-}" ]; then
    kill "$NET_PID" >/dev/null 2>&1 || true
  fi
  if [ -n "${PAUSE_PID:-}" ]; then
    kill "$PAUSE_PID" >/dev/null 2>&1 || true
  fi
  if [ -n "${BUMP_REF:-}" ]; then
    git update-ref -d "$BUMP_REF" >/dev/null 2>&1 || true
  fi
  [ -n "${BUMP_TMP:-}" ] || return 0
  git worktree remove --force "$BUMP_TMP/tree" >/dev/null 2>&1 || true
  rm -rf "${BUMP_TMP:?}"
}

# main <version> <destination-branch>: the whole run.
main() {
  local version="${1:-}" branch="${2:-}" tag attempt tip wt
  if [ -z "$version" ] || [ -z "$branch" ]; then
    echo "Usage: $0 <version> <destination-branch>" >&2
    echo "Example: $0 2.5.0 main" >&2
    exit 1
  fi
  # deploy/image-tag must hold a tag the deploy scripts accept (vX.Y.Z), and
  # the value goes into the rewritten files as it is. Every version the release
  # pipeline accepts (validate_version in detect-all-changes.sh: X.Y.Z with an
  # optional leading v) is handled: one with a suffix (X.Y.Z-... or X.Y.Z+...)
  # is left alone with success, a stable X.Y.Z is pinned as vX.Y.Z, and a stable
  # vX.Y.Z is skipped with a warning, as the manifest job publishes vvX.Y.Z.
  if [[ "$version" =~ ^v?[0-9]+\.[0-9]+\.[0-9]+[-+][A-Za-z0-9.+_-]+$ ]]; then
    echo "Prerelease $version: leaving deploy templates on the previous stable tag"
    exit 0
  fi
  if [[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    echo "::warning::Version $version already starts with v, so the release published the image tag v$version, not $version; no deploy pin was changed"
    exit 0
  fi
  if ! [[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    fail "'$version' is neither a stable X.Y.Z version nor an X.Y.Z-<prerelease>"
  fi
  tag="v$version"
  PUSH_TRIED=0
  if [ -n "${BUMP_IMAGE_DIGEST:-}" ] && ! [[ "$BUMP_IMAGE_DIGEST" =~ ^sha256:[0-9a-f]{64}$ ]]; then
    fail "BUMP_IMAGE_DIGEST '$BUMP_IMAGE_DIGEST' is not a sha256 digest"
  fi

  DEST="$branch"
  # An explicit template under TMPDIR: macOS mktemp -d without one ignores
  # TMPDIR and uses the per-user Darwin temporary directory.
  BUMP_TMP="$(mktemp -d "${TMPDIR:-/tmp}/bump-deploy.XXXXXX")"
  # The destination tip is fetched into a ref only this run uses, so a fetch
  # made by anything else in the same repository cannot change what is read.
  BUMP_REF="refs/bump/$$-$RANDOM$RANDOM"
  trap cleanup EXIT
  trap 'exit 143' TERM INT HUP
  wt="$BUMP_TMP/tree"
  mkdir "$BUMP_TMP/out"

  # Other release jobs push to this branch too. Every attempt starts from the
  # tip origin holds at that moment.
  for attempt in 1 2 3 4 5; do
    if ! net git fetch -q origin "+refs/heads/$branch:$BUMP_REF"; then
      fail "Could not fetch $branch from origin"
    fi
    tip="$(git rev-parse --verify -q "$BUMP_REF^{commit}")" \
      || fail "Could not read the fetched tip of $branch"
    git worktree remove --force "$wt" >/dev/null 2>&1 || true
    git worktree add -q --detach "$wt" "$tip"
    apply_pins "$version" "$wt" "$BUMP_TMP/out"
    if [ "${#CHANGED[@]}" -eq 0 ]; then
      if [ "$KEPT_NEWER" -gt 0 ]; then
        echo "::notice::$branch on origin holds a pin newer than $tag; this run changes nothing"
      fi
      echo "Nothing to commit"
      exit 0
    fi
    git -C "$wt" add -- "${CHANGED[@]}"
    # --skip-ci in the first line is what this repository's workflows check to skip
    # a rerun (see the check-skip jobs); GitHub's own [skip ci] marker is not used.
    git -C "$wt" -c user.name="github-actions[bot]" -c user.email="41898282+github-actions[bot]@users.noreply.github.com" \
      commit -q -m "Pins deploy templates and examples to $tag --skip-ci"
    # From here on origin may hold the commit whatever answer comes back.
    PUSH_TRIED=1
    echo "Pushing the deploy pin commit to $branch (attempt $attempt)"
    if net git -C "$wt" push origin "HEAD:refs/heads/$branch"; then
      exit 0
    fi
    echo "Push attempt $attempt failed; fetching $branch again and recomputing the pins"
    pause $((attempt * 5))
  done
  fail "Could not push the deploy pins for $tag to $branch after 5 attempts"
}

main "$@"; exit $?
