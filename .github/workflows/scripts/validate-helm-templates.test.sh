#!/usr/bin/env bash
set -euo pipefail

# Checks around the Bifrost Helm chart's credentials and its template check:
#   - validate-helm-templates.sh keeps its renders in one private directory it
#     creates and removes, never a fixed /tmp path;
#   - the bundled PostgreSQL ships no default password: a render that enables
#     it with neither postgresql.auth.password nor postgresql.auth.existingSecret
#     fails with a message naming both; a password, an existing Secret with a
#     custom key, an external database and no database all render;
#   - every image pull Secret block in the README and the Helm and Enterprise
#     guides, run against stubs, writes a private .dockerconfigjson holding
#     the key for its registry without docker (so a credential helper cannot
#     leave it empty), never puts the key in a command's arguments, stops on a
#     mktemp failure or an empty key, and removes its private directory; the
#     decoded auth is exactly user:key, without a line terminator;
#   - every render passes image.tag; password files are fresh mktemp files;
#     no instruction puts a password on a command line; the pull Secret
#     rotation replaces it in place; the refresh CronJobs name an image with
#     gcloud and kubectl; NOTES warns only for a password that can reach it.
# The render cases need helm; without it they are reported as SKIP and the
# test fails only when REQUIRE_HELM=1. Everything else runs with bash and
# python3 only.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$SCRIPT_DIR/../../.." && pwd)"
CHART="$REPO/helm-charts/bifrost"
VALIDATE="$SCRIPT_DIR/validate-helm-templates.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT

FAILED=0
SKIPPED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }
pass() { echo "PASS: $*"; }

# --- validate-helm-templates.sh uses a private render directory -------------

# HELM-TMP-1: no fixed /tmp path anywhere in the script.
if grep -nE '(^|[^A-Za-z0-9_$])/tmp/' "$VALIDATE" >"$WORK/tmp-paths"; then
  fail "HELM-TMP-1: validate-helm-templates.sh writes to fixed /tmp paths: $(cut -c1-120 "$WORK/tmp-paths" | head -3 | tr '\n' ' ')"
else
  pass "HELM-TMP-1: validate-helm-templates.sh names no fixed /tmp path"
fi

# HELM-TMP-2: one directory from mktemp -d, created before the first render
# and removed by an EXIT trap.
mktemp_count="$(grep -cE 'mktemp[[:space:]]+-d' "$VALIDATE" || true)"
mktemp_line="$(grep -nE 'mktemp[[:space:]]+-d' "$VALIDATE" | head -n 1 | cut -d: -f1)"
render_line="$(grep -nE 'helm[[:space:]]+template' "$VALIDATE" | head -n 1 | cut -d: -f1)"
if [[ "$mktemp_count" != 1 ]]; then
  fail "HELM-TMP-2: validate-helm-templates.sh must create exactly one private directory with mktemp -d, found $mktemp_count"
elif [[ -n "$render_line" && "$mktemp_line" -gt "$render_line" ]]; then
  fail "HELM-TMP-2: the mktemp -d directory (line $mktemp_line) must exist before the first helm template render (line $render_line)"
elif ! grep -qE "^[[:space:]]*trap[[:space:]].*rm -rf.*EXIT" "$VALIDATE"; then
  fail "HELM-TMP-2: validate-helm-templates.sh must remove its private directory in an EXIT trap"
else
  pass "HELM-TMP-2: one mktemp -d directory from the first render, removed on exit"
fi

# HELM-TMP-3: inline Python reads the render path from the environment, never
# from a literal absolute path.
if grep -nE 'open\("/' "$VALIDATE" >"$WORK/py-paths"; then
  fail "HELM-TMP-3: inline Python in validate-helm-templates.sh opens a literal path: $(cut -c1-100 "$WORK/py-paths" | head -2 | tr '\n' ' ')"
elif grep -nE 'yaml\.safe_load_all\(open\(' "$VALIDATE" | grep -vq 'os\.environ'; then
  fail "HELM-TMP-3: inline Python must take the render path from os.environ"
else
  pass "HELM-TMP-3: inline Python takes the render path from the environment"
fi

# --- Bundled PostgreSQL credentials --------------------------------------------

# value_of <dotted.path>: the value values.yaml sets there, as JSON.
value_of() {
  python3 -I - "$CHART/values.yaml" "$1" <<'PY'
import json, re, sys
path, key = sys.argv[1], sys.argv[2].split(".")
lines = open(path, encoding="utf-8").read().splitlines()
indent, depth, value = -1, 0, None
for line in lines:
    if not line.strip() or line.lstrip().startswith("#"):
        continue
    cur = len(line) - len(line.lstrip())
    m = re.match(r"^\s*([A-Za-z0-9_-]+):\s*(.*?)\s*(#.*)?$", line)
    if not m:
        continue
    if depth > 0 and cur <= indent:
        break
    if m.group(1) == key[depth] and (depth == 0 and cur == 0 or depth > 0 and cur > indent):
        if depth == len(key) - 1:
            value = m.group(2)
            break
        indent, depth = cur, depth + 1
print(json.dumps(value))
PY
}

# HELM-PG-1: no default password for the bundled PostgreSQL.
pw="$(value_of postgresql.auth.password)"
if [[ "$pw" == '"\"\""' || "$pw" == '""' ]]; then
  pass "HELM-PG-1: postgresql.auth.password has no default"
else
  fail "HELM-PG-1: values.yaml sets postgresql.auth.password to $pw; the bundled database must not ship a known password"
fi

# HELM-PG-2: the Secret template fails the render with a message naming both
# ways to give the password.
# The fail lines are read once, so grep -q closing the pipe early cannot fail
# the check under pipefail.
pg2_fails="$(grep -hE 'fail' "$CHART/templates/secrets.yaml" "$CHART/templates/_helpers.tpl" || true)"
if [[ -n "$pg2_fails" ]] && grep -q 'postgresql.auth.password' <<<"$pg2_fails" \
  && grep -q 'postgresql.auth.existingSecret' <<<"$pg2_fails"; then
  pass "HELM-PG-2: the chart fails a bundled PostgreSQL render without a password"
else
  fail "HELM-PG-2: secrets.yaml (or _helpers.tpl) must call fail with a message naming postgresql.auth.password and postgresql.auth.existingSecret"
fi

# HELM-PG-3: the chart refuses the example placeholders the same way (so no
# render reaches NOTES with one; HELM-NOTES-1 covers the warning).
for ph in REPLACE_ME_WITH_STRONG_PASSWORD CHANGE_ME_SECURE_PASSWORD; do
  if grep -E 'fail|has ' "$CHART/templates/secrets.yaml" | grep -q "$ph"; then
    pass "HELM-PG-3: the chart refuses the placeholder $ph"
  else
    fail "HELM-PG-3: secrets.yaml must fail on the example placeholder $ph"
  fi
done
# Each example whose postgresql block carries a placeholder says the chart
# refuses it (other placeholders, such as a Redis password, are not this rule).
python3 -I - "$CHART"/values-examples/*.yaml >"$WORK/pg3.out" <<'PY' || fail "HELM-PG-3: $(cat "$WORK/pg3.out")"
import os, re, sys
bad = []
for path in sys.argv[1:]:
    text = open(path, encoding="utf-8").read()
    m = re.search(r"^postgresql:\n((?:[ #].*\n|\n)*)", text, re.M)
    if not m:
        continue
    block = m.group(1)
    ph = re.search(r'^( *)password: "(REPLACE_ME_WITH_STRONG_PASSWORD|CHANGE_ME_SECURE_PASSWORD)"', block, re.M)
    if ph and "refuses this placeholder" not in block[: ph.start()].split("\n\n")[-1]:
        bad.append(os.path.basename(path))
if bad:
    print("examples carry a PostgreSQL password placeholder without saying the chart refuses it: " + ", ".join(bad))
    sys.exit(1)
PY


# HELM-PG-REG: unchanged inputs keep their defaults.
[[ "$(value_of postgresql.enabled)" == '"false"' ]] || fail "HELM-PG-REG: postgresql.enabled stays false by default"
[[ "$(value_of postgresql.auth.passwordKey)" == '"\"password\""' ]] || fail "HELM-PG-REG: postgresql.auth.passwordKey stays \"password\""
[[ "$(value_of postgresql.auth.existingSecret)" == '"\"\""' ]] || fail "HELM-PG-REG: postgresql.auth.existingSecret stays empty by default"

# render <name> <expect: ok|fail> <text or ""> <helm args...>
render() {
  local name=$1 expect=$2 text=$3 got=0
  shift 3
  # image.tag is required by the chart; every case passes one.
  helm template bifrost "$CHART" --set image.tag=v1.0.0 "$@" >"$WORK/render.yaml" 2>"$WORK/render.err" || got=$?
  if [[ "$expect" == ok && $got -ne 0 ]]; then
    fail "$name: render failed: $(head -3 "$WORK/render.err" | tr '\n' ' ')"
    return 1
  fi
  if [[ "$expect" == fail && $got -eq 0 ]]; then
    fail "$name: render succeeded, expected it to fail"
    return 1
  fi
  if [[ -n "$text" ]] && ! grep -qF -- "$text" "$WORK/render.err" "$WORK/render.yaml"; then
    fail "$name: output lacks '$text': $(head -3 "$WORK/render.err" | tr '\n' ' ')"
    return 1
  fi
  pass "$name"
}

if command -v helm >/dev/null 2>&1; then
  # HELM-PG-R1: bundled PostgreSQL without a password fails, naming both ways.
  render "HELM-PG-R1: bundled PostgreSQL without a password fails the render" fail "postgresql.auth.password" \
    --set storage.mode=postgres --set postgresql.enabled=true || true
  grep -qF 'postgresql.auth.existingSecret' "$WORK/render.err" \
    || fail "HELM-PG-R1: the failure message must also name postgresql.auth.existingSecret"
  grep -qF 'bifrost_password' "$WORK/render.yaml" "$WORK/render.err" \
    && fail "HELM-PG-R1: the old default password must not appear in any render"

  # HELM-PG-R2: with a password the Secret carries it.
  if render "HELM-PG-R2: bundled PostgreSQL with a password renders" ok "" \
    --set storage.mode=postgres --set postgresql.enabled=true --set postgresql.auth.password=s3cret-test; then
    grep -qF "$(printf 's3cret-test' | base64)" "$WORK/render.yaml" \
      || fail "HELM-PG-R2: the postgresql Secret must carry the given password"
    # The gateway reads the password from the chart's Secret through
    # BIFROST_POSTGRES_PASSWORD; no ConfigMap holds it, and a change to it
    # rolls the gateway through a checksum of the chart's Secrets.
    cp "$WORK/render.yaml" "$WORK/r2a.yaml"
    python3 -I - "$WORK/r2a.yaml" >"$WORK/r2.out" 2>&1 <<'PY' || fail "HELM-PG-R2: $(cat "$WORK/r2.out")"
import json, sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
problems = []
for d in docs:
    if d.get("kind") == "ConfigMap" and "s3cret-test" in json.dumps(d):
        problems.append(f"ConfigMap {d['metadata']['name']} holds the supplied password")
cms = [d for d in docs if d.get("kind") == "ConfigMap" and "config.json" in d.get("data", {})]
if len(cms) != 1:
    problems.append(f"expected one gateway ConfigMap, got {len(cms)}")
else:
    config = json.loads(cms[0]["data"]["config.json"])
    for section in ("config_store", "logs_store"):
        got = config.get(section, {}).get("config", {}).get("password")
        if got != "env.BIFROST_POSTGRES_PASSWORD":
            problems.append(f"{section}.config.password is {got!r}, expected env.BIFROST_POSTGRES_PASSWORD")
gateways = [d for d in docs if d.get("kind") in ("Deployment", "StatefulSet") and d["metadata"]["name"] == "bifrost"]
if len(gateways) != 1:
    problems.append(f"expected one gateway workload, got {len(gateways)}")
else:
    spec = gateways[0]["spec"]["template"]
    refs = [e.get("valueFrom", {}).get("secretKeyRef") for c in spec["spec"]["containers"] for e in c.get("env", []) if e.get("name") == "BIFROST_POSTGRES_PASSWORD"]
    if refs != [{"name": "bifrost-postgresql", "key": "password"}]:
        problems.append(f"BIFROST_POSTGRES_PASSWORD must come from bifrost-postgresql/password, got {refs}")
    if "checksum/secrets" not in (spec["metadata"].get("annotations") or {}):
        problems.append("the gateway pod template has no checksum/secrets annotation")
if problems:
    print("; ".join(problems))
    sys.exit(1)
PY
    if render "HELM-PG-R2: a changed password renders" ok "" \
      --set storage.mode=postgres --set postgresql.enabled=true --set postgresql.auth.password=other-test; then
      python3 -I - "$WORK/r2a.yaml" "$WORK/render.yaml" >"$WORK/r2b.out" 2>&1 <<'PY' || fail "HELM-PG-R2: $(cat "$WORK/r2b.out")"
import sys, yaml
def gateway_annotations(path):
    docs = [d for d in yaml.safe_load_all(open(path)) if d]
    gw = [d for d in docs if d.get("kind") in ("Deployment", "StatefulSet") and d["metadata"]["name"] == "bifrost"]
    return gw[0]["spec"]["template"]["metadata"].get("annotations") or {} if gw else {}
if gateway_annotations(sys.argv[1]) == gateway_annotations(sys.argv[2]):
    print("a changed password must change the gateway pod template, so the gateway rolls")
    sys.exit(1)
PY
    fi
  fi

  # HELM-PG-R3: an existing Secret with a custom key renders, no chart Secret
  # is created, and each workload that reads the password (the bundled
  # PostgreSQL and Bifrost) takes it from that Secret and key.
  if render "HELM-PG-R3: bundled PostgreSQL with an existing Secret renders" ok "" \
    --set storage.mode=postgres --set postgresql.enabled=true \
    --set postgresql.auth.existingSecret=pg-creds --set postgresql.auth.passwordKey=db-pass; then
    python3 -I - "$WORK/render.yaml" >"$WORK/r3.out" 2>&1 <<'PY' || fail "HELM-PG-R3: $(cat "$WORK/r3.out")"
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
problems = []
if any(d.get("kind") == "Secret" and d["metadata"]["name"].endswith("-postgresql") for d in docs):
    problems.append("a chart postgresql Secret is rendered next to existingSecret")
want = {"bifrost-postgresql": "POSTGRES_PASSWORD", "bifrost": "BIFROST_POSTGRES_PASSWORD"}
for name, var in want.items():
    workloads = [d for d in docs if d.get("kind") in ("Deployment", "StatefulSet") and d["metadata"]["name"] == name]
    if len(workloads) != 1:
        problems.append(f"expected one workload {name}, got {len(workloads)}")
        continue
    refs = [e.get("valueFrom", {}).get("secretKeyRef") for c in workloads[0]["spec"]["template"]["spec"]["containers"] for e in c.get("env", []) if e.get("name") == var]
    if refs != [{"name": "pg-creds", "key": "db-pass"}]:
        problems.append(f"{name} {var} reads {refs}, expected pg-creds / db-pass")
if problems:
    print("; ".join(problems))
    sys.exit(1)
PY
  fi

  # HELM-PG-R4: an external database needs no bundled password.
  render "HELM-PG-R4: external PostgreSQL renders without a bundled password" ok "" \
    --set storage.mode=postgres --set postgresql.enabled=false \
    --set postgresql.external.enabled=true --set postgresql.external.host=db.example.internal \
    --set postgresql.external.password=ext-pass || true

  # HELM-PG-R6: the example placeholder is refused like a missing password.
  render "HELM-PG-R6: the example password placeholder fails the render" fail "placeholder" \
    --set storage.mode=postgres --set postgresql.enabled=true \
    --set postgresql.auth.password=REPLACE_ME_WITH_STRONG_PASSWORD || true

  # HELM-PG-R7: bundled PostgreSQL left on together with an external database
  # renders without a bundled password, deploys no bundled PostgreSQL and
  # points Bifrost at the external host.
  if render "HELM-PG-R7: external database with postgresql.enabled left on renders" ok "" \
    --set storage.mode=postgres --set postgresql.enabled=true \
    --set postgresql.external.enabled=true --set postgresql.external.host=db.example.internal \
    --set postgresql.external.password=ext-pass; then
    grep -q 'name: bifrost-postgresql$' "$WORK/render.yaml" \
      && fail "HELM-PG-R7: no bundled PostgreSQL resources with an external database"
    grep -q 'db.example.internal' "$WORK/render.yaml" || fail "HELM-PG-R7: Bifrost must point at the external host"
  fi

  # HELM-PG-R5: no PostgreSQL at all renders as before.
  render "HELM-PG-R5: the default SQLite chart renders" ok "" || true

  # HELM-PG-R8: the default SQLite chart deploys no PostgreSQL and carries none
  # of the bundled password wiring: no chart postgresql Secret, no
  # BIFROST_POSTGRES_PASSWORD on the gateway, no checksum/secrets annotation and
  # no env.BIFROST_POSTGRES_PASSWORD in config.json.
  if render "HELM-PG-R8: the default SQLite chart has no bundled password wiring" ok ""; then
    python3 -I - "$WORK/render.yaml" >"$WORK/r8.out" 2>&1 <<'PY' || fail "HELM-PG-R8: $(cat "$WORK/r8.out")"
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
problems = []
if any(d.get("kind") == "Secret" and d["metadata"]["name"].endswith("-postgresql") for d in docs):
    problems.append("a chart postgresql Secret is rendered")
for d in docs:
    if d.get("kind") not in ("Deployment", "StatefulSet"):
        continue
    template = d["spec"]["template"]
    if "checksum/secrets" in ((template.get("metadata") or {}).get("annotations") or {}):
        problems.append(f"{d['metadata']['name']} carries checksum/secrets")
    for c in template["spec"]["containers"]:
        if any(e.get("name") == "BIFROST_POSTGRES_PASSWORD" for e in c.get("env", [])):
            problems.append(f"{d['metadata']['name']} sets BIFROST_POSTGRES_PASSWORD")
for d in docs:
    if d.get("kind") == "ConfigMap" and "env.BIFROST_POSTGRES_PASSWORD" in str(d.get("data")):
        problems.append(f"ConfigMap {d['metadata']['name']} names env.BIFROST_POSTGRES_PASSWORD")
if problems:
    print("; ".join(problems))
    sys.exit(1)
PY
  fi

  # HELM-PG-R9: SQLite config store with a bundled PostgreSQL logs store renders
  # no chart postgresql Secret, so the logs store keeps the password it was given.
  if render "HELM-PG-R9: a SQLite config store with a postgres logs store keeps its password" ok "" \
    --set postgresql.enabled=true --set postgresql.auth.password=r9-logs-pass --set storage.logsStore.type=postgres; then
    python3 -I - "$WORK/render.yaml" >"$WORK/r9.out" 2>&1 <<'PY' || fail "HELM-PG-R9: $(cat "$WORK/r9.out")"
import json, sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
config = [json.loads(d["data"]["config.json"]) for d in docs if d.get("kind") == "ConfigMap" and "config.json" in (d.get("data") or {})]
got = config[0].get("logs_store", {}).get("config", {}).get("password") if config else None
if got != "r9-logs-pass":
    print(f"logs_store password is {got!r}, expected the configured one")
    sys.exit(1)
PY
  fi

  # --- Bundled Redis gets the PostgreSQL treatment ---------------------------
  RD=(--set vectorStore.enabled=true --set vectorStore.type=redis --set vectorStore.redis.enabled=true)

  # HELM-RD-R1: bundled Redis with auth and neither a password nor an existing
  # Secret fails, naming both ways.
  render "HELM-RD-R1: bundled Redis without a password fails the render" fail "vectorStore.redis.auth.password" "${RD[@]}" || true
  grep -qF 'vectorStore.redis.auth.existingSecret' "$WORK/render.err" \
    || fail "HELM-RD-R1: the failure message must also name vectorStore.redis.auth.existingSecret"

  # HELM-RD-R2: with a password the gateway reads it from the chart's Secret
  # through BIFROST_REDIS_PASSWORD, no ConfigMap holds it, and a change rolls
  # the gateway.
  if render "HELM-RD-R2: bundled Redis with a password renders" ok "" "${RD[@]}" --set vectorStore.redis.auth.password=r3dis-test; then
    cp "$WORK/render.yaml" "$WORK/rd2a.yaml"
    python3 -I - "$WORK/rd2a.yaml" >"$WORK/rd2.out" 2>&1 <<'PY' || fail "HELM-RD-R2: $(cat "$WORK/rd2.out")"
import base64, json, sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
problems = []
secrets = [d for d in docs if d.get("kind") == "Secret" and d["metadata"]["name"] == "bifrost-redis"]
if len(secrets) != 1 or base64.b64decode(secrets[0]["data"]["password"]) != b"r3dis-test":
    problems.append("the chart Secret bifrost-redis must carry the given password")
for d in docs:
    if d.get("kind") == "ConfigMap" and "r3dis-test" in json.dumps(d):
        problems.append(f"ConfigMap {d['metadata']['name']} holds the Redis password")
cms = [json.loads(d["data"]["config.json"]) for d in docs if d.get("kind") == "ConfigMap" and "config.json" in (d.get("data") or {})]
got = cms[0].get("vector_store", {}).get("config", {}).get("password") if cms else None
if got != "env.BIFROST_REDIS_PASSWORD":
    problems.append(f"vector_store.config.password is {got!r}, expected env.BIFROST_REDIS_PASSWORD")
gw = [d for d in docs if d.get("kind") in ("Deployment", "StatefulSet") and d["metadata"]["name"] == "bifrost"]
if len(gw) != 1:
    problems.append(f"expected one gateway workload, got {len(gw)}")
else:
    spec = gw[0]["spec"]["template"]
    refs = [e.get("valueFrom", {}).get("secretKeyRef") for c in spec["spec"]["containers"] for e in c.get("env", []) if e.get("name") == "BIFROST_REDIS_PASSWORD"]
    if refs != [{"name": "bifrost-redis", "key": "password"}]:
        problems.append(f"BIFROST_REDIS_PASSWORD must come from bifrost-redis/password, got {refs}")
    if "checksum/secrets" not in (spec["metadata"].get("annotations") or {}):
        problems.append("the gateway pod template has no checksum/secrets annotation")
if problems:
    print("; ".join(problems))
    sys.exit(1)
PY
    if render "HELM-RD-R2: a changed Redis password renders" ok "" "${RD[@]}" --set vectorStore.redis.auth.password=other-r3dis; then
      python3 -I - "$WORK/rd2a.yaml" "$WORK/render.yaml" >"$WORK/rd2b.out" 2>&1 <<'PY' || fail "HELM-RD-R2: $(cat "$WORK/rd2b.out")"
import sys, yaml
def ann(path):
    docs = [d for d in yaml.safe_load_all(open(path)) if d]
    gw = [d for d in docs if d.get("kind") in ("Deployment", "StatefulSet") and d["metadata"]["name"] == "bifrost"]
    return (gw[0]["spec"]["template"]["metadata"].get("annotations") or {}) if gw else {}
if ann(sys.argv[1]) == ann(sys.argv[2]):
    print("a changed Redis password must change the gateway pod template")
    sys.exit(1)
PY
    fi
  fi

  # HELM-RD-R3: an existing Secret with a custom key: no chart Redis Secret, and
  # both Redis and the gateway read the password from it.
  if render "HELM-RD-R3: bundled Redis with an existing Secret renders" ok "" "${RD[@]}" \
    --set vectorStore.redis.auth.existingSecret=redis-creds --set vectorStore.redis.auth.passwordKey=rkey; then
    python3 -I - "$WORK/render.yaml" >"$WORK/rd3.out" 2>&1 <<'PY' || fail "HELM-RD-R3: $(cat "$WORK/rd3.out")"
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
problems = []
if any(d.get("kind") == "Secret" and d["metadata"]["name"] == "bifrost-redis" for d in docs):
    problems.append("a chart Redis Secret is rendered next to existingSecret")
want = {"bifrost-redis-master": "REDIS_PASSWORD", "bifrost": "BIFROST_REDIS_PASSWORD"}
for name, var in want.items():
    wl = [d for d in docs if d.get("kind") in ("Deployment", "StatefulSet") and d["metadata"]["name"] == name]
    if len(wl) != 1:
        problems.append(f"expected one workload {name}, got {len(wl)}")
        continue
    refs = [e.get("valueFrom", {}).get("secretKeyRef") for c in wl[0]["spec"]["template"]["spec"]["containers"] for e in c.get("env", []) if e.get("name") == var]
    if not refs or any(r != {"name": "redis-creds", "key": "rkey"} for r in refs):
        problems.append(f"{name} must read {var} from redis-creds/rkey, got {refs}")
if problems:
    print("; ".join(problems))
    sys.exit(1)
PY
  fi

  # HELM-RD-R4: the published old default is refused on a new install and
  # still accepted on an upgrade, which needs it to keep the existing data.
  render "HELM-RD-R4: the old default Redis password fails a new install" fail "redis_password" \
    "${RD[@]}" --set vectorStore.redis.auth.password=redis_password || true
  render "HELM-RD-R4: the old default Redis password still upgrades" ok "" \
    --is-upgrade "${RD[@]}" --set vectorStore.redis.auth.password=redis_password || true
  render "HELM-RD-R4: the example Redis placeholder fails the render" fail "placeholder" \
    "${RD[@]}" --set vectorStore.redis.auth.password=REPLACE_ME_WITH_STRONG_PASSWORD || true

  # HELM-RD-R5: unchanged: Redis without auth needs no password.
  render "HELM-RD-R5: bundled Redis without auth renders" ok "" "${RD[@]}" --set vectorStore.redis.auth.enabled=false || true

  # HELM-PG-R10: the published old default PostgreSQL password is refused on a
  # new install and accepted on an upgrade.
  render "HELM-PG-R10: the old default PostgreSQL password fails a new install" fail "bifrost_password" \
    --set storage.mode=postgres --set postgresql.enabled=true --set postgresql.auth.password=bifrost_password || true
  render "HELM-PG-R10: the old default PostgreSQL password still upgrades" ok "" \
    --is-upgrade --set storage.mode=postgres --set postgresql.enabled=true --set postgresql.auth.password=bifrost_password || true

  # HELM-EX-MIXED: the mixed-backend example renders as it is, carries no
  # password in its ConfigMap and points its logs store at a database it
  # reads the password for from a Secret.
  if render "HELM-EX-MIXED: the mixed-backend example renders as written" ok "" -f "$CHART/values-examples/mixed-backend.yaml"; then
    python3 -I - "$WORK/render.yaml" >"$WORK/mixed.out" 2>&1 <<'PY' || fail "HELM-EX-MIXED: $(cat "$WORK/mixed.out")"
import json, sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
problems = []
cms = [json.loads(d["data"]["config.json"]) for d in docs if d.get("kind") == "ConfigMap" and "config.json" in (d.get("data") or {})]
config = cms[0] if cms else {}
if config.get("config_store", {}).get("type") != "sqlite":
    problems.append(f"config store is {config.get('config_store')}, expected sqlite")
logs = config.get("logs_store", {})
if logs.get("type") != "postgres":
    problems.append(f"logs store type is {logs.get('type')!r}, expected postgres")
if not str(logs.get("config", {}).get("password", "")).startswith("env."):
    problems.append(f"the logs store password must be an env reference, got {logs.get('config', {}).get('password')!r}")
if "REPLACE_ME" in open(sys.argv[1]).read():
    problems.append("the render carries a placeholder password")
if problems:
    print("; ".join(problems))
    sys.exit(1)
PY
  fi
  # HELM-RD-R6: a changed chart-managed Redis password changes both the
  # gateway and the Redis pod templates, so both restart with it.
  if render "HELM-RD-R6: a Redis password renders" ok "" "${RD[@]}" --set vectorStore.redis.auth.password=first-r3dis; then
    cp "$WORK/render.yaml" "$WORK/rd6a.yaml"
    if render "HELM-RD-R6: a changed Redis password renders" ok "" "${RD[@]}" --set vectorStore.redis.auth.password=second-r3dis; then
      python3 -I - "$WORK/rd6a.yaml" "$WORK/render.yaml" >"$WORK/rd6.out" 2>&1 <<'PY' || fail "HELM-RD-R6: $(cat "$WORK/rd6.out")"
import sys, yaml
def ann(path, name):
    docs = [d for d in yaml.safe_load_all(open(path)) if d]
    wl = [d for d in docs if d.get("kind") in ("Deployment", "StatefulSet") and d["metadata"]["name"] == name]
    return (wl[0]["spec"]["template"]["metadata"].get("annotations") or {}) if wl else None
problems = []
for name in ("bifrost", "bifrost-redis-master"):
    a, b = ann(sys.argv[1], name), ann(sys.argv[2], name)
    if a is None or b is None:
        problems.append(f"no workload {name}")
    elif a == b:
        problems.append(f"{name}: a changed Redis password must change its pod template")
if problems:
    print("; ".join(problems))
    sys.exit(1)
PY
    fi
  fi

  # HELM-RD-R7: bundled Redis with auth off gives the gateway no password, also
  # when an earlier values file still holds one.
  if render "HELM-RD-R7: bundled Redis without auth and a kept password renders" ok "" "${RD[@]}" \
    --set vectorStore.redis.auth.enabled=false --set vectorStore.redis.auth.password=kept-r3dis; then
    python3 -I - "$WORK/render.yaml" >"$WORK/rd7.out" 2>&1 <<'PY' || fail "HELM-RD-R7: $(cat "$WORK/rd7.out")"
import json, sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
problems = []
for d in docs:
    if d.get("kind") == "ConfigMap" and "kept-r3dis" in json.dumps(d):
        problems.append(f"ConfigMap {d['metadata']['name']} carries the kept password")
cms = [json.loads(d["data"]["config.json"]) for d in docs if d.get("kind") == "ConfigMap" and "config.json" in (d.get("data") or {})]
if cms and cms[0].get("vector_store", {}).get("config", {}).get("password"):
    problems.append("vector_store.config.password is set for a Redis without auth")
if problems:
    print("; ".join(problems))
    sys.exit(1)
PY
  fi

  # HELM-RD-R8: unchanged: an external Redis keeps its inline password.
  if render "HELM-RD-R8: external Redis keeps its inline password" ok "" --set vectorStore.enabled=true --set vectorStore.type=redis \
    --set vectorStore.redis.external.enabled=true --set vectorStore.redis.external.host=redis.example.internal --set vectorStore.redis.external.password=ext-r3dis; then
    grep -q '"password":"ext-r3dis"' "$WORK/render.yaml" || fail "HELM-RD-R8: the external Redis password must reach config.json as before"
  fi

  # HELM-EX-MIXED-USAGE: the install command the mixed-backend example
  # documents renders as written (only the chart and file paths are mapped).
  usage="$(sed -n 's/^# Usage: helm install bifrost \.\/bifrost //p' "$CHART/values-examples/mixed-backend.yaml")"
  if [[ -z "$usage" ]]; then
    fail "HELM-EX-MIXED-USAGE: mixed-backend.yaml documents no 'helm install bifrost ./bifrost' command"
  else
    read -r -a usage_args <<<"${usage//values-examples\//$CHART/values-examples/}"
    if helm template bifrost "$CHART" "${usage_args[@]}" >"$WORK/usage.yaml" 2>"$WORK/usage.err"; then
      pass "HELM-EX-MIXED-USAGE: the documented mixed-backend install renders"
    else
      fail "HELM-EX-MIXED-USAGE: the documented mixed-backend install fails: $(head -2 "$WORK/usage.err" | tr '\n' ' ')"
    fi
  fi
else
  SKIPPED=27
  echo "SKIP: helm not found; render cases HELM-PG-R1 to HELM-PG-R10, HELM-RD-R1 to HELM-RD-R8, HELM-EX-MIXED and HELM-EX-MIXED-USAGE not run"
fi

# --- Bundled Redis credentials and inline passwords --------------------------

# HELM-RD-1: the bundled Redis ships no default password and takes an existing
# Secret, in values.yaml and values.schema.json.
[[ "$(value_of vectorStore.redis.auth.password)" == '"\"\""' ]] || fail "HELM-RD-1: vectorStore.redis.auth.password must default to \"\", got $(value_of vectorStore.redis.auth.password)"
# existingSecret and passwordKey are optional settings added with this
# chart version, so values.yaml shows them as commented examples.
python3 -I - "$CHART/values.yaml" >"$WORK/rdopt.out" <<'PY' || fail "HELM-RD-1: $(cat "$WORK/rdopt.out")"
import re, sys
text = open(sys.argv[1], encoding="utf-8").read()
m = re.search(r"^  redis:\n(?:.*\n)*?    auth:\n((?:      .*\n|\s*\n)*)", text, re.M)
block = m.group(1) if m else ""
problems = []
for key, value in (("existingSecret", '""'), ("passwordKey", '"password"')):
    if not re.search(rf"^      # {key}: {re.escape(value)}", block, re.M):
        problems.append(f"vectorStore.redis.auth.{key} must appear as a commented example ({key}: {value})")
    if re.search(rf"^      {key}:", block, re.M):
        problems.append(f"vectorStore.redis.auth.{key} must not be an active default")
if problems:
    print("; ".join(problems))
    sys.exit(1)
PY
python3 -I - "$CHART/values.schema.json" >"$WORK/rdschema.out" <<'PY' || fail "HELM-RD-1: $(cat "$WORK/rdschema.out")"
import json, sys
schema = json.load(open(sys.argv[1]))
auth = schema["properties"]["vectorStore"]["properties"]["redis"]["properties"]["auth"]["properties"]
missing = [k for k in ("password", "existingSecret", "passwordKey") if k not in auth]
if missing:
    print("values.schema.json vectorStore.redis.auth lacks " + ", ".join(missing))
    sys.exit(1)
if auth["password"].get("default") != "":
    print(f"values.schema.json vectorStore.redis.auth.password default is {auth['password'].get('default')!r}, expected \"\"")
    sys.exit(1)
PY

# HELM-RD-2: no example ships the published Redis default, and each example
# whose Redis block carries a placeholder says the chart refuses it; the
# chart's own validation passes a validation-only Redis password.
if grep -n 'password: "redis_password"' "$CHART"/values-examples/*.yaml >"$WORK/rd2s.out"; then
  fail "HELM-RD-2: an example ships the published Redis password: $(cut -c1-120 "$WORK/rd2s.out" | tr '\n' ' ')"
fi
python3 -I - "$CHART"/values-examples/*.yaml >"$WORK/rd2p.out" <<'PY' || fail "HELM-RD-2: $(cat "$WORK/rd2p.out")"
import os, re, sys
bad = []
for path in sys.argv[1:]:
    text = open(path, encoding="utf-8").read()
    m = re.search(r"^  redis:\n((?:    .*\n|\s*\n)*)", text, re.M)
    if not m:
        continue
    block = m.group(1)
    ph = re.search(r'password: "(REPLACE_ME_WITH_STRONG_PASSWORD|CHANGE_ME_SECURE_PASSWORD)"', block)
    if ph and "refuses this placeholder" not in block[: ph.start()]:
        bad.append(os.path.basename(path))
if bad:
    print("examples carry a Redis password placeholder without saying the chart refuses it: " + ", ".join(bad))
    sys.exit(1)
PY
grep -q 'vectorStore.redis.auth.password=validate-only-password' "$CHART/scripts/validate.sh" \
  || fail "HELM-RD-2: scripts/validate.sh must pass a validation-only Redis password to the examples"

# HELM-RD-TEXT: the bundled Redis reads its password from the Secret when it
# starts and keeps none in its data, so NOTES and the render failure say a new
# value applies when the pods restart, not CONFIG SET or "kept in its data".
if grep -nE 'CONFIG SET|keeps it in its data' "$CHART/templates/NOTES.txt" "$CHART/templates/secrets.yaml" >"$WORK/rdtext.out"; then
  fail "HELM-RD-TEXT: Redis password text still describes a stored password: $(cut -c1-140 "$WORK/rdtext.out" | tr '\n' ' ')"
elif ! grep -q 'restart' "$CHART/templates/NOTES.txt"; then
  fail "HELM-RD-TEXT: the NOTES Redis warning must say a new password applies when the pods restart"
else
  pass "HELM-RD-TEXT: the Redis password text says a new value applies on restart"
fi
grep -q 'restart both' "$CHART/README.md" \
  || fail "HELM-RD-TEXT: the README must say to restart both Redis and Bifrost after changing an existing Redis Secret in place"

# HELM-UPGRADE-RENDERED: the upgrade notes say a release deployed by rendering
# counts as an install, so it rotates an old default or moves it to
# existingSecret first.
for f in "$CHART/README.md" "$REPO/docs/changelogs/helm-v2.1.55.mdx"; do
  grep -q 'helm template' "$f" && grep -q 'Argo CD' "$f" && grep -q 'counts as an install' "$f" \
    || fail "HELM-UPGRADE-RENDERED: $(basename "$f") must say that a release deployed by rendering (helm template, Argo CD) counts as an install"
done

# HELM-EX-MIXED-TAG: the mixed-backend usage line names a concrete image tag.
grep -qE '^# Usage: helm install .*--set image\.tag=v[0-9]' "$CHART/values-examples/mixed-backend.yaml" \
  || fail "HELM-EX-MIXED-TAG: the mixed-backend usage line must set a concrete image.tag"

# HELM-EXISTING-ROTATE: the release notes say the checksum follows only the
# chart's own Secrets, so a Secret named in existingSecret and changed in place
# needs a restart of the workloads that read it.
for f in "$CHART/README.md" "$REPO/docs/changelogs/helm-v2.1.55.mdx"; do
  python3 -I - "$f" >"$WORK/rot.out" <<'PY' || fail "HELM-EXISTING-ROTATE: $(basename "$f"): $(cat "$WORK/rot.out")"
import sys
lines = open(sys.argv[1], encoding="utf-8").read().splitlines()
problems = []
for marker in ("the bundled Redis (`vectorStore.redis.enabled`", "The bundled PostgreSQL password the chart keeps in its own Secret"):
    line = next((l for l in lines if marker in l), "")
    if "existingSecret" not in line or "restart" not in line:
        problems.append(f"the bullet starting {marker[:40]!r} must say to restart after changing an existingSecret in place")
if problems:
    print("; ".join(problems))
    sys.exit(1)
PY
done

# HELM-B64-STDIN: base64 decodes read the file on stdin, which macOS and GNU
# base64 both accept (macOS base64 takes no file operand).
if grep -rnE 'base64 (-d|--decode) +[^<|) -]' "$REPO/docs/deployment-guides" "$CHART/README.md" >"$WORK/b64.out"; then
  fail "HELM-B64-STDIN: a base64 decode takes a file operand: $(cut -c1-140 "$WORK/b64.out" | tr '\n' ' ')"
fi

# HELM-STORAGE-REDIS: the storage guide's Redis example that offers
# --set-file for the password does not also set an existingSecret, which
# would win over it.
python3 -I - "$REPO/docs/deployment-guides/helm/storage.mdx" >"$WORK/stor.out" <<'PY' || fail "HELM-STORAGE-REDIS: $(cat "$WORK/stor.out")"
import re, sys
text = open(sys.argv[1], encoding="utf-8").read()
bad = [b for b in re.findall(r"```yaml\n(.*?)```", text, re.S)
       if "--set-file vectorStore.redis.auth.password" in b and re.search(r"^\s*existingSecret:", b, re.M)]
if bad:
    print("a Redis example offers --set-file and also sets an active existingSecret")
    sys.exit(1)
PY

# HELM-INLINE-PW: values.yaml and the README say, next to each inline password
# of an external database, logs store, pgvector or Redis, that it is rendered
# into the ConfigMap and that existingSecret avoids it.
python3 -I - "$CHART/values.yaml" "$CHART/README.md" >"$WORK/inline.out" <<'PY' || fail "HELM-INLINE-PW: $(cat "$WORK/inline.out")"
import re, sys
values = open(sys.argv[1], encoding="utf-8").read().splitlines()
readme = open(sys.argv[2], encoding="utf-8").read()
problems = []
# (README key, path of parents in values.yaml leading to the password line)
fields = {
    "postgresql.external.password": ["postgresql:", "external:"],
    "storage.logsStore.postgres.password": ["storage:", "logsStore:", "postgres:"],
    "vectorStore.pgvector.external.password": ["vectorStore:", "pgvector:", "external:"],
    "vectorStore.redis.external.password": ["vectorStore:", "redis:", "external:"],
}
for key, parents in fields.items():
    # Find the password line under the parents (commented or not), then read
    # the comment lines right above it and the trailing comment.
    i, depth = 0, 0
    found = None
    for n, line in enumerate(values):
        stripped = line.lstrip("# ").rstrip()
        if depth < len(parents) and stripped == parents[depth]:
            depth += 1
            continue
        if depth == len(parents) and re.match(r"password:", stripped):
            found = n
            break
    if found is None:
        problems.append(f"values.yaml: no {key} line found")
        continue
    context = " ".join(values[max(0, found - 4): found + 1])
    if "ConfigMap" not in context or "existingSecret" not in context:
        problems.append(f"values.yaml: {key} must say that an inline password is rendered into the ConfigMap and that existingSecret avoids it")
    row = [l for l in readme.splitlines() if l.startswith(f"| `{key}`")]
    if not row or "ConfigMap" not in row[0] or "existingSecret" not in row[0]:
        problems.append(f"README.md: the {key} row must say the same")
if problems:
    print("; ".join(problems))
    sys.exit(1)
PY

# --- Instructions that handle the PostgreSQL password and registry keys -------
# Static checks over the chart README, the Helm and Enterprise guides, the
# example values and the chart's own messages.

# HELM-RENDER-TAG: every render the tests and the validator make passes
# image.tag, which the chart requires; so does the README's local install of
# an example.
if declare -f render | grep -q -- 'image.tag='; then
  pass "HELM-RENDER-TAG: the render helper passes image.tag"
else
  fail "HELM-RENDER-TAG: the render helper must pass image.tag; the chart fails every render without one"
fi
python3 -I - "$CHART/README.md" "$VALIDATE" "$CHART/scripts/validate.sh" >"$WORK/tag.out" <<'PY' || fail "HELM-RENDER-TAG: $(cat "$WORK/tag.out")"
import re, sys
problems = []
for script in sys.argv[2:]:
    lines = open(script).read().splitlines()
    for n, line in enumerate(lines):
        if re.search(r"\bhelm (template|lint|install)\b", line) and not line.lstrip().startswith("#"):
            command = line
            k = n
            while command.rstrip().endswith("\\") and k + 1 < len(lines):
                k += 1
                command += lines[k]
            if "image.tag=" not in command:
                problems.append(f"{script.rsplit('/', 2)[-2]}/{script.rsplit('/', 1)[-1]}:{n + 1} renders without image.tag")
readme = open(sys.argv[1]).read()
for block in re.findall(r"```bash\n(.*?)```", readme, re.DOTALL):
    joined = block.replace("\\\n", " ")
    for command in joined.splitlines():
        if re.search(r"helm (install|upgrade)\b.*values-examples/", command) and "image.tag=" not in command:
            problems.append(f"README.md: '{command.strip()[:90]}' installs an example without image.tag")
if problems:
    print("; ".join(problems))
    sys.exit(1)
PY

# HELM-PW-FILE: an instruction that writes the PostgreSQL password to a file
# uses a fresh mktemp file it removes afterwards (no fixed name an existing
# file or link could stand in for), and prompts in a way bash and zsh both
# accept (printf, then read -rs; zsh reads -p as a coprocess).
python3 -I - "$CHART/README.md" "$REPO/docs/deployment-guides/helm/storage.mdx" "$REPO/docs/deployment-guides/helm.mdx" >"$WORK/pwfile.out" <<'PY' || fail "HELM-PW-FILE: $(cat "$WORK/pwfile.out")"
import re, sys
problems = []
for path in sys.argv[1:]:
    text = open(path, encoding="utf-8").read()
    name = path.rsplit("/", 1)[-1]
    if re.search(r"\bread -r?s?p\b|\bread -[a-z]*p ", text):
        problems.append(f"{name}: read -p prompts only in bash")
    for block in re.findall(r"```(?:bash|sh|shell)\n(.*?)```", text, re.DOTALL):
        for m in re.finditer(r"(--set-file postgresql\.auth\.password=|--from-file=password=)(\S+)", block):
            if not m.group(2).startswith('"$'):
                problems.append(f"{name}: {m.group(0)} reads a fixed file name")
        if re.search(r"--set-file postgresql\.auth\.password=|--from-file=password=", block):
            if "mktemp" not in block or not re.search(r"trap 'rm -f|rm -f \"\$", block):
                problems.append(f"{name}: a block that writes the password to a file needs a fresh mktemp file it removes")
if problems:
    print("; ".join(problems))
    sys.exit(1)
PY
[[ -s "$WORK/pwfile.out" ]] || pass "HELM-PW-FILE: password files are fresh mktemp files removed afterwards, and the prompt works in bash and zsh"

# HELM-PW-READ: the README rotation block saves exactly the password typed at
# its prompt, leading and trailing spaces included, into the file Helm reads.
PWR="$WORK/pwread"
mkdir -p "$PWR/bin" "$PWR/tmp"
cat >"$PWR/bin/helm" <<'STUB'
#!/usr/bin/env bash
for a in "$@"; do
  case "$a" in postgresql.auth.password=*) cp "${a#postgresql.auth.password=}" "$PWR_COPY" ;; esac
done
exit 0
STUB
printf '#!/bin/sh\nexit 0\n' >"$PWR/bin/kubectl"
chmod +x "$PWR/bin/"*
python3 -I - "$CHART/README.md" "$PWR/block.sh" <<'PY'
import re, sys
text = open(sys.argv[1], encoding="utf-8").read()
blocks = [b for b in re.findall(r"```bash\n(.*?)```", text, re.DOTALL) if "read -" in b and "--set-file postgresql.auth.password" in b]
open(sys.argv[2], "w").write(blocks[0] if blocks else "exit 3\n")
PY
typed='  pass word  '
if printf '%s\n' "$typed" | env PATH="$PWR/bin:$PATH" TMPDIR="$PWR/tmp" PWR_COPY="$PWR/copy" bash "$PWR/block.sh" >"$PWR/out" 2>&1; then
  if python3 -I -c 'import sys; sys.exit(open(sys.argv[1], "rb").read() != sys.argv[2].encode())' "$PWR/copy" "$typed"; then
    pass "HELM-PW-READ: the rotation saves the typed password byte for byte"
  else
    fail "HELM-PW-READ: the rotation saved $(od -c "$PWR/copy" 2>/dev/null | head -1) for the typed '$typed'"
  fi
  [[ -z "$(ls -A "$PWR/tmp")" ]] || fail "HELM-PW-READ: the password file is left behind: $(ls -A "$PWR/tmp")"
else
  fail "HELM-PW-READ: the rotation block failed: $(tail -2 "$PWR/out" | tr '\n' ' ')"
fi

# HELM-PW-ARGV: no message, guide or example comment suggests putting the
# password on Helm's command line.
if grep -rnF -- '--set postgresql.auth.password=\"$(' "$CHART/templates" >"$WORK/argv.out" \
  || grep -rnF -- '--set postgresql.auth.password="$(' "$CHART/templates" "$CHART/values-examples" "$CHART/README.md" \
    "$REPO/docs/deployment-guides" >>"$WORK/argv.out"; then
  fail "HELM-PW-ARGV: a generated password is suggested on Helm's command line: $(cut -c1-140 "$WORK/argv.out" | head -3 | tr '\n' ' ')"
else
  pass "HELM-PW-ARGV: no instruction puts a generated password on Helm's command line"
fi

# HELM-ONPREM-1: the on-premise manual rotation replaces the pull Secret in
# place, so a failed step leaves the working one; and no page logs docker in
# with the key on its command line.
onprem="$REPO/docs/deployment-guides/enterprise/on-premise.mdx"
if grep -n 'kubectl delete secret bifrost-pull-secret' "$onprem" >/dev/null; then
  fail "HELM-ONPREM-1: the rotation deletes the working pull Secret before the replacement exists"
else
  pass "HELM-ONPREM-1: the rotation replaces the pull Secret in place"
fi
if grep -nE 'docker login .* -p ' "$onprem" "$REPO/docs/deployment-guides/helm.mdx" "$REPO/docs/deployment-guides/enterprise/gcp.mdx" \
  "$REPO/docs/deployment-guides/enterprise/azure.mdx" "$CHART/README.md" >"$WORK/dlogin.out"; then
  fail "HELM-ONPREM-1: docker login takes the key on its command line: $(cut -c1-140 "$WORK/dlogin.out" | head -2 | tr '\n' ' ')"
else
  pass "HELM-ONPREM-1: docker login reads the key from stdin everywhere"
fi

# HELM-CRONJOB-1: the refresh CronJobs run an image that has both gcloud and
# kubectl (google/cloud-sdk:slim has no kubectl) and say so.
for page in "$REPO/docs/deployment-guides/enterprise/gcp.mdx" "$REPO/docs/deployment-guides/enterprise/azure.mdx"; do
  if grep -n 'image: google/cloud-sdk:slim' "$page" >/dev/null; then
    fail "HELM-CRONJOB-1: $(basename "$page") runs the refresh job on google/cloud-sdk:slim, which has no kubectl"
  elif ! grep -q 'gcloud and kubectl' "$page"; then
    fail "HELM-CRONJOB-1: $(basename "$page") must state that the job image needs gcloud and kubectl"
  else
    pass "HELM-CRONJOB-1: $(basename "$page") names an image with gcloud and kubectl"
  fi
done

# HELM-CRONJOB-2: that image is published for amd64 only, so each refresh
# CronJob's pod is pinned to amd64 nodes.
python3 -I - "$REPO/docs/deployment-guides/enterprise/gcp.mdx" "$REPO/docs/deployment-guides/enterprise/azure.mdx" >"$WORK/cron2.out" <<'PY' || fail "HELM-CRONJOB-2: $(cat "$WORK/cron2.out")"
import re, sys, yaml
problems = []
for path in sys.argv[1:]:
    name = path.rsplit("/", 1)[-1]
    text = open(path, encoding="utf-8").read()
    jobs = []
    for block in re.findall(r"```yaml\n(.*?)```", text, re.DOTALL):
        try:
            docs = [d for d in yaml.safe_load_all(block) if isinstance(d, dict)]
        except yaml.YAMLError:
            continue
        jobs += [d for d in docs if d.get("kind") == "CronJob"]
    if not jobs:
        problems.append(f"{name}: no CronJob example found")
    for job in jobs:
        spec = job["spec"]["jobTemplate"]["spec"]["template"]["spec"]
        if spec.get("nodeSelector") != {"kubernetes.io/arch": "amd64"}:
            problems.append(f"{name}: CronJob {job['metadata']['name']} has nodeSelector {spec.get('nodeSelector')}, expected kubernetes.io/arch: amd64")
if problems:
    print("; ".join(problems))
    sys.exit(1)
PY
[[ -s "$WORK/cron2.out" ]] || pass "HELM-CRONJOB-2: the refresh CronJobs run on amd64 nodes"

# HELM-NOTES-1: NOTES warns only for a published password that can reach it;
# the placeholders fail the render first.
notes_list="$(grep -o 'has .Values.postgresql.auth.password (list [^)]*)' "$CHART/templates/NOTES.txt" || true)"
if [[ "$notes_list" == 'has .Values.postgresql.auth.password (list "bifrost_password")' ]]; then
  pass "HELM-NOTES-1: NOTES warns for the old default password only"
else
  fail "HELM-NOTES-1: NOTES must list only bifrost_password, got: $notes_list"
fi

# --- Registry secret commands --------------------------------------------------
# Every bash block in the chart README and the Helm and Enterprise guides that
# creates an image pull Secret from a .dockerconfigjson is run against stub
# kubectl, docker, gcloud and aws, in a scratch directory whose key files hold
# a sentinel. The blocks must write the file themselves: a docker login would
# leave only an empty auths entry where Docker uses a credential helper, which
# the docker stub reproduces.

# registry_blocks <file> <dir>: writes each such bash block of <file> to
# <dir>/<n>.sh and prints the paths.
registry_blocks() {
  python3 -I - "$1" "$2" <<'PY'
import os, re, sys
text = open(sys.argv[1], encoding="utf-8").read()
n = 0
for block in re.findall(r"```(?:bash|sh|shell)\n(.*?)```", text, re.DOTALL):
    if "kubectl create secret generic" in block and ".dockerconfigjson" in block:
        n += 1
        path = os.path.join(sys.argv[2], f"{n}.sh")
        open(path, "w").write(block)
        print(path)
PY
}

SECRET="registry-key-sentinel-$$-do-not-print"
REG="$WORK/reg"
mkdir -p "$REG/bin" "$REG/run" "$REG/home" "$REG/tmp" "$REG/blocks" "$REG/failbin"
for f in key.json service-account-key.json sa-key.json bifrost-credentials.json new-credentials.json; do
  printf '{"type":"service_account","private_key":"%s"}\n' "$SECRET" >"$REG/run/$f"
done
printf '%s\n' "$SECRET" >"$REG/run/sp-password.txt"
printf '%s\n' "$SECRET" >"$REG/run/registry-password.txt"
printf '{"private_key":"%s"}' "$SECRET" | base64 >"$REG/run/bifrost-credentials.b64"

# Every stub records its arguments. docker, if a block still calls it, stores
# the credential the way a credential helper does: an empty auths entry.
for tool in docker gcloud aws; do
  cat >"$REG/bin/$tool" <<'STUB'
#!/usr/bin/env bash
# One write per record, so two stubs in a pipeline never interleave.
record="$(basename "$0")$(printf ' %q' "$@")"; printf '%s\n' "$record" >>"$REG_ARGV"
case "$(basename "$0") $*" in
  "gcloud auth print-access-token"*) printf '%s\n' "$REG_SENTINEL" ;;
  "aws ecr get-login-password"*) printf '%s\n' "$REG_SENTINEL" ;;
  "docker login"*)
    cat >/dev/null
    dir="${DOCKER_CONFIG:-$HOME/.docker}"; mkdir -p "$dir"
    server=""; shift
    while [[ $# -gt 0 ]]; do
      case "$1" in -u | --username) shift 2 ;; --password-stdin) shift ;; *) server=$1; shift ;; esac
    done
    printf '{"auths":{"%s":{}},"credsStore":"desktop"}\n' "$server" >"$dir/config.json" ;;
esac
exit 0
STUB
done
# Stub kubectl: records its arguments, keeps a copy of the file it is given,
# its mode and its directory (the caller removes the file afterwards).
cat >"$REG/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
# One write per record, so the two kubectl calls of a pipeline never interleave.
record="kubectl$(printf ' %q' "$@")"; printf '%s\n' "$record" >>"$REG_ARGV"
for a in "$@"; do
  case "$a" in
    --from-file=*)
      f=${a#--from-file=}; f=${f#*=}
      if [[ -f "$f" ]]; then
        cp "$f" "$REG_FILE_COPY"
        (stat -c %a "$f" 2>/dev/null || stat -f %Lp "$f") >"$REG_FILE_MODE"
        dirname "$f" >"$REG_FILE_DIR"
      fi ;;
  esac
done
[[ "${REG_KUBECTL_FAIL:-0}" == 1 ]] && { echo "stub kubectl: refused" >&2; exit 1; }
exit 0
STUB
printf '#!/bin/sh\necho "mktemp: cannot create directory" >&2\nexit 1\n' >"$REG/failbin/mktemp"
chmod +x "$REG/bin/"* "$REG/failbin/mktemp"

# run_block <block> [VAR=value ...]: runs one block with the stubs first on
# PATH (FIRST_PATH, when set, goes before them).
run_block() {
  local block=$1
  shift
  : >"$REG/argv"; rm -f "$REG/file-copy" "$REG/file-mode" "$REG/file-dir"
  (cd "$REG/run" && env "$@" PATH="${FIRST_PATH:+$FIRST_PATH:}$REG/bin:$PATH" HOME="$REG/home" TMPDIR="$REG/tmp" \
    REG_ARGV="$REG/argv" REG_SENTINEL="$SECRET" REG_FILE_COPY="$REG/file-copy" REG_FILE_MODE="$REG/file-mode" \
    REG_FILE_DIR="$REG/file-dir" bash "$block") >"$REG/out" 2>&1
}

# auth_for <server>: prints the decoded auth the copied Secret file holds for
# <server>, or nothing.
auth_for() {
  python3 -I - "$REG/file-copy" "$1" <<'PY'
import base64, json, sys
try:
    entry = json.load(open(sys.argv[1]))["auths"][sys.argv[2]]
    print(base64.b64decode(entry.get("auth", "")).decode(errors="replace"), end="")
except Exception:
    pass
PY
}

# expected_auth <page> <n>: the registry user name and key source block <n> of
# <page> must write: "<user>|token|" for a token or one-line password (the
# sentinel), "<user>|file|<key file>" or "<user>|b64|<base64 key file>".
expected_auth() {
  case "$1:$2" in
    README.md:1) echo "_json_key|file|key.json" ;;
    helm.mdx:1) echo "_json_key|file|service-account-key.json" ;;
    helm.mdx:2) echo "AWS|token|" ;;
    helm.mdx:3) echo "<service-principal-id>|token|" ;;
    helm.mdx:4) echo "<username>|token|" ;;
    gcp.mdx:1) echo "oauth2accesstoken|token|" ;;
    gcp.mdx:2) echo "_json_key|file|sa-key.json" ;;
    on-premise.mdx:1) echo "_json_key|file|bifrost-credentials.json" ;;
    on-premise.mdx:2) echo "_json_key|b64|bifrost-credentials.b64" ;;
    on-premise.mdx:3) echo "_json_key|file|new-credentials.json" ;;
    *) echo "" ;;
  esac
}

# auth_exact <server> <expectation>: checks, byte for byte, that the copied
# Secret file holds the complete expected <user>:<key> for <server>. A token or
# one-line password must be exactly the sentinel, with no line terminator; a
# JSON key is the key file's bytes, with or without its final newline (JSON
# ignores it). Prints the problem, if any.
auth_exact() {
  python3 -I - "$REG/file-copy" "$1" "$SECRET" "$2" "$REG/run" <<'PY'
import base64, json, os, sys
copy, server, secret, expect, run = sys.argv[1], sys.argv[2], sys.argv[3].encode(), sys.argv[4], sys.argv[5]
if not expect:
    print("no expected user name and key source is listed for this block")
    sys.exit(0)
user, kind, source = expect.split("|")
try:
    raw = base64.b64decode(json.load(open(copy))["auths"][server]["auth"])
except Exception as err:
    print(f"no auth for {server}: {err}")
    sys.exit(0)
if kind == "token":
    wanted = [user.encode() + b":" + secret]
else:
    data = open(os.path.join(run, source), "rb").read()
    if kind == "b64":
        data = base64.b64decode(data)
    wanted = [user.encode() + b":" + data, user.encode() + b":" + data.rstrip(b"\n")]
if raw not in wanted:
    got_user = raw.partition(b":")[0]
    print(f"expected {user}:<{kind} {source or 'sentinel'}>, got user {got_user!r} and {len(raw)} bytes ending {raw[-12:]!r}")
PY
}

# check_block <label> <block> <expectation>: the shared checks for one block;
# <expectation> is what expected_auth prints for it.
check_block() {
  local label=$1 block=$2 expect=$3 server
  server="$(sed -n "s/^[[:space:]]*server='\([^']*\)'.*/\1/p" "$block" | head -n1)"
  if ! run_block "$block"; then
    fail "$label: the block failed: $(tail -3 "$REG/out" | tr '\n' ' ')"
    return
  fi
  if grep -qF "$SECRET" "$REG/argv"; then
    fail "$label: the registry key appears in a command's arguments: $(grep -F "$SECRET" "$REG/argv" | cut -c1-120 | head -1)"
  fi
  if grep -q '^docker' "$REG/argv"; then
    fail "$label: the block runs docker; with a credential helper its config holds no usable auth"
  fi
  if ! grep -E '^kubectl create secret generic ' "$REG/argv" | grep -q -- '--type=kubernetes.io/dockerconfigjson' \
    || ! grep -E '^kubectl create secret generic ' "$REG/argv" | grep -q -- '--from-file=.dockerconfigjson='; then
    fail "$label: no kubectl create secret generic --from-file=.dockerconfigjson=... --type=kubernetes.io/dockerconfigjson; ran: $(grep '^kubectl' "$REG/argv" | cut -c1-160 | tr '\n' ' ')"
    return
  fi
  local auth
  auth="$(auth_for "$server")"
  if [[ -z "$server" || "$auth" != *:* || -z "${auth#*:}" ]] || ! grep -qF "$SECRET" <<<"$auth"; then
    fail "$label: the Secret file holds no auth carrying the key for ${server:-<no server>}: $(head -c 200 "$REG/file-copy" 2>/dev/null)"
  fi
  local exact
  exact="$(auth_exact "$server" "$expect")"
  [[ -z "$exact" ]] || fail "$label: decoded auth for $server: $exact"
  [[ "$(cat "$REG/file-mode" 2>/dev/null)" == 600 ]] || fail "$label: the Secret file must be mode 600, got $(cat "$REG/file-mode" 2>/dev/null)"
  if [[ -e "$(cat "$REG/file-dir")" ]]; then
    fail "$label: the private directory $(cat "$REG/file-dir") is left behind"
  fi
}

registry_blocks "$CHART/README.md" "$REG/blocks" >"$REG/readme-blocks" || true
README_BLOCK="$(grep -m1 . "$REG/readme-blocks" || true)"
if [[ -z "$README_BLOCK" ]] || ! grep -q 'my-registry-secret' "$README_BLOCK"; then
  fail "HELM-REG-0: README.md has no bash block that creates my-registry-secret from a .dockerconfigjson"
else
  # HELM-REG-1 to HELM-REG-3: the key stays off every command line, no docker
  # login (so a credential helper cannot empty the auth), and the Secret file
  # is private and holds the key for the registry.
  before=$FAILED
  check_block "HELM-REG-1/2/3 (README)" "$README_BLOCK" "$(expected_auth README.md 1)"
  [[ $FAILED -eq $before ]] && pass "HELM-REG-1/2/3: the README block writes a private Secret file with the key, off every command line, without docker"
  [[ "$(auth_for us-west1-docker.pkg.dev)" == "_json_key:"* ]] || fail "HELM-REG-3: the README Secret file must hold _json_key:<key> for us-west1-docker.pkg.dev"

  # HELM-REG-4: the private directory is removed after a kubectl failure too.
  run_block "$README_BLOCK" REG_KUBECTL_FAIL=1 || true
  if [[ -s "$REG/file-dir" && -e "$(cat "$REG/file-dir")" ]]; then
    fail "HELM-REG-4: the private directory $(cat "$REG/file-dir") is left behind after kubectl fails"
  else
    pass "HELM-REG-4: the private directory is removed after a failure"
  fi

  # HELM-REG-5: a mktemp failure stops the block before kubectl runs.
  if FIRST_PATH="$REG/failbin" run_block "$README_BLOCK"; then
    fail "HELM-REG-5: the block must fail when mktemp fails"
  elif grep -q '^kubectl' "$REG/argv"; then
    fail "HELM-REG-5: kubectl ran after mktemp failed"
  else
    pass "HELM-REG-5: a mktemp failure stops the block before kubectl"
  fi

  # HELM-REG-6: an empty key file stops the block before kubectl runs.
  cp "$REG/run/key.json" "$REG/key.json.keep"
  : >"$REG/run/key.json"
  if run_block "$README_BLOCK"; then
    fail "HELM-REG-6: the block must fail on an empty key file"
  elif grep -q '^kubectl' "$REG/argv"; then
    fail "HELM-REG-6: kubectl ran with an empty key"
  else
    pass "HELM-REG-6: an empty key file stops the block before kubectl"
  fi
  cp "$REG/key.json.keep" "$REG/run/key.json"
fi

# HELM-REG-DOCS: no page passes the key with --docker-password, and every
# pull-Secret block in the guides passes the same checks as the README's.
for page in docs/deployment-guides/helm.mdx docs/deployment-guides/enterprise/gcp.mdx \
  docs/deployment-guides/enterprise/azure.mdx docs/deployment-guides/enterprise/on-premise.mdx; do
  if grep -n -- '--docker-password' "$REPO/$page" >/dev/null; then
    fail "HELM-REG-DOCS: $page still passes the registry key with --docker-password"
  fi
  dir="$REG/blocks/$(basename "$page" .mdx)"
  mkdir -p "$dir"
  before=$FAILED
  count=0
  while IFS= read -r block; do
    count=$((count + 1))
    check_block "HELM-REG-DOCS ($page block $count)" "$block" "$(expected_auth "$(basename "$page")" "$count")"
  done < <(registry_blocks "$REPO/$page" "$dir")
  [[ $FAILED -eq $before ]] && pass "HELM-REG-DOCS: $page ($count pull-Secret blocks)"
done

# --- Generated secrets in the guides -------------------------------------------
# A value the guide generates (an encryption key, a database password) or reads
# from a file goes into kubectl through a private file, never through the
# command line.

# HELM-GEN-1: no `--from-literal=<key>="$(...)"` in the chart README or the
# Helm and Enterprise guides.
if grep -rnE -- '--from-literal=[^ ]*="\$\(' "$CHART/README.md" "$REPO/docs/deployment-guides/helm.mdx" \
  "$REPO/docs/deployment-guides/helm" "$REPO/docs/deployment-guides/enterprise" >"$WORK/gen1.out"; then
  fail "HELM-GEN-1: a generated or file value is expanded into kubectl's arguments: $(cut -c1-140 "$WORK/gen1.out" | head -3 | tr '\n' ' ')"
else
  pass "HELM-GEN-1: no generated or file value is expanded into kubectl's arguments"
fi

# HELM-GEN-2: every bash block that generates a secret with openssl and creates
# it with kubectl runs against stubs: the value is on no command line, each
# Secret gets exactly the generated bytes from a file, and the files are gone
# afterwards.
GEN="$WORK/gen"
mkdir -p "$GEN/bin" "$GEN/run" "$GEN/tmp" "$GEN/blocks"
GEN_SECRET="generated-sentinel-$$"
cat >"$GEN/bin/openssl" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$GEN_SENTINEL"
STUB
cat >"$GEN/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
record="kubectl$(printf ' %q' "$@")"; printf '%s\n' "$record" >>"$GEN_ARGV"
for a in "$@"; do
  case "$a" in
    --from-file=*)
      f=${a#--from-file=}; f=${f#*=}
      [[ -f "$f" ]] && cp "$f" "$GEN_COPIES/$(date +%s%N)" ;;
  esac
done
exit 0
STUB
printf '#!/bin/sh\nexit 0\n' >"$GEN/bin/helm"
chmod +x "$GEN/bin/"*
python3 -I - "$REPO/docs/deployment-guides/helm.mdx" "$CHART/README.md" "$GEN/blocks" >"$GEN/list" <<'PY'
import os, re, sys
n = 0
for path in sys.argv[1:-1]:
    text = open(path, encoding="utf-8").read()
    for block in re.findall(r"```(?:bash|sh|shell)\n(.*?)```", text, re.DOTALL):
        if "openssl rand" in block and "kubectl create secret generic" in block:
            n += 1
            out = os.path.join(sys.argv[-1], f"{n}.sh")
            open(out, "w").write(block)
            print(f"{os.path.basename(path)}|{out}")
PY
gen_count=0
while IFS='|' read -r page block; do
  gen_count=$((gen_count + 1))
  : >"$GEN/argv"; rm -rf "$GEN/copies" "$GEN/tmp"; mkdir -p "$GEN/copies" "$GEN/tmp"
  if ! (cd "$GEN/run" && env PATH="$GEN/bin:$PATH" TMPDIR="$GEN/tmp" GEN_SENTINEL="$GEN_SECRET" GEN_ARGV="$GEN/argv" \
    GEN_COPIES="$GEN/copies" bash "$block") >"$GEN/out" 2>&1; then
    fail "HELM-GEN-2 ($page block $gen_count): the block failed: $(tail -2 "$GEN/out" | tr '\n' ' ')"
    continue
  fi
  grep -qF "$GEN_SECRET" "$GEN/argv" && fail "HELM-GEN-2 ($page block $gen_count): the generated value is on a command line"
  copies=("$GEN/copies"/*)
  if [[ ! -e "${copies[0]}" ]]; then
    fail "HELM-GEN-2 ($page block $gen_count): no Secret was created from a file"
  fi
  for c in "${copies[@]}"; do
    [[ -e "$c" ]] || continue
    python3 -I -c 'import sys; sys.exit(open(sys.argv[1], "rb").read() != sys.argv[2].encode())' "$c" "$GEN_SECRET" \
      || fail "HELM-GEN-2 ($page block $gen_count): a Secret file does not hold exactly the generated value: $(od -c "$c" | head -2 | tr '\n' ' ')"
  done
  [[ -z "$(ls -A "$GEN/tmp")" ]] || fail "HELM-GEN-2 ($page block $gen_count): files are left in TMPDIR: $(ls -A "$GEN/tmp")"
done <"$GEN/list"
if [[ $gen_count -eq 0 ]]; then
  fail "HELM-GEN-2: no block generates a secret with openssl and kubectl; the check found nothing to run"
fi

# HELM-REG-7: the auth check catches a wrong registry user name: the ECR
# block with its user changed from AWS must fail it.
ecr_block="$(grep -l "dkr.ecr" "$REG/blocks/helm"/*.sh | head -n 1)"
sed "s/user='AWS'/user='aws'/" "$ecr_block" >"$REG/blocks/wrong-user.sh"
if ( FAILED=0; check_block "mutated" "$REG/blocks/wrong-user.sh" "AWS|token|" 2>/dev/null; exit $FAILED ); then
  fail "HELM-REG-7: a block that writes the wrong registry user name passes the auth check"
else
  pass "HELM-REG-7: a wrong registry user name fails the auth check"
fi

if [[ "${REQUIRE_HELM:-0}" == 1 && $SKIPPED -gt 0 ]]; then
  fail "REQUIRE_HELM=1 but helm is not installed; $SKIPPED render cases did not run"
fi
if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: helm chart credentials and template-check hygiene"
