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
