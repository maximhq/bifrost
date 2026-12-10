#!/usr/bin/env bash
# Publishes the Helm chart: the GitHub release archive, its OCI copy, and the
# Pages directory (index.yaml, the released archive, the chart source) that
# helm-release.yml deploys to gh-pages/helm-charts.
#
# The release archive is the only source of bytes: a version is packaged only
# when it has no release, and later runs read the archive back, so the index
# digest, the release asset and the OCI layer describe the same bytes. Index
# entries whose digest differs from their own release asset are repaired; all
# other entries are kept. A version that is already served but has no release
# archive is republished only from the served bytes (the OCI copy, or the Pages
# archive the index digest describes); without them the run stops and asks for a
# version bump. Every conflict check runs before the first write.
#
# Environment: MODE (publish, or check: compare the chart with its released
# archive and write nothing), CHART_DIR, PAGES_DIR and OUT_DIR (publish),
# GITHUB_REF, PROTECTED_REF (space-separated refs that may publish), GITHUB_SHA,
# RELEASE_URL_BASE, OCI_REPO, PLAIN_HTTP_REGISTRY=1 (tests), GITHUB_OUTPUT.
#
# Exit codes: 0 ok; 1 unexpected error (a gh error other than "release not
# found", an index that is not a Helm index, a helm failure, an unreadable OCI
# registry while the release lacks its archive); 3 the ref may not
# publish; 4 the version is released with different contents; 5 the release
# lacks its archive while the version is served; 6 OCI holds other bytes.
set -euo pipefail

MODE="${MODE:-publish}"
CHART_DIR="${CHART_DIR:-helm-charts/bifrost}"
PROTECTED_REF="${PROTECTED_REF:-refs/heads/main}"
RELEASE_URL_BASE="${RELEASE_URL_BASE:-https://github.com/maximhq/bifrost/releases/download}"
OCI_REPO="${OCI_REPO:-oci://ghcr.io/maximhq/helm-charts}"
PLAIN_HTTP=()
[[ "${PLAIN_HTTP_REGISTRY:-}" == "1" ]] && PLAIN_HTTP=(--plain-http)

die() { echo "::error::$2" >&2; exit "$1"; }

[[ -f "$CHART_DIR/Chart.yaml" ]] || die 1 "no Chart.yaml in $CHART_DIR"
NAME="$(sed -n 's/^name:[[:space:]]*//p' "$CHART_DIR/Chart.yaml" | tr -d '"' | head -1)"
VERSION="$(sed -n 's/^version:[[:space:]]*//p' "$CHART_DIR/Chart.yaml" | tr -d '"' | head -1)"
[[ -n "$NAME" && -n "$VERSION" ]] || die 1 "cannot read name and version from $CHART_DIR/Chart.yaml"
TAG="helm-chart-v${VERSION}"
ASSET="${NAME}-${VERSION}.tgz"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT

sha256() { sha256sum "$1" | awk '{print $1}'; }

# release_state prints present or absent for a release tag. Any gh error other
# than "release not found" is fatal, so an outage never reads as "absent".
# Call it in an assignment, so its exit status stops the script.
release_state() {
  if gh release view "$1" --json assets > "$WORK/view.json" 2> "$WORK/view.err"; then
    echo present
  elif grep -qi 'release not found' "$WORK/view.err"; then
    echo absent
  else
    die 1 "cannot read release $1: $(cat "$WORK/view.err")"
  fi
}

# release_has_asset <asset> [view json] prints true when a viewed release (the
# last release_state call by default) lists the asset.
release_has_asset() {
  python3 -c 'import json, sys; print(str(any(a.get("name") == sys.argv[2] for a in json.load(open(sys.argv[1])).get("assets") or [])).lower())' \
    "${2:-$WORK/view.json}" "$1"
}

# download_asset <tag> <asset> <dir> downloads one release asset; errors are fatal.
download_asset() {
  mkdir -p "$3"
  gh release download "$1" --pattern "$2" --dir "$3" 2> "$WORK/dl.err" \
    || die 1 "cannot download $2 from release $1: $(cat "$WORK/dl.err")"
}

# same_contents succeeds when an archive holds the same chart as CHART_DIR. Both
# go through `helm package` and are compared file by file, so file times and
# archive metadata do not count. A link is compared as a link, never followed.
same_contents() {
  rm -rf "${WORK:?}/cmp" && mkdir -p "$WORK/cmp/a" "$WORK/cmp/b" "$WORK/cmp/p"
  tar -xzf "$1" -C "$WORK/cmp/a"
  helm package "$CHART_DIR" -d "$WORK/cmp/p" >/dev/null
  tar -xzf "$WORK/cmp/p/$ASSET" -C "$WORK/cmp/b"
  diff -r --no-dereference "$WORK/cmp/a" "$WORK/cmp/b" >/dev/null
}

changed_contents() {
  die 4 "chart ${NAME} ${VERSION} is already released (${TAG}) with different contents; bump the version in ${CHART_DIR}/Chart.yaml"
}

if [[ "$MODE" == "check" ]]; then
  state="$(release_state "$TAG")"
  if [[ "$state" == "present" && "$(release_has_asset "$ASSET")" == "true" ]]; then
    download_asset "$TAG" "$ASSET" "$WORK/released"
    same_contents "$WORK/released/$ASSET" || changed_contents
    echo "chart ${NAME} ${VERSION} matches its released archive"
  else
    echo "chart ${NAME} ${VERSION} is not released yet"
  fi
  exit 0
fi
[[ "$MODE" == "publish" ]] || die 1 "MODE must be publish or check, got ${MODE}"

ref_allowed=false
for ref in $PROTECTED_REF; do
  [[ "${GITHUB_REF:-}" == "$ref" ]] && ref_allowed=true
done
[[ "$ref_allowed" == "true" ]] || die 3 "refusing to publish the Helm chart from ${GITHUB_REF:-<unset>}; only ${PROTECTED_REF} may publish"

: "${PAGES_DIR:?PAGES_DIR is required in publish mode}" "${OUT_DIR:?OUT_DIR is required in publish mode}"
[[ ! -d "$OUT_DIR" || -z "$(ls -A "$OUT_DIR")" ]] || die 1 "OUT_DIR ${OUT_DIR} is not empty"
INDEX="$PAGES_DIR/index.yaml"
[[ -f "$INDEX" ]] || die 1 "no index.yaml in ${PAGES_DIR}; refusing to publish an index without the existing entries"

# index_tool runs one operation over a Helm index. Timestamps stay the strings
# Helm wrote and strings keep Helm's double quotes, so untouched entries are
# written back byte for byte.
index_tool() {
  python3 - "$@" <<'PY'
import datetime, sys, tarfile
import yaml

class Loader(yaml.SafeLoader):
    pass

Loader.yaml_implicit_resolvers = {
    k: [r for r in v if r[0] != "tag:yaml.org,2002:timestamp"]
    for k, v in yaml.SafeLoader.yaml_implicit_resolvers.items()
}

class Dumper(yaml.SafeDumper):
    def choose_scalar_style(self):
        style = super().choose_scalar_style()
        return '"' if style == "'" else style

def load(path):
    with open(path) as fh:
        doc = yaml.load(fh, Loader=Loader)
    if not isinstance(doc, dict) or doc.get("apiVersion") != "v1" or not isinstance(doc.get("entries"), dict):
        sys.exit(f"{path} is not a Helm repository index")
    return doc

op, path, name = sys.argv[1], sys.argv[2], sys.argv[3]
doc = load(path)
entries = doc["entries"].setdefault(name, [])
if op == "has-version":
    print(str(any(str(e.get("version")) == sys.argv[4] for e in entries)).lower())
elif op == "digest":
    print(next((e.get("digest") or "" for e in entries if str(e.get("version")) == sys.argv[4]), ""))
elif op == "release-hosted":
    # Versions whose only URL is their own release asset.
    for e in entries:
        v = str(e.get("version"))
        if (e.get("urls") or []) == [f"{sys.argv[4]}/helm-chart-v{v}/{name}-{v}.tgz"]:
            print(v)
elif op == "write":
    out, version, digest, url, archive, assets = sys.argv[4:10]
    released = dict(line.split() for line in open(assets) if line.strip())
    for e in entries:
        v = str(e.get("version"))
        if v != version and v in released and e.get("digest") != released[v]:
            print(f"repaired {v} {e.get('digest')} -> {released[v]}")
            e["digest"] = released[v]
    now = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ")
    current = next((e for e in entries if str(e.get("version")) == version), None)
    if current is None:
        with tarfile.open(archive) as tf:
            meta = yaml.safe_load(tf.extractfile(f"{name}/Chart.yaml"))
        current = {k: v for k, v in meta.items() if v not in (None, "", [], {})}
        current["created"] = now
        entries.insert(0, current)
    elif current.get("digest") != digest:
        print(f"repaired {version} {current.get('digest')} -> {digest}")
    current["digest"], current["urls"], doc["generated"] = digest, [url], now
    with open(out, "w") as fh:
        yaml.dump(doc, fh, Dumper=Dumper, default_flow_style=False, sort_keys=True)
PY
}

in_index="$(index_tool has-version "$INDEX" "$NAME" "$VERSION" 2> "$WORK/index.err")" || die 1 "$(cat "$WORK/index.err")"

# The OCI copy is present, absent, or unknown on a registry error other than
# "not found". Unknown is neither compared nor pushed; the next run retries.
oci_state=absent
mkdir -p "$WORK/oci"
if helm pull "$OCI_REPO/$NAME" --version "$VERSION" "${PLAIN_HTTP[@]}" -d "$WORK/oci" >/dev/null 2> "$WORK/oci.err"; then
  oci_state=present
elif ! grep -qiE 'not found|manifest unknown|name unknown' "$WORK/oci.err"; then
  echo "::warning title=Helm OCI copy not checked::cannot read ${OCI_REPO}/${NAME}:${VERSION}: $(tr '\n' ' ' < "$WORK/oci.err")" >&2
  oci_state=unknown
fi

ARCHIVE="$WORK/release/$ASSET"
mkdir -p "$WORK/release"
release_write=none
state="$(release_state "$TAG")"
[[ "$state" == "absent" ]] && release_write=create || release_write=upload
if [[ "$state" == "present" && "$(release_has_asset "$ASSET")" == "true" ]]; then
  download_asset "$TAG" "$ASSET" "$WORK/release"
  same_contents "$ARCHIVE" || changed_contents
  release_write=none
elif [[ "$in_index" == "true" || "$oci_state" == "present" ]]; then
  served="$WORK/oci/$ASSET"
  if [[ "$oci_state" != "present" ]]; then
    served="$PAGES_DIR/$ASSET"
    [[ -f "$served" && "$(sha256 "$served")" == "$(index_tool digest "$INDEX" "$NAME" "$VERSION")" ]] \
      || die 5 "release ${TAG} has no ${ASSET} while ${VERSION} is already served and the served bytes are not available; upload the served archive to the release or bump the chart version"
  fi
  cp "$served" "$ARCHIVE"
  same_contents "$ARCHIVE" || changed_contents
else
  # A release without its archive is rebuilt only when OCI is known not to
  # hold the version, since OCI may hold bytes the rebuild would not match.
  [[ "$state" == "absent" || "$oci_state" == "absent" ]] \
    || die 1 "release ${TAG} has no ${ASSET} and ${OCI_REPO}/${NAME}:${VERSION} could not be read, so OCI may already hold other bytes; nothing is written, rerun once the registry answers"
  helm package "$CHART_DIR" -d "$WORK/release" >/dev/null
fi
DIGEST="$(sha256 "$ARCHIVE")"
if [[ "$oci_state" == "present" && "$(sha256 "$WORK/oci/$ASSET")" != "$DIGEST" ]]; then
  die 6 "${OCI_REPO}/${NAME}:${VERSION} holds other bytes than the release archive (${DIGEST}); OCI is left as it is"
fi

# The release asset of every other entry served from a release, for the repair.
# An entry whose release or asset is absent, or cannot be read right now, is
# left as it is: only the chart being published can stop this run.
: > "$WORK/assets.tsv"
while IFS= read -r v; do
  [[ "$v" != "$VERSION" ]] || continue
  if ! gh release view "helm-chart-v$v" --json assets > "$WORK/old.json" 2> "$WORK/asset.err"; then
    grep -qi 'release not found' "$WORK/asset.err" \
      || echo "::warning title=Helm index entry not checked::cannot read release helm-chart-v$v ($(tr '\n' ' ' < "$WORK/asset.err")); entry $v is left as it is" >&2
  elif [[ "$(release_has_asset "$NAME-$v.tgz" "$WORK/old.json")" != "true" ]]; then
    continue
  elif gh release download "helm-chart-v$v" --pattern "$NAME-$v.tgz" --dir "$WORK/assets/$v" 2> "$WORK/asset.err"; then
    echo "$v $(sha256 "$WORK/assets/$v/$NAME-$v.tgz")" >> "$WORK/assets.tsv"
  else
    echo "::warning title=Helm index entry not checked::cannot download $NAME-$v.tgz ($(tr '\n' ' ' < "$WORK/asset.err")); entry $v is left as it is" >&2
  fi
done < <(index_tool release-hosted "$INDEX" "$NAME" "$RELEASE_URL_BASE")

# Writes start here.
if [[ "$release_write" == "create" ]]; then
  gh release create "$TAG" "$ARCHIVE" --target "${GITHUB_SHA:?GITHUB_SHA is required to create a release}" \
    --title "Helm Chart v${VERSION}" --notes "Helm chart release for Bifrost v${VERSION}"
elif [[ "$release_write" == "upload" ]]; then
  gh release upload "$TAG" "$ARCHIVE"
fi
if [[ "$oci_state" == "absent" ]]; then
  helm push "$ARCHIVE" "$OCI_REPO" "${PLAIN_HTTP[@]}" >/dev/null 2> "$WORK/push.err" \
    || echo "::warning title=Helm OCI copy not pushed::$(tr '\n' ' ' < "$WORK/push.err"); the next run pushes it from the release archive" >&2
fi
mkdir -p "$OUT_DIR"
index_tool write "$INDEX" "$NAME" "$OUT_DIR/index.yaml" "$VERSION" "$DIGEST" \
  "$RELEASE_URL_BASE/$TAG/$ASSET" "$ARCHIVE" "$WORK/assets.tsv"
cp "$ARCHIVE" "$OUT_DIR/$ASSET"
cp -R "$CHART_DIR" "$OUT_DIR/$NAME"
echo "version=${VERSION}" >> "${GITHUB_OUTPUT:-/dev/null}"
echo "sha256=${DIGEST}" >> "${GITHUB_OUTPUT:-/dev/null}"
echo "published ${NAME} ${VERSION} (sha256 ${DIGEST})"
