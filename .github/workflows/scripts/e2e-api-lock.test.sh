#!/usr/bin/env bash
set -euo pipefail

# Tests the lockfile of the E2E API test dependencies (tests/e2e/api).
#
# Every package npm installs from the registry must carry an `integrity` hash and a
# registry `resolved` URL, so `npm ci` verifies what it downloads instead of taking
# whatever the registry serves for that version. The three local newman reporters
# stay `file:` links, and the root dependencies in the lock match package.json.
#
# The checker runs first against small fixtures (so a lock that drops a hash, a
# registry URL or a local link is shown to fail), then against the real lock.
#
# Optional checks, both off by default because they read outside the checkout:
#   LOCK_BASE_REF=<git ref>  compare the dependency graph (package paths, versions,
#                            dependency ranges, optional/dev/peer flags and link
#                            targets) with the lock at that ref; they must be equal.
#   LOCK_NPM_CI=1            run `npm ci --ignore-scripts` (as the release pipeline
#                            does) on a copy of the directory with an empty npm
#                            cache, so every tarball is downloaded from
#                            registry.npmjs.org and checked against its hash, and
#                            check every installed version matches the lock; then
#                            run `npm install --ignore-scripts` (as the Makefile
#                            does) and check it leaves the lock byte-identical.
#
# Usage: ./e2e-api-lock.test.sh

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"
API_DIR="${REPO_ROOT}/tests/e2e/api"
LOCK_REL="tests/e2e/api/package-lock.json"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

passed=0
failed=0

# check_lock DIR: exits non-zero and prints each problem when the package-lock.json
# in DIR misses an integrity hash or registry URL on a registry entry, holds a SHA-512
# hash that is not 64 bytes, marks a package as a link that package.json does not
# declare as a local package, drops a local reporter link, or disagrees with
# DIR/package.json on the root dependencies.
check_lock() {
  python3 - "$1" <<'PY'
import base64, binascii, json, os, sys

directory = sys.argv[1]
with open(os.path.join(directory, "package-lock.json")) as f:
    lock = json.load(f)
with open(os.path.join(directory, "package.json")) as f:
    manifest = json.load(f)

problems = []
packages = lock.get("packages", {})
if lock.get("lockfileVersion") != 3:
    problems.append(f"lockfileVersion is {lock.get('lockfileVersion')}, want 3")

root = packages.get("", {})
if root.get("dependencies", {}) != manifest.get("dependencies", {}):
    problems.append("root dependencies in the lock differ from package.json")

local = {name: spec[len("file:"):].lstrip("./")
         for name, spec in manifest.get("dependencies", {}).items() if spec.startswith("file:")}
for name, target in sorted(local.items()):
    entry = packages.get(f"node_modules/{name}")
    if not entry or entry.get("link") is not True or entry.get("resolved") != target:
        problems.append(f"node_modules/{name}: want a link to {target}, got {json.dumps(entry)}")
    if target not in packages:
        problems.append(f"{target}: local package entry missing")

registry = 0
for path, entry in sorted(packages.items()):
    if not path.startswith("node_modules/"):
        continue
    if entry.get("link"):
        if path[len("node_modules/"):] not in local:
            problems.append(f"{path}: link to {entry.get('resolved')!r} is not a local package declared in package.json")
        continue
    registry += 1
    resolved = entry.get("resolved", "")
    integrity = entry.get("integrity", "")
    if not integrity.startswith("sha512-"):
        problems.append(f"{path}: no sha512 integrity")
    else:
        try:
            size = len(base64.b64decode(integrity[len("sha512-"):], validate=True))
        except (binascii.Error, ValueError):
            size = -1
        if size != 64:
            problems.append(f"{path}: sha512 integrity is not a 64-byte base64 digest")
    name = path.rsplit("node_modules/", 1)[1]
    want = f"https://registry.npmjs.org/{name}/-/{name.rsplit('/', 1)[-1]}-{entry.get('version')}.tgz"
    if resolved != want:
        problems.append(f"{path}: resolved is {resolved!r}, want {want!r}")

if registry == 0:
    problems.append("no registry entries found")
for problem in problems:
    print(f"    {problem}", file=sys.stderr)
print(f"    {registry} registry entries, {len(problems)} problems", file=sys.stderr)
sys.exit(1 if problems else 0)
PY
}

# graph FILE: prints the dependency graph of a lockfile as canonical JSON.
graph() {
  python3 - "$1" <<'PY'
import json, sys
with open(sys.argv[1]) as f:
    lock = json.load(f)
keep = ("version", "dependencies", "optionalDependencies", "peerDependencies",
        "peerDependenciesMeta", "optional", "dev", "devOptional", "peer", "link")
out = {}
for path, entry in lock.get("packages", {}).items():
    node = {k: entry[k] for k in keep if k in entry}
    if entry.get("link"):
        node["resolved"] = entry.get("resolved")
    out[path] = node
print(json.dumps(out, sort_keys=True, indent=1))
PY
}

expect_pass() {
  local id="$1" dir="$2"
  if check_lock "$dir"; then
    echo "  ok - ${id}"
    passed=$((passed + 1))
  else
    echo "FAIL: ${id}: lock rejected" >&2
    failed=$((failed + 1))
  fi
}

# expect_fail ID DIR WANT: the checker must reject the lock in DIR and name the
# problem WANT in its output, so a lock rejected for another reason does not pass.
expect_fail() {
  local id="$1" dir="$2" want="$3" out
  if out="$(check_lock "$dir" 2>&1)"; then
    echo "FAIL: ${id}: lock accepted" >&2
    failed=$((failed + 1))
  elif [[ "$out" != *"$want"* ]]; then
    echo "FAIL: ${id}: lock rejected without the problem '${want}':" >&2
    echo "$out" >&2
    failed=$((failed + 1))
  else
    echo "  ok - ${id}"
    passed=$((passed + 1))
  fi
}

# fixture_fail ID NAME PYTHON WANT: builds fixture NAME with PYTHON applied, then
# expects the checker to reject it with the problem WANT. A fixture that cannot be
# built fails the case.
fixture_fail() {
  local id="$1" name="$2" edit="$3" want="$4" dir
  if ! dir="$(fixture "$name" "$edit")"; then
    echo "FAIL: ${id}: fixture could not be built" >&2
    failed=$((failed + 1))
    return 0
  fi
  expect_fail "$id" "$dir" "$want"
}

# fixture NAME PYTHON: writes a fixture directory holding a small valid lock, after
# applying the PYTHON statements (which may edit `lock` and `manifest`) to it.
fixture() {
  local dir="${WORK}/$1"
  mkdir -p "$dir" || return 1
  if ! python3 - "$dir" "$2" <<'PY'
import json, os, sys
directory, edit = sys.argv[1], sys.argv[2]
manifest = {"name": "fixture", "version": "1.0.0",
            "dependencies": {"pg-int8": "1.0.1", "local-reporter": "file:./local-reporter"}}
lock = {"name": "fixture", "version": "1.0.0", "lockfileVersion": 3, "requires": True,
        "packages": {
            "": {"name": "fixture", "version": "1.0.0", "dependencies": dict(manifest["dependencies"])},
            "local-reporter": {"version": "1.0.0"},
            "node_modules/local-reporter": {"resolved": "local-reporter", "link": True},
            "node_modules/pg-int8": {"version": "1.0.1",
                                     "resolved": "https://registry.npmjs.org/pg-int8/-/pg-int8-1.0.1.tgz",
                                     "integrity": "sha512-WCtabS6t3c8SkpDBUlb1kjOs7l66xsGdKpIPZsg4wR+B3+u9UAum2odSsF9tnvxg80h4ZxLWMy4pRjOsFIqQpw==",
                                     "license": "ISC"},
            "node_modules/@scope/pkg": {"version": "2.0.0",
                                        "resolved": "https://registry.npmjs.org/@scope/pkg/-/pkg-2.0.0.tgz",
                                        "integrity": "sha512-AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gISIjJCUmJygpKissLS4vMDEyMzQ1Njc4OTo7PD0+Pw=="}}}
exec(edit)
with open(os.path.join(directory, "package.json"), "w") as f:
    json.dump(manifest, f)
with open(os.path.join(directory, "package-lock.json"), "w") as f:
    json.dump(lock, f)
PY
  then
    return 1
  fi
  echo "$dir"
}

echo "checker on fixtures"
valid_dir="$(fixture valid 'pass')"
expect_pass "LOCK-FX-01 valid lock with a scoped package and a local link" "$valid_dir"
fixture_fail "LOCK-FX-02 registry entry without integrity" no-integrity \
  'del lock["packages"]["node_modules/pg-int8"]["integrity"]' \
  "node_modules/pg-int8: no sha512 integrity"
fixture_fail "LOCK-FX-03 registry entry without resolved" no-resolved \
  'del lock["packages"]["node_modules/pg-int8"]["resolved"]' \
  "node_modules/pg-int8: resolved is ''"
fixture_fail "LOCK-FX-04 registry entry resolved from another host" other-host \
  'lock["packages"]["node_modules/pg-int8"]["resolved"]="https://example.invalid/pg-int8-1.0.1.tgz"' \
  "node_modules/pg-int8: resolved is 'https://example.invalid/pg-int8-1.0.1.tgz'"
fixture_fail "LOCK-FX-05 resolved tarball of another version" other-version \
  'lock["packages"]["node_modules/pg-int8"]["resolved"]="https://registry.npmjs.org/pg-int8/-/pg-int8-1.0.0.tgz"' \
  "node_modules/pg-int8: resolved is 'https://registry.npmjs.org/pg-int8/-/pg-int8-1.0.0.tgz'"
fixture_fail "LOCK-FX-06 sha1 integrity only" sha1 \
  'lock["packages"]["node_modules/pg-int8"]["integrity"]="sha1-abc"' \
  "node_modules/pg-int8: no sha512 integrity"
fixture_fail "LOCK-FX-07 local reporter no longer a link" no-link \
  'lock["packages"]["node_modules/local-reporter"]={"version":"1.0.0","resolved":"https://registry.npmjs.org/local-reporter/-/local-reporter-1.0.0.tgz","integrity":lock["packages"]["node_modules/@scope/pkg"]["integrity"]}' \
  "node_modules/local-reporter: want a link to local-reporter"
fixture_fail "LOCK-FX-08 root dependencies differ from package.json" root-drift \
  'lock["packages"][""]["dependencies"]["pg-int8"]="1.0.0"' \
  "root dependencies in the lock differ from package.json"
fixture_fail "LOCK-FX-09 nested registry entry without integrity" nested \
  'lock["packages"]["node_modules/@scope/pkg/node_modules/pg-int8"]={"version":"1.0.0","resolved":"https://registry.npmjs.org/pg-int8/-/pg-int8-1.0.0.tgz"}' \
  "node_modules/@scope/pkg/node_modules/pg-int8: no sha512 integrity"
fixture_fail "LOCK-FX-10 registry package marked as a link to skip the hash check" undeclared-link \
  'lock["packages"]["node_modules/pg-int8"]={"version":"1.0.1","link":True,"resolved":"pg-int8"}' \
  "node_modules/pg-int8: link to 'pg-int8' is not a local package declared in package.json"
fixture_fail "LOCK-FX-11 truncated sha512 digest" truncated-digest \
  'lock["packages"]["node_modules/pg-int8"]["integrity"]="sha512-AAAA"' \
  "node_modules/pg-int8: sha512 integrity is not a 64-byte base64 digest"
fixture_fail "LOCK-FX-12 sha512 digest that is not base64" bad-base64 \
  'lock["packages"]["node_modules/pg-int8"]["integrity"]="sha512-not*base64"' \
  "node_modules/pg-int8: sha512 integrity is not a 64-byte base64 digest"

echo "tests/e2e/api lock"
cd "$REPO_ROOT"
expect_pass "LOCK-01 every registry entry has integrity and a registry resolved, local reporters linked" "$API_DIR"

if [ -n "${LOCK_BASE_REF:-}" ]; then
  git show "${LOCK_BASE_REF}:${LOCK_REL}" > "${WORK}/base-lock.json"
  graph "${WORK}/base-lock.json" > "${WORK}/base-graph.json"
  graph "${API_DIR}/package-lock.json" > "${WORK}/head-graph.json"
  if diff -u "${WORK}/base-graph.json" "${WORK}/head-graph.json" > "${WORK}/graph.diff"; then
    echo "  ok - LOCK-02 dependency graph equal to ${LOCK_BASE_REF}"
    passed=$((passed + 1))
  else
    echo "FAIL: LOCK-02 dependency graph differs from ${LOCK_BASE_REF}:" >&2
    head -60 "${WORK}/graph.diff" >&2
    failed=$((failed + 1))
  fi
fi

if [ "${LOCK_NPM_CI:-0}" = "1" ]; then
  mkdir -p "${WORK}/ci"
  cp -R "${API_DIR}/package.json" "${API_DIR}/package-lock.json" "${API_DIR}"/newman-reporter-* "${WORK}/ci/"
  if (cd "${WORK}/ci" && npm ci --ignore-scripts --no-audit --no-fund --cache "${WORK}/npm-cache" > "${WORK}/npm-ci.log" 2>&1); then
    if python3 - "${WORK}/ci" <<'PY'
import json, os, sys
d = sys.argv[1]
lock = json.load(open(os.path.join(d, "package-lock.json")))
bad = []
for path, entry in lock["packages"].items():
    if not path.startswith("node_modules/") or entry.get("link"):
        continue
    manifest = os.path.join(d, path, "package.json")
    if not os.path.exists(manifest):
        if not entry.get("optional"):
            bad.append(f"{path}: not installed")
        continue
    got = json.load(open(manifest)).get("version")
    if got != entry.get("version"):
        bad.append(f"{path}: installed {got}, lock says {entry.get('version')}")
for b in bad:
    print(f"    {b}", file=sys.stderr)
sys.exit(1 if bad else 0)
PY
    then
      echo "  ok - LOCK-03 npm ci installs exactly the locked versions"
      passed=$((passed + 1))
    else
      echo "FAIL: LOCK-03 installed versions differ from the lock" >&2
      failed=$((failed + 1))
    fi
  else
    echo "FAIL: LOCK-03 npm ci failed:" >&2
    tail -20 "${WORK}/npm-ci.log" >&2
    failed=$((failed + 1))
  fi

  cp "${WORK}/ci/package-lock.json" "${WORK}/lock-before-install.json"
  if (cd "${WORK}/ci" && npm install --ignore-scripts --no-audit --no-fund --cache "${WORK}/npm-cache" > "${WORK}/npm-install.log" 2>&1); then
    if cmp -s "${WORK}/lock-before-install.json" "${WORK}/ci/package-lock.json"; then
      echo "  ok - LOCK-04 npm install leaves the lock unchanged"
      passed=$((passed + 1))
    else
      echo "FAIL: LOCK-04 npm install rewrote the lock:" >&2
      diff -u "${WORK}/lock-before-install.json" "${WORK}/ci/package-lock.json" | head -40 >&2
      failed=$((failed + 1))
    fi
  else
    echo "FAIL: LOCK-04 npm install failed:" >&2
    tail -20 "${WORK}/npm-install.log" >&2
    failed=$((failed + 1))
  fi
fi

echo
echo "${passed} passed, ${failed} failed"
[ "$failed" -eq 0 ]
