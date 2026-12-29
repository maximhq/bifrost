#!/usr/bin/env bash
set -euo pipefail

# Tests the Node base image of the UI build stage in the three gateway Dockerfiles.
#
# The UI builder runs on the Node major that .nvmrc names (a maintained release
# line), on the alpine3.23 variant, pinned by the digest of the multi-arch image
# index so both linux/amd64 and linux/arm64 builds resolve the same pin. All three
# Dockerfiles use the same pin, and every FROM line stays digest-pinned.
#
# Optional online check, off by default: with CRANE=<path to crane>, the pinned
# digest is fetched and must be an image index holding linux/amd64 and
# linux/arm64 images whose NODE_VERSION has the .nvmrc major.
#
# Usage: bash transports/docker-node-base.test.sh

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
DOCKERFILES=(transports/Dockerfile transports/Dockerfile.redhat transports/Dockerfile.local)

passed=0
failed=0

ok() {
  echo "  ok - $1"
  passed=$((passed + 1))
}

fail() {
  echo "FAIL: $1" >&2
  failed=$((failed + 1))
}

cd "$REPO_ROOT"
nvm_major="$(tr -d '[:space:]v' < .nvmrc | cut -d. -f1)"
if ! [[ "$nvm_major" =~ ^[0-9]+$ ]]; then
  echo "FAIL: .nvmrc holds no Node major: $(cat .nvmrc)" >&2
  exit 1
fi

pins=()
for file in "${DOCKERFILES[@]}"; do
  node_lines="$(grep -E '^[[:space:]]*FROM[[:space:]]+node:' "$file" || true)"
  count="$(printf '%s' "$node_lines" | grep -c . || true)"
  if [ "$count" != "1" ]; then
    fail "NODE-01 ${file}: want exactly one node FROM line, found ${count}"
    continue
  fi
  line="$(echo "$node_lines" | sed -E 's/^[[:space:]]+//')"
  if [[ "$line" =~ ^FROM\ node:${nvm_major}-alpine3\.23@sha256:([0-9a-f]{64})\ AS\ ui-builder$ ]]; then
    ok "NODE-01 ${file}: UI builder on node:${nvm_major}-alpine3.23 by digest"
    pins+=("${BASH_REMATCH[1]}")
  else
    fail "NODE-01 ${file}: UI builder is '${line}', want 'FROM node:${nvm_major}-alpine3.23@sha256:<digest> AS ui-builder' (.nvmrc major ${nvm_major})"
  fi
done

# Regression: today's three Dockerfiles share one Node pin, and must keep doing so.
all_digests="$(grep -hoE '^[[:space:]]*FROM[[:space:]]+node:[^ ]+' "${DOCKERFILES[@]}" | sed -E 's/.*@sha256://' | sort -u)"
if [ "$(echo "$all_digests" | grep -c .)" = "1" ]; then
  ok "NODE-02 all three Dockerfiles share one Node digest"
else
  fail "NODE-02 the Dockerfiles pin different Node digests: $(echo "$all_digests" | tr '\n' ' ')"
fi

# Regression: every base image in the three Dockerfiles stays pinned by digest.
for file in "${DOCKERFILES[@]}"; do
  unpinned="$(grep -E '^[[:space:]]*FROM[[:space:]]' "$file" | grep -v '@sha256:[0-9a-f]\{64\}' || true)"
  if [ -z "$unpinned" ]; then
    ok "NODE-03 ${file}: every FROM is digest-pinned"
  else
    fail "NODE-03 ${file}: FROM without a digest: ${unpinned}"
  fi
done

# Regression: the stage names other stages copy from stay the same.
for file in "${DOCKERFILES[@]}"; do
  if grep -qE 'AS ui-builder$' "$file" && grep -qE 'AS builder$' "$file" && grep -qE 'COPY --from=ui-builder' "$file"; then
    ok "NODE-04 ${file}: ui-builder and builder stages kept"
  else
    fail "NODE-04 ${file}: ui-builder or builder stage, or the copy from ui-builder, is missing"
  fi
done

if [ -n "${CRANE:-}" ] && [ "${#pins[@]}" -gt 0 ]; then
  digest="sha256:${pins[0]}"
  manifest="$("$CRANE" manifest "node@${digest}")"
  if python3 -c '
import json, sys
m = json.loads(sys.argv[1])
index_types = ("application/vnd.oci.image.index.v1+json",
               "application/vnd.docker.distribution.manifest.list.v2+json")
platforms = {(p["platform"]["os"], p["platform"]["architecture"]) for p in m.get("manifests", [])}
sys.exit(0 if m.get("mediaType") in index_types and {("linux", "amd64"), ("linux", "arm64")} <= platforms else 1)
' "$manifest"; then
    ok "NODE-05 ${digest} is a multi-arch index with linux/amd64 and linux/arm64"
  else
    fail "NODE-05 ${digest} is not an image index holding linux/amd64 and linux/arm64"
  fi
  for platform in linux/amd64 linux/arm64; do
    version="$("$CRANE" config "node@${digest}" --platform "$platform" | python3 -c '
import json, sys
env = json.load(sys.stdin)["config"].get("Env", [])
print(next((e.split("=", 1)[1] for e in env if e.startswith("NODE_VERSION=")), ""))
')"
    if [ "${version%%.*}" = "$nvm_major" ]; then
      ok "NODE-06 ${platform} image runs Node ${version}"
    else
      fail "NODE-06 ${platform} image runs Node '${version}', want major ${nvm_major}"
    fi
  done
fi

echo
echo "${passed} passed, ${failed} failed"
[ "$failed" -eq 0 ]
