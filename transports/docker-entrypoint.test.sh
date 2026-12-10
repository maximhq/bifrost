#!/usr/bin/env bash
set -euo pipefail

# Exercise docker-entrypoint.sh's config bootstrap offline. The only edit to the
# script under test is the binary it execs, which is pointed at a stub that
# records its arguments. Everything else (APP_DIR probing, BIFROST_CONFIG_JSON /
# BIFROST_CONFIG_B64 handling) runs unchanged.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
mkdir -p "$WORK/bin"

sed "s#exec /app/main#exec \"$WORK/bin/main\"#" "$SCRIPT_DIR/docker-entrypoint.sh" > "$WORK/entrypoint.sh"
grep -q "$WORK/bin/main" "$WORK/entrypoint.sh" || { echo "FAIL: could not point the entrypoint at the stub binary" >&2; exit 1; }

cat > "$WORK/bin/main" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$@" > "$MAIN_ARGS"
env | awk '/^PG_/' | sort > "$MAIN_ARGS.env"
STUB
chmod +x "$WORK/bin/main"

FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }

file_mode() {
  if stat -c '%a' "$1" >/dev/null 2>&1; then stat -c '%a' "$1"; else stat -f '%Lp' "$1"; fi
}

# leftovers <dir> <glob>: names in <dir> matching <glob>, empty when none.
leftovers() {
  local f out=""
  for f in "$1"/$2; do
    [[ -e "$f" ]] && out="$out ${f##*/}"
  done
  printf '%s' "$out"
}

# run <name> [VAR=value ...] [-- entrypoint args...]: fresh APP_DIR per case.
run() {
  local name=$1; shift
  local -a envs=() args=()
  while [[ $# -gt 0 ]]; do
    if [[ "$1" == "--" ]]; then shift; args=("$@"); break; fi
    envs+=("$1"); shift
  done
  APP_DIR="$WORK/data-$name"
  mkdir -p "$APP_DIR"
  export APP_DIR MAIN_ARGS="$WORK/args-$name"
  rm -f "$MAIN_ARGS"
  local rc=0
  env -u BIFROST_CONFIG_JSON -u BIFROST_CONFIG_B64 -u PORT \
      -u PG_HOST -u PG_PORT -u PG_USER -u PG_PASSWORD -u PG_DATABASE -u PG_SSL_MODE \
      BIFROST_PORT_FILE="$WORK/port-$name" "${envs[@]}" sh "$WORK/entrypoint.sh" "${args[@]}" > "$WORK/log-$name" 2>&1 || rc=$?
  return $rc
}

# main_port: the -port value the stub binary received in the last run.
main_port() { awk 'prev=="-port" {print; exit} {prev=$0}' "$MAIN_ARGS"; }
# port_file <case>: what the entrypoint recorded for the image health check in that run.
port_file() { cat "$WORK/port-$1" 2>/dev/null; }

JSON='{"client":{"drop_excess_requests":false},"encryption_key":"env.BIFROST_ENCRYPTION_KEY"}'
OTHER='{"marker":"from-b64"}'
B64="$(printf '%s' "$OTHER" | base64 | tr -d '\n')"

# 1. BIFROST_CONFIG_JSON is written verbatim, private to the container user, and main starts.
if run json BIFROST_CONFIG_JSON="$JSON"; then
  [[ "$(cat "$APP_DIR/config.json")" == "$JSON" ]] || fail "JSON case: config.json content differs"
  [[ "$(file_mode "$APP_DIR/config.json")" == "600" ]] || fail "JSON case: config.json mode is $(file_mode "$APP_DIR/config.json"), expected 600"
  [[ -f "$MAIN_ARGS" ]] || fail "JSON case: main was not started"
  grep -q -- "-app-dir" "$MAIN_ARGS" || fail "JSON case: main did not receive -app-dir"
  [[ -z "$(leftovers "$APP_DIR" 'config.json.*')" ]] || fail "JSON case: temp file left behind:$(leftovers "$APP_DIR" 'config.json.*')"
else
  cat "$WORK/log-json" >&2; fail "JSON case: entrypoint exited non-zero"
fi

# 2. An existing config.json is never overwritten.
APP_DIR="$WORK/data-keep"; mkdir -p "$APP_DIR"; printf '%s' '{"kept":true}' > "$APP_DIR/config.json"
if run keep BIFROST_CONFIG_JSON="$JSON"; then
  [[ "$(cat "$APP_DIR/config.json")" == '{"kept":true}' ]] || fail "keep case: existing config.json was overwritten"
else
  cat "$WORK/log-keep" >&2; fail "keep case: entrypoint exited non-zero"
fi

# 2b. A directory at the config path causes a nonzero exit and no temp file is left.
APP_DIR="$WORK/data-dirblock"; mkdir -p "$APP_DIR"
mkdir -p "$APP_DIR/config.json"
if run dirblock BIFROST_CONFIG_JSON="$JSON"; then
  fail "dir-block case: entrypoint should exit non-zero when config.json is a directory"
else
  [[ -d "$APP_DIR/config.json" ]] || fail "dir-block case: config.json directory was removed"
  [[ ! -f "$MAIN_ARGS" ]] || fail "dir-block case: main was started"
  [[ -z "$(leftovers "$APP_DIR" 'config.json.*')" ]] || fail "dir-block case: temp file left behind:$(leftovers "$APP_DIR" 'config.json.*')"
fi

# 2c. A symlink pointing at a directory also causes a nonzero exit with no temp file.
APP_DIR="$WORK/data-symlinkblock"; mkdir -p "$APP_DIR"
_sym_target="$WORK/data-symlinkblock-dir"; mkdir -p "$_sym_target"
ln -s "$_sym_target" "$APP_DIR/config.json"
if run symlinkblock BIFROST_CONFIG_JSON="$JSON"; then
  fail "symlink-block case: entrypoint should exit non-zero when config.json is a symlink to a directory"
else
  [[ -L "$APP_DIR/config.json" ]] || fail "symlink-block case: config.json symlink was removed"
  [[ ! -f "$MAIN_ARGS" ]] || fail "symlink-block case: main was started"
  [[ -z "$(leftovers "$APP_DIR" 'config.json.*')" ]] || fail "symlink-block case: temp file left behind:$(leftovers "$APP_DIR" 'config.json.*')"
fi
unset _sym_target

# 3. BIFROST_CONFIG_JSON wins when both are set.
if run both BIFROST_CONFIG_JSON="$JSON" BIFROST_CONFIG_B64="$B64"; then
  [[ "$(cat "$APP_DIR/config.json")" == "$JSON" ]] || fail "precedence case: B64 document won over JSON"
else
  cat "$WORK/log-both" >&2; fail "precedence case: entrypoint exited non-zero"
fi

# 4. BIFROST_CONFIG_B64 is decoded, also mode 600.
if run b64 BIFROST_CONFIG_B64="$B64"; then
  [[ "$(cat "$APP_DIR/config.json")" == "$OTHER" ]] || fail "B64 case: decoded content differs"
  [[ "$(file_mode "$APP_DIR/config.json")" == "600" ]] || fail "B64 case: config.json mode is $(file_mode "$APP_DIR/config.json"), expected 600"
else
  cat "$WORK/log-b64" >&2; fail "B64 case: entrypoint exited non-zero"
fi

# 5. Invalid base64 fails the start and leaves no config.json for the next boot to keep.
if run badb64 BIFROST_CONFIG_B64='%%%not-base64%%%'; then
  fail "bad base64 case: entrypoint should exit non-zero"
else
  [[ ! -e "$APP_DIR/config.json" ]] || fail "bad base64 case: config.json was left behind"
  [[ ! -f "$MAIN_ARGS" ]] || fail "bad base64 case: main was started"
  [[ -z "$(leftovers "$APP_DIR" 'config.json*')" ]] || fail "bad base64 case: partial file left behind:$(leftovers "$APP_DIR" 'config.json*')"
fi

# 6. A decoder that emits partial output and then fails must not leave that output as config.json.
mkdir -p "$WORK/badbin"
cat > "$WORK/badbin/base64" <<'STUB'
#!/usr/bin/env bash
printf '{"partial":'
exit 1
STUB
chmod +x "$WORK/badbin/base64"
if run partial PATH="$WORK/badbin:$PATH" BIFROST_CONFIG_B64="$B64"; then
  fail "partial write case: entrypoint should exit non-zero"
else
  [[ -z "$(leftovers "$APP_DIR" 'config.json*')" ]] || fail "partial write case: partial config left behind:$(leftovers "$APP_DIR" 'config.json*')"
fi

# 6b. A filesystem write failure stops the start and leaves no config.json.
# The failure comes from RLIMIT_FSIZE=0, under which every write to a regular
# file fails (EFBIG, or SIGXFSZ for the writing subshell) whatever the uid; a
# directory with mode 555 would not do, because root's CAP_DAC_OVERRIDE ignores
# it. The mkdir write probe is unaffected, so the first failing write is the
# config temp file. Output goes through a pipe, which the limit does not cover.
APP_DIR="$WORK/data-rofs"; mkdir -p "$APP_DIR"
export APP_DIR MAIN_ARGS="$WORK/args-rofs"; rm -f "$MAIN_ARGS"
if ( ulimit -f 0; exec env -u BIFROST_CONFIG_B64 -u PORT BIFROST_PORT_FILE="$WORK/port-rofs" BIFROST_CONFIG_JSON="$JSON" sh "$WORK/entrypoint.sh" ) 2>&1 | cat > "$WORK/log-rofs"; then
  fail "write-failure case: entrypoint should exit non-zero when the temp file cannot be written"
else
  [[ ! -e "$APP_DIR/config.json" ]] || fail "write-failure case: config.json appeared despite the failed write"
  [[ -z "$(leftovers "$APP_DIR" 'config.json*')" ]] || fail "write-failure case: partial file left behind:$(leftovers "$APP_DIR" 'config.json*')"
  [[ ! -f "$MAIN_ARGS" ]] || fail "write-failure case: main was started"
  grep -q 'Could not write' "$WORK/log-rofs" || fail "write-failure case: no write error reported, got: $(tail -3 "$WORK/log-rofs")"
fi

# 7. Nothing set: no file is written and main still starts.
if run none; then
  [[ ! -e "$APP_DIR/config.json" ]] || fail "no-env case: config.json appeared from nowhere"
  [[ -f "$MAIN_ARGS" ]] || fail "no-env case: main was not started"
else
  cat "$WORK/log-none" >&2; fail "no-env case: entrypoint exited non-zero"
fi

# pg <name>: value of PG_<name> the stub binary saw in the last run.
pg() { awk -F= -v k="PG_$1" '$1==k {sub(/^[^=]*=/,""); print; exit}' "$MAIN_ARGS.env"; }

# 8. DATABASE_URL with every part present: percent-decoded credentials, explicit port and sslmode.
if run url_full DATABASE_URL='postgres://app%2Duser:p%40ss%3Aword@db.example.internal:6543/bifrost?sslmode=require&application_name=x'; then
  [[ "$(pg HOST)" == "db.example.internal" ]] || fail "url_full: PG_HOST=$(pg HOST)"
  [[ "$(pg PORT)" == "6543" ]] || fail "url_full: PG_PORT=$(pg PORT)"
  [[ "$(pg USER)" == "app-user" ]] || fail "url_full: PG_USER=$(pg USER)"
  [[ "$(pg PASSWORD)" == "p@ss:word" ]] || fail "url_full: PG_PASSWORD=$(pg PASSWORD)"
  [[ "$(pg DATABASE)" == "bifrost" ]] || fail "url_full: PG_DATABASE=$(pg DATABASE)"
  [[ "$(pg SSL_MODE)" == "require" ]] || fail "url_full: PG_SSL_MODE=$(pg SSL_MODE)"
else
  cat "$WORK/log-url_full" >&2; fail "url_full: entrypoint exited non-zero"
fi

# 9. postgresql:// scheme, no password, no port, no query: defaults apply.
if run url_minimal DATABASE_URL='postgresql://bifrost@db.internal/app'; then
  [[ "$(pg HOST)" == "db.internal" ]] || fail "url_minimal: PG_HOST=$(pg HOST)"
  [[ "$(pg PORT)" == "5432" ]] || fail "url_minimal: PG_PORT=$(pg PORT)"
  [[ "$(pg USER)" == "bifrost" ]] || fail "url_minimal: PG_USER=$(pg USER)"
  [[ "$(pg PASSWORD)" == "" ]] || fail "url_minimal: PG_PASSWORD should be empty, got $(pg PASSWORD)"
  [[ "$(pg DATABASE)" == "app" ]] || fail "url_minimal: PG_DATABASE=$(pg DATABASE)"
  [[ "$(pg SSL_MODE)" == "prefer" ]] || fail "url_minimal: PG_SSL_MODE=$(pg SSL_MODE)"
else
  cat "$WORK/log-url_minimal" >&2; fail "url_minimal: entrypoint exited non-zero"
fi

# 10. Explicit PG_* values win over the URL.
if run url_override DATABASE_URL='postgres://u:p@db.internal:5432/app?sslmode=disable' PG_HOST=pgbouncer.internal PG_SSL_MODE=require; then
  [[ "$(pg HOST)" == "pgbouncer.internal" ]] || fail "url_override: PG_HOST=$(pg HOST)"
  [[ "$(pg SSL_MODE)" == "require" ]] || fail "url_override: PG_SSL_MODE=$(pg SSL_MODE)"
  [[ "$(pg USER)" == "u" ]] || fail "url_override: PG_USER=$(pg USER)"
else
  cat "$WORK/log-url_override" >&2; fail "url_override: entrypoint exited non-zero"
fi

# 11. Bracketed IPv6 hosts, with and without a port.
if run url_ipv6 DATABASE_URL='postgres://u:p@[2001:db8::1]:5433/app'; then
  [[ "$(pg HOST)" == "2001:db8::1" ]] || fail "url_ipv6: PG_HOST=$(pg HOST)"
  [[ "$(pg PORT)" == "5433" ]] || fail "url_ipv6: PG_PORT=$(pg PORT)"
else
  cat "$WORK/log-url_ipv6" >&2; fail "url_ipv6: entrypoint exited non-zero"
fi
if run url_ipv6_noport DATABASE_URL='postgres://u:p@[2001:db8::1]/app'; then
  [[ "$(pg HOST)" == "2001:db8::1" ]] || fail "url_ipv6_noport: PG_HOST=$(pg HOST)"
  [[ "$(pg PORT)" == "5432" ]] || fail "url_ipv6_noport: PG_PORT=$(pg PORT)"
else
  cat "$WORK/log-url_ipv6_noport" >&2; fail "url_ipv6_noport: entrypoint exited non-zero"
fi

# 12. An @ or # after the authority belongs to the path, never to userinfo.
if run url_at_in_path DATABASE_URL='postgres://db.internal/db@x#frag'; then
  [[ "$(pg HOST)" == "db.internal" ]] || fail "url_at_in_path: PG_HOST=$(pg HOST)"
  [[ "$(pg USER)" == "" ]] || fail "url_at_in_path: PG_USER should be empty, got $(pg USER)"
  [[ "$(pg DATABASE)" == "db@x" ]] || fail "url_at_in_path: PG_DATABASE=$(pg DATABASE)"
else
  cat "$WORK/log-url_at_in_path" >&2; fail "url_at_in_path: entrypoint exited non-zero"
fi

# 13b. A present-but-empty port or sslmode falls back to the defaults.
if run url_empty_port DATABASE_URL='postgres://u:p@db.internal:/app?sslmode='; then
  [[ "$(pg HOST)" == "db.internal" ]] || fail "url_empty_port: PG_HOST=$(pg HOST)"
  [[ "$(pg PORT)" == "5432" ]] || fail "url_empty_port: an empty port must fall back to 5432, got '$(pg PORT)'"
  [[ "$(pg SSL_MODE)" == "prefer" ]] || fail "url_empty_port: an empty sslmode must fall back to prefer, got '$(pg SSL_MODE)'"
else
  cat "$WORK/log-url_empty_port" >&2; fail "url_empty_port: entrypoint exited non-zero"
fi

# 13. Other schemes are left alone.
if run url_other DATABASE_URL='mysql://u:p@db.internal/app'; then
  [[ "$(pg HOST)" == "" ]] || fail "url_other: PG_HOST should be unset, got $(pg HOST)"
else
  cat "$WORK/log-url_other" >&2; fail "url_other: entrypoint exited non-zero"
fi

# 9b. url_decode preserves percent-encoded newlines inside a password.
# A%0AB (A + newline + B) must arrive as PG_PASSWORD=A<NL>B: exactly 3 bytes.
# The env/awk dump cannot distinguish "A\nB" from just "A" because the continuation
# line "B" appears as a bare line in the dump regardless of whether it was
# exported, so a byte-count stub is used instead.
cat > "$WORK/bin/main_bc_9b" <<'BC9B'
#!/usr/bin/env bash
printf '%d\n' "${#PG_PASSWORD}" > "$MAIN_ARGS"
BC9B
chmod +x "$WORK/bin/main_bc_9b"
sed 's|/main"|/main_bc_9b"|g' "$WORK/entrypoint.sh" > "$WORK/entrypoint_bc_9b.sh"
APP_DIR="$WORK/data-url_newline_pass"; mkdir -p "$APP_DIR"
rc_9b=0
env -u PG_HOST -u PG_PORT -u PG_USER -u PG_PASSWORD -u PG_DATABASE -u PG_SSL_MODE \
    APP_DIR="$APP_DIR" MAIN_ARGS="$WORK/args-url_newline_pass" \
    DATABASE_URL='postgres://u:A%0AB@db.internal/app' \
    sh "$WORK/entrypoint_bc_9b.sh" >"$WORK/log-url_newline_pass" 2>&1 || rc_9b=$?
if [ "$rc_9b" -eq 0 ]; then
  bytecount_9b=$(cat "$WORK/args-url_newline_pass" 2>/dev/null || echo 0)
  [[ "$bytecount_9b" == "3" ]] \
    || fail "url_newline_pass: PG_PASSWORD byte count $bytecount_9b, want 3 (A + newline + B); encoded newline was dropped or B was lost"
else
  cat "$WORK/log-url_newline_pass" >&2; fail "url_newline_pass: entrypoint exited non-zero"
fi

# 9c. The outer command substitution must not strip a trailing decoded newline.
# "A%0A" in a credential has 2 bytes after decode (A + newline). env/awk-based dump
# cannot observe trailing newlines, so a byte-count stub is used instead.
cat > "$WORK/bin/main_bc" <<'BCSTUB'
#!/usr/bin/env bash
printf '%d\n' "${#PG_PASSWORD}" > "$MAIN_ARGS"
BCSTUB
chmod +x "$WORK/bin/main_bc"
sed 's|/main"|/main_bc"|g' "$WORK/entrypoint.sh" > "$WORK/entrypoint_bc.sh"
APP_DIR="$WORK/data-url_trailing_nl_bc"; mkdir -p "$APP_DIR"
rc=0
env -u PG_HOST -u PG_PORT -u PG_USER -u PG_PASSWORD -u PG_DATABASE -u PG_SSL_MODE \
    APP_DIR="$APP_DIR" MAIN_ARGS="$WORK/args-url_trailing_nl_bc" \
    DATABASE_URL='postgres://u:A%0A@db.internal/app' \
    sh "$WORK/entrypoint_bc.sh" >"$WORK/log-url_trailing_nl_bc" 2>&1 || rc=$?
if [ $rc -eq 0 ]; then
  bytecount=$(cat "$WORK/args-url_trailing_nl_bc" 2>/dev/null || echo 0)
  [[ "$bytecount" == "2" ]] \
    || fail "url_trailing_newline_outer: PG_PASSWORD byte count $bytecount, want 2 (outer command substitution strips trailing newline)"
else
  cat "$WORK/log-url_trailing_nl_bc" >&2; fail "url_trailing_newline_outer: entrypoint exited non-zero"
fi

# 9d. A percent-encoded sslmode value must be decoded before export.
# ?sslmode=verify%2Dfull must produce PG_SSL_MODE=verify-full, not verify%2Dfull.
if run url_encoded_sslmode DATABASE_URL='postgres://u:p@db.internal/app?sslmode=verify%2Dfull'; then
  [[ "$(pg SSL_MODE)" == "verify-full" ]] \
    || fail "url_encoded_sslmode: sslmode not decoded (got $(pg SSL_MODE))"
else
  cat "$WORK/log-url_encoded_sslmode" >&2; fail "url_encoded_sslmode: entrypoint exited non-zero"
fi

# 9e. sslmode extraction must match the exact query key, not a value that embeds it.
# ?application_name=sslmode=disable&sslmode=require: sslmode appears first as a VALUE
# inside application_name, then as a KEY.  The extraction must yield "require", not "disable".
if run url_sslmode_key DATABASE_URL='postgres://u:p@db.internal/app?application_name=sslmode=disable&sslmode=require'; then
  [[ "$(pg SSL_MODE)" == "require" ]] \
    || fail "url_sslmode_key: extracted $(pg SSL_MODE), want require (sslmode= in a value must not shadow the key)"
else
  cat "$WORK/log-url_sslmode_key" >&2; fail "url_sslmode_key: entrypoint exited non-zero"
fi

# 14. PORT: unset keeps APP_PORT, empty is ignored, set overrides APP_PORT, and --port wins over both.
if run port_unset APP_PORT=8080; then
  [[ "$(main_port)" == "8080" ]] || fail "port_unset: expected 8080, got $(main_port)"
  [[ "$(port_file port_unset)" == "8080" ]] || fail "port_unset: health-check port file holds '$(port_file port_unset)', expected 8080"
else
  cat "$WORK/log-port_unset" >&2; fail "port_unset: entrypoint exited non-zero"
fi
if run port_empty APP_PORT=8080 PORT=; then
  [[ "$(main_port)" == "8080" ]] || fail "port_empty: an empty PORT must not override APP_PORT, got $(main_port)"
  [[ "$(port_file port_empty)" == "8080" ]] || fail "port_empty: health-check port file holds '$(port_file port_empty)', expected 8080"
else
  cat "$WORK/log-port_empty" >&2; fail "port_empty: entrypoint exited non-zero"
fi
if run port_set APP_PORT=8080 PORT=10000; then
  [[ "$(main_port)" == "10000" ]] || fail "port_set: PORT must override APP_PORT, got $(main_port)"
  [[ "$(port_file port_set)" == "10000" ]] || fail "port_set: health-check port file holds '$(port_file port_set)', expected 10000"
else
  cat "$WORK/log-port_set" >&2; fail "port_set: entrypoint exited non-zero"
fi
if run port_arg APP_PORT=8080 PORT=10000 -- --port 7000 --host 0.0.0.0; then
  [[ "$(main_port)" == "7000" ]] || fail "port_arg: --port must win over PORT and APP_PORT, got $(main_port)"
  [[ "$(port_file port_arg)" == "7000" ]] || fail "port_arg: health-check port file holds '$(port_file port_arg)', expected 7000"
else
  cat "$WORK/log-port_arg" >&2; fail "port_arg: entrypoint exited non-zero"
fi

# 15. PG_* variables in the calling environment must not bleed into URL-derived values.
# If the caller exports PG_HOST, the run helper must unset it before passing control.
export PG_HOST="poisoned.example"
if run url_no_pg_inherit DATABASE_URL='postgres://u:p@clean.db.internal/app'; then
  [[ "$(pg HOST)" == "clean.db.internal" ]] \
    || fail "url_no_pg_inherit: PG_HOST bled in from caller env (got $(pg HOST))"
else
  cat "$WORK/log-url_no_pg_inherit" >&2; fail "url_no_pg_inherit: entrypoint exited non-zero"
fi
unset PG_HOST


if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: docker-entrypoint.sh config bootstrap"
