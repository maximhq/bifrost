#!/usr/bin/env bash
set -uo pipefail

# Tests publish-tag.sh, which release scripts use to put tags on GitHub. Uses a
# real throwaway git repository and a fake `gh` on PATH, so this runs offline
# and never creates a real tag.
#
# Usage: ./publish-tag.test.sh

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PUBLISH="${SCRIPT_DIR}/publish-tag.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

TAG_OBJECT="1111111111111111111111111111111111111111"
OTHER_COMMIT="2222222222222222222222222222222222222222"

mkdir -p "$WORK/bin" "$WORK/repo"
# Answers from files the cases write, and records every POST. --jq is applied
# with the real jq so the script's filters are exercised.
cat > "$WORK/bin/gh" <<FAKE
#!/usr/bin/env bash
WORK="$WORK"
TAG_OBJECT="$TAG_OBJECT"
FAKE
cat >> "$WORK/bin/gh" <<'FAKE'
[[ "$1" == api ]] || exit 2
shift
method=GET path="" filter="." input="" fields=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --method) method="$2"; shift 2 ;;
    --jq) filter="$2"; shift 2 ;;
    --input) input="$2"; shift 2 ;;
    -f) fields+=("$2"); shift 2 ;;
    --silent) shift ;;
    *) path="$1"; shift ;;
  esac
done
case "$method $path" in
  "GET repos/o/r/git/matching-refs/tags/"*)
    [[ -f "$WORK/down" ]] && { echo "gh: HTTP 502" >&2; exit 1; }
    cat "$WORK/refs.json" ;;
  "GET repos/o/r/git/tags/$TAG_OBJECT") jq -r "$filter" "$WORK/tag.json" ;;
  "POST repos/o/r/git/tags")
    [[ "$input" == - ]] || exit 2
    cat > "$WORK/posted-tag.json"
    jq -n --arg sha "$TAG_OBJECT" '{sha: $sha}' | jq -r "$filter" ;;
  "POST repos/o/r/git/refs")
    [[ -f "$WORK/refuse" ]] && { echo "gh: HTTP 403" >&2; exit 1; }
    printf '%s\n' "${fields[@]}" > "$WORK/posted-ref" ;;
  *) echo "unexpected call: $method $path" >&2; exit 2 ;;
esac
FAKE
chmod +x "$WORK/bin/gh"

cd "$WORK/repo" || exit 1
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null
git init -q .
git config user.name "github-actions[bot]"
git config user.email "bot@example.com"
git commit -q --allow-empty -m "init"
COMMIT="$(git rev-parse HEAD)"
CHANGELOG=$'- feat: "quoted" `code` $HOME and \\ backslash\n  <Warning>\n  indented 🏷️\n  </Warning>'
git tag core/v1.2.0 -m "Release core v1.2.0" -m "$CHANGELOG"
git tag cli-light

passed=0
failed=0
check() {
  local label="$1"; shift
  if "$@"; then
    echo "  ok - $label"; passed=$((passed + 1))
  else
    echo "FAIL: $label" >&2; sed 's/^/    /' "$WORK/log" >&2; failed=$((failed + 1))
  fi
}
reset() {
  rm -f "$WORK"/{posted-ref,posted-tag.json,down,refuse}
  echo '[]' > "$WORK/refs.json"
}
run() { PATH="$WORK/bin:$PATH" GITHUB_REPOSITORY=o/r bash "$PUBLISH" "$@" > "$WORK/log" 2>&1; }
refused() { ! run "$@"; }
posted_ref() { [[ "$(cat "$WORK/posted-ref" 2>/dev/null)" == "ref=refs/tags/$1"$'\n'"sha=$2" ]]; }
nothing_posted() { [[ ! -e "$WORK/posted-ref" && ! -e "$WORK/posted-tag.json" ]]; }
tag_field() { [[ "$(jq -r "$1" "$WORK/posted-tag.json")" == "$2" ]]; }

reset
check "annotated tag publishes" run core/v1.2.0
check "ref points at the tag object" posted_ref core/v1.2.0 "$TAG_OBJECT"
check "tag object points at the commit" tag_field '"\(.type) \(.object)"' "commit $COMMIT"
check "message is unchanged" tag_field .message "$(git tag -l --format='%(contents)' core/v1.2.0)"
check "message holds the changelog" tag_field .message "Release core v1.2.0"$'\n\n'"$CHANGELOG"
check "tagger is kept" tag_field '"\(.tagger.name) \(.tagger.email)"' "github-actions[bot] bot@example.com"

reset
check "lightweight tag publishes" run cli-light
check "ref points at the commit" posted_ref cli-light "$COMMIT"
check "no tag object is created" test ! -e "$WORK/posted-tag.json"

reset
echo "[{\"ref\":\"refs/tags/core/v1.2.0-rc1\",\"object\":{\"type\":\"commit\",\"sha\":\"$OTHER_COMMIT\"}}]" > "$WORK/refs.json"
check "a longer tag with the same prefix is not a match" run core/v1.2.0
check "tag is still published" posted_ref core/v1.2.0 "$TAG_OBJECT"

reset
echo "[{\"ref\":\"refs/tags/core/v1.2.0\",\"object\":{\"type\":\"tag\",\"sha\":\"$TAG_OBJECT\"}}]" > "$WORK/refs.json"
echo "{\"object\":{\"sha\":\"$COMMIT\"}}" > "$WORK/tag.json"
check "tag already published at the same commit succeeds" run core/v1.2.0
check "nothing is written" nothing_posted
echo "{\"object\":{\"sha\":\"$OTHER_COMMIT\"}}" > "$WORK/tag.json"
check "tag published at another commit is refused" refused core/v1.2.0
check "the other tag is left alone" nothing_posted

reset; touch "$WORK/down"
check "failed lookup is an error, not a missing tag" refused core/v1.2.0
check "nothing is written after a failed lookup" nothing_posted
reset; touch "$WORK/refuse"
check "refused ref creation fails" refused core/v1.2.0
reset
check "tag missing locally is refused" refused core/v9.9.9
check "no arguments is refused" refused

# Every release path must go through publish-tag.sh.
tag_pushes() { grep -nE 'git push .*TAG' "$SCRIPT_DIR"/*.sh "$SCRIPT_DIR"/../*.yml | grep -v 'publish-tag'; }
tag_pushes > "$WORK/log"
check "no release script or workflow pushes a tag with git push" test ! -s "$WORK/log"

# publish-tag.sh runs with a token that can write to the repository, so every job
# that reaches it must block outbound calls and still allow the GitHub API.
unblocked_publishers() {
  python3 - "$SCRIPT_DIR/.." <<'PY'
import glob, sys
import yaml

SCRIPTS = ("publish-tag.sh", "release-core.sh", "release-framework.sh", "release-all-plugins.sh",
           "release-bifrost-http-finalize.sh", "release-cli.sh", "release-bifrost-migration-cli.sh",
           "create-npx-release.sh")
found = set()
for path in sorted(glob.glob(sys.argv[1] + "/*.yml")):
    for name, job in yaml.safe_load(open(path))["jobs"].items():
        steps = job.get("steps") or []
        used = {s for s in SCRIPTS for step in steps if "scripts/" + s in step.get("run", "")}
        if not used:
            continue
        found |= used
        policy = next((step.get("with", {}) for step in steps if "harden-runner" in step.get("uses", "")), {})
        if policy.get("egress-policy") != "block" or "api.github.com:443" not in policy.get("allowed-endpoints", "").split():
            print(f"{path}: job {name} does not block egress, or omits api.github.com:443")
for script in sorted(set(SCRIPTS) - found):
    print(f"no workflow job runs {script}")
PY
}
unblocked_publishers > "$WORK/log" 2>&1
check "every job that publishes tags blocks egress and allows the GitHub API" test ! -s "$WORK/log"

echo "$passed passed, $failed failed"
[[ "$failed" -eq 0 ]]
