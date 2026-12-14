#!/usr/bin/env bash
# Image fixtures for the release script tests. Sourced after release-test-lib.sh
# and start_registry.
#
#   start_builder / stop_builder: a docker-container Buildx builder on the host
#     network that may push to the local plain-HTTP registry. Exports
#     BUILDX_BUILDER so every `docker buildx` call (the scripts' too) uses it.
#   build_fixture <repo> <tag> <platform> <flavor>: builds a tiny FROM-scratch
#     image for one platform, with an SBOM and min provenance, pushes it as
#     <repo>:<tag> and prints the pushed digest (an index holding the image and
#     its attestation manifest, as docker/build-push-action pushes it). The
#     build context is a git repository, so the provenance names its commit,
#     exported as FIXTURE_COMMIT.

start_builder() {
  BUILDER_NAME="release-test-${REGISTRY_PORT}-$$"
  printf '[registry."%s"]\n  http = true\n  insecure = true\n' "$REGISTRY" > "$WORK/buildkitd.toml"
  docker buildx create --name "$BUILDER_NAME" --driver docker-container \
    --driver-opt network=host --buildkitd-config "$WORK/buildkitd.toml" >/dev/null
  docker buildx inspect --bootstrap "$BUILDER_NAME" >/dev/null 2>&1
  export BUILDX_BUILDER="$BUILDER_NAME"

  FIXTURE_CTX="$WORK/fixture-ctx"
  mkdir -p "$FIXTURE_CTX"
  printf 'FROM scratch\nARG FLAVOR\nARG TARGETARCH\nCOPY payload /payload\nLABEL org.opencontainers.image.title="release-fixture"\n' > "$FIXTURE_CTX/Dockerfile"
  echo seed > "$FIXTURE_CTX/payload"
  git -C "$FIXTURE_CTX" init -q
  git -C "$FIXTURE_CTX" remote add origin https://github.com/maximhq/bifrost
  git -C "$FIXTURE_CTX" -c user.name=t -c user.email=t@example.com add -A
  git -C "$FIXTURE_CTX" -c user.name=t -c user.email=t@example.com commit -qm fixture
  FIXTURE_COMMIT="$(git -C "$FIXTURE_CTX" rev-parse HEAD)"
  export FIXTURE_COMMIT
}

stop_builder() {
  if [[ -n "${BUILDER_NAME:-}" ]]; then
    docker buildx rm -f "$BUILDER_NAME" >/dev/null 2>&1 || true
  fi
}

build_fixture() {
  local repo="$1" tag="$2" platform="$3" flavor="$4"
  printf '%s %s %s\n' "$flavor" "$platform" "$tag" > "$FIXTURE_CTX/payload"
  local md="$WORK/md.$RANDOM.json"
  docker buildx build --builder "$BUILDER_NAME" --platform "$platform" \
    --build-arg FLAVOR="$flavor" --sbom=true --provenance=mode=min \
    -t "${repo}:${tag}" --push --metadata-file "$md" "$FIXTURE_CTX" >/dev/null 2>&1
  python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["containerimage.digest"])' "$md"
}

# raw_manifest <repo without registry> <ref>: the manifest JSON the local
# registry serves for a tag or digest.
raw_manifest() {
  curl -fsS -H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json' \
    "http://${REGISTRY}/v2/$1/manifests/$2"
}

# ref_digest <repo without registry> <ref>: the digest the registry serves.
ref_digest() {
  curl -fsSI -H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json' \
    "http://${REGISTRY}/v2/$1/manifests/$2" 2>/dev/null | tr -d '\r' | awk -F': ' 'tolower($1)=="docker-content-digest"{print $2}' || true
}

# blob <repo without registry> <digest>: a blob's bytes.
blob() { curl -fsS "http://${REGISTRY}/v2/$1/blobs/$2"; }

# check_index <repo without registry> <ref> <expected commit>: prints one
# problem per line about the index at <ref>: it must hold exactly linux/amd64
# and linux/arm64 images, each with one attestation manifest that carries an
# SPDX SBOM and a SLSA provenance whose subject is that image and whose
# provenance names <expected commit>.
check_index() {
  local repo="$1" ref="$2" commit="$3"
  raw_manifest "$repo" "$ref" > "$WORK/idx.json" 2>/dev/null || { echo "no manifest for $repo:$ref"; return 0; }
  python3 - "$WORK/idx.json" "$repo" "$commit" "$REGISTRY" <<'PY'
import json, sys, urllib.request
idx = json.load(open(sys.argv[1])); repo, commit, reg = sys.argv[2], sys.argv[3], sys.argv[4]
def get(path, accept=None):
    req = urllib.request.Request(f"http://{reg}/v2/{repo}/{path}")
    if accept: req.add_header("Accept", accept)
    return urllib.request.urlopen(req).read()
ms = idx.get("manifests")
if ms is None:
    print("not an index"); sys.exit(0)
images = {f'{m["platform"]["os"]}/{m["platform"]["architecture"]}': m["digest"] for m in ms
          if (m.get("annotations") or {}).get("vnd.docker.reference.type") != "attestation-manifest"}
if sorted(images) != ["linux/amd64", "linux/arm64"]:
    print(f"platforms are {sorted(images)}")
att = {(m.get("annotations") or {}).get("vnd.docker.reference.digest"): m["digest"] for m in ms
       if (m.get("annotations") or {}).get("vnd.docker.reference.type") == "attestation-manifest"}
for plat, dg in sorted(images.items()):
    if dg not in att:
        print(f"{plat}: no attestation manifest"); continue
    am = json.loads(get(f"manifests/{att[dg]}", "application/vnd.oci.image.manifest.v1+json"))
    kinds = {}
    for layer in am.get("layers", []):
        st = json.loads(get(f"blobs/{layer['digest']}"))
        kinds[st.get("predicateType")] = st
        subjects = [s["digest"]["sha256"] for s in st.get("subject", [])]
        if subjects != [dg.split(":", 1)[1]]:
            print(f"{plat}: {st.get('predicateType')} subject {subjects} is not {dg}")
    if not any(k and "spdx" in k for k in kinds):
        print(f"{plat}: no SBOM")
    prov = next((v for k, v in kinds.items() if k and "slsa.dev/provenance" in k), None)
    if prov is None:
        print(f"{plat}: no provenance")
    else:
        rev = (((prov.get("predicate") or {}).get("runDetails") or {}).get("metadata") or {}).get("buildkit_metadata", {}).get("vcs", {}).get("revision")
        if rev != commit:
            print(f"{plat}: provenance revision {rev} is not {commit}")
PY
}
