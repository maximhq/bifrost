#!/usr/bin/env bash
# Builds, signs, uploads and verifies the signed manifest of a release's
# binaries: one cosign signature over the product, version, OS, architecture,
# path and SHA-256 of every binary. Each binary's .sha256 file stays as it is.
#
#   build  --product <name> --version <V> --out <manifest.json>
#          [--platforms "<os/arch ...>"] [--verify-binaries] <dist dir>...
#     Reads <os>/<arch>/<name>.sha256 under the dist directories. Exits 2 and
#     writes nothing when a platform is missing, outside the set, present twice
#     or its checksum names another binary; with --verify-binaries also when a
#     binary differs from its .sha256 or its header is for another platform.
#   sign   <manifest.json>                     writes <manifest.json>.sigstore.json
#   upload --manifest <m> --dest <s3 prefix/> [--also <s3 prefix/>]
#   verify --manifest <m> --bundle <b> [--dist <dir>]   exit 0 only if all verify
#
# A missing signature prints a ::error line and signature=missing on
# GITHUB_OUTPUT and exits 0, unless REQUIRE_SIGNATURES is "true". SKIP_SIGNING
# (a reason) skips signing. COSIGN_KEY/COSIGN_PASSWORD and COSIGN_PUB select key
# signing and verification (tests); unset means keyless, with the identity of
# the product's release workflow on main. R2_ENDPOINT and R2_AWS_PROFILE as the
# other R2 scripts.
set -euo pipefail

OUTPUT="${GITHUB_OUTPUT:-/dev/null}"
ISSUER="https://token.actions.githubusercontent.com"
DEFAULT_PLATFORMS="darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 windows/amd64"

usage() { echo "usage: $0 build|sign|upload|verify ... (see the header of this script)" >&2; exit 2; }

# missing reports a signature that could not be made or published and ends the script.
missing() {
  echo "::error title=Binary signature missing::$1. The release is not affected; rerun the signing job to add the signature." >&2
  echo "signature=missing" >> "$OUTPUT"
  [[ "${REQUIRE_SIGNATURES:-}" == "true" ]] && exit 1
  exit 0
}

# workflow_identity prints the certificate identity of the workflow that signs a product.
workflow_identity() {
  local -A wf=([bifrost-http]=release-pipeline.yml [bifrost]=release-cli.yml [bifrost-migration-cli]=release-bifrost-migration-cli.yml)
  [[ -n "${wf[$1]:-}" ]] || { echo "unknown product: $1" >&2; return 1; }
  echo "https://github.com/maximhq/bifrost/.github/workflows/${wf[$1]}@refs/heads/main"
}

# cmd_build writes the manifest from the dist directories' checksum files.
cmd_build() {
  local product="" version="" out="" platforms="$DEFAULT_PLATFORMS" verify=0 dists=()
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --product) product="$2"; shift 2 ;;
      --version) version="$2"; shift 2 ;;
      --out) out="$2"; shift 2 ;;
      --platforms) platforms="$2"; shift 2 ;;
      --verify-binaries) verify=1; shift ;;
      --*) usage ;;
      *) dists+=("$1"); shift ;;
    esac
  done
  [[ -n "$product" && -n "$version" && -n "$out" && ${#dists[@]} -gt 0 ]] || usage
  local tmp; tmp="$(mktemp)"
  if ! python3 - "$product" "$version" "$platforms" "$verify" "$tmp" "${dists[@]}" <<'PY'; then
import hashlib, json, os, struct, sys
product, version, platforms, verify, out = sys.argv[1:6]
dists, wanted, problems, entries = sys.argv[6:], sys.argv[3].split(), [], {}

def header_platform(path):
    """Returns (os, arch) read from the executable header, or None."""
    with open(path, "rb") as fh:
        head = fh.read(4096)
    if head[:4] == b"\x7fELF" and len(head) >= 20:
        endian = "<" if head[5] == 1 else ">"
        machine = struct.unpack(endian + "H", head[18:20])[0]
        return "linux", {0x3E: "amd64", 0xB7: "arm64", 0x03: "386", 0x28: "arm"}.get(machine, hex(machine))
    if head[:4] in (b"\xcf\xfa\xed\xfe", b"\xce\xfa\xed\xfe") and len(head) >= 8:
        cpu = struct.unpack("<I", head[4:8])[0]
        return "darwin", {0x01000007: "amd64", 0x0100000C: "arm64", 7: "386"}.get(cpu, hex(cpu))
    if head[:2] == b"MZ" and len(head) >= 0x40:
        off = struct.unpack("<I", head[0x3C:0x40])[0]
        if head[off:off + 4] == b"PE\x00\x00":
            machine = struct.unpack("<H", head[off + 4:off + 6])[0]
            return "windows", {0x8664: "amd64", 0xAA64: "arm64", 0x014C: "386"}.get(machine, hex(machine))
    return None

for dist in dists:
    for root, _, files in os.walk(dist):
        for f in files:
            if not f.endswith(".sha256"):
                continue
            rel = os.path.relpath(os.path.join(root, f), dist).split(os.sep)
            if len(rel) != 3:
                problems.append(f"{os.path.join(root, f)}: not at <os>/<arch>/<name>.sha256")
                continue
            o, a, _ = rel
            plat = f"{o}/{a}"
            name = product + (".exe" if o == "windows" else "")
            if plat not in wanted:
                problems.append(f"{plat}: platform outside the release set ({platforms})")
                continue
            fields = open(os.path.join(root, f)).read().split()
            if len(fields) != 2 or len(fields[0]) != 64 or f != name + ".sha256" or fields[1].lstrip("*") != name:
                problems.append(f"{plat}: checksum file {f} does not name {name}")
                continue
            digest = fields[0].lower()
            if plat in entries:
                problems.append(f"{plat}: present more than once")
                continue
            if verify == "1":
                binary = os.path.join(root, name)
                if not os.path.isfile(binary):
                    problems.append(f"{plat}: binary {name} is missing")
                    continue
                with open(binary, "rb") as fh:
                    actual = hashlib.sha256(fh.read()).hexdigest()
                if actual != digest:
                    problems.append(f"{plat}: {name} does not match its .sha256")
                    continue
                found = header_platform(binary)
                if found != (o, a):
                    problems.append(f"{plat}: {name} is built for {'/'.join(found) if found else 'an unknown format'}")
                    continue
            entries[plat] = {"os": o, "arch": a, "name": name, "path": f"{plat}/{name}", "sha256": digest}
for plat in wanted:
    if plat not in entries and not any(p.startswith(plat + ":") for p in problems):
        problems.append(f"{plat}: missing from the release")
if problems:
    for p in problems:
        print(f"::error title=Release manifest refused::{product} {version}: {p}", file=sys.stderr)
    sys.exit(2)
manifest = {"schema": 1, "product": product, "version": version,
            "files": sorted(entries.values(), key=lambda e: e["path"])}
with open(out, "w") as fh:
    fh.write(json.dumps(manifest, indent=2, sort_keys=True) + "\n")
PY
    rm -f "$tmp"
    exit 2
  fi
  mv "$tmp" "$out"
  echo "wrote ${out}"
}

# cmd_sign writes the Sigstore bundle of a manifest next to it.
cmd_sign() {
  local manifest="${1:-}"
  [[ -f "$manifest" ]] || usage
  if [[ -n "${SKIP_SIGNING:-}" ]]; then
    echo "signing skipped: ${SKIP_SIGNING}"
    echo "signature=skipped" >> "$OUTPUT"
    exit 0
  fi
  local key_flags=() err
  [[ -n "${COSIGN_KEY:-}" ]] && key_flags=(--key "$COSIGN_KEY" --tlog-upload=false)
  err="$(mktemp)"
  rm -f "${manifest}.sigstore.json"
  if ! cosign sign-blob --yes "${key_flags[@]}" --bundle "${manifest}.sigstore.json" "$manifest" > /dev/null 2> "$err"; then
    rm -f "${manifest}.sigstore.json"
    missing "cosign sign-blob of ${manifest} failed: $(tail -3 "$err" | tr '\n' ' ')"
  fi
  rm -f "$err"
  echo "signed ${manifest}"
  echo "signature=signed" >> "$OUTPUT"
}

# s3_cp copies one file to R2 with the endpoint and profile the other R2 scripts use.
s3_cp() {
  aws s3 cp "$1" "$2" --endpoint-url "$(echo "${R2_ENDPOINT:?R2_ENDPOINT is required}" | tr -d '[:space:]')" \
    --profile "${R2_AWS_PROFILE:-R2}" --no-progress
}

# cmd_upload puts the manifest and its bundle next to the binaries.
cmd_upload() {
  local manifest="" dests=()
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --manifest) manifest="$2"; shift 2 ;;
      --dest|--also) dests+=("${2%/}/"); shift 2 ;;
      *) usage ;;
    esac
  done
  [[ -f "$manifest" && ${#dests[@]} -gt 0 ]] || usage
  local bundle="${manifest}.sigstore.json" d failed=""
  for d in "${dests[@]}"; do
    s3_cp "$manifest" "${d}release-manifest.json" || failed+=" ${d}release-manifest.json"
    if [[ -f "$bundle" ]]; then
      s3_cp "$bundle" "${d}release-manifest.json.sigstore.json" || failed+=" ${d}release-manifest.json.sigstore.json"
    fi
  done
  [[ -z "$failed" ]] || missing "upload failed:${failed}"
  if [[ ! -f "$bundle" ]]; then
    if [[ -n "${SKIP_SIGNING:-}" ]]; then
      echo "uploaded the unsigned manifest; signing skipped: ${SKIP_SIGNING}"
      echo "signature=skipped" >> "$OUTPUT"
      exit 0
    fi
    missing "${manifest} has no signature; uploaded it unsigned"
  fi
  echo "uploaded the manifest and its signature to ${dests[*]}"
  echo "signature=signed" >> "$OUTPUT"
}

# cmd_verify checks the manifest's signature and, with --dist, every listed file.
cmd_verify() {
  local manifest="" bundle="" dist=""
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --manifest) manifest="$2"; shift 2 ;;
      --bundle) bundle="$2"; shift 2 ;;
      --dist) dist="$2"; shift 2 ;;
      *) usage ;;
    esac
  done
  [[ -f "$manifest" && -f "$bundle" ]] || { echo "manifest or bundle missing" >&2; exit 1; }
  local flags=()
  if [[ -n "${COSIGN_PUB:-}" ]]; then
    flags=(--key "$COSIGN_PUB" --insecure-ignore-tlog=true)
  else
    local product identity
    product="$(python3 -c 'import json, sys; print(json.load(open(sys.argv[1])).get("product", ""))' "$manifest")" || exit 1
    identity="$(workflow_identity "$product")" || exit 1
    flags=(--certificate-identity "$identity" --certificate-oidc-issuer "$ISSUER")
  fi
  if ! cosign verify-blob "${flags[@]}" --bundle "$bundle" "$manifest" > /dev/null 2>&1; then
    echo "signature of ${manifest} does not verify" >&2
    exit 1
  fi
  echo "signature of ${manifest} verified"
  [[ -z "$dist" ]] && exit 0
  local sums; sums="$(mktemp)"
  python3 -c 'import json, sys; [print(e["sha256"] + "  " + e["path"]) for e in json.load(open(sys.argv[1]))["files"]]' \
    "$manifest" > "$sums" || exit 1
  [[ -s "$sums" ]] || { echo "${manifest} lists no files" >&2; exit 1; }
  (cd "$dist" && sha256sum --quiet -c -) < "$sums" || { echo "files of ${dist} differ from the manifest" >&2; exit 1; }
  echo "every file of ${dist} matches the manifest"
}

case "${1:-}" in
  build|sign|upload|verify) sub="$1"; shift; "cmd_${sub}" "$@" ;;
  *) usage ;;
esac
