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
#   LICENSE_STATIC_LIBC   "musl" when the binary links musl statically (the Alpine image builds)
#   GOOS, GOARCH, GOWORK  read by `go list`, set them as the build does
#
# The Go section lists every module with a package linked into the binary (`go list -deps`,
# not go.sum, which also names test-only and unused modules) and copies the license files
# from the module cache, so it needs no network once the build has downloaded its modules.
# A module with no license file fails the run. POSIX sh: it runs in the Alpine build stage.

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
BODY="$WORK_DIR/body.txt"

# Path, version and directory of every module that contributes a package to the binary.
# The main module and workspace members report Main and are left out here.
(
  cd "$PKG_DIR"
  go list -deps -tags "${LICENSE_BUILD_TAGS:-}" \
    -f '{{with .Module}}{{if not .Main}}{{.Path}}	{{.Version}}	{{.Dir}}{{end}}{{end}}' .
) | sort -u > "$MODULES" || die "go list failed for $PKG_DIR"

# Print the license files of a module, relative to its directory, one per line. A matching
# directory (LICENSES/) contributes the files directly inside it.
license_files() {
  for entry in "$1"/*; do
    name="${entry##*/}"
    case "$(printf '%s' "$name" | tr '[:upper:]' '[:lower:]')" in
      license* | licence* | copying* | notice* | unlicense* | copyright* | patents*) ;;
      *) continue ;;
    esac
    if [ -f "$entry" ]; then
      echo "$name"
    elif [ -d "$entry" ]; then
      for inner in "$entry"/*; do
        [ -f "$inner" ] && echo "$name/${inner##*/}"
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
while IFS="$TAB" read -r mod_path mod_version mod_dir; do
  [ -n "$mod_path" ] || continue
  # Bifrost's own modules are covered by the Apache-2.0 LICENSE at the repository root.
  case "$mod_path" in "$FIRST_PARTY_PREFIX"*) continue ;; esac
  if [ -z "$mod_dir" ] || [ ! -d "$mod_dir" ]; then
    missing="$missing
  $mod_path $mod_version (module is not downloaded)"
    continue
  fi
  files="$(license_files "$mod_dir")"
  if [ -z "$files" ]; then
    missing="$missing
  $mod_path $mod_version (no license file in $mod_dir)"
    continue
  fi
  count=$((count + 1))
  {
    echo "$RULE"
    echo "$mod_path $mod_version"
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
  if [ -n "$UI_FILE" ]; then
    cat "$UI_FILE"
  fi
} > "$OUT_FILE"

echo "third-party-licenses: wrote $count Go modules to $OUT_FILE"
