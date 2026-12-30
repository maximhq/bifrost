#!/bin/sh
# Writes THIRD_PARTY_LICENSES.txt: the license inventory that ships with a gateway binary.
#
# Usage: third-party-licenses.sh <go-package-dir> <out-file> [ui-inventory-file]
#
#   <go-package-dir>     the main package the binary is built from (bifrost-http)
#   <out-file>           where to write the inventory
#   [ui-inventory-file]  output of ui/scripts/thirdPartyLicenses.mjs, appended as-is
#
# Environment:
#   LICENSE_BUILD_TAGS    Go build tags of the binary, so the module set matches it
#   LICENSE_STATIC_LIBC   C library linked statically into the binary: "musl" (the Alpine image
#                         builds) or "glibc" (the Linux release binaries). Unset adds no section.
#   LICENSE_GLIBC_VERSION, LICENSE_GLIBC_LICENSE_FILE, LICENSE_GLIBC_COPYRIGHT_FILE
#                         override what the glibc section reads from the build machine
#   GOOS, GOARCH, GOWORK  read by `go list`, set them as the build does
#
# The Go section lists every module with a package linked into the binary (`go list -deps`,
# not go.sum, which also names test-only and unused modules) and copies the license files
# from the module cache, so it needs no network once the build has downloaded its modules.
# A module with no license file fails the run. POSIX sh: it runs in the Alpine build stage.
#
# glibc is LGPL-2.1, and section 6 of that license sets the terms for an executable that
# contains it: a prominent notice, a copy of the license, and the means to relink against a
# modified library. The glibc section carries all three, read from the Debian or Ubuntu build
# machine so the version and notices are those of the library that was linked.

set -eu

FIRST_PARTY_PREFIX="github.com/maximhq/bifrost/"
RULE="--------------------------------------------------------------------------------"
BANNER="================================================================================"

die() {
  echo "third-party-licenses: $*" >&2
  exit 1
}

[ "$#" -ge 2 ] && [ "$#" -le 3 ] || die "usage: $0 <go-package-dir> <out-file> [ui-inventory-file]"
PKG_DIR="$1"
OUT_FILE="$2"
UI_FILE="${3:-}"

[ -d "$PKG_DIR" ] || die "package directory not found: $PKG_DIR"
if [ -n "$UI_FILE" ] && [ ! -f "$UI_FILE" ]; then
  die "UI inventory not found: $UI_FILE"
fi

WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT
MODULES="$WORK_DIR/modules.tsv"
MODULES_RAW="$WORK_DIR/modules.raw"
BODY="$WORK_DIR/body.txt"

# Path, version and directory of every module that contributes a package to the binary.
# The main module and workspace members report Main and are left out here. A module that
# go.mod replaces with another module also prints that module's path and version: its
# directory, and so its license files, are the replacement's.
#
# go list can print some modules and still fail, when one import does not resolve. Its
# status is checked on its own, before sort: in a pipeline only sort's status would count.
(
  cd "$PKG_DIR" &&
    go list -deps -tags "${LICENSE_BUILD_TAGS:-}" \
      -f '{{with .Module}}{{if not .Main}}{{.Path}}	{{.Version}}	{{.Dir}}	{{with .Replace}}{{if .Version}}{{.Path}}	{{.Version}}{{end}}{{end}}{{end}}{{end}}' .
) > "$MODULES_RAW" || die "go list failed for $PKG_DIR"
sort -u "$MODULES_RAW" > "$MODULES"

# Reports whether a file name is a source or data file.
is_source() {
  case "$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')" in
    *.go | *.s | *.c | *.h | *.py | *.sh | *.json | *.yaml | *.yml) return 0 ;;
  esac
  return 1
}

# Print the license files of a module, relative to its directory, one per line: license
# texts under any name that says so (LICENSE, LICENSE-MIT, APACHE-LICENSE-2.0, UNLICENSE),
# COPYING, NOTICE, COPYRIGHT, PATENTS, CREDITS and third-party notice files. A matching
# directory (LICENSES/) contributes the files directly inside it. Source files are never
# license files, whatever their name (license.go).
license_files() {
  for entry in "$1"/*; do
    name="${entry##*/}"
    lower="$(printf '%s' "$name" | tr '[:upper:]' '[:lower:]')"
    if is_source "$name"; then continue; fi
    case "$lower" in
      *license* | *licence* | copying* | notice* | copyright* | patents* | credits*) ;;
      third*party*notice*) ;;
      *) continue ;;
    esac
    if [ -f "$entry" ]; then
      echo "$name"
    elif [ -d "$entry" ]; then
      for inner in "$entry"/*; do
        [ -f "$inner" ] || continue
        is_source "${inner##*/}" || echo "$name/${inner##*/}"
      done
    fi
  done | LC_ALL=C sort
}

# Official Go distributions keep LICENSE in GOROOT. Homebrew keeps it one level up.
GOROOT_DIR="$(go env GOROOT)"
GO_LICENSE="$GOROOT_DIR/LICENSE"
[ -f "$GO_LICENSE" ] || GO_LICENSE="$GOROOT_DIR/../LICENSE"
[ -f "$GO_LICENSE" ] || die "Go standard library license not found in or beside $GOROOT_DIR"

count=0
missing=""
: > "$BODY"
TAB="$(printf '\t')"
while IFS="$TAB" read -r mod_path mod_version mod_dir fork_path fork_version; do
  [ -n "$mod_path" ] || continue
  mod_label="$mod_path $mod_version"
  if [ -n "$fork_path" ]; then
    mod_label="$fork_path $fork_version (replaces $mod_path $mod_version)"
  fi
  # Bifrost's own modules are covered by the Apache-2.0 LICENSE at the repository root.
  case "$mod_path" in "$FIRST_PARTY_PREFIX"*) continue ;; esac
  if [ -z "$mod_dir" ] || [ ! -d "$mod_dir" ]; then
    missing="$missing
  $mod_label (module is not downloaded)"
    continue
  fi
  files="$(license_files "$mod_dir")"
  if [ -z "$files" ]; then
    missing="$missing
  $mod_label (no license file in $mod_dir)"
    continue
  fi
  count=$((count + 1))
  {
    echo "$RULE"
    echo "$mod_label"
    echo "$RULE"
    echo ""
    echo "$files" | while IFS= read -r file; do
      [ -f "$mod_dir/$file" ] || continue
      echo "[$file]"
      cat "$mod_dir/$file"
      echo ""
    done
  } >> "$BODY"
done < "$MODULES"

[ -z "$missing" ] || die "cannot build the Go license inventory:$missing"

case "${LICENSE_STATIC_LIBC:-}" in
  "" | musl) ;;
  glibc)
    GLIBC_VERSION="${LICENSE_GLIBC_VERSION:-$(dpkg-query -W -f='${Version}' libc6 2>/dev/null || true)}"
    GLIBC_LICENSE="${LICENSE_GLIBC_LICENSE_FILE:-/usr/share/common-licenses/LGPL-2.1}"
    GLIBC_COPYRIGHT="${LICENSE_GLIBC_COPYRIGHT_FILE:-/usr/share/doc/libc6/copyright}"
    [ -n "$GLIBC_VERSION" ] || die "glibc version not found (dpkg-query libc6); set LICENSE_GLIBC_VERSION"
    [ -s "$GLIBC_LICENSE" ] || die "LGPL-2.1 text not found at $GLIBC_LICENSE"
    [ -s "$GLIBC_COPYRIGHT" ] || die "glibc copyright notices not found at $GLIBC_COPYRIGHT"
    GLIBC_DISTRO="$(sed -n 's/^ID=//p' /etc/os-release 2>/dev/null | tr -d '"' || true)"
    case "$GLIBC_DISTRO" in
      ubuntu) GLIBC_SOURCE="https://launchpad.net/ubuntu/+source/glibc/$GLIBC_VERSION" ;;
      debian) GLIBC_SOURCE="https://sources.debian.org/src/glibc/$GLIBC_VERSION/" ;;
      *) GLIBC_SOURCE="https://sourceware.org/glibc/sources.html" ;;
    esac
    ;;
  *) die "unknown LICENSE_STATIC_LIBC: ${LICENSE_STATIC_LIBC} (expected musl or glibc)" ;;
esac
[ "$count" -gt 0 ] || die "go list returned no third-party modules for $PKG_DIR"

mkdir -p "$(dirname "$OUT_FILE")"
{
  echo "THIRD-PARTY LICENSES"
  echo ""
  echo "Bifrost is licensed under the Apache License, Version 2.0. This file lists the"
  echo "third-party software distributed with this gateway binary, with the license and"
  echo "copyright notices each component requires. It is generated at build time from the"
  echo "dependency set of the binary it ships with. See THIRD_PARTY_NOTICES.md for the"
  echo "components that carry terms beyond the permissive MIT, BSD and Apache-2.0 set."
  echo ""
  echo "$BANNER"
  echo "Go modules compiled into the gateway binary"
  echo "$BANNER"
  echo ""
  echo "$count modules for $(go env GOOS)/$(go env GOARCH), plus the Go standard library."
  echo ""
  echo "$RULE"
  echo "Go standard library and runtime $(go env GOVERSION)"
  echo "$RULE"
  echo ""
  echo "[LICENSE]"
  cat "$GO_LICENSE"
  echo ""
  cat "$BODY"
  if [ "${LICENSE_STATIC_LIBC:-}" = "musl" ]; then
    echo "$BANNER"
    echo "C library linked statically into the gateway binary"
    echo "$BANNER"
    echo ""
    echo "$RULE"
    echo "musl libc"
    echo "$RULE"
    echo ""
    echo "Source and the full COPYRIGHT file, which lists the contributors and the notices"
    echo "of individual source files: https://musl.libc.org/"
    echo ""
    cat <<'MUSL'
musl as a whole is licensed under the following standard MIT license:

----------------------------------------------------------------------
Copyright © 2005-2020 Rich Felker, et al.

Permission is hereby granted, free of charge, to any person obtaining
a copy of this software and associated documentation files (the
"Software"), to deal in the Software without restriction, including
without limitation the rights to use, copy, modify, merge, publish,
distribute, sublicense, and/or sell copies of the Software, and to
permit persons to whom the Software is furnished to do so, subject to
the following conditions:

The above copyright notice and this permission notice shall be
included in all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND,
EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF
MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT.
IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY
CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION OF CONTRACT,
TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE
SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
----------------------------------------------------------------------
MUSL
    echo ""
  fi
  if [ "${LICENSE_STATIC_LIBC:-}" = "glibc" ]; then
    echo "$BANNER"
    echo "C library linked statically into the gateway binary"
    echo "$BANNER"
    echo ""
    echo "$RULE"
    echo "GNU C Library (glibc) $GLIBC_VERSION"
    echo "$RULE"
    echo ""
    echo "This binary contains portions of the GNU C Library (glibc). The library and its use"
    echo "are covered by the GNU Lesser General Public License, version 2.1, reproduced below."
    echo ""
    echo "Source code of the library as linked into this binary, including the changes made"
    echo "by the distribution it was built on:"
    echo "  $GLIBC_SOURCE"
    echo ""
    echo "You may modify the library and relink this binary against it. The complete source"
    echo "code of Bifrost and the script that builds this binary"
    echo "(.github/workflows/scripts/build-executables.sh) are published at"
    echo "https://github.com/maximhq/bifrost under the tag of this release."
    echo ""
    echo "[copyright]"
    cat "$GLIBC_COPYRIGHT"
    echo ""
    echo "[LGPL-2.1]"
    cat "$GLIBC_LICENSE"
    echo ""
  fi
  if [ -n "$UI_FILE" ]; then
    cat "$UI_FILE"
  fi
} > "$OUT_FILE"

echo "third-party-licenses: wrote $count Go modules to $OUT_FILE"
