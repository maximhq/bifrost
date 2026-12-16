#!/usr/bin/env bash
set -euo pipefail

# Tests for resolve-scan-commit.sh: the commit the vulnerability gate scans is
# the one bifrost-http-prep left when prep succeeded, the branch tip only for
# a docker-only release, and an error otherwise.
#
# A bare repository stands in for origin.
#
# Needs: git.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SUT="$SCRIPT_DIR/resolve-scan-commit.sh"
# shellcheck source=release-test-lib.sh
source "$SCRIPT_DIR/release-test-lib.sh"

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT
G=(git -c user.name=t -c user.email=t@example.com -c commit.gpgsign=false)

git init -q --bare -b main "$WORK/origin.git"
git clone -q "$WORK/origin.git" "$WORK/dev" 2>/dev/null
echo tip > "$WORK/dev/file"
"${G[@]}" -C "$WORK/dev" add file
"${G[@]}" -C "$WORK/dev" commit -qm tip
"${G[@]}" -C "$WORK/dev" push -q origin HEAD:main
TIP="$(git -C "$WORK/dev" rev-parse HEAD)"
PREP="0123456789abcdef0123456789abcdef01234567"
UPPER="$(tr a-f A-F <<< "$PREP")"

# resolve <name> <args...>: runs the script with GITHUB_OUTPUT set; leaves the
# exit code in RC, stdout in OUT and the output file in $WORK/<name>.out.
resolve() {
  local name="$1"
  shift
  : > "$WORK/$name.out"
  set +e
  OUT="$(GITHUB_OUTPUT="$WORK/$name.out" bash "$SUT" "$@" 2> "$WORK/$name.log")"
  RC=$?
  set -e
}

# ---------------------------------------------------------------------------
# RS-01: prep succeeded: the commit prep left, never the branch tip.
# ---------------------------------------------------------------------------
case_start "RS-01 a successful prep gives its commit"
for gateway in true false; do
  resolve "prep-$gateway" success "$PREP" "$gateway" "$WORK/origin.git" main
  [[ "$RC" -eq 0 && "$OUT" == "$PREP" && "$(cat "$WORK/prep-$gateway.out")" == "sha=$PREP" ]] \
    || fail "RS-01 prep success (gateway $gateway) gave exit $RC, '$OUT': $(cat "$WORK/prep-$gateway.log")"
done

# ---------------------------------------------------------------------------
# RS-02: a docker-only release (prep skipped, no gateway version due) scans
# the branch tip.
# ---------------------------------------------------------------------------
case_start "RS-02 a docker-only release gives the branch tip"
resolve docker skipped "" false "$WORK/origin.git" main
[[ "$RC" -eq 0 && "$OUT" == "$TIP" && "$(cat "$WORK/docker.out")" == "sha=$TIP" ]] \
  || fail "RS-02 docker-only gave exit $RC, '$OUT': $(cat "$WORK/docker.log")"

# ---------------------------------------------------------------------------
# RS-03: every other input is an error and writes no output; a skipped prep
# reads the branch tip only when the gateway release flag is the literal false.
# ---------------------------------------------------------------------------
case_start "RS-03 missing or malformed inputs are errors"
i=0
for args in "success||true|$WORK/origin.git|main" "success|${PREP:0:39}|true|$WORK/origin.git|main" \
  "success|$UPPER|true|$WORK/origin.git|main" "success|main|true|$WORK/origin.git|main" \
  "skipped||true|$WORK/origin.git|main" "skipped|$PREP|true|$WORK/origin.git|main" \
  "failure|$PREP|true|$WORK/origin.git|main" "cancelled|$PREP|true|$WORK/origin.git|main" \
  "||false|$WORK/origin.git|main" "skipped||false|$WORK/origin.git|" "skipped||false||main" \
  "skipped||false|$WORK/origin.git|other" "skipped||false|$WORK/missing.git|main" \
  "skipped|||$WORK/origin.git|main" "skipped||False|$WORK/origin.git|main" "skipped||0|$WORK/origin.git|main" \
  "skipped||no|$WORK/origin.git|main" "skipped|| false|$WORK/origin.git|main"; do
  i=$((i + 1))
  IFS='|' read -r -a parts <<< "$args|"
  resolve "bad$i" "${parts[@]:0:5}"
  [[ "$RC" -ne 0 && -z "$OUT" && ! -s "$WORK/bad$i.out" ]] \
    || fail "RS-03 '$args' was accepted (exit $RC, '$OUT')"
  [[ "$RC" -eq 2 ]] || grep -q '^::error::' "$WORK/bad$i.log" \
    || fail "RS-03 '$args' failed without an error annotation: $(cat "$WORK/bad$i.log")"
done
resolve fourargs success "$PREP" true "$WORK/origin.git"
[[ "$RC" -eq 2 && ! -s "$WORK/fourargs.out" ]] || fail "RS-03 four arguments were accepted (exit $RC)"

# ---------------------------------------------------------------------------
# RS-04: a docker-only release with no repository or no branch says so.
# ---------------------------------------------------------------------------
case_start "RS-04 a missing repository or branch is named"
resolve norepo skipped "" false "" main
resolve nobranch skipped "" false "$WORK/origin.git" ""
for name in norepo nobranch; do
  grep -qF '::error::cannot resolve the commit to scan: no repository or branch to read the tip of' "$WORK/$name.log" \
    || fail "RS-04 $name failed without naming the missing input: $(cat "$WORK/$name.log")"
done

# ---------------------------------------------------------------------------
# RS-05: the tip is read from the branch itself: a tag with the branch's name
# and a branch whose name ends with it do not change the commit.
# ---------------------------------------------------------------------------
case_start "RS-05 only the branch ref gives the tip"
echo other > "$WORK/dev/file"
"${G[@]}" -C "$WORK/dev" commit -qam other
OTHER="$(git -C "$WORK/dev" rev-parse HEAD)"
"${G[@]}" -C "$WORK/dev" push -q origin "$OTHER:refs/tags/main" "$OTHER:refs/heads/x/main"
resolve refs skipped "" false "$WORK/origin.git" main
[[ "$RC" -eq 0 && "$OUT" == "$TIP" ]] || fail "RS-05 a tag or branch ending in main changed the tip (exit $RC, '$OUT'): $(cat "$WORK/refs.log")"

# ---------------------------------------------------------------------------
# RS-06: a skipped prep with a gateway release due names that reason.
# ---------------------------------------------------------------------------
case_start "RS-06 a skipped prep with a gateway release due is named"
resolve due skipped "" true "$WORK/origin.git" main
[[ "$RC" -eq 1 && ! -s "$WORK/due.out" ]] || fail "RS-06 a skipped prep with a gateway release due was accepted (exit $RC)"
grep -qF '::error::cannot resolve the commit to scan: bifrost-http-prep was skipped although a gateway release is due' "$WORK/due.log" \
  || fail "RS-06 the error does not name the due gateway release: $(cat "$WORK/due.log")"

finish resolve-scan-commit.test.sh
