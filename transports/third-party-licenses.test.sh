#!/usr/bin/env bash
set -euo pipefail

# Exercise third-party-licenses.sh offline against a throwaway Go module whose dependencies
# are local `replace` directories, so no module is downloaded.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="$SCRIPT_DIR/third-party-licenses.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }
has() { grep -qF -- "$2" "$1" || fail "$3: expected to find: $2"; }
lacks() { if grep -qF -- "$2" "$1"; then fail "$3: expected not to find: $2"; fi; }

# A dependency module: <dir> <module-path> <package-name> [license-file license-text]
make_dep() {
  local dir="$1" mod="$2" pkg="$3"
  mkdir -p "$dir"
  printf 'module %s\n\ngo 1.21\n' "$mod" > "$dir/go.mod"
  printf 'package %s\n\nfunc Name() string { return "%s" }\n' "$pkg" "$pkg" > "$dir/$pkg.go"
  if [[ $# -ge 5 ]]; then printf '%s\n' "$5" > "$dir/$4"; fi
}

# An app module importing the listed dependencies: <dir> <import-path>...
make_app() {
  local dir="$1"; shift
  mkdir -p "$dir/cmd/app"
  {
    printf 'module example.test/app\n\ngo 1.21\n\n'
    for mod in "$@"; do printf 'require %s v0.0.0\n' "$mod"; done
    for mod in "$@"; do printf 'replace %s => ../deps/%s\n' "$mod" "${mod##*/}"; done
  } > "$dir/go.mod"
  {
    printf 'package main\n\nimport (\n'
    for mod in "$@"; do printf '\t"%s"\n' "$mod"; done
    printf ')\n\nfunc main() {\n'
    for mod in "$@"; do printf '\t_ = %s.Name()\n' "${mod##*/}"; done
    printf '}\n'
  } > "$dir/cmd/app/main.go"
}

export GOWORK=off GOFLAGS=-mod=mod GOPROXY=off

make_dep "$WORK/deps/alpha" example.test/alpha alpha LICENSE "ALPHA-LICENSE-TEXT Copyright Alpha Authors"
make_dep "$WORK/deps/beta" example.test/beta beta COPYING.md "BETA-COPYING-TEXT"
printf 'BETA-NOTICE-TEXT\n' > "$WORK/deps/beta/NOTICE"
# Licenses kept in a directory, and a source file whose name only looks like one.
mkdir -p "$WORK/deps/beta/LICENSES"
printf 'BETA-VENDORED-BSD-TEXT\n' > "$WORK/deps/beta/LICENSES/BSD-3-Clause.txt"
printf 'package beta\n\n// NOT-A-LICENSE-FILE\n' > "$WORK/deps/beta/helper.go"
make_dep "$WORK/deps/unused" example.test/unused unused LICENSE "UNUSED-LICENSE-TEXT"
# First-party module with no license file of its own: covered by the repository LICENSE.
make_dep "$WORK/deps/core" github.com/maximhq/bifrost/core core
make_dep "$WORK/deps/bare" example.test/bare bare

# --- Case 1: linked modules are listed with every license file; unused and first-party are not.
make_app "$WORK/app" example.test/alpha example.test/beta github.com/maximhq/bifrost/core
printf 'require example.test/unused v0.0.0\nreplace example.test/unused => ../deps/unused\n' >> "$WORK/app/go.mod"
OUT="$WORK/out/THIRD_PARTY_LICENSES.txt"
if ! sh "$SCRIPT" "$WORK/app/cmd/app" "$OUT" > "$WORK/run1.log" 2>&1; then
  fail "case 1: script failed: $(cat "$WORK/run1.log")"
else
  has "$OUT" "example.test/alpha" "case 1"
  has "$OUT" "ALPHA-LICENSE-TEXT Copyright Alpha Authors" "case 1"
  has "$OUT" "[COPYING.md]" "case 1"
  has "$OUT" "BETA-COPYING-TEXT" "case 1"
  has "$OUT" "[NOTICE]" "case 1"
  has "$OUT" "BETA-NOTICE-TEXT" "case 1"
  has "$OUT" "[LICENSES/BSD-3-Clause.txt]" "case 1"
  has "$OUT" "BETA-VENDORED-BSD-TEXT" "case 1"
  lacks "$OUT" "NOT-A-LICENSE-FILE" "case 1 (source file)"
  has "$OUT" "Go standard library and runtime" "case 1"
  has "$OUT" "2 modules for" "case 1"
  lacks "$OUT" "example.test/unused" "case 1 (module in go.mod but not linked)"
  lacks "$OUT" "UNUSED-LICENSE-TEXT" "case 1 (module in go.mod but not linked)"
  lacks "$OUT" "github.com/maximhq/bifrost/core" "case 1 (first-party module)"
  lacks "$OUT" "musl libc" "case 1 (LICENSE_STATIC_LIBC unset)"
  lacks "$OUT" "npm packages bundled" "case 1 (no UI inventory passed)"
fi

# --- Case 2: the musl notice and the UI inventory are appended when asked for.
printf 'npm packages bundled into the dashboard UI\nUI-INVENTORY-BODY\n' > "$WORK/ui.txt"
OUT2="$WORK/out/with-ui.txt"
if ! LICENSE_STATIC_LIBC=musl sh "$SCRIPT" "$WORK/app/cmd/app" "$OUT2" "$WORK/ui.txt" > "$WORK/run2.log" 2>&1; then
  fail "case 2: script failed: $(cat "$WORK/run2.log")"
else
  has "$OUT2" "musl libc" "case 2"
  has "$OUT2" "Rich Felker" "case 2"
  has "$OUT2" "UI-INVENTORY-BODY" "case 2"
  [[ "$(tail -n 1 "$OUT2")" == "UI-INVENTORY-BODY" ]] || fail "case 2: the UI inventory must be the last section"
fi

# --- Case 3: a linked module with no license file fails the run and is named.
make_app "$WORK/app3" example.test/alpha example.test/bare
OUT3="$WORK/out/bare.txt"
if sh "$SCRIPT" "$WORK/app3/cmd/app" "$OUT3" > "$WORK/run3.log" 2>&1; then
  fail "case 3: script must fail when a module has no license file"
else
  has "$WORK/run3.log" "example.test/bare" "case 3"
  has "$WORK/run3.log" "no license file" "case 3"
fi
[[ ! -e "$OUT3" ]] || fail "case 3: no inventory may be written when a license is missing"

# --- Case 4: build tags select the module set.
make_app "$WORK/app4" example.test/alpha
mkdir -p "$WORK/app4/cmd/app"
printf '//go:build extra\n\npackage main\n\nimport "example.test/beta"\n\nvar _ = beta.Name()\n' > "$WORK/app4/cmd/app/extra.go"
printf 'require example.test/beta v0.0.0\nreplace example.test/beta => ../deps/beta\n' >> "$WORK/app4/go.mod"
OUT4="$WORK/out/tags.txt"
sh "$SCRIPT" "$WORK/app4/cmd/app" "$OUT4" > "$WORK/run4.log" 2>&1 || fail "case 4: script failed without tags: $(cat "$WORK/run4.log")"
lacks "$OUT4" "example.test/beta" "case 4 (tag off)"
LICENSE_BUILD_TAGS=extra sh "$SCRIPT" "$WORK/app4/cmd/app" "$OUT4" > "$WORK/run4.log" 2>&1 || fail "case 4: script failed with tags: $(cat "$WORK/run4.log")"
has "$OUT4" "example.test/beta" "case 4 (tag on)"

# --- Case 6: the glibc section carries the notice, the version, the notices and the LGPL text.
printf 'GLIBC-COPYRIGHT-NOTICES\n' > "$WORK/glibc-copyright"
printf 'GNU LESSER GENERAL PUBLIC LICENSE Version 2.1 FULL-TEXT\n' > "$WORK/lgpl"
OUT6="$WORK/out/glibc.txt"
if ! LICENSE_STATIC_LIBC=glibc LICENSE_GLIBC_VERSION=2.39-0test1 LICENSE_GLIBC_COPYRIGHT_FILE="$WORK/glibc-copyright" \
  LICENSE_GLIBC_LICENSE_FILE="$WORK/lgpl" sh "$SCRIPT" "$WORK/app/cmd/app" "$OUT6" > "$WORK/run6.log" 2>&1; then
  fail "case 6: script failed: $(cat "$WORK/run6.log")"
else
  has "$OUT6" "GNU C Library (glibc) 2.39-0test1" "case 6"
  has "$OUT6" "This binary contains portions of the GNU C Library" "case 6"
  has "$OUT6" "covered by the GNU Lesser General Public License, version 2.1" "case 6"
  has "$OUT6" "relink this binary" "case 6"
  has "$OUT6" "GLIBC-COPYRIGHT-NOTICES" "case 6"
  has "$OUT6" "FULL-TEXT" "case 6"
  lacks "$OUT6" "musl libc" "case 6"
fi
# Without the license text the run fails instead of shipping a notice with no license.
OUT6B="$WORK/out/glibc-missing.txt"
if LICENSE_STATIC_LIBC=glibc LICENSE_GLIBC_VERSION=2.39-0test1 LICENSE_GLIBC_COPYRIGHT_FILE="$WORK/glibc-copyright" \
  LICENSE_GLIBC_LICENSE_FILE="$WORK/no-such-lgpl" sh "$SCRIPT" "$WORK/app/cmd/app" "$OUT6B" > "$WORK/run6.log" 2>&1; then
  fail "case 6: a missing LGPL text must fail"
fi
[[ ! -e "$OUT6B" ]] || fail "case 6: no inventory may be written when the LGPL text is missing"
if LICENSE_STATIC_LIBC=uclibc sh "$SCRIPT" "$WORK/app/cmd/app" "$OUT6B" > "$WORK/run6.log" 2>&1; then
  fail "case 6: an unknown LICENSE_STATIC_LIBC must fail"
fi

# --- Case 7: a module replaced by a fork is listed as the fork, whose files are the ones copied.
# The fork needs a version, so it is served from a throwaway file proxy instead of a directory.
FORK_SRC="$WORK/forksrc/example.test/fork@v1.2.3"
mkdir -p "$FORK_SRC" "$WORK/proxy/example.test/fork/@v"
printf 'module example.test/origin\n\ngo 1.21\n' > "$FORK_SRC/go.mod"
printf 'package origin\n\nfunc Name() string { return "origin" }\n' > "$FORK_SRC/origin.go"
printf 'FORK-LICENSE-TEXT\n' > "$FORK_SRC/LICENSE"
cp "$FORK_SRC/go.mod" "$WORK/proxy/example.test/fork/@v/v1.2.3.mod"
printf '{"Version":"v1.2.3","Time":"2026-01-01T00:00:00Z"}\n' > "$WORK/proxy/example.test/fork/@v/v1.2.3.info"
printf 'v1.2.3\n' > "$WORK/proxy/example.test/fork/@v/list"
(cd "$WORK/forksrc" && python3 -c 'import sys, zipfile
with zipfile.ZipFile(sys.argv[1], "w") as z:
    for name in ("go.mod", "origin.go", "LICENSE"):
        z.write("example.test/fork@v1.2.3/" + name)' "$WORK/proxy/example.test/fork/@v/v1.2.3.zip")
mkdir -p "$WORK/app7/cmd/app"
printf 'module example.test/app\n\ngo 1.21\n\nrequire example.test/origin v1.0.0\n\nreplace example.test/origin => example.test/fork v1.2.3\n' > "$WORK/app7/go.mod"
printf 'package main\n\nimport "example.test/origin"\n\nfunc main() { _ = origin.Name() }\n' > "$WORK/app7/cmd/app/main.go"
OUT7="$WORK/out/fork.txt"
if ! GOPROXY="file://$WORK/proxy" GOSUMDB=off GOFLAGS="-mod=mod -modcacherw" GOMODCACHE="$WORK/modcache" \
  sh "$SCRIPT" "$WORK/app7/cmd/app" "$OUT7" > "$WORK/run7.log" 2>&1; then
  fail "case 7: script failed: $(cat "$WORK/run7.log")"
else
  has "$OUT7" "example.test/fork v1.2.3 (replaces example.test/origin v1.0.0)" "case 7"
  has "$OUT7" "FORK-LICENSE-TEXT" "case 7"
fi
# A module replaced by a directory has no other name or version, so it keeps its own.
lacks "$OUT" "(replaces" "case 7 (directory replacement)"

# --- Case 8: a go list that fails after printing some modules fails the run.
make_app "$WORK/app8" example.test/alpha
printf 'package main\n\nimport _ "example.test/absent/pkg"\n' > "$WORK/app8/cmd/app/absent.go"
OUT8="$WORK/out/partial.txt"
if sh "$SCRIPT" "$WORK/app8/cmd/app" "$OUT8" > "$WORK/run8.log" 2>&1; then
  fail "case 8: script must fail when go list fails"
else
  has "$WORK/run8.log" "go list failed" "case 8"
fi
[[ ! -e "$OUT8" ]] || fail "case 8: no inventory may be written when go list fails"

# --- Case 9: every kind of notice file is copied, and source files never are.
make_dep "$WORK/deps/gamma" example.test/gamma gamma LICENSE "GAMMA-LICENSE-TEXT"
printf 'GAMMA-THIRD-PARTY-TEXT\n' > "$WORK/deps/gamma/ThirdPartyNotices.txt"
printf 'GAMMA-THIRD-PARTY-UNDERSCORE-TEXT\n' > "$WORK/deps/gamma/THIRD_PARTY_NOTICES.md"
printf 'GAMMA-CREDITS-TEXT\n' > "$WORK/deps/gamma/CREDITS"
printf 'GAMMA-APACHE-TEXT\n' > "$WORK/deps/gamma/APACHE-LICENSE-2.0"
printf 'GAMMA-PATENTS-TEXT\n' > "$WORK/deps/gamma/PATENTS"
printf 'package gamma\n\n// GAMMA-SOURCE-NAMED-LICENSE\n' > "$WORK/deps/gamma/license.go"
printf 'package gamma\n\n// GAMMA-SOURCE-NAMED-CREDITS\n' > "$WORK/deps/gamma/credits_table.go"
mkdir -p "$WORK/deps/gamma/licenses"
printf 'GAMMA-NESTED-LICENSE-TEXT\n' > "$WORK/deps/gamma/licenses/MIT.txt"
printf 'package licenses\n\n// GAMMA-NESTED-SOURCE\n' > "$WORK/deps/gamma/licenses/licenses.go"
make_app "$WORK/app9" example.test/gamma
OUT9="$WORK/out/notices.txt"
if ! sh "$SCRIPT" "$WORK/app9/cmd/app" "$OUT9" > "$WORK/run9.log" 2>&1; then
  fail "case 9: script failed: $(cat "$WORK/run9.log")"
else
  for text in GAMMA-LICENSE-TEXT GAMMA-THIRD-PARTY-TEXT GAMMA-THIRD-PARTY-UNDERSCORE-TEXT GAMMA-CREDITS-TEXT GAMMA-APACHE-TEXT GAMMA-PATENTS-TEXT; do
    has "$OUT9" "$text" "case 9"
  done
  lacks "$OUT9" "GAMMA-SOURCE-NAMED-LICENSE" "case 9 (license.go)"
  lacks "$OUT9" "GAMMA-SOURCE-NAMED-CREDITS" "case 9 (credits_table.go)"
  has "$OUT9" "GAMMA-NESTED-LICENSE-TEXT" "case 9 (licenses/MIT.txt)"
  lacks "$OUT9" "GAMMA-NESTED-SOURCE" "case 9 (licenses/licenses.go)"
fi

# --- Case 5: bad arguments are rejected.
if sh "$SCRIPT" "$WORK/app/cmd/app" > "$WORK/run5.log" 2>&1; then fail "case 5: missing out-file must fail"; fi
if sh "$SCRIPT" "$WORK/app/cmd/app" "$WORK/out/x.txt" "$WORK/no-such-ui.txt" > "$WORK/run5.log" 2>&1; then
  fail "case 5: a missing UI inventory must fail"
fi

if [[ "$FAILED" -ne 0 ]]; then
  echo "third-party-licenses.test.sh: FAILED" >&2
  exit 1
fi
echo "third-party-licenses.test.sh: all cases passed"
