#!/usr/bin/env bash
# Binary fixtures for the release manifest tests. Sourced after release-test-lib.sh.
#
#   fake_bin <path> <os> <arch>: a small file with the executable header of
#     <os>/<arch> (ELF, Mach-O or PE), so architecture checks have something
#     real to read, followed by random bytes.
#   make_dist <dir> <binary base name> <os/arch ...>: the dist layout the build
#     scripts write: <dir>/<os>/<arch>/<name>[.exe] and its .sha256 file in the
#     `shasum -a 256` format ("<hex>  <name>").

fake_bin() {
  local path="$1" os="$2" arch="$3"
  mkdir -p "$(dirname "$path")"
  python3 - "$path" "$os" "$arch" <<'PY'
import os, struct, sys
path, osname, arch = sys.argv[1:]
if osname == "linux":
    machine = {"amd64": 0x3E, "arm64": 0xB7, "386": 0x03}[arch]
    head = b"\x7fELF\x02\x01\x01" + b"\x00" * 9 + struct.pack("<HH", 2, machine)
elif osname == "darwin":
    cpu = {"amd64": 0x01000007, "arm64": 0x0100000C}[arch]
    head = struct.pack("<II", 0xFEEDFACF, cpu)
elif osname == "windows":
    machine = {"amd64": 0x8664, "arm64": 0xAA64, "386": 0x014C}[arch]
    head = b"MZ" + b"\x00" * 58 + struct.pack("<I", 0x40) + b"PE\x00\x00" + struct.pack("<H", machine)
else:
    raise SystemExit(f"unknown os {osname}")
with open(path, "wb") as fh:
    fh.write(head + os.urandom(256))
PY
}

make_dist() {
  local dir="$1" base="$2"; shift 2
  local p os arch name
  for p in "$@"; do
    os="${p%/*}"; arch="${p#*/}"; name="$base"
    [[ "$os" == windows ]] && name+=".exe"
    fake_bin "$dir/$os/$arch/$name" "$os" "$arch"
    (cd "$dir/$os/$arch" && sha256sum "$name" > "$name.sha256")
  done
}

ALL_PLATFORMS=(darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 windows/amd64)
