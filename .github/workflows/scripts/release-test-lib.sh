#!/usr/bin/env bash
# Shared helpers for the release script tests (*.test.sh in this directory).
#
# Sourced, never executed. Provides:
#   - tool lookup: HELM, COSIGN, CRANE resolve from HELM_BIN / COSIGN_BIN /
#     CRANE_BIN, else from PATH; a missing tool fails the test, never skips it;
#   - a local registry:2 container on a free loopback port;
#   - a `gh` stub backed by a directory, so release scripts can be run without
#     GitHub;
#   - an `aws` stub whose `s3` commands work on a local directory tree;
#   - small assertion helpers that record failures and keep going.
#
# Every helper writes under $WORK, which the caller creates and removes.

FAILED=0
CASES_RUN=0

# fail records a failed assertion with its case ID and message.
fail() { echo "FAIL: $*" >&2; FAILED=1; }

# pass prints a passed case ID.
pass() { echo "ok:   $*"; }

# case_start announces a case so the log shows which case a failure belongs to.
case_start() { CASES_RUN=$((CASES_RUN + 1)); echo "---- $*"; }

# finish prints the summary line and exits non-zero when any case failed.
finish() {
  local name="$1"
  if [[ "$FAILED" -ne 0 ]]; then
    echo "${name}: FAILED (${CASES_RUN} cases run)" >&2
    exit 1
  fi
  echo "${name}: all ${CASES_RUN} cases passed"
}

# cosign_offline: makes the test's cosign calls independent of the network, as
# the lint job's egress allowlist requires. Call it after require_tool COSIGN.
# COSIGN becomes a wrapper that runs cosign with an empty TUF cache and a dead
# proxy, so a call that needs Sigstore's trust root fails here too, and
# TRUSTED_ROOT names an empty trusted root for key verification of bundles
# (`cosign verify-blob --key ... --trusted-root "$TRUSTED_ROOT"`).
cosign_offline() {
  mkdir -p "$WORK/offline-bin" "$WORK/tuf-empty"
  cat > "$WORK/offline-bin/cosign" <<WRAP
#!/usr/bin/env bash
exec env TUF_ROOT="$WORK/tuf-empty" NO_PROXY=127.0.0.1,localhost HTTPS_PROXY=http://127.0.0.1:1 HTTP_PROXY=http://127.0.0.1:1 "$COSIGN" "\$@"
WRAP
  chmod +x "$WORK/offline-bin/cosign"
  COSIGN="$WORK/offline-bin/cosign"
  TRUSTED_ROOT="$WORK/trusted-root.json"
  echo '{"mediaType":"application/vnd.dev.sigstore.trustedroot+json;version=0.1","tlogs":[],"certificateAuthorities":[],"ctlogs":[],"timestampAuthorities":[]}' > "$TRUSTED_ROOT"
}

# require_tool <var> <binary> <env override>: resolves a tool into <var> or
# exits the test with a failure. A test that silently skips proves nothing.
require_tool() {
  local var="$1" bin="$2" override="${3:-}"
  local path=""
  if [[ -n "$override" && -n "${!override:-}" ]]; then
    path="${!override}"
  else
    path="$(command -v "$bin" || true)"
  fi
  if [[ -z "$path" || ! -x "$path" ]]; then
    echo "FAIL: required tool '$bin' not found (set ${override:-PATH})" >&2
    exit 1
  fi
  printf -v "$var" '%s' "$path"
}

# free_port prints a free TCP port on 127.0.0.1.
free_port() {
  python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])'
}

# start_registry starts a throwaway registry:2 on a free loopback port and sets
# REGISTRY_PORT, REGISTRY (host:port) and REGISTRY_CONTAINER. stop_registry
# removes it; callers put stop_registry in their EXIT trap.
start_registry() {
  REGISTRY_PORT="$(free_port)"
  REGISTRY_CONTAINER="release-test-registry-${REGISTRY_PORT}-$$"
  docker run -d --rm --name "$REGISTRY_CONTAINER" \
    -p "127.0.0.1:${REGISTRY_PORT}:5000" registry:2 >/dev/null
  REGISTRY="127.0.0.1:${REGISTRY_PORT}"
  local i
  for i in $(seq 1 50); do
    if curl -fsS "http://${REGISTRY}/v2/" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.2
  done
  echo "FAIL: local registry did not start on ${REGISTRY}" >&2
  exit 1
}

# stop_registry removes the registry container started by start_registry.
stop_registry() {
  if [[ -n "${REGISTRY_CONTAINER:-}" ]]; then
    docker rm -f "$REGISTRY_CONTAINER" >/dev/null 2>&1 || true
  fi
}

# make_gh_stub <root>: writes $root/bin/gh and sets GH_STUB_ROOT.
#
# Releases live in $root/releases/<tag>/<asset files>. Supported calls, with the
# exit codes and messages of the real CLI for the cases release scripts must
# tell apart:
#   gh release view <tag> [--json assets|tagName ...]
#       0 and JSON {"tagName":..,"assets":[{"name":..}]} when present;
#       1 and "release not found" on stderr when absent;
#       1 and "HTTP 502: Bad Gateway" when $root/fail-view exists or
#       $root/fail-view-tags lists the tag.
#   gh release download <tag> --pattern <glob> --dir <dir> [--clobber]
#       1 and "release not found" when absent, 1 and "no assets to download"
#       for a release without assets, 1 and "no assets match the file pattern"
#       when nothing matches, 1 and "HTTP 502" when $root/fail-download exists
#       or $root/fail-download-tags lists the tag or $root/fail-download-patterns
#       lists the pattern.
#   gh release create <tag> [files...] [--title t] [--notes n] [--target sha] [...]
#       1 when the tag exists; 1 when $root/fail-create exists.
#   gh release upload <tag> files... [--clobber]
#       1 when $root/fail-upload exists, 1 when an asset exists and no --clobber.
#   gh api [--paginate] <path> [--jq <expr>]
#       0 and the content of $root/api/<path, every character outside
#       [A-Za-z0-9] replaced by _> (through `jq -c` with --jq); 1 and
#       "Not Found (HTTP 404)" without it; 1 and "HTTP 502" when the file's
#       content is the single word FAIL. With --paginate the files
#       <name>.page2, <name>.page3, ... follow, as further pages; without it
#       only the first page is returned, as the real CLI does.
# Every call is appended to $root/calls, one line each.
make_gh_stub() {
  GH_STUB_ROOT="$1"
  mkdir -p "$GH_STUB_ROOT/bin" "$GH_STUB_ROOT/releases"
  : > "$GH_STUB_ROOT/calls"
  cat > "$GH_STUB_ROOT/bin/gh" <<'GH'
#!/usr/bin/env bash
set -euo pipefail
root="${GH_STUB_ROOT:?}"
echo "gh $*" >> "$root/calls"
if [[ "${1:-}" == "api" ]]; then
  shift; paginate=0; path=""; expr=""
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --paginate) paginate=1; shift ;;
      --jq) expr="$2"; shift 2 ;;
      *) path="$1"; shift ;;
    esac
  done
  f="$root/api/$(printf '%s' "$path" | tr -c 'A-Za-z0-9' '_')"
  [[ -f "$f" ]] || { echo "gh: Not Found (HTTP 404)" >&2; exit 1; }
  pages=("$f")
  if [[ "$paginate" -eq 1 ]]; then for extra in "$f".page*; do [[ -e "$extra" ]] && pages+=("$extra"); done; fi
  for page in "${pages[@]}"; do
    [[ "$(cat "$page")" != "FAIL" ]] || { echo "gh: Bad Gateway (HTTP 502)" >&2; exit 1; }
    if [[ -n "$expr" ]]; then jq -c -r "$expr" "$page"; else cat "$page"; fi
  done
  exit 0
fi
[[ "${1:-}" == "release" ]] || { echo "gh stub: unsupported command: $*" >&2; exit 2; }
sub="${2:-}"; shift 2 || true
tag="${1:-}"; shift || true
rel="$root/releases/$tag"
# Drop repository selectors so scripts may pass -R/--repo.
args=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    -R|--repo) shift 2 ;;
    *) args+=("$1"); shift ;;
  esac
done
set -- "${args[@]+"${args[@]}"}"
case "$sub" in
  view)
    if [[ -e "$root/fail-view" ]] || grep -qxF "$tag" "$root/fail-view-tags" 2>/dev/null; then echo "HTTP 502: Bad Gateway (https://api.github.com/)" >&2; exit 1; fi
    if [[ ! -d "$rel" ]]; then echo "release not found" >&2; exit 1; fi
    python3 - "$tag" "$rel" <<'PY'
import json, os, sys
tag, rel = sys.argv[1], sys.argv[2]
print(json.dumps({"tagName": tag, "assets": [{"name": n} for n in sorted(os.listdir(rel))]}))
PY
    ;;
  download)
    if [[ -e "$root/fail-download" ]] || grep -qxF "$tag" "$root/fail-download-tags" 2>/dev/null; then echo "HTTP 502: Bad Gateway" >&2; exit 1; fi
    [[ -d "$rel" ]] || { echo "release not found" >&2; exit 1; }
    [[ -n "$(ls -A "$rel")" ]] || { echo "no assets to download" >&2; exit 1; }
    pattern="*"; dir="."; output=""
    while [[ $# -gt 0 ]]; do
      case "$1" in
        -p|--pattern) pattern="$2"; shift 2
          if grep -qxF "$pattern" "$root/fail-download-patterns" 2>/dev/null; then echo "HTTP 502: Bad Gateway" >&2; exit 1; fi ;;
        -D|--dir) dir="$2"; shift 2 ;;
        -O|--output) output="$2"; shift 2 ;;
        --clobber|--skip-existing) shift ;;
        *) shift ;;
      esac
    done
    found=0
    for f in "$rel"/*; do
      [[ -e "$f" ]] || continue
      name="$(basename "$f")"
      # shellcheck disable=SC2053
      if [[ "$name" == $pattern ]]; then
        if [[ -n "$output" ]]; then cp "$f" "$output"; else mkdir -p "$dir"; cp "$f" "$dir/$name"; fi
        found=1
      fi
    done
    [[ "$found" -eq 1 ]] || { echo "no assets match the file pattern" >&2; exit 1; }
    ;;
  create)
    if [[ -e "$root/fail-create" ]]; then echo "HTTP 502: Bad Gateway" >&2; exit 1; fi
    [[ ! -d "$rel" ]] || { echo "a release with the same tag name already exists: $tag" >&2; exit 1; }
    mkdir -p "$rel"
    while [[ $# -gt 0 ]]; do
      case "$1" in
        -t|--title|-n|--notes|--target|-F|--notes-file) shift 2 ;;
        --*) shift ;;
        *) f="${1%%#*}"; cp "$f" "$rel/"; shift ;;
      esac
    done
    ;;
  upload)
    if [[ -e "$root/fail-upload" ]]; then echo "HTTP 502: Bad Gateway" >&2; exit 1; fi
    [[ -d "$rel" ]] || { echo "release not found" >&2; exit 1; }
    clobber=0; files=()
    for a in "$@"; do
      case "$a" in --clobber) clobber=1 ;; --*) ;; *) files+=("${a%%#*}") ;; esac
    done
    for f in "${files[@]}"; do
      if [[ -e "$rel/$(basename "$f")" && "$clobber" -eq 0 ]]; then
        echo "asset under the same name already exists: $(basename "$f")" >&2; exit 1
      fi
      cp "$f" "$rel/"
    done
    ;;
  *) echo "gh stub: unsupported release subcommand: $sub" >&2; exit 2 ;;
esac
GH
  chmod +x "$GH_STUB_ROOT/bin/gh"
  export GH_STUB_ROOT
}

# make_aws_stub <root>: writes $root/bin/aws and sets AWS_STUB_ROOT.
#
# s3://<bucket>/<key> maps to $root/s3/<bucket>/<key>. Supported:
#   aws s3 cp <src> <dst> [--recursive] [--exclude <glob>]... [...]
#   aws s3 sync <src> <dst> [--delete] [...]   (copies a file only when it is
#       missing at the destination, its size differs, or the source is newer,
#       as the real CLI does)
#   aws s3 ls <s3 prefix>      (exit 1 when the prefix holds nothing)
# Unknown flags (--endpoint-url, --profile, --no-progress) are ignored.
# A destination key listed in $root/fail-keys (one glob per line) fails with
# exit 1, so tests can make one upload fail.
make_aws_stub() {
  AWS_STUB_ROOT="$1"
  mkdir -p "$AWS_STUB_ROOT/bin" "$AWS_STUB_ROOT/s3"
  : > "$AWS_STUB_ROOT/calls"
  cat > "$AWS_STUB_ROOT/bin/aws" <<'AWS'
#!/usr/bin/env bash
set -euo pipefail
root="${AWS_STUB_ROOT:?}"
echo "aws $*" >> "$root/calls"
[[ "${1:-}" == "s3" ]] || { echo "aws stub: unsupported: $*" >&2; exit 2; }
sub="$2"; shift 2
pos=(); recursive=0; delete=0; excludes=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --recursive) recursive=1; shift ;;
    --delete) delete=1; shift ;;
    --exclude) excludes+=("$2"); shift 2 ;;
    --endpoint-url|--profile|--region|--content-type|--cache-control) shift 2 ;;
    --*) shift ;;
    *) pos+=("$1"); shift ;;
  esac
done
map() { local p="$1"; if [[ "$p" == s3://* ]]; then echo "$root/s3/${p#s3://}"; else echo "$p"; fi; }
blocked() {
  local key="$1"
  [[ -f "$root/fail-keys" ]] || return 1
  while IFS= read -r g; do
    [[ -n "$g" ]] || continue
    # shellcheck disable=SC2053
    [[ "$key" == $g ]] && return 0
  done < "$root/fail-keys"
  return 1
}
case "$sub" in
  cp)
    src="$(map "${pos[0]}")"; dst_uri="${pos[1]}"; dst="$(map "$dst_uri")"
    if [[ "$recursive" -eq 1 ]]; then
      (cd "$src" && find . -type f | sed 's|^\./||') | while IFS= read -r rel; do
        skip=0
        # shellcheck disable=SC2053
        for g in "${excludes[@]+"${excludes[@]}"}"; do [[ "$rel" == $g ]] && skip=1; done
        [[ "$skip" -eq 0 ]] || continue
        if blocked "${dst_uri%/}/$rel"; then echo "upload failed: ${dst_uri%/}/$rel" >&2; exit 1; fi
        mkdir -p "$(dirname "$dst/$rel")"; cp "$src/$rel" "$dst/$rel"
      done
    else
      if [[ "$dst_uri" == */ ]]; then dst="$dst$(basename "$src")"; dst_uri="$dst_uri$(basename "$src")"; fi
      if blocked "$dst_uri"; then echo "upload failed: $dst_uri" >&2; exit 1; fi
      mkdir -p "$(dirname "$dst")"; cp "$src" "$dst"
    fi
    ;;
  sync)
    src="$(map "${pos[0]}")"; dst="$(map "${pos[1]}")"
    mkdir -p "$dst"
    if [[ "$delete" -eq 1 ]]; then
      (cd "$dst" && find . -type f | sed 's|^\./||') | while IFS= read -r rel; do
        [[ -e "$src/$rel" ]] || rm -f "$dst/$rel"
      done
    fi
    (cd "$src" && find . -type f | sed 's|^\./||') | while IFS= read -r rel; do
      if [[ -e "$dst/$rel" && "$(stat -c %s "$src/$rel")" == "$(stat -c %s "$dst/$rel")" && ! "$src/$rel" -nt "$dst/$rel" ]]; then continue; fi
      mkdir -p "$(dirname "$dst/$rel")"; cp "$src/$rel" "$dst/$rel"
    done
    ;;
  ls)
    p="$(map "${pos[0]}")"
    if [[ -d "$p" ]] && [[ -n "$(ls -A "$p")" ]]; then ls -1 "$p"; else exit 1; fi
    ;;
  *) echo "aws stub: unsupported s3 subcommand: $sub" >&2; exit 2 ;;
esac
AWS
  chmod +x "$AWS_STUB_ROOT/bin/aws"
  export AWS_STUB_ROOT
}

# sha256_of <file>: prints the hex SHA-256 of a file.
sha256_of() { sha256sum "$1" | awk '{print $1}'; }

# yaml_get <file> <python expression over `d`>: evaluates an expression over the
# parsed YAML document and prints the result (JSON for containers).
yaml_get() {
  python3 - "$1" "$2" <<'PY'
import json, sys, yaml
with open(sys.argv[1]) as fh:
    d = yaml.safe_load(fh)
v = eval(sys.argv[2], {"d": d})
print(json.dumps(v) if isinstance(v, (dict, list)) else ("" if v is None else v))
PY
}
