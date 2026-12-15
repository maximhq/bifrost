#!/usr/bin/env bash
set -euo pipefail

# Tests for run-vuln-gate.sh, run as the release runs it, with stand-ins for
# the Go tools: a go command that "installs" a scanner and "builds" a vulngate
# that records each scan's settings and fails the scans named in FAIL_ON.
#
#   RV-01: the x86 leg scans its five configurations from transports/, with
#          cgo on, the build's compiler per target and the scan row's tags,
#          checks the forks once, and passes; an exported GOVULNDB, GOFLAGS
#          and GOEXPERIMENT are dropped.
#   RV-02: the arm64 leg scans its two configurations with gcc.
#   RV-03: one failed scan fails the leg, and the other scans still run.
#   RV-04: VULN_GATE_CGO=0 scans with cgo off.
#   RV-05: an unknown leg is refused.
#   RV-06: the scanner install and the tool build run for this machine: the
#          GOOS, GOARCH, CC, CXX, CGO_ENABLED and GOFLAGS a job exports are
#          dropped and GOWORK is off.
#   RV-07: a scan row for the other leg stops the leg.
#   RV-08: a scan row for a platform with no compiler stops the leg.
#   RV-09: an unreadable pinned scanner version stops the leg before any
#          install or scan.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SUT="$SCRIPT_DIR/run-vuln-gate.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT
FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }

mkdir -p "$WORK/bin"
cat > "$WORK/bin/go" <<'GO'
#!/usr/bin/env bash
set -euo pipefail
echo "$1 goos=${GOOS-unset} goarch=${GOARCH-unset} cc=${CC-unset} cxx=${CXX-unset} cgo=${CGO_ENABLED-unset} flags=${GOFLAGS-unset} gowork=${GOWORK-unset}" >> "${HOSTREC:-/dev/null}"
case "$1" in
  install) printf '#!/bin/sh\nexit 0\n' > "$GOBIN/govulncheck"; chmod +x "$GOBIN/govulncheck" ;;
  build)
    cat > "$3" <<'VG'
#!/usr/bin/env bash
all="$*" goarch="" forks=""
while [[ $# -gt 0 ]]; do
  case "$1" in -goarch) goarch="$2" ;; -forks=*) forks="${1#-forks=}" ;; esac
  shift
done
echo "${GOOS}/${goarch} cgo=${CGO_ENABLED} cc=${CC} forks=${forks} db=${GOVULNDB-unset} flags=${GOFLAGS-unset}/${GOEXPERIMENT-unset} dir=${PWD##*/} args=${all}" >> "$RECORD"
[[ " ${FAIL_ON:-} " != *" ${GOOS}/${goarch} "* ]]
VG
    chmod +x "$3" ;;
  *) echo "unexpected go $*" >&2; exit 1 ;;
esac
GO
chmod +x "$WORK/bin/go"

# leg <name> <leg> [env...]: runs the runner for one leg with the stand-ins;
# leaves its scan records in $WORK/<name>.rec and its exit code in RC. With
# RUNNER set, runs that copy of the runner instead.
leg() {
  local name="$1" which="$2"; shift 2
  : > "$WORK/$name.rec"
  set +e
  env PATH="$WORK/bin:$PATH" RECORD="$WORK/$name.rec" GOVULNDB=https://elsewhere.example.com GOFLAGS=-tags=other GOEXPERIMENT=boringcrypto "$@" \
    bash "${RUNNER:-$SUT}" "$which" > "$WORK/$name.log" 2>&1
  RC=$?
  set -e
}

# has <name> <text>: the scan records contain the line.
has() { grep -qxF -- "$2" "$WORK/$1.rec" || fail "$1: no scan recorded as '$2': $(cat "$WORK/$1.rec")"; }

ARGS='-allow REPO/transports/vulnallow.txt -scanner BIN/govulncheck'
norm() { sed -E "s|-allow [^ ]*/transports/vulnallow.txt|-allow REPO/transports/vulnallow.txt|; s|-scanner [^ ]*/govulncheck|-scanner BIN/govulncheck|" "$WORK/$1.rec" > "$WORK/$1.rec.n" && mv "$WORK/$1.rec.n" "$WORK/$1.rec"; }

# RV-01
leg RV-01 x86
norm RV-01
[[ "$RC" -eq 0 ]] || fail "RV-01 the x86 leg failed: $(tail -5 "$WORK/RV-01.log")"
has RV-01 "linux/amd64 cgo=1 cc=gcc forks=true db=unset flags=unset/unset dir=transports args=$ARGS -forks=true -goarch amd64 -tags netgo,osusergo,sqlite_static ./bifrost-http"
has RV-01 "linux/amd64 cgo=1 cc=gcc forks=false db=unset flags=unset/unset dir=transports args=$ARGS -forks=false -goarch amd64 -tags sqlite_static ./bifrost-http"
has RV-01 "darwin/amd64 cgo=1 cc=o64-clang forks=false db=unset flags=unset/unset dir=transports args=$ARGS -forks=false -goarch amd64 ./bifrost-http"
has RV-01 "darwin/arm64 cgo=1 cc=oa64-clang forks=false db=unset flags=unset/unset dir=transports args=$ARGS -forks=false -goarch arm64 ./bifrost-http"
has RV-01 "windows/amd64 cgo=1 cc=x86_64-w64-mingw32-gcc forks=false db=unset flags=unset/unset dir=transports args=$ARGS -forks=false -goarch amd64 ./bifrost-http"
[[ "$(wc -l < "$WORK/RV-01.rec")" -eq 5 ]] || fail "RV-01 want 5 scans: $(cat "$WORK/RV-01.rec")"

# RV-02
leg RV-02 arm64
norm RV-02
[[ "$RC" -eq 0 ]] || fail "RV-02 the arm64 leg failed: $(tail -5 "$WORK/RV-02.log")"
has RV-02 "linux/arm64 cgo=1 cc=gcc forks=true db=unset flags=unset/unset dir=transports args=$ARGS -forks=true -goarch arm64 -tags netgo,osusergo,sqlite_static ./bifrost-http"
has RV-02 "linux/arm64 cgo=1 cc=gcc forks=false db=unset flags=unset/unset dir=transports args=$ARGS -forks=false -goarch arm64 -tags sqlite_static ./bifrost-http"
[[ "$(wc -l < "$WORK/RV-02.rec")" -eq 2 ]] || fail "RV-02 want 2 scans: $(cat "$WORK/RV-02.rec")"

# RV-03
leg RV-03 x86 FAIL_ON=windows/amd64
[[ "$RC" -ne 0 ]] || fail "RV-03 a failed windows/amd64 scan passed the leg"
grep -q '::error::vulnerability gate failed for windows/amd64' "$WORK/RV-03.log" || fail "RV-03 the failed scan is not named"
[[ "$(wc -l < "$WORK/RV-03.rec")" -eq 5 ]] || fail "RV-03 a failed scan stopped the other scans"
leg RV-03b arm64 FAIL_ON=linux/arm64
[[ "$RC" -ne 0 ]] || fail "RV-03b failed arm64 scans passed the leg"

# RV-04
leg RV-04 arm64 VULN_GATE_CGO=0
if ! grep -q 'cgo=0' "$WORK/RV-04.rec" || grep -q 'cgo=1' "$WORK/RV-04.rec"; then
  fail "RV-04 VULN_GATE_CGO=0 did not turn cgo off"
fi

# RV-05
leg RV-05 riscv
[[ "$RC" -ne 0 && ! -s "$WORK/RV-05.rec" ]] || fail "RV-05 an unknown leg ran scans or passed"

# RV-06
leg RV-06 x86 HOSTREC="$WORK/RV-06.host" GOOS=windows GOARCH=arm64 CC=x86_64-w64-mingw32-gcc CXX=x86_64-w64-mingw32-g++ CGO_ENABLED=0
[[ "$RC" -eq 0 ]] || fail "RV-06 the x86 leg failed with a cross-compile environment exported: $(tail -5 "$WORK/RV-06.log")"
for step in install build; do
  grep -qxF "$step goos=unset goarch=unset cc=unset cxx=unset cgo=unset flags=unset gowork=off" "$WORK/RV-06.host" \
    || fail "RV-06 go $step did not run for this machine: $(cat "$WORK/RV-06.host")"
done

# variant <name> <old> <new> [<scan.go>]: a copy of the runner with one text
# replaced, in a tree like the repository's (transports/ and the tool directory
# linked, or the tool directory holding only the given scan.go); prints its path.
variant() {
  local dir="$WORK/$1/.github/workflows/scripts"
  mkdir -p "$dir"
  ln -s "$SCRIPT_DIR/../../../transports" "$WORK/$1/transports"
  if [[ $# -ge 4 ]]; then
    mkdir -p "$dir/vulngate"
    printf '%s\n' "$4" > "$dir/vulngate/scan.go"
  else
    ln -s "$SCRIPT_DIR/vulngate" "$dir/vulngate"
  fi
  python3 - "$SUT" "$dir/run-vuln-gate.sh" "$2" "$3" <<'PYV'
import sys
src, out, old, new = sys.argv[1:]
text = open(src).read()
assert text.count(old) == 1, old
open(out, "w").write(text.replace(old, new.replace("\\n", "\n")))
PYV
  echo "$dir/run-vuln-gate.sh"
}

# RV-07
RUNNER="$(variant RV-07-tree "    scan x86 windows/amd64 -" "    scan x86 windows/amd64 -\n    scan arm64 linux/arm64 -")" leg RV-07 x86
[[ "$RC" -ne 0 ]] || fail "RV-07 a scan row for the arm64 leg passed the x86 leg"
grep -qF '::error::scan row for leg arm64 in leg x86' "$WORK/RV-07.log" || fail "RV-07 the row's leg is not named: $(tail -3 "$WORK/RV-07.log")"
! grep -q '^linux/arm64 ' "$WORK/RV-07.rec" || fail "RV-07 the other leg's row was scanned"

# RV-08
RUNNER="$(variant RV-08-tree "    scan x86 windows/amd64 -" "    scan x86 windows/amd64 -\n    scan x86 freebsd/amd64 -")" leg RV-08 x86
[[ "$RC" -ne 0 ]] || fail "RV-08 a platform with no compiler passed the leg"
grep -qF '::error::no compiler for freebsd/amd64' "$WORK/RV-08.log" || fail "RV-08 the platform is not named: $(tail -3 "$WORK/RV-08.log")"
! grep -q '^freebsd/' "$WORK/RV-08.rec" || fail "RV-08 a platform with no compiler was scanned"

# RV-09
RUNNER="$(variant RV-09-tree "set -euo pipefail" "set -euo pipefail" "package main")" leg RV-09 x86 HOSTREC="$WORK/RV-09.host"
[[ "$RC" -ne 0 ]] || fail "RV-09 an unreadable scanner version passed the leg"
grep -qF '::error::cannot read the pinned govulncheck version' "$WORK/RV-09.log" || fail "RV-09 the unreadable version is not named: $(tail -3 "$WORK/RV-09.log")"
[[ ! -s "$WORK/RV-09.rec" && ! -s "$WORK/RV-09.host" ]] || fail "RV-09 the leg installed or scanned without a pinned version"

if [[ "$FAILED" -ne 0 ]]; then echo "run-vuln-gate.test.sh: FAILED" >&2; exit 1; fi
echo "run-vuln-gate.test.sh: all cases passed"
