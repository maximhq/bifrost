#!/usr/bin/env bash
set -euo pipefail

# Tests for update-helm-index.sh, the script that publishes the Helm chart: it
# creates the GitHub release for a new chart version, pushes the OCI copy, and
# writes the Pages directory (index.yaml, the released archive and the chart
# source) that helm-release.yml deploys to gh-pages/helm-charts.
#
# Runs with a real `helm`, a local registry:2 as the OCI registry, and a `gh`
# stub holding the releases. Nothing leaves the machine.
#
# Needs: helm (HELM_BIN), docker, python3 with PyYAML, curl; gitleaks
# (GITLEAKS_BIN) for the example-file case.
#
# Interface under test (update-helm-index.sh):
#   MODE=publish|check (default publish)
#   CHART_DIR        chart source directory (default helm-charts/bifrost)
#   PAGES_DIR        current gh-pages helm-charts/ content (publish; required)
#   OUT_DIR          where the publish set is written (publish; required)
#   GITHUB_REF       ref of the run (publish; required)
#   PROTECTED_REF    the only ref allowed to publish (default refs/heads/main)
#   GITHUB_SHA       commit passed to `gh release create --target`
#   RELEASE_URL_BASE default https://github.com/maximhq/bifrost/releases/download
#   OCI_REPO         default oci://ghcr.io/maximhq/helm-charts
#   PLAIN_HTTP_REGISTRY=1  pass --plain-http to helm registry commands
# Exit codes: 0 ok; 1 unexpected error (gh error other than "release not found",
# unreadable index, helm failure); 3 ref not allowed to publish; 4 the version
# is released with different chart contents (message names the version and asks
# for a Chart.yaml version bump); 5 the release lacks its archive while the index
# or OCI already serves that version; 6 OCI holds that version with other bytes.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
SUT="$SCRIPT_DIR/update-helm-index.sh"
# shellcheck source=release-test-lib.sh
source "$SCRIPT_DIR/release-test-lib.sh"

WORK="$(mktemp -d)"
cleanup() { stop_registry; [[ -n "${HTTP_PID:-}" ]] && kill "$HTTP_PID" 2>/dev/null; rm -rf "${WORK:?}"; }
trap cleanup EXIT

require_tool HELM helm HELM_BIN
command -v docker >/dev/null || { echo "FAIL: docker not found" >&2; exit 1; }
export HELM_CONFIG_HOME="$WORK/helm/config" HELM_CACHE_HOME="$WORK/helm/cache" HELM_DATA_HOME="$WORK/helm/data"
export HELM_REGISTRY_CONFIG="$WORK/helm/registry.json"

DEFAULT_BASE="https://github.com/maximhq/bifrost/releases/download"
start_registry
OCI="oci://${REGISTRY}/helm-charts"

# mkchart <dir> <version> <values text>: a minimal chart named bifrost.
mkchart() {
  rm -rf "${1:?}"; mkdir -p "$1/templates"
  printf 'apiVersion: v2\nname: bifrost\ndescription: test chart\ntype: application\nversion: %s\nappVersion: "1.0.0"\n' "$2" > "$1/Chart.yaml"
  printf '%s\n' "$3" > "$1/values.yaml"
  printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}\ndata:\n  v: {{ .Values.v | quote }}\n' > "$1/templates/cm.yaml"
}

# package_at <chart dir> <out dir> <touch time>: packages with every file's
# mtime set, so two calls with different times give the same chart contents in
# different archive bytes, as two fresh checkouts do.
package_at() {
  find "$1" -exec touch -d "$3" {} +
  mkdir -p "$2"
  "$HELM" package "$1" -d "$2" >/dev/null
  ls "$2"/bifrost-*.tgz
}

# mkindex <out> <json list of {version,digest,url,created}>: a Helm repo index.
mkindex() {
  python3 - "$1" "$2" <<'PY'
import json, sys, yaml
out, entries = sys.argv[1], json.loads(sys.argv[2])
doc = {"apiVersion": "v1", "entries": {"bifrost": [
    {"apiVersion": "v2", "appVersion": "1.0.0", "created": e["created"], "description": "test chart",
     "digest": e["digest"], "name": "bifrost", "type": "application", "urls": [e["url"]], "version": e["version"]}
    for e in entries]}, "generated": "2026-12-01T00:00:00Z"}
with open(out, "w") as fh:
    yaml.safe_dump(doc, fh)
PY
}

# entry <index> <version> <field>: one field of one index entry ("" when absent).
entry() {
  [[ -f "$1" ]] || return 0
  python3 - "$1" "$2" "$3" <<'PY' || true
import sys, yaml
d = yaml.safe_load(open(sys.argv[1])) or {}
for e in (d.get("entries") or {}).get("bifrost") or []:
    if str(e.get("version")) == sys.argv[2]:
        v = e.get(sys.argv[3])
        print(v[0] if isinstance(v, list) else v)
        break
PY
}

# entries_except <index> <version>: every other entry, canonical JSON, for
# "kept as it was" comparisons.
entries_except() {
  [[ -f "$1" ]] || { echo missing; return 0; }
  python3 - "$1" "$2" <<'PY' || true
import json, sys, yaml
d = yaml.safe_load(open(sys.argv[1]))
print(json.dumps(sorted([e for e in d["entries"]["bifrost"] if str(e["version"]) != sys.argv[2]],
                        key=lambda e: str(e["version"])), sort_keys=True, default=str))
PY
}

# oci_sha <version>: SHA-256 of the archive OCI serves for a version, or "none".
oci_sha() {
  local d="$WORK/ocipull.$RANDOM"
  mkdir -p "$d"
  if "$HELM" pull "${OCI}/bifrost" --version "$1" --plain-http -d "$d" >/dev/null 2>&1; then
    sha256_of "$d/bifrost-$1.tgz"
  else
    echo none
  fi
}

# oci_push <archive>: seeds the OCI registry directly.
oci_push() { "$HELM" push "$1" "$OCI" --plain-http >/dev/null 2>&1; }

# run_sut <name> [VAR=value ...]: runs the script with the stub gh first on
# PATH and the local registry; output in $WORK/<name>.log, exit code in RC.
run_sut() {
  local name="$1"; shift
  set +e
  env PATH="$GH_STUB_ROOT/bin:$(dirname "$HELM"):$PATH" \
    GITHUB_REF=refs/heads/main GITHUB_SHA=0123456789abcdef0123456789abcdef01234567 \
    OCI_REPO="$OCI" PLAIN_HTTP_REGISTRY=1 GITHUB_OUTPUT="$WORK/$name.out" "$@" \
    bash "$SUT" > "$WORK/$name.log" 2>&1
  RC=$?
  set -e
}

# fresh <name>: a new gh stub root, pages dir and out dir for one case.
fresh() {
  CASE="${WORK:?}/${1:?}"; rm -rf "${CASE:?}"; mkdir -p "$CASE/pages" "$CASE/out"
  make_gh_stub "$CASE/gh"
}

calls_matching() { grep -c -- "$1" "$GH_STUB_ROOT/calls" || true; }

if [[ ! -f "$SUT" ]]; then
  fail "update-helm-index.sh does not exist at $SUT"
fi

# ---------------------------------------------------------------------------
# HI-01: a second run after a new release changes nothing. Today's workflow
# repackages on every run and merges with the fresh archive preferred, so the
# second run rewrites the digest to bytes nobody published.
# ---------------------------------------------------------------------------
case_start "HI-01 second run keeps the released digest"
fresh hi01
mkchart "$CASE/chart" 2.1.60 'v: one'
OLD="$(package_at "$CASE/chart" "$CASE/old" '2026-11-01 10:00')"
mkindex "$CASE/pages/index.yaml" "[{\"version\":\"2.1.59\",\"digest\":\"$(sha256_of "$OLD")\",\"url\":\"$DEFAULT_BASE/helm-chart-v2.1.59/bifrost-2.1.59.tgz\",\"created\":\"2026-11-01T10:00:00Z\"}]"
find "$CASE/chart" -exec touch -d '2026-12-01 10:00' {} +
run_sut hi01-run1 CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out"
if [[ "$RC" -ne 0 ]]; then
  fail "HI-01 first run exited $RC: $(tail -3 "$WORK/hi01-run1.log")"
else
  ASSET="$GH_STUB_ROOT/releases/helm-chart-v2.1.60/bifrost-2.1.60.tgz"
  [[ -f "$ASSET" ]] || fail "HI-01 first run created no release asset"
  D1="$(entry "$CASE/out/index.yaml" 2.1.60 digest)"
  [[ "$D1" == "$(sha256_of "$ASSET")" ]] || fail "HI-01 index digest $D1 is not the release asset's"
  grep -qx "sha256=$D1" "$WORK/hi01-run1.out" || fail "HI-01 the published archive's SHA-256 is not a step output for the signing job"
  [[ "$(oci_sha 2.1.60)" == "$(sha256_of "$ASSET")" ]] || fail "HI-01 OCI archive is not the release asset"
  C1="$(entry "$CASE/out/index.yaml" 2.1.60 created)"
  # Second run: a fresh checkout (new mtimes) and the Pages content the first run wrote.
  mkdir -p "$CASE/pages2" "$CASE/out2"; cp -r "$CASE/out/." "$CASE/pages2/"
  find "$CASE/chart" -exec touch -d '2026-12-02 11:00' {} +
  CREATES_BEFORE="$(calls_matching 'release create')"
  run_sut hi01-run2 CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages2" OUT_DIR="$CASE/out2"
  [[ "$RC" -eq 0 ]] || fail "HI-01 second run exited $RC: $(tail -3 "$WORK/hi01-run2.log")"
  D2="$(entry "$CASE/out2/index.yaml" 2.1.60 digest)"
  [[ "$D2" == "$D1" ]] || fail "HI-01 second run changed the digest: $D1 -> $D2"
  [[ "$(entry "$CASE/out2/index.yaml" 2.1.60 created)" == "$C1" ]] || fail "HI-01 second run changed the created time"
  [[ "$(calls_matching 'release create')" == "$CREATES_BEFORE" ]] || fail "HI-01 second run created a release again"
  [[ "$(oci_sha 2.1.60)" == "$(sha256_of "$ASSET")" ]] || fail "HI-01 second run changed the OCI archive"
  cmp -s "$CASE/out2/bifrost-2.1.60.tgz" "$ASSET" || fail "HI-01 published archive differs from the release asset"
  # Regression: index URL keeps today's form.
  [[ "$(entry "$CASE/out2/index.yaml" 2.1.60 urls)" == "$DEFAULT_BASE/helm-chart-v2.1.60/bifrost-2.1.60.tgz" ]] \
    || fail "HI-01 index URL changed form: $(entry "$CASE/out2/index.yaml" 2.1.60 urls)"
  [[ "$(entries_except "$CASE/out2/index.yaml" 2.1.60)" == "$(entries_except "$CASE/pages/index.yaml" 2.1.60)" ]] \
    || fail "HI-01 other entries were changed"
fi

# ---------------------------------------------------------------------------
# HI-02: the release exists but the Pages index never got its entry (a failed
# Pages step). The entry is written from the release asset's bytes.
# ---------------------------------------------------------------------------
case_start "HI-02 stale index gets the entry from the release asset"
fresh hi02
mkchart "$CASE/chart" 2.1.61 'v: two'
REL="$(package_at "$CASE/chart" "$CASE/rel" '2026-11-05 09:00')"
mkdir -p "$GH_STUB_ROOT/releases/helm-chart-v2.1.61"; cp "$REL" "$GH_STUB_ROOT/releases/helm-chart-v2.1.61/"
oci_push "$REL"
mkindex "$CASE/pages/index.yaml" "[{\"version\":\"2.1.40\",\"digest\":\"aaaa\",\"url\":\"$DEFAULT_BASE/helm-chart-v2.1.40/bifrost-2.1.40.tgz\",\"created\":\"2026-01-01T00:00:00Z\"}]"
find "$CASE/chart" -exec touch -d '2026-12-03 09:00' {} +
run_sut hi02 CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out"
[[ "$RC" -eq 0 ]] || fail "HI-02 exited $RC: $(tail -3 "$WORK/hi02.log")"
[[ "$(entry "$CASE/out/index.yaml" 2.1.61 digest 2>/dev/null)" == "$(sha256_of "$REL")" ]] || fail "HI-02 entry digest is not the release asset's"
[[ "$(calls_matching 'release create')" == 0 ]] || fail "HI-02 created a release that already existed"
[[ "$(entries_except "$CASE/out/index.yaml" 2.1.61 2>/dev/null)" == "$(entries_except "$CASE/pages/index.yaml" 2.1.61)" ]] || fail "HI-02 other entries changed"

# ---------------------------------------------------------------------------
# HI-03: a manual dispatch on another ref publishes nothing. PROTECTED_REF may
# list several refs; any ref outside the list is refused.
# ---------------------------------------------------------------------------
case_start "HI-03 dispatch on another ref is refused before any write"
fresh hi03
mkchart "$CASE/chart" 2.1.62 'v: three'
mkindex "$CASE/pages/index.yaml" '[]'
run_sut hi03 CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out" GITHUB_REF=refs/heads/feature/x
[[ "$RC" -eq 3 ]] || fail "HI-03 expected exit 3, got $RC"
grep -q 'refs/heads/feature/x' "$WORK/hi03.log" || fail "HI-03 message does not name the refused ref"
[[ "$(calls_matching 'release create')$(calls_matching 'release upload')" == "00" ]] || fail "HI-03 touched releases"
[[ "$(oci_sha 2.1.62)" == none ]] || fail "HI-03 pushed to OCI"
[[ ! -e "$CASE/out/index.yaml" ]] || fail "HI-03 wrote an index"
# A tag ref is not the protected branch either.
run_sut hi03b CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out" GITHUB_REF=refs/tags/helm-chart-v2.1.62
[[ "$RC" -eq 3 ]] || fail "HI-03b tag ref: expected exit 3, got $RC"
# The list form used by helm-release.yml: both listed refs pass the ref check,
# any other ref is still refused.
run_sut hi03c CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out" \
  PROTECTED_REF="refs/heads/main refs/heads/v1.5.0" GITHUB_REF=refs/heads/v1.5.1
[[ "$RC" -eq 3 ]] || fail "HI-03c ref outside the list: expected exit 3, got $RC"
[[ ! -e "$CASE/out/index.yaml" ]] || fail "HI-03c wrote an index"
fresh hi03d
mkchart "$CASE/chart" 2.1.62 'v: three'
mkindex "$CASE/pages/index.yaml" '[]'
run_sut hi03d CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out" \
  PROTECTED_REF="refs/heads/main refs/heads/v1.5.0" GITHUB_REF=refs/heads/v1.5.0
[[ "$RC" -eq 0 ]] || fail "HI-03d a listed ref was refused: exit $RC: $(tail -3 "$WORK/hi03d.log")"
[[ -f "$CASE/out/index.yaml" ]] || fail "HI-03d a listed ref published no index"

# ---------------------------------------------------------------------------
# HI-04: the release exists without its archive (upload failed). With nothing
# published for the version anywhere else, the archive is packaged, uploaded,
# pushed to OCI and indexed from the same bytes. When the index already serves
# the version, the bytes cannot be reproduced: exit 5, nothing written.
# ---------------------------------------------------------------------------
case_start "HI-04 missing release asset"
fresh hi04
mkchart "$CASE/chart" 2.1.63 'v: four'
mkdir -p "$GH_STUB_ROOT/releases/helm-chart-v2.1.63"
mkindex "$CASE/pages/index.yaml" '[]'
run_sut hi04 CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out"
[[ "$RC" -eq 0 ]] || fail "HI-04 exited $RC: $(tail -3 "$WORK/hi04.log")"
UP="$GH_STUB_ROOT/releases/helm-chart-v2.1.63/bifrost-2.1.63.tgz"
if [[ -f "$UP" ]]; then
  [[ "$(entry "$CASE/out/index.yaml" 2.1.63 digest)" == "$(sha256_of "$UP")" ]] || fail "HI-04 index digest is not the uploaded asset's"
  [[ "$(oci_sha 2.1.63)" == "$(sha256_of "$UP")" ]] || fail "HI-04 OCI archive is not the uploaded asset"
else
  fail "HI-04 the missing asset was not uploaded"
fi
fresh hi04b
mkchart "$CASE/chart" 2.1.64 'v: four-b'
mkdir -p "$GH_STUB_ROOT/releases/helm-chart-v2.1.64"
mkindex "$CASE/pages/index.yaml" "[{\"version\":\"2.1.64\",\"digest\":\"bbbb\",\"url\":\"$DEFAULT_BASE/helm-chart-v2.1.64/bifrost-2.1.64.tgz\",\"created\":\"2026-11-01T00:00:00Z\"}]"
run_sut hi04b CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out"
[[ "$RC" -eq 5 ]] || fail "HI-04b expected exit 5, got $RC"
[[ ! -e "$GH_STUB_ROOT/releases/helm-chart-v2.1.64/bifrost-2.1.64.tgz" ]] || fail "HI-04b uploaded an archive the index does not describe"
[[ ! -e "$CASE/out/index.yaml" ]] || fail "HI-04b wrote an index"
# The whole release is gone while the index serves the version. With the served
# archive on Pages the release is recreated from those bytes (c); without the
# bytes nothing is created (d); with a changed chart the version must be bumped (e).
for sub in c d e; do
  fresh "hi04$sub"
  case "$sub" in c) SV=2.1.65 ;; d) SV=2.1.66 ;; e) SV=2.1.67 ;; esac
  mkchart "$CASE/chart" "$SV" 'v: served'
  A="$(package_at "$CASE/chart" "$CASE/served" '2026-11-10 10:00')"
  mkindex "$CASE/pages/index.yaml" "[{\"version\":\"$SV\",\"digest\":\"$(sha256_of "$A")\",\"url\":\"$DEFAULT_BASE/helm-chart-v$SV/bifrost-$SV.tgz\",\"created\":\"2026-11-10T10:00:00Z\"}]"
  [[ "$sub" == d ]] || cp "$A" "$CASE/pages/"
  [[ "$sub" != e ]] || mkchart "$CASE/chart" "$SV" 'v: replaced'
  find "$CASE/chart" -exec touch -d '2026-12-06 08:00' {} +
  run_sut "hi04$sub" CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out"
  REL="$GH_STUB_ROOT/releases/helm-chart-v$SV/bifrost-$SV.tgz"
  case "$sub" in
    c) [[ "$RC" -eq 0 ]] || fail "HI-04c exited $RC: $(tail -3 "$WORK/hi04c.log")"
       cmp -s "$REL" "$A" || fail "HI-04c the release was not recreated from the served archive"
       [[ "$(entry "$CASE/out/index.yaml" "$SV" digest)" == "$(sha256_of "$A")" ]] || fail "HI-04c the served digest changed" ;;
    d) [[ "$RC" -eq 5 ]] || fail "HI-04d missing release for a served version: expected exit 5, got $RC" ;;
    e) [[ "$RC" -eq 4 ]] || fail "HI-04e changed chart under a served version: expected exit 4, got $RC" ;;
  esac
  if [[ "$sub" != c ]]; then
    [[ "$(calls_matching 'release create')" -eq 0 && ! -e "$REL" ]] || fail "HI-04$sub created a release for a version that is already served"
    [[ ! -e "$CASE/out/index.yaml" ]] || fail "HI-04$sub wrote an index"
  fi
done
# The release exists without its archive, nothing serves the version, and the
# OCI registry cannot be read: OCI may already hold other bytes, so nothing is
# packaged or written (f).
fresh hi04f
mkchart "$CASE/chart" 2.1.72 'v: four-f'
mkdir -p "$GH_STUB_ROOT/releases/helm-chart-v2.1.72"
mkindex "$CASE/pages/index.yaml" '[]'
run_sut hi04f CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out" OCI_REPO="oci://127.0.0.1:1/helm-charts"
[[ "$RC" -eq 1 ]] || fail "HI-04f missing asset with an unreadable OCI registry: expected exit 1, got $RC"
grep -q "^::error::release helm-chart-v2.1.72 has no bifrost-2.1.72.tgz and .* could not be read" "$WORK/hi04f.log" || fail "HI-04f the refusal does not name the unreadable OCI copy: $(tail -2 "$WORK/hi04f.log")"
[[ ! -e "$GH_STUB_ROOT/releases/helm-chart-v2.1.72/bifrost-2.1.72.tgz" && "$(calls_matching 'release upload')" -eq 0 ]] || fail "HI-04f uploaded an archive while the OCI copy was unknown"
[[ ! -e "$CASE/out/index.yaml" ]] || fail "HI-04f wrote an index"

# ---------------------------------------------------------------------------
# HI-05: OCI already holds the version with other bytes: refuse, change nothing.
# ---------------------------------------------------------------------------
case_start "HI-05 conflicting OCI content"
fresh hi05
mkchart "$CASE/chart" 2.1.65 'v: five'
REL="$(package_at "$CASE/chart" "$CASE/rel" '2026-11-05 09:00')"
OTHER="$(package_at "$CASE/chart" "$CASE/other" '2026-11-06 09:00')"
[[ "$(sha256_of "$REL")" != "$(sha256_of "$OTHER")" ]] || fail "HI-05 fixture: archives should differ in bytes"
mkdir -p "$GH_STUB_ROOT/releases/helm-chart-v2.1.65"; cp "$REL" "$GH_STUB_ROOT/releases/helm-chart-v2.1.65/"
oci_push "$OTHER"
mkindex "$CASE/pages/index.yaml" '[]'
run_sut hi05 CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out"
[[ "$RC" -eq 6 ]] || fail "HI-05 expected exit 6, got $RC"
[[ "$(oci_sha 2.1.65)" == "$(sha256_of "$OTHER")" ]] || fail "HI-05 OCI content was overwritten"
[[ ! -e "$CASE/out/index.yaml" ]] || fail "HI-05 wrote an index"
# The OCI copy is pushed when it is missing (partial failure on an earlier run).
fresh hi05b
mkdir -p "$GH_STUB_ROOT/releases/helm-chart-v2.1.66"
mkchart "$CASE/chart" 2.1.66 'v: five-b'
REL="$(package_at "$CASE/chart" "$CASE/rel" '2026-11-05 09:00')"; cp "$REL" "$GH_STUB_ROOT/releases/helm-chart-v2.1.66/"
mkindex "$CASE/pages/index.yaml" '[]'
run_sut hi05b CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out"
[[ "$RC" -eq 0 ]] || fail "HI-05b exited $RC"
[[ "$(oci_sha 2.1.66)" == "$(sha256_of "$REL")" ]] || fail "HI-05b missing OCI copy was not pushed from the release asset"

# ---------------------------------------------------------------------------
# HI-06: an error page where the index should be never becomes the index.
# HI-07: a GitHub error is not "release absent": no release is created.
# ---------------------------------------------------------------------------
case_start "HI-06 error page instead of index"
fresh hi06
mkchart "$CASE/chart" 2.1.67 'v: six'
printf '<!DOCTYPE html><html><body>404 Not Found</body></html>\n' > "$CASE/pages/index.yaml"
run_sut hi06 CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out"
[[ "$RC" -ne 0 ]] || fail "HI-06 accepted an HTML page as the index"
[[ ! -e "$CASE/out/index.yaml" ]] || fail "HI-06 wrote an index"
[[ "$(calls_matching 'release create')" == 0 ]] || fail "HI-06 created a release from a broken state"
rm -f "$CASE/pages/index.yaml"
run_sut hi06b CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out"
[[ "$RC" -ne 0 ]] || fail "HI-06b accepted a missing index"

case_start "HI-07 GitHub error is told apart from release not found"
fresh hi07
mkchart "$CASE/chart" 2.1.68 'v: seven'
mkindex "$CASE/pages/index.yaml" '[]'
touch "$GH_STUB_ROOT/fail-view"
run_sut hi07 CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out"
[[ "$RC" -eq 1 ]] || fail "HI-07 expected exit 1 on a GitHub error, got $RC"
[[ "$(calls_matching 'release create')" == 0 ]] || fail "HI-07 treated a GitHub error as an absent release"
[[ "$(oci_sha 2.1.68)" == none ]] || fail "HI-07 pushed to OCI after a GitHub error"

# ---------------------------------------------------------------------------
# HI-08: entries whose digest differs from their own release asset are
# repaired; entries without a release asset and entries hosted elsewhere stay
# as they are. Mirrors the published 2.1.50 to 2.1.52 entries.
# ---------------------------------------------------------------------------
case_start "HI-08 repair of index entries"
fresh hi08
ENTRIES="["
for v in 2.1.50 2.1.51 2.1.52; do
  mkchart "$CASE/c$v" "$v" "v: '$v'"
  A="$(package_at "$CASE/c$v" "$CASE/rel$v" '2026-11-10 10:00')"
  B="$(package_at "$CASE/c$v" "$CASE/idx$v" '2026-11-11 10:00')"
  mkdir -p "$GH_STUB_ROOT/releases/helm-chart-v$v"; cp "$A" "$GH_STUB_ROOT/releases/helm-chart-v$v/"
  oci_push "$A"
  ENTRIES+="{\"version\":\"$v\",\"digest\":\"$(sha256_of "$B")\",\"url\":\"$DEFAULT_BASE/helm-chart-v$v/bifrost-$v.tgz\",\"created\":\"2026-11-11T10:00:00Z\"},"
done
# Old entries that cannot be repaired right now: a release without assets, a
# release that cannot be read, an asset that cannot be downloaded.
for v in 2.1.31 2.1.32 2.1.33; do
  mkdir -p "$GH_STUB_ROOT/releases/helm-chart-v$v"
  ENTRIES+="{\"version\":\"$v\",\"digest\":\"eeee\",\"url\":\"$DEFAULT_BASE/helm-chart-v$v/bifrost-$v.tgz\",\"created\":\"2026-05-02T00:00:00Z\"},"
done
echo x > "$GH_STUB_ROOT/releases/helm-chart-v2.1.32/bifrost-2.1.32.tgz"; echo helm-chart-v2.1.32 > "$GH_STUB_ROOT/fail-view-tags"
echo x > "$GH_STUB_ROOT/releases/helm-chart-v2.1.33/bifrost-2.1.33.tgz"; echo helm-chart-v2.1.33 > "$GH_STUB_ROOT/fail-download-tags"
ENTRIES+="{\"version\":\"2.1.30\",\"digest\":\"cccc\",\"url\":\"$DEFAULT_BASE/helm-chart-v2.1.30/bifrost-2.1.30.tgz\",\"created\":\"2026-05-01T00:00:00Z\"},"
ENTRIES+="{\"version\":\"1.5.12\",\"digest\":\"dddd\",\"url\":\"https://example.invalid/charts/bifrost-1.5.12.tgz\",\"created\":\"2026-01-01T00:00:00Z\"}]"
mkindex "$CASE/pages/index.yaml" "$ENTRIES"
mkchart "$CASE/chart" 2.1.52 "v: '2.1.52'"
run_sut hi08 CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out"
[[ "$RC" -eq 0 ]] || fail "HI-08 exited $RC: $(tail -3 "$WORK/hi08.log")"
for v in 2.1.50 2.1.51 2.1.52; do
  want="$(sha256_of "$GH_STUB_ROOT/releases/helm-chart-v$v/bifrost-$v.tgz")"
  got="$(entry "$CASE/out/index.yaml" "$v" digest 2>/dev/null)"
  [[ "$got" == "$want" ]] || fail "HI-08 $v not repaired: index $got, asset $want"
  grep -q "repaired $v" "$WORK/hi08.log" || fail "HI-08 no 'repaired $v' line"
done
[[ "$(entry "$CASE/out/index.yaml" 2.1.30 digest 2>/dev/null)" == cccc ]] || fail "HI-08 entry without a release asset was changed"
for v in 2.1.31 2.1.32 2.1.33; do
  [[ "$(entry "$CASE/out/index.yaml" "$v" digest 2>/dev/null)" == eeee ]] || fail "HI-08 entry $v, which could not be checked, was changed"
done
for v in 2.1.32 2.1.33; do
  grep -q "^::warning.*entry $v is left as it is" "$WORK/hi08.log" || fail "HI-08 no warning for the unreadable entry $v"
done
grep -q "entry 2.1.31" "$WORK/hi08.log" && fail "HI-08 a release without assets was reported as a failure"
[[ "$(entry "$CASE/out/index.yaml" 1.5.12 digest 2>/dev/null)" == dddd ]] || fail "HI-08 entry hosted elsewhere was changed"

# ---------------------------------------------------------------------------
# HI-12: `helm pull` of each repaired entry gives the archive the index
# describes. Serves the stub releases over HTTP at RELEASE_URL_BASE.
# ---------------------------------------------------------------------------
case_start "HI-12 helm pull checksum of repaired entries"
HTTP_PORT="$(free_port)"
mkdir -p "$WORK/www/releases/download" "$WORK/www/repo"
cp -r "$GH_STUB_ROOT/releases/." "$WORK/www/releases/download/"
(cd "$WORK/www" && exec python3 -m http.server "$HTTP_PORT" --bind 127.0.0.1 >/dev/null 2>&1) &
HTTP_PID=$!
fresh hi12
cp -r "$WORK/www/releases/download/." "$GH_STUB_ROOT/releases/"
sed "s|$DEFAULT_BASE|http://127.0.0.1:$HTTP_PORT/releases/download|" "$WORK/hi08/pages/index.yaml" > "$CASE/pages/index.yaml"
mkchart "$CASE/chart" 2.1.52 "v: '2.1.52'"
for i in $(seq 1 50); do curl -fsS "http://127.0.0.1:$HTTP_PORT/" >/dev/null 2>&1 && break; sleep 0.1; done
run_sut hi12 CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out" RELEASE_URL_BASE="http://127.0.0.1:$HTTP_PORT/releases/download"
if [[ "$RC" -ne 0 ]]; then
  fail "HI-12 exited $RC"
else
  cp "$CASE/out/index.yaml" "$WORK/www/repo/index.yaml"
  "$HELM" repo add hi12 "http://127.0.0.1:$HTTP_PORT/repo" >/dev/null
  for v in 2.1.50 2.1.51 2.1.52; do
    rm -rf "${WORK:?}/pull"; mkdir -p "$WORK/pull"
    "$HELM" pull hi12/bifrost --version "$v" -d "$WORK/pull" >/dev/null 2>&1 || { fail "HI-12 helm pull $v failed"; continue; }
    [[ "$(sha256_of "$WORK/pull/bifrost-$v.tgz")" == "$(entry "$CASE/out/index.yaml" "$v" digest)" ]] \
      || fail "HI-12 helm pull $v: archive checksum differs from the index digest"
  done
fi

# A download failure for the chart being published stays fatal.
fresh hi08b
mkchart "$CASE/chart" 2.1.58 "v: '2.1.58'"
A="$(package_at "$CASE/chart" "$CASE/rel" '2026-11-10 10:00')"
mkdir -p "$GH_STUB_ROOT/releases/helm-chart-v2.1.58"; cp "$A" "$GH_STUB_ROOT/releases/helm-chart-v2.1.58/"
echo helm-chart-v2.1.58 > "$GH_STUB_ROOT/fail-download-tags"
mkindex "$CASE/pages/index.yaml" '[]'
run_sut hi08b CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out"
[[ "$RC" -eq 1 && ! -e "$CASE/out/index.yaml" ]] || fail "HI-08b a failed download of the published chart's own archive: expected exit 1 and no index, got $RC"

# ---------------------------------------------------------------------------
# HI-09: the version is released and the chart contents changed without a
# version bump: fail, name the released version, ask for a bump.
# HI-10: MODE=check, the pull-request check, gives the same verdict and writes
# nothing.
# ---------------------------------------------------------------------------
case_start "HI-09 same-version content conflict"
fresh hi09
mkchart "$CASE/chart" 2.1.69 'v: nine'
REL="$(package_at "$CASE/chart" "$CASE/rel" '2026-11-05 09:00')"
mkdir -p "$GH_STUB_ROOT/releases/helm-chart-v2.1.69"; cp "$REL" "$GH_STUB_ROOT/releases/helm-chart-v2.1.69/"
oci_push "$REL"
mkindex "$CASE/pages/index.yaml" "[{\"version\":\"2.1.69\",\"digest\":\"$(sha256_of "$REL")\",\"url\":\"$DEFAULT_BASE/helm-chart-v2.1.69/bifrost-2.1.69.tgz\",\"created\":\"2026-11-05T09:00:00Z\"}]"
printf 'v: nine-changed\n' > "$CASE/chart/values.yaml"
run_sut hi09 CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out"
[[ "$RC" -eq 4 ]] || fail "HI-09 expected exit 4, got $RC"
grep -q '2\.1\.69' "$WORK/hi09.log" || fail "HI-09 message does not name the released version"
grep -qi 'bump' "$WORK/hi09.log" || fail "HI-09 message does not ask for a version bump"
[[ ! -e "$CASE/out/index.yaml" ]] || fail "HI-09 wrote an index"
[[ "$(oci_sha 2.1.69)" == "$(sha256_of "$REL")" ]] || fail "HI-09 changed OCI"

case_start "HI-10 pull-request check mode"
run_sut hi10a MODE=check CHART_DIR="$CASE/chart"
[[ "$RC" -eq 4 ]] || fail "HI-10a changed contents, same version: expected exit 4, got $RC"
grep -q '2\.1\.69' "$WORK/hi10a.log" || fail "HI-10a message does not name the released version"
printf 'v: nine\n' > "$CASE/chart/values.yaml"
find "$CASE/chart" -exec touch -d '2026-12-05 12:00' {} +
run_sut hi10b MODE=check CHART_DIR="$CASE/chart"
[[ "$RC" -eq 0 ]] || fail "HI-10b same contents, new mtimes: expected exit 0, got $RC"
sed -i 's/^version: .*/version: 2.1.70/' "$CASE/chart/Chart.yaml"; printf 'v: ten\n' > "$CASE/chart/values.yaml"
run_sut hi10c MODE=check CHART_DIR="$CASE/chart"
[[ "$RC" -eq 0 ]] || fail "HI-10c bumped version: expected exit 0, got $RC"
[[ "$(calls_matching 'release create')$(calls_matching 'release upload')" == "00" ]] || fail "HI-10 check mode wrote releases"

# ---------------------------------------------------------------------------
# HI-18: a released archive whose members are symbolic links into the directory
# it is compared with holds none of the chart's files, and is not taken for the
# chart: the check refuses it like any other changed content.
# ---------------------------------------------------------------------------
case_start "HI-18 an archive of links is not the chart"
fresh hi18
mkchart "$CASE/chart" 2.1.77 'v: links'
mkdir -p "$CASE/links/bifrost/templates" "$GH_STUB_ROOT/releases/helm-chart-v2.1.77"
ln -s ../../b/bifrost/Chart.yaml "$CASE/links/bifrost/Chart.yaml"
ln -s ../../b/bifrost/values.yaml "$CASE/links/bifrost/values.yaml"
ln -s ../../../b/bifrost/templates/cm.yaml "$CASE/links/bifrost/templates/cm.yaml"
tar -czf "$GH_STUB_ROOT/releases/helm-chart-v2.1.77/bifrost-2.1.77.tgz" -C "$CASE/links" bifrost
run_sut hi18 MODE=check CHART_DIR="$CASE/chart"
[[ "$RC" -eq 4 ]] || fail "HI-18 check mode took an archive of links for the chart (exit $RC)"
mkindex "$CASE/pages/index.yaml" '[]'
run_sut hi18b CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out"
[[ "$RC" -eq 4 && ! -e "$CASE/out/index.yaml" ]] || fail "HI-18b publish took an archive of links for the chart (exit $RC)"

# ---------------------------------------------------------------------------
# HI-11: the published directory holds exactly what gh-pages/helm-charts holds
# today: index.yaml, the released archive, and the chart source as bifrost/.
# ---------------------------------------------------------------------------
case_start "HI-11 published directory inventory"
if [[ -d "$WORK/hi01/out2" ]]; then
  got="$(cd "$WORK/hi01/out2" && ls -A | sort | tr '\n' ' ')"
  [[ "$got" == "bifrost bifrost-2.1.60.tgz index.yaml " ]] || fail "HI-11 top level is '$got'"
  a="$(cd "$WORK/hi01/chart" && find . -type f | sort)"
  b="$(cd "$WORK/hi01/out2/bifrost" 2>/dev/null && find . -type f | sort)"
  [[ "$a" == "$b" ]] || fail "HI-11 bifrost/ is not the chart source"
else
  fail "HI-11 no publish output from HI-01"
fi

# ---------------------------------------------------------------------------
# HI-13: the real chart publishes and stays stable across a fresh checkout.
# ---------------------------------------------------------------------------
case_start "HI-13 real chart, two runs"
fresh hi13
cp -r "$REPO_ROOT/helm-charts/bifrost" "$CASE/chart"
REAL_V="$(sed -n 's/^version: //p' "$CASE/chart/Chart.yaml")"
mkindex "$CASE/pages/index.yaml" '[]'
run_sut hi13a CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out"
if [[ "$RC" -eq 0 ]]; then
  mkdir -p "$CASE/p2" "$CASE/o2"; cp -r "$CASE/out/." "$CASE/p2/"
  find "$CASE/chart" -exec touch -d '2026-12-06 08:00' {} +
  run_sut hi13b CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/p2" OUT_DIR="$CASE/o2"
  [[ "$RC" -eq 0 ]] || fail "HI-13 second run exited $RC"
  [[ "$(entry "$CASE/o2/index.yaml" "$REAL_V" digest)" == "$(entry "$CASE/out/index.yaml" "$REAL_V" digest)" ]] || fail "HI-13 digest changed"
else
  fail "HI-13 first run exited $RC: $(tail -3 "$WORK/hi13a.log")"
fi

# ---------------------------------------------------------------------------
# HI-14: the example values file carries no secret-scanner hit, while a real
# key-shaped value in it is still reported.
# ---------------------------------------------------------------------------
case_start "HI-14 example values file and gitleaks"
require_tool GITLEAKS gitleaks GITLEAKS_BIN
EX="$REPO_ROOT/helm-charts/bifrost/values-examples/providers-and-virtual-keys.yaml"
mkdir -p "$WORK/gl1" "$WORK/gl2"
cp "$EX" "$WORK/gl1/"
if ! "$GITLEAKS" dir "$WORK/gl1" --no-banner --log-level error --exit-code 1 -v >"$WORK/gl1.log" 2>&1; then
  fail "HI-14 gitleaks reports the example file: $(grep -m1 -E 'RuleID|Finding' "$WORK/gl1.log" || true)"
fi
{ cat "$EX"; printf '\nextraConfig:\n  apiKey: "Xa7Qm2Lp9Rt4Vw8Zb3Nc6Hd1Jf5Kg0Ys"\n'; } > "$WORK/gl2/providers-and-virtual-keys.yaml"
if "$GITLEAKS" dir "$WORK/gl2" --no-banner --log-level error --exit-code 1 >/dev/null 2>&1; then
  fail "HI-14 gitleaks no longer catches a key-shaped value in the file"
fi
grep -q 'ANTHROPIC_API_KEY_1' "$EX" && grep -q 'ANTHROPIC_API_KEY_2' "$EX" \
  || fail "HI-14 the example still has to name both Anthropic variables"

# ---------------------------------------------------------------------------
# HI-15: publishing never rewrites the chart's own version fields: the chart
# source in the publish set and the index entry carry the version and
# appVersion of Chart.yaml, whatever they are. The example comment change keeps
# its changelog entries.
# ---------------------------------------------------------------------------
case_start "HI-15 chart version and changelog"
CH="$REPO_ROOT/helm-charts/bifrost/Chart.yaml"
REAL_APP="$(sed -n 's/^appVersion: //p' "$CH" | tr -d '"')"
[[ -n "$REAL_V" && -n "$REAL_APP" ]] || fail "HI-15 cannot read version and appVersion from Chart.yaml"
cmp -s "$CH" "$WORK/hi13/out/bifrost/Chart.yaml" || fail "HI-15 the published chart source does not carry Chart.yaml as it is"
[[ "$(entry "$WORK/hi13/out/index.yaml" "$REAL_V" appVersion)" == "$REAL_APP" ]] || fail "HI-15 index entry appVersion differs from Chart.yaml"
grep -q 'providers-and-virtual-keys' "$REPO_ROOT/docs/changelogs/helm-v2.1.53.mdx" \
  || fail "HI-15 docs/changelogs/helm-v2.1.53.mdx has no entry for the example comment change"
awk '/^### 2\.1\.53/{f=1;next} /^### /{f=0} f' "$REPO_ROOT/helm-charts/bifrost/README.md" | grep -q 'providers-and-virtual-keys' \
  || fail "HI-15 README 2.1.53 section has no entry for the example comment change"

# ---------------------------------------------------------------------------
# HI-16: helm-release.yml and workflow-lint.yml wiring.
# ---------------------------------------------------------------------------
case_start "HI-16 workflow wiring"
python3 - "$REPO_ROOT" > "$WORK/hi16.log" 2>&1 <<'PY' || fail "HI-16 $(cat "$WORK/hi16.log")"
import os, re, sys, yaml
root = sys.argv[1]
problems = []
hr = yaml.safe_load(open(os.path.join(root, ".github/workflows/helm-release.yml")))
text = open(os.path.join(root, ".github/workflows/helm-release.yml")).read()
jobs = hr["jobs"]
if "concurrency" not in hr and not any("concurrency" in j for j in jobs.values()):
    problems.append("helm-release.yml has no concurrency group")
conc = hr.get("concurrency") or jobs["release"].get("concurrency") or {}
if not isinstance(conc, dict) or conc.get("queue") != "max" or conc.get("cancel-in-progress") is not False:
    problems.append("the concurrency group does not queue every pending run (queue: max, cancel-in-progress: false)")
rel_steps = jobs["release"].get("steps", [])
rel_allowed = set((next(s for s in rel_steps if "harden-runner" in (s.get("uses") or "")).get("with") or {}).get("allowed-endpoints", "").split())
for host in ("auth.docker.io:443", "registry-1.docker.io:443", "maximhq.github.io:443"):
    if host in rel_allowed:
        problems.append(f"the release job still allows {host}, which no step uses")
if any(s.get("id") == "chart-version" for s in rel_steps):
    problems.append("the release job still has the unused chart-version step")
runs = [(jn, s) for jn, j in jobs.items() for s in j.get("steps", []) if isinstance(s, dict)]
if not any("update-helm-index.sh" in (s.get("run") or "") for _, s in runs):
    problems.append("no step runs update-helm-index.sh")
if any("curl" in l and "|| true" in l for l in text.splitlines()):
    problems.append("an index download still ends in '|| true'")
if not any((s.get("with") or {}).get("ref") == "gh-pages" for _, s in runs if "actions/checkout" in (s.get("uses") or "")):
    problems.append("the gh-pages branch is not checked out (the index must come from the branch, not the cached page)")
# Every publishing step (the Pages deploy and the update-helm-index.sh publish
# run) is limited to the same refs, and the script is told the same refs, so a
# dispatch from any other ref publishes nothing.
def refs_of(cond):
    return set(re.findall(r"refs/(?:heads|tags)/[A-Za-z0-9._/-]+", cond))
ref_sets = {}
for jn, s in runs:
    r = s.get("run") or ""
    if "gh release create" in r or "helm push" in r:
        problems.append(f"job {jn}: step '{s.get('name')}' publishes outside update-helm-index.sh")
    cond = str(s.get("if", "")) + " " + str(jobs[jn].get("if", ""))
    if "actions-gh-pages" in (s.get("uses") or ""):
        if "refs/heads/main" not in cond:
            problems.append("Pages deploy is not restricted to refs/heads/main")
        ref_sets["Pages deploy"] = refs_of(cond)
    if "update-helm-index.sh" in r and (s.get("env") or {}).get("MODE", "publish") != "check" and "MODE=check" not in r:
        ref_sets["publish step if"] = refs_of(cond)
        protected = str((s.get("env") or {}).get("PROTECTED_REF", ""))
        ref_sets["publish step PROTECTED_REF"] = set(protected.split())
if len(ref_sets) != 3:
    problems.append(f"cannot find the Pages deploy, the publish step condition and PROTECTED_REF: {sorted(ref_sets)}")
elif len({frozenset(v) for v in ref_sets.values()}) != 1 or not ref_sets["Pages deploy"]:
    problems.append(f"publishing steps are not limited to the same refs: {ref_sets}")
wl = yaml.safe_load(open(os.path.join(root, ".github/workflows/workflow-lint.yml")))
wltext = open(os.path.join(root, ".github/workflows/workflow-lint.yml")).read()
paths = (wl.get(True) or wl.get("on"))["pull_request"]["paths"]
if "helm-charts/**" not in paths:
    problems.append("workflow-lint.yml does not trigger on helm-charts/**")
job = wl["jobs"].get("release-script-tests")
if job is None:
    problems.append("workflow-lint.yml has no release-script-tests job")
else:
    steps = job.get("steps", [])
    harden = next((s for s in steps if "harden-runner" in (s.get("uses") or "")), None)
    allowed = set(((harden or {}).get("with") or {}).get("allowed-endpoints", "").split())
    if (harden or {}).get("with", {}).get("egress-policy") != "block":
        problems.append("release-script-tests is not egress-policy: block")
    if "get.helm.sh:443" not in allowed:
        problems.append("release-script-tests does not allow get.helm.sh:443")
    body = "\n".join(s.get("run") or "" for s in steps)
    if "c77e9e7c1cc96e066bd240d190d1beed9a6b08060b2043ef0862c4f865eca08f" not in body:
        problems.append("helm v4.0.0 is not downloaded by its checksum in release-script-tests")
    for t in ("update-helm-index.test.sh", "release-signing-lint.test.sh"):
        if t not in body:
            problems.append(f"release-script-tests does not run {t}")
    if "requirements/pyyaml.txt" not in body or "--require-hashes" not in body:
        problems.append("release-script-tests does not install PyYAML from the hashed requirements file")
    for host in ("pypi.org:443", "files.pythonhosted.org:443"):
        if host not in allowed:
            problems.append(f"release-script-tests does not allow {host}")
    if "MODE=check" not in body and not any((s.get("env") or {}).get("MODE") == "check" for s in steps):
        problems.append("no pull-request step runs update-helm-index.sh in MODE=check")
if problems:
    print("\n".join(problems)); sys.exit(1)
PY

# ---------------------------------------------------------------------------
# HI-17 (regression): an unreachable OCI registry never holds the chart
# release. The release, the index entry and the Pages directory are written
# from the same archive, the missing OCI copy is reported as a warning, and
# the next run pushes it.
# ---------------------------------------------------------------------------
case_start "HI-17 OCI registry unreachable"
fresh hi17
mkchart "$CASE/chart" 2.1.71 'v: seventeen'
mkindex "$CASE/pages/index.yaml" '[]'
run_sut hi17 CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages" OUT_DIR="$CASE/out" OCI_REPO="oci://127.0.0.1:1/helm-charts"
[[ "$RC" -eq 0 ]] || fail "HI-17 an unreachable OCI registry failed the release (exit $RC)"
ASSET="$GH_STUB_ROOT/releases/helm-chart-v2.1.71/bifrost-2.1.71.tgz"
[[ -f "$ASSET" ]] || fail "HI-17 no release asset"
[[ -f "$ASSET" && "$(entry "$CASE/out/index.yaml" 2.1.71 digest)" == "$(sha256_of "$ASSET")" ]] || fail "HI-17 index entry is not the release asset's"
grep -q '^::warning' "$WORK/hi17.log" || fail "HI-17 the missing OCI copy is not reported"
# The next run, with the registry back, pushes the released bytes.
mkdir -p "$CASE/pages2" "$CASE/out2"; cp -r "$CASE/out/." "$CASE/pages2/"
run_sut hi17b CHART_DIR="$CASE/chart" PAGES_DIR="$CASE/pages2" OUT_DIR="$CASE/out2"
[[ "$RC" -eq 0 ]] || fail "HI-17b exited $RC"
[[ -f "$ASSET" && "$(oci_sha 2.1.71)" == "$(sha256_of "$ASSET")" ]] || fail "HI-17b the OCI copy was not pushed from the release asset on the next run"

finish update-helm-index.test.sh
