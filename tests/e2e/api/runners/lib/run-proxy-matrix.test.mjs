// Unit tests for tests/e2e/api/runners/proxy/run-proxy-matrix.sh.
// Run directly: `node run-proxy-matrix.test.mjs`. No proxies, no gateway, no network: the
// script's pure shell helpers are extracted and run on their own.
import assert from "node:assert";
import { execFileSync, spawnSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../../../../..");
const SCRIPT = path.join(REPO_ROOT, "tests/e2e/api/runners/proxy/run-proxy-matrix.sh");
const source = readFileSync(SCRIPT, "utf8");

let passed = 0;
async function test(name, fn) {
  await fn();
  passed++;
  console.log(`  ok - ${name}`);
}

// The script documents local macOS runs (brew hints, the global-https cell's macOS
// branch), and macOS ships Bash 3.2 as /bin/bash, which `#!/usr/bin/env bash` resolves
// to by default. Bash 4-only syntax would stop the script under `set -e` after the
// gateway is built and the proxies are up, with no cell run.
await test("run-proxy-matrix.sh uses no Bash 4-only syntax", () => {
  const bash4Only = [
    { re: /^\s*declare\s+-[a-zA-Z]*A/m, what: "declare -A (associative arrays)" },
    { re: /^\s*(mapfile|readarray)\b/m, what: "mapfile/readarray" },
    { re: /\$\{[A-Za-z_][A-Za-z0-9_]*(,,|\^\^)\}/m, what: "${var,,} / ${var^^} case conversion" },
    { re: /&>>/m, what: "&>> append redirection" },
  ];
  for (const { re, what } of bash4Only) {
    assert.ok(!re.test(source), `${what} needs Bash 4, which macOS /bin/bash (3.2) lacks`);
  }
});

// Cell results are kept in one plain variable per cell, so the summary table and the
// per-cell failure line read the value that was set for that cell, and a cell that never
// ran reports as such.
await test("cell results round-trip through set_cell_result / get_cell_result", () => {
  const defs = source
    .split("\n")
    .filter((line) => /^(set|get)_cell_result\(\)/.test(line))
    .join("\n");
  const script = `${defs}
set_cell_result global-https pass
set_cell_result env-socks5 'fail (harness exit 1, routes ok)'
get_cell_result global-https; echo
get_cell_result env-socks5; echo
get_cell_result env-http; echo`;
  const out = execFileSync("bash", ["-c", script], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
  assert.deepStrictEqual(out.split("\n"), ["pass", "fail (harness exit 1, routes ok)", "not run", ""]);
});

// With PROXY_E2E_STRICT_EGRESS=1 the script installs an IPv4 and an IPv6 REJECT rule
// on the host. If the second insert fails, set -e exits; the EXIT trap must still remove
// the IPv4 rule that did go in, and must not try to remove the IPv6 one that did not.
await test("strict-egress cleanup removes every rule that was installed, even after a failed insert", () => {
  const cleanup = source.match(/^cleanup\(\) \{[\s\S]*?\n\}/m);
  assert.ok(cleanup, "cleanup() not found in run-proxy-matrix.sh");
  const lines = source.split("\n");
  const start = lines.findIndex((l) => /^\s*sudo iptables -I OUTPUT/.test(l));
  const end = lines.findIndex((l, i) => i > start && /# Prove the rule bites/.test(l));
  assert.ok(start >= 0 && end > start, "strict-egress insert block not found");
  const inserts = lines.slice(start, end).join("\n");
  const preamble = lines.slice(0, lines.findIndex((l) => /^cleanup\(\) \{/.test(l))).filter((l) => /^[A-Z0-9_]+=/.test(l)).join("\n");
  const script = `set -euo pipefail
LOG="$1"
EGRESS_GROUP=bifrost-egress
harness_stop_gateway() { :; }
proxy_stop() { :; }
sudo() { echo "$*" >> "$LOG"; case "$*" in "ip6tables -I"*) return 1 ;; esac; }
${preamble}
${cleanup[0]}
trap cleanup EXIT
${inserts}
`;
  const dir = mkdtempSync(path.join(tmpdir(), "strict-egress-"));
  const log = path.join(dir, "sudo.log");
  writeFileSync(log, "");
  let failure;
  try {
    execFileSync("bash", ["-c", script, "bash", log], { stdio: ["ignore", "pipe", "pipe"] });
    assert.fail("the failed ip6tables insert must stop the script");
  } catch (err) {
    if (err instanceof assert.AssertionError) throw err;
    failure = err;
  }
  // cleanup must run to its end and exit with the failed insert's status, not die on an
  // unset flag partway through.
  assert.doesNotMatch(String(failure.stderr), /STRICT_RULE_V[46]_ADDED: unbound variable/, `cleanup did not finish: ${failure.stderr}`);
  assert.strictEqual(failure.status, 1, `cleanup exited ${failure.status}, not the failed insert's status: ${failure.stderr}`);
  const ran = readFileSync(log, "utf8").trim().split("\n");
  assert.ok(ran.some((c) => c.startsWith("iptables -D OUTPUT")), `the installed IPv4 rule was left on the host; sudo ran: ${JSON.stringify(ran)}`);
  assert.ok(!ran.some((c) => c.startsWith("ip6tables -D OUTPUT")), `cleanup tried to remove an IPv6 rule that was never installed; sudo ran: ${JSON.stringify(ran)}`);
  rmSync(dir, { recursive: true, force: true });
});

// The egress check writes the proxy credentials to a file in the kept work
// directory; the exit cleanup removes it whatever ended the run.
await test("the exit cleanup removes the egress check's credential file", () => {
  const cleanup = source.match(/^cleanup\(\) \{[\s\S]*?\n\}/m);
  assert.ok(cleanup, "cleanup() not found in run-proxy-matrix.sh");
  const preamble = source
    .split("\n")
    .slice(0, source.split("\n").findIndex((l) => /^cleanup\(\) \{/.test(l)))
    .filter((l) => /^[A-Z0-9_]+=/.test(l))
    .join("\n");
  const dir = mkdtempSync(path.join(tmpdir(), "egress-curlrc-"));
  const rc = path.join(dir, "egress-check.curlrc");
  const script = `set -euo pipefail
harness_stop_gateway() { :; }
proxy_stop() { :; }
${preamble}
${cleanup[0]}
trap cleanup EXIT
EGRESS_CURLRC=${JSON.stringify(rc)}
printf 'proxy-user = "u:p"\\n' > "$EGRESS_CURLRC"
false
`;
  try {
    spawnSync("bash", ["-c", script], { stdio: ["ignore", "pipe", "pipe"] });
    assert.ok(!existsSync(rc), "the credential file was left in the work directory");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// shellFunction returns the source of a top-level bash function in the script, or "".
function shellFunction(name) {
  const m = source.match(new RegExp(`^${name}\\(\\) \\{[\\s\\S]*?\\n\\}`, "m"));
  return m ? m[0] : "";
}

// A setup failure in one cell (the gateway never comes up, or the global proxy cannot
// be configured) must be recorded for that cell, keep its artifacts, and let the matrix
// go on to the next cell. Under set -e an unguarded failure would end the whole run
// before any result or the summary was written.
await test("a cell whose gateway fails to start is recorded and the matrix continues", () => {
  const loopStart = source.indexOf("\nOVERALL=0\n");
  const loopEnd = source.indexOf("\ndone\n", loopStart);
  assert.ok(loopStart >= 0 && loopEnd > loopStart, "cell loop not found");
  const loop = source.slice(loopStart, loopEnd + "\ndone\n".length);
  const helpers = ["set_cell_result", "get_cell_result", "run_cell", "collect_cell_artifacts", "await_cell_routes"].map(shellFunction).join("\n");
  const dir = mkdtempSync(path.join(tmpdir(), "proxy-matrix-cells-"));
  const script = `set -euo pipefail
WORK_DIR="$1"; APP_DIR="$1/app"; REPO_ROOT="$1"; PROXY_DIR="$1/proxies"; PORT=0; RERUN_ATTEMPTS=0
mkdir -p "$REPO_ROOT/tmp" "$PROXY_DIR"
PROXY_CELLS="env-http global-https"
seed_cell() { :; }
harness_start_gateway() { if [ "$mode" = env ]; then echo "gateway never became healthy" > "$3"; return 1; fi; : > "$3"; }
enable_global_proxy() { :; }
proxy_reset_logs() { :; }
reset_cell_artifacts() { :; }
run_harness() { :; }
item_failure_count() { echo 0; }
assert_cell_routes() { :; }
cell_proxy_hosts() { :; }
harness_stop_gateway() { :; }
${helpers}
${loop}
echo "env-http=$(get_cell_result env-http)"
echo "global-https=$(get_cell_result global-https)"
echo "OVERALL=$OVERALL"
`;
  let out = "";
  try {
    out = execFileSync("bash", ["-c", script, "bash", dir], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
  } catch (err) {
    assert.fail(`the matrix stopped at the failed cell instead of recording it: exit ${err.status}, stdout: ${err.stdout}`);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
  assert.match(out, /^env-http=fail \(gateway start\)$/m, out);
  assert.match(out, /^global-https=pass$/m, out);
  assert.match(out, /^OVERALL=1$/m, out);
});

// A cell that fails setup keeps the proxy logs in its artifacts, so they must be its own:
// the logs are reset when the cell starts, not only after setup succeeds.
await test("a cell that fails setup does not carry the previous cell's proxy logs", () => {
  const run = shellFunction("run_cell");
  assert.ok(run, "run_cell() not found");
  const helpers = ["set_cell_result", "get_cell_result", "collect_cell_artifacts"].map(shellFunction).join("\n");
  const dir = mkdtempSync(path.join(tmpdir(), "proxy-matrix-logs-"));
  const script = `set -euo pipefail
WORK_DIR="$1"; APP_DIR="$1/app"; REPO_ROOT="$1"; PROXY_DIR="$1/proxies"; PORT=0; RERUN_ATTEMPTS=0; OVERALL=0
mkdir -p "$REPO_ROOT/tmp" "$PROXY_DIR"
echo "previous cell traffic" > "$PROXY_DIR/squid-access.log"
proxy_reset_logs() { : > "$PROXY_DIR/squid-access.log"; }
seed_cell() { :; }
harness_start_gateway() { : > "$3"; return 1; }
enable_global_proxy() { :; }
reset_cell_artifacts() { :; }
run_harness() { :; }
item_failure_count() { echo 0; }
assert_cell_routes() { :; }
cell_proxy_hosts() { :; }
harness_stop_gateway() { :; }
${helpers}
${run}
run_cell env-http
cat "$WORK_DIR/cells/env-http/squid-access.log"
`;
  let out;
  try {
    out = execFileSync("bash", ["-c", script, "bash", dir], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
  assert.ok(!out.includes("previous cell traffic"), `the failed cell's artifacts carry the previous cell's proxy log: ${JSON.stringify(out)}`);
});

// enable_global_proxy runs inside "if !" in the cell loop, where bash turns errexit off
// for the whole function, so it must check each API call itself.
await test("enable_global_proxy fails when the proxy-config PUT fails, even with errexit off", () => {
  const fn = shellFunction("enable_global_proxy");
  assert.ok(fn, "enable_global_proxy() not found");
  const script = `set -euo pipefail
BASE_URL=http://127.0.0.1:1; PROXY_USER=u; PROXY_PASS=p; NO_PROXY_LIST=""
cell_proxy_url() { echo "http://127.0.0.1:3128"; }
api_curl() { case "$*" in *"-X PUT"*) return 22 ;; esac; echo '{"enabled":true,"enable_for_inference":true}'; }
${fn}
if ! enable_global_proxy http; then echo refused; else echo accepted; fi
`;
  const out = execFileSync("bash", ["-c", script], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
  assert.match(out, /^refused$/m, `a failed PUT was treated as a configured proxy: ${out}`);
});

// Every pillar runs in every cell, so a credential the pillar's provider reads from the
// environment and the release job does not pass fails the release gate on auth, not egress.
await test("the test-proxy-e2e job passes every env credential the proxy pillars read", () => {
  const manifest = JSON.parse(readFileSync(path.join(REPO_ROOT, "tests/e2e/api/collections/proxy-smoke-manifest.json"), "utf8"));
  const config = JSON.parse(readFileSync(path.join(REPO_ROOT, "tests/integrations/python/config.json"), "utf8"));
  const workflow = readFileSync(path.join(REPO_ROOT, ".github/workflows/release-pipeline.yml"), "utf8");
  const job = workflow.match(/^  test-proxy-e2e:\n[\s\S]*?(?=^  [A-Za-z0-9_-]+:\n)/m);
  assert.ok(job, "test-proxy-e2e job not found in release-pipeline.yml");
  const passedEnv = new Set([...job[0].matchAll(/^\s+([A-Z0-9_]+):\s*\$\{\{/gm)].map((m) => m[1]));
  const envRefs = (node, out) => {
    if (typeof node === "string") {
      const ref = node.match(/^env\.([A-Z0-9_]+)$/);
      if (ref) out.add(ref[1]);
    } else if (node && typeof node === "object") {
      for (const value of Object.values(node)) envRefs(value, out);
    }
    return out;
  };
  const missing = [];
  for (const pillar of manifest.pillars) {
    const provider = config.providers[pillar.key];
    if (!provider) continue;
    for (const name of envRefs(provider, new Set())) {
      if (!passedEnv.has(name)) missing.push(`${pillar.key}: ${name}`);
    }
  }
  assert.deepStrictEqual(missing, [], `test-proxy-e2e does not pass: ${missing.join(", ")}`);
});

// The fresh gateway boots the python profile, which sets setup_token and has no admin
// account, so SetupLockMiddleware answers every /api call without the token with 401.
// The token and any admin credential reach curl as config read from a pipe (-K), so
// they are sent without appearing on curl's command line.
await test("api_curl sends the setup token on management calls, never on curl's command line", () => {
  const fn = shellFunction("api_curl");
  assert.ok(fn, "api_curl() not found");
  const headers = shellFunction("api_curl_headers");
  assert.ok(headers, "api_curl_headers() not found");
  const script = `set -euo pipefail
curl() {
  printf 'argv: %s\\n' "$@"
  while [ $# -gt 0 ]; do
    if [ "$1" = "-K" ]; then sed 's/^/config: /' "$2"; shift; fi
    shift
  done
}
${readFileSync(path.join(REPO_ROOT, "tests/e2e/api/runners/lib/curl-config.sh"), "utf8")}
${headers}
${fn}
api_curl http://127.0.0.1:1/api/proxy-config
`;
  const out = execFileSync("bash", ["-c", script], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"], env: { ...process.env, BIFROST_SETUP_TOKEN: "", PROXY_E2E_ADMIN_AUTH: "Basic YWRtaW46cHc=" } });
  assert.match(out, /^config: header = "X-Bifrost-Setup-Token: bifrost-e2e-setup-token"$/m, `api_curl sent no setup token: ${out}`);
  assert.match(out, /^config: header = "Authorization: Basic YWRtaW46cHc="$/m, `api_curl sent no admin credential: ${out}`);
  assert.ok(!/^argv: .*(bifrost-e2e-setup-token|YWRtaW46cHc=)/m.test(out), `a credential is on curl's command line: ${out}`);
});

// curl reads a double-quoted config value with backslash escapes, so the management
// headers and the proxy credentials are escaped before they are written: curl then
// sends each value exactly as given. A local server echoes the headers it receives.
await test("curl sends the management headers and proxy credentials exactly, backslashes and quotes included", () => {
  const helperPath = path.join(REPO_ROOT, "tests/e2e/api/runners/lib/curl-config.sh");
  const helper = existsSync(helperPath) ? readFileSync(helperPath, "utf8") : "";
  const lib = readFileSync(path.join(REPO_ROOT, "tests/e2e/api/runners/proxy/proxy-lib.sh"), "utf8");
  const auth = lib.match(/^proxy_curl_auth\(\) \{[\s\S]*?\n\}/m)?.[0];
  assert.ok(auth, "proxy_curl_auth() not found in proxy-lib.sh");
  const headers = shellFunction("api_curl_headers");
  assert.ok(headers, "api_curl_headers() not found");
  const dir = mkdtempSync(path.join(tmpdir(), "curl-config-"));
  const server = path.join(dir, "server.cjs");
  writeFileSync(
    server,
    `const http = require("http");
const s = http.createServer((req, res) => { res.end(JSON.stringify(req.headers) + "\\n"); });
s.listen(0, "127.0.0.1", () => { require("fs").writeFileSync(process.argv[2], String(s.address().port)); });
setTimeout(() => process.exit(0), 20000);
`,
  );
  const portFile = path.join(dir, "port");
  const script = `set -euo pipefail
node ${JSON.stringify(server)} ${JSON.stringify(portFile)} &
server=$!
trap 'kill $server 2>/dev/null' EXIT
for _ in $(seq 100); do [ -s ${JSON.stringify(portFile)} ] && break; sleep 0.05; done
port=$(cat ${JSON.stringify(portFile)})
${helper}
${headers}
${auth}
curl -sS --noproxy '*' -K <(api_curl_headers) "http://127.0.0.1:$port/api"
curl -sS --noproxy '' -K <(proxy_curl_auth) -x "http://127.0.0.1:$port" "http://upstream.invalid/"
`;
  const values = {
    BIFROST_SETUP_TOKEN: 'tok\\en"one\\\\',
    PROXY_E2E_ADMIN_AUTH: 'Basic a\\"b\\\\',
    PROXY_USER: 'us\\er"',
    PROXY_PASS: 'p"a\\ss',
  };
  let out;
  try {
    out = execFileSync("bash", ["-c", script], {
      encoding: "utf8",
      stdio: ["ignore", "pipe", "pipe"],
      env: { PATH: process.env.PATH, HOME: dir, ...values },
    });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
  const [management, proxied] = out.trim().split("\n").map((l) => JSON.parse(l));
  assert.strictEqual(management["x-bifrost-setup-token"], values.BIFROST_SETUP_TOKEN);
  assert.strictEqual(management.authorization, values.PROXY_E2E_ADMIN_AUTH);
  assert.strictEqual(
    proxied["proxy-authorization"],
    "Basic " + Buffer.from(`${values.PROXY_USER}:${values.PROXY_PASS}`).toString("base64"),
  );
});

// Every curl config line a runner writes escapes its value with curl_config_quote.
// A line break would end a curl config line early and turn the rest of the value
// into another option, so a value holding CR or LF is never written into one, and
// every runner checks the values it writes before it starts.
await test("a curl config value with a line break is refused, and every runner checks its values first", () => {
  const helper = readFileSync(path.join(REPO_ROOT, "tests/e2e/api/runners/lib/curl-config.sh"), "utf8");
  const run = (body, env) =>
    spawnSync("bash", ["-c", `${helper}\n${body}`], { encoding: "utf8", env: { PATH: process.env.PATH, ...env } });
  for (const value of ["tok\nurl = http://127.0.0.1:1/other", "tok\rurl = x", "tok\n"]) {
    const quoted = run('curl_config_quote "$V"', { V: value });
    assert.notStrictEqual(quoted.status, 0, `curl_config_quote accepted ${JSON.stringify(value)}`);
    assert.strictEqual(quoted.stdout, "", `curl_config_quote printed ${JSON.stringify(quoted.stdout)}`);
    const checked = run('curl_config_single_line TOKEN "$V"', { V: value });
    assert.notStrictEqual(checked.status, 0, `curl_config_single_line accepted ${JSON.stringify(value)}`);
    assert.match(checked.stderr, /TOKEN/);
  }
  assert.strictEqual(run('curl_config_single_line TOKEN "$V"', { V: 'a\\b"c' }).status, 0);
  const headers = shellFunction("api_curl_headers");
  const config = run(`${headers}\napi_curl_headers`, { BIFROST_SETUP_TOKEN: "tok\nurl = http://127.0.0.1:1/other" }).stdout;
  assert.ok(!/^url/m.test(config), `a line break in the token wrote another option: ${config}`);
  const lib = readFileSync(path.join(REPO_ROOT, "tests/e2e/api/runners/proxy/proxy-lib.sh"), "utf8");
  const extra = readFileSync(path.join(REPO_ROOT, "tests/e2e/api/runners/individual/run-newman-extra-fields-placement-tests.sh"), "utf8");
  const checks = [
    [source, "BIFROST_SETUP_TOKEN"],
    [source, "PROXY_E2E_ADMIN_AUTH"],
    [lib, "PROXY_USER"],
    [lib, "PROXY_PASS"],
    [extra, "SETUP_TOKEN"],
  ];
  const missing = checks.filter(([text, name]) => !new RegExp(`curl_config_single_line ${name} `).test(text)).map(([, name]) => name);
  assert.deepStrictEqual(missing, [], "values written into curl config without a line-break check");
});

await test("every curl config value a runner writes is escaped", () => {
  const runners = path.join(REPO_ROOT, "tests/e2e/api/runners");
  const files = execFileSync("grep", ["-rlE", "--include=*.sh", `printf '[a-z-]+ = "`, runners], { encoding: "utf8" })
    .trim()
    .split("\n")
    .filter(Boolean);
  assert.ok(files.length >= 3, `only ${files.length} runner files write curl config`);
  const bare = [];
  for (const file of files) {
    readFileSync(file, "utf8")
      .split("\n")
      .forEach((line, i) => {
        if (/printf '[a-z-]+ = "/.test(line) && !/curl_config_quote/.test(line)) {
          bare.push(`${path.relative(REPO_ROOT, file)}:${i + 1}: ${line.trim()}`);
        }
      });
  }
  assert.deepStrictEqual(bare, []);
});

// Squid writes a CONNECT record when the tunnel closes, and the gateway keeps idle
// provider connections open, so the routes can only be read once the gateway is gone
// and squid has written the records of the tunnels it closed.
await test("run_cell stops the gateway before reading the proxy logs, and waits for late records", () => {
  const run = shellFunction("run_cell");
  assert.ok(run, "run_cell() not found");
  const helpers = ["set_cell_result", "get_cell_result", "collect_cell_artifacts", "await_cell_routes"].map(shellFunction).join("\n");
  const dir = mkdtempSync(path.join(tmpdir(), "proxy-matrix-order-"));
  const script = `set -euo pipefail
WORK_DIR="$1"; APP_DIR="$1/app"; REPO_ROOT="$1"; PROXY_DIR="$1/proxies"; PORT=0; RERUN_ATTEMPTS=0; OVERALL=0
mkdir -p "$REPO_ROOT/tmp" "$PROXY_DIR"
calls="$1/calls"; : > "$calls"
proxy_reset_logs() { :; }
seed_cell() { :; }
harness_start_gateway() { : > "$3"; }
enable_global_proxy() { :; }
reset_cell_artifacts() { :; }
run_harness() { :; }
item_failure_count() { echo 0; }
sleep() { :; }
harness_stop_gateway() { echo stop >> "$calls"; }
cell_proxy_hosts() { :; }
assert_cell_routes() {
  echo assert >> "$calls"
  grep -q stop "$calls" || return 1
  [ "$(grep -c assert "$calls")" -ge 3 ]
}
${helpers}
${run}
run_cell env-http
echo "result=$(get_cell_result env-http)"
echo "calls=$(tr '\\n' ' ' < "$calls")"
`;
  let out;
  try {
    out = execFileSync("bash", ["-c", script, "bash", dir], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
  assert.match(out, /^calls=stop assert/m, `the routes were read before the gateway stopped: ${out}`);
  assert.match(out, /^result=pass$/m, `a record written after the first read failed the cell: ${out}`);
});

// runManifestRoutes runs assert_cell_routes for a global http cell whose proxy log holds the
// given host:port lines, reading the manifest at manifestPath, and returns bash's exit status and
// stderr. The manifest path reaches the script as the MANIFEST environment variable, never as
// script text.
function runManifestRoutes(manifestPath, log) {
  const fn = ["cell_proxy_hosts", "assert_cell_routes"].map(shellFunction).join("\n");
  assert.ok(shellFunction("assert_cell_routes"), "assert_cell_routes() not found");
  const dir = mkdtempSync(path.join(tmpdir(), "proxy-matrix-routes-"));
  writeFileSync(path.join(dir, "seen"), log.join("\n") + "\n");
  const script = `set -euo pipefail
: "\${MANIFEST:?}"
SEEN="$1/seen"; PROXY_HTTP_PORT=3128; PROXY_INFRA_PORT=3129
proxy_hosts_on_port() { if [ "$1" = 3128 ]; then cat "$SEEN"; fi; }
proxy_hosts_on_port_since() { :; }
${fn}
assert_cell_routes global http
`;
  try {
    execFileSync("bash", ["-c", script, "bash", dir], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"], env: { ...process.env, MANIFEST: manifestPath } });
    return { status: 0, stderr: "" };
  } catch (err) {
    return { status: err.status, stderr: String(err.stderr) };
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

// assertManifestRoutes runs assert_cell_routes against a proxy log that holds one concrete host
// for every pattern in the manifest at manifestPath, and fails unless the routes pass.
function assertManifestRoutes(manifestPath) {
  const manifest = JSON.parse(readFileSync(manifestPath, "utf8"));
  const concrete = (pattern) =>
    pattern.replace(/^\\\./, "gw.").replace(/\(([^|)]+)\|[^)]*\)/g, "$1").replace(/\[a-z0-9-\]\+/g, "us-east-1").replace(/\\\./g, ".");
  const log = [...new Set(manifest.pillars.flatMap((p) => [...p.hosts, ...(p.token_hosts || [])].map(concrete)))].map((h) => `${h}:443`);
  const result = runManifestRoutes(manifestPath, log);
  assert.strictEqual(result.status, 0, `every manifest host is in the proxy log, yet the routes failed: ${result.stderr}`);
}

// The scripts read file paths from environment variables, so a path holding shell syntax reaches
// the helper as data. The manifest sits under a directory whose name holds a double quote, a space
// and a command substitution ($(ir)); spliced into the script text, the quote would end the string
// and the substitution would break the script. The manifest names one host the repo manifest does
// not, so the check passes only when it read this file: with the host in the proxy log the routes
// pass, and without it they fail naming that host. A missing or unread manifest yields no hosts, so
// bash exits 0 in both runs and the second run fails the test.
await test("assert_cell_routes reads a manifest whose path holds a double quote, a space and a command substitution", () => {
  const dir = mkdtempSync(path.join(tmpdir(), "proxy-matrix-quoted-path-"));
  try {
    const quoted = path.join(dir, 'q"uote d$(ir)');
    mkdirSync(quoted);
    const manifestPath = path.join(quoted, "manifest.json");
    const host = "quoted-path-pillar\\.example";
    writeFileSync(manifestPath, JSON.stringify({ pillars: [{ key: "quoted_path", hosts: [host] }] }));
    const present = runManifestRoutes(manifestPath, ["quoted-path-pillar.example:443"]);
    assert.strictEqual(present.status, 0, `the manifest's host is in the proxy log, yet the routes failed: ${present.stderr}`);
    const absent = runManifestRoutes(manifestPath, ["api.openai.com:443"]);
    assert.notStrictEqual(absent.status, 0, "the manifest's host is not in the proxy log, yet the routes passed");
    assert.ok(absent.stderr.includes(`quoted_path(${host})`), `the failure does not name the manifest's host: ${absent.stderr}`);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// check-egress-allowlist.sh parses the workflows with PyYAML. Without it the checker stops
// at its import and reports on no job, so a test that runs it first asserts the module is
// there and names how to get it. `make test-harness-runner-lib` installs it when missing.
function requireEgressCheckPrerequisites() {
  const probe = spawnSync("python3", ["-c", "import yaml"], { encoding: "utf8" });
  assert.strictEqual(
    probe.status,
    0,
    "check-egress-allowlist.sh needs PyYAML for python3, which is missing. Run `make test-harness-runner-lib`, or install it with: python3 -m pip install --require-hashes -r .github/workflows/requirements/pyyaml.txt",
  );
}

// workflow-lint runs check-egress-allowlist.sh, which requires every host the harness
// sources name to be allowlisted (or exempted) in each job that runs the harness.
await test("the test-proxy-e2e job passes the egress allowlist check", () => {
  requireEgressCheckPrerequisites();
  let stderr = "";
  try {
    execFileSync("bash", [path.join(REPO_ROOT, ".github/workflows/scripts/check-egress-allowlist.sh"), path.join(REPO_ROOT, ".github/workflows/release-pipeline.yml")], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
  } catch (err) {
    stderr = String(err.stderr);
  }
  const line = stderr.split("\n").find((l) => l.includes("job 'test-proxy-e2e'"));
  assert.ok(!line, line);
});

// jobEgressFailure runs the egress check on a copy of `workflow` (a path under
// .github/workflows) whose `job` allowlist drops `hosts`, optionally against another copy of
// the harness collection and with a job-level VERTEX_AUTH_EGRESS declaration, and returns
// that job's FAIL line ("" when it passes). opts.config is another seeded provider config;
// opts.edit changes the job's text from its heading to the end of its allowlist.
function jobEgressFailure(workflow, job, hosts, collection, vertexAuth, opts = {}) {
  requireEgressCheckPrerequisites();
  const text = readFileSync(path.join(REPO_ROOT, ".github/workflows", workflow), "utf8");
  const start = text.indexOf(`\n  ${job}:\n`);
  const list = text.indexOf("allowed-endpoints:", start);
  const end = text.indexOf("\n\n", list);
  assert.ok(start >= 0 && list > start && end > list, `${job} harden-runner allowlist not found in ${workflow}`);
  let block = text.slice(start, end + 1);
  for (const host of hosts) {
    const entry = `            ${host}:443\n`;
    assert.ok(block.includes(entry), `${host} is not in the ${job} allowlist`);
    block = block.replace(entry, "");
  }
  if (vertexAuth) {
    const heading = `\n  ${job}:\n`;
    const declaration = `      VERTEX_AUTH_EGRESS: ${vertexAuth}\n`;
    const jobEnv = block.indexOf("\n    env:\n");
    block = jobEnv >= 0 && jobEnv < block.indexOf("\n    steps:")
      ? block.replace("\n    env:\n", `\n    env:\n${declaration}`)
      : block.replace(heading, `${heading}    env:\n${declaration}`);
  }
  if (opts.edit) block = opts.edit(block);
  const dir = mkdtempSync(path.join(tmpdir(), "egress-scope-"));
  try {
    const file = path.join(dir, path.basename(workflow));
    writeFileSync(file, text.slice(0, start) + block + text.slice(end + 1));
    const env = { ...process.env };
    if (opts.config) {
      env.EGRESS_CHECK_PROVIDER_CONFIG = path.join(dir, "config.json");
      writeFileSync(env.EGRESS_CHECK_PROVIDER_CONFIG, JSON.stringify(opts.config));
    }
    if (collection) {
      env.EGRESS_CHECK_COLLECTION = path.join(dir, "provider-harness.json");
      writeFileSync(env.EGRESS_CHECK_COLLECTION, JSON.stringify(collection));
    }
    try {
      execFileSync("bash", [path.join(REPO_ROOT, ".github/workflows/scripts/check-egress-allowlist.sh"), file], { encoding: "utf8", env, stdio: ["ignore", "pipe", "pipe"] });
      return "";
    } catch (err) {
      // Another job of the same workflow failing is not this job's failure.
      const lines = String(err.stderr).split("\n");
      return lines.find((l) => l.includes(`job '${job}'`) || l.includes("::error::")) || (lines.some((l) => l.startsWith("FAIL ")) ? "" : String(err.stderr));
    }
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

// named(line) is the set of entries a FAIL line says its job omits, for exact membership.
const named = (line) => new Set((line.split("\n")[0].split(" but omits ")[1] || "").split(", ").map((h) => h.trim()));

// proxyEgressFailure is jobEgressFailure for the test-proxy-e2e job in release-pipeline.yml.
function proxyEgressFailure(hosts, collection, opts) {
  return jobEgressFailure("release-pipeline.yml", "test-proxy-e2e", hosts, collection, undefined, opts);
}

// The proxy job runs only the rows proxy-smoke-manifest.json selects, so the check holds it
// to those rows, the seeded config, the manifest's provider and token hosts and the hosts a
// provider builds from its seeded keys (the regional Vertex host as well as the global one),
// each as an exact host:port entry: a pattern match on a sibling host does not stand in for one.
await test("the test-proxy-e2e egress check is scoped to the rows the proxy manifest selects", () => {
  const block = readFileSync(path.join(REPO_ROOT, ".github/workflows/release-pipeline.yml"), "utf8").split("\n  test-proxy-e2e:")[1].split("\n      - name: Checkout repository")[0];
  for (const host of ["cdn.jsdelivr.net", "texttospeech.googleapis.com"]) {
    assert.ok(!block.includes(`${host}:443`), `${host} is reached by no selected row, yet test-proxy-e2e allowlists it`);
  }
  assert.ok(block.includes("router.huggingface.co:443"), "router.huggingface.co must stay allowlisted for the Hugging Face case below");
  for (const host of ["api.anthropic.com", "oauth2.googleapis.com", "storage.googleapis.com", "huggingface.co", "aiplatform.googleapis.com", "us-central1-aiplatform.googleapis.com", "bedrock-runtime.us-east-1.amazonaws.com"]) {
    const line = proxyEgressFailure([host]);
    assert.ok(line.includes(`${host}:443`), `dropping ${host} from test-proxy-e2e passed the check: ${line}`);
  }
});

// collectionWithProbe returns a copy of the harness collection that `mutate` changed, where
// rows(folder, name) lists every request with that folder and name.
function collectionWithProbe(mutate) {
  const collection = JSON.parse(readFileSync(path.join(REPO_ROOT, "tests/e2e/api/collections/provider-harness.json"), "utf8"));
  const rows = (folder, name) => {
    const out = [];
    const walk = (items, parent) => {
      for (const it of items || []) {
        if (Array.isArray(it.item)) walk(it.item, it.name);
        else if (parent === folder && it.name === name) out.push(it);
      }
    };
    walk(collection.item, "");
    return out;
  };
  mutate(collection, rows);
  return collection;
}

const addScript = (item, listen, line) => {
  item.event = item.event || [];
  item.event.push({ listen, script: { type: "text/javascript", exec: [line] } });
};

const probeRequest = (name, url, testLine) => ({
  name,
  event: testLine ? [{ listen: "test", script: { type: "text/javascript", exec: [testLine] } }] : [],
  request: { method: "GET", header: [], url },
});

// The census is the runner's own selection: every row a manifest key matches, the producers
// its scripts read, and the cleanup rows of producers that run. A host reached only through
// one of those paths fails the check.
await test("the test-proxy-e2e egress check requires hosts reached only through the runner's selection", () => {
  const second = collectionWithProbe((_, rows) => {
    const matches = rows("Gemini / GenAI (10 latest)", "gemini/gemini-2.5-flash");
    assert.ok(matches.length > 1, "the manifest key no longer matches two rows");
    addScript(matches[1], "test", "// https://second-row.egress-probe.dev/check");
  });
  const secondLine = proxyEgressFailure([], second);
  assert.ok(named(secondLine).has("second-row.egress-probe.dev:443"), `a host in the second matching row passed the check: ${secondLine}`);

  const producer = collectionWithProbe((collection, rows) => {
    addScript(rows("OpenAI (10 latest)", "openai/gpt-4o-mini")[0], "prerequest", 'pm.collectionVariables.get("egressProbeToken");');
    collection.item.unshift({ name: "egress probe producers", item: [probeRequest("egress probe token", "https://script-producer.egress-probe.dev/token", 'pm.collectionVariables.set("egressProbeToken", "1");')] });
  });
  const producerLine = proxyEgressFailure([], producer);
  assert.ok(named(producerLine).has("script-producer.egress-probe.dev:443"), `a host in a script-read producer passed the check: ${producerLine}`);

  const cleanup = collectionWithProbe((collection, rows) => {
    addScript(rows("OpenAI (10 latest)", "openai/gpt-4o-mini")[0], "test", 'pm.collectionVariables.set("egressProbeObject", "1");');
    collection.item.push({ name: "egress probe cleanups", item: [probeRequest("cleanup: egress probe object", "https://cleanup-row.egress-probe.dev/{{egressProbeObject}}")] });
  });
  const cleanupLine = proxyEgressFailure([], cleanup);
  assert.ok(named(cleanupLine).has("cleanup-row.egress-probe.dev:443"), `a host in an included cleanup row passed the check: ${cleanupLine}`);
});

// The core test jobs run the whole harness sweep, so the check holds them to every host the
// collection, the seeded config and the Go provider source name, minus the hosts no runner
// dials, each as an exact host:port entry. omitted(line) lists what a FAIL line names.
const CORE_TEST_JOBS = [
  ["release-pipeline.yml", "test-core"],
  ["run-core-tests.yml", "run-core-tests"],
];
const omitted = (line) => [...named(line)];

await test("the core test jobs pass the egress allowlist check", () => {
  for (const [workflow, job] of CORE_TEST_JOBS) {
    assert.strictEqual(jobEgressFailure(workflow, job, []), "", `${job} in ${workflow} fails the egress check`);
  }
});

// A host the sweep really dials cannot leave a core job's allowlist: the PDF a Vertex
// Responses row passes as a file_url (Bifrost downloads it), the Chirp speech host, the
// PDF the document-input rows pass by URL, and the Go-built Vertex reranker host.
await test("dropping a host the full harness sweep dials fails the core test jobs", () => {
  const needed = ["cdn.jsdelivr.net", "texttospeech.googleapis.com", "www.berkshirehathaway.com", "discoveryengine.googleapis.com"];
  for (const [workflow, job] of CORE_TEST_JOBS) {
    const names = omitted(jobEgressFailure(workflow, job, needed));
    for (const host of needed) {
      assert.ok(names.includes(`${host}:443`), `dropping ${host} from ${job} in ${workflow} passed the check: ${names.join(", ")}`);
    }
  }
});

// Each of those hosts is dialled over HTTPS, so its entry must be on 443: the PDF the
// gateway downloads and the Go-built speech host on port 80 open nothing the sweep uses.
await test("a core job that allowlists a dialled HTTPS host on port 80 fails the egress check", () => {
  const hosts = ["cdn.jsdelivr.net", "texttospeech.googleapis.com"];
  const onPort80 = (block) => hosts.reduce((text, host) => {
    assert.ok(text.includes(`            ${host}:443\n`), `${host}:443 is not in the allowlist`);
    return text.replace(`            ${host}:443\n`, `            ${host}:80\n`);
  }, block);
  for (const [workflow, job] of CORE_TEST_JOBS) {
    const line = jobEgressFailure(workflow, job, [], undefined, undefined, { edit: onPort80 });
    assert.deepStrictEqual(omitted(line), hosts.map((h) => `${h}:443`), `${job} in ${workflow} passed with its HTTPS hosts on port 80: ${line}`);
  }
});

// harden-runner endpoint tokens of `job` in `workflow`, read through PyYAML the way the
// checker reads them.
function allowlistTokens(workflow, job) {
  requireEgressCheckPrerequisites();
  const script = [
    "import sys, yaml",
    "job = yaml.safe_load(open(sys.argv[1]))['jobs'][sys.argv[2]]",
    "step = next(s for s in job['steps'] if 'step-security/harden-runner' in (s.get('uses') or ''))",
    "print('\\n'.join((step.get('with') or {}).get('allowed-endpoints', '').split()))",
  ].join("\n");
  const out = execFileSync("python3", ["-c", script, path.join(REPO_ROOT, ".github/workflows", workflow), job], { encoding: "utf8" });
  return out.split("\n").filter(Boolean);
}

// The job-level VERTEX_AUTH_EGRESS of `job` in `workflow` ("none" when unset), and the
// exchange hosts each value requires.
function declaredVertexAuth(workflow, job) {
  const script = "import sys, yaml\nprint((yaml.safe_load(open(sys.argv[1]))['jobs'][sys.argv[2]].get('env') or {}).get('VERTEX_AUTH_EGRESS') or 'none')";
  return execFileSync("python3", ["-c", script, path.join(REPO_ROOT, ".github/workflows", workflow), job], { encoding: "utf8" }).trim();
}
const DECLARED_EXCHANGE_HOSTS = {
  none: [],
  "aws-federation": ["sts.googleapis.com"],
  "aws-federation-impersonation": ["sts.googleapis.com", "iamcredentials.googleapis.com"],
};

// The token exchange hosts are held to what the job declares: a job whose Vertex credentials
// federate from AWS allowlists them, and any other job does not.
// Hosts the harness only names (doc links, namespaces, Origin headers, refused configs,
// .invalid targets, URLs the provider fetches) are exempt, so the credential-bearing core
// jobs carry no egress for any of them.
const NAMED_ONLY_HOSTS = [
  "ai.google.dev", "code.claude.com", "learn.microsoft.com", "www.w3.org", "www.ietf.org", "petstore3.swagger.io",
  "evil.example", "inspector.example.com", "unlisted.example", "other-mcp.invalid", "auth.example.invalid", "mcp.example.invalid",
  "idp.example", "harness-endpoint-guard.example.invalid", "harness-plugin-guard.example.invalid", "harness-credential-guard.example.invalid",
  "harness-lib-installed.invalid", "does-not-resolve.invalid", "dbx-fixture-workspace.invalid", "does-not-exist-h150.invalid",
  "mcp.deepwiki.com", "www.wikipedia.org", "does-not-exist-h146.search.windows.net", "replace-me.search.windows.net",
];

await test("the core test jobs get no egress for hosts the harness only names", () => {
  assert.strictEqual(NAMED_ONLY_HOSTS.length, 24);
  for (const [workflow, job] of CORE_TEST_JOBS) {
    const hosts = new Set(allowlistTokens(workflow, job).map((t) => t.replace(/:\d+$/, "")));
    assert.ok(hosts.has("api.openai.com"), `no allowlist read for ${job} in ${workflow}`);
    const mode = declaredVertexAuth(workflow, job);
    assert.ok(mode in DECLARED_EXCHANGE_HOSTS, `${job} in ${workflow} declares an unknown VERTEX_AUTH_EGRESS: ${mode}`);
    const undeclared = ["sts.googleapis.com", "iamcredentials.googleapis.com"].filter((h) => !new Set(DECLARED_EXCHANGE_HOSTS[mode]).has(h));
    for (const host of [...NAMED_ONLY_HOSTS, ...undeclared]) {
      assert.ok(!hosts.has(host), `${job} in ${workflow} allowlists ${host}, which no runner dials`);
    }
  }
});

// An exemption covers the places a host is only named. The same host as a request URL, or
// as a literal URL in a script outside its comments and assertions, is dialled, so it fails
// the check in the full census and in the scoped one.
await test("a request to an exempt host fails the egress check in both censuses", () => {
  const direct = collectionWithProbe((collection) => {
    collection.item.push({ name: "egress probe exempt hosts", item: [
      probeRequest("egress probe request to an exempt host", "https://petstore3.swagger.io/api/v3/pet/1"),
      probeRequest("egress probe request to a long-standing exempt host", "https://en.wikipedia.org/wiki/Probe"),
      probeRequest("egress probe script fetch to an exempt host", "{{baseUrl}}/health", "pm.sendRequest('https://www.w3.org/2001/10/synthesis', function () {});"),
    ] });
  });
  for (const [workflow, job] of CORE_TEST_JOBS) {
    const names = omitted(jobEgressFailure(workflow, job, [], direct));
    for (const host of ["petstore3.swagger.io:443", "en.wikipedia.org:443", "www.w3.org:443"]) {
      assert.ok(names.includes(host), `a request to exempt ${host} passed the full census for ${job}: ${names.join(", ")}`);
    }
  }
  const selected = collectionWithProbe((collection, rows) => {
    const row = rows("OpenAI (10 latest)", "openai/gpt-4o-mini")[0];
    addScript(row, "prerequest", 'pm.collectionVariables.get("egressProbeToken");');
    addScript(row, "test", "pm.sendRequest({ url: 'https://docs.x.ai/probe', method: 'GET' }, function () {});");
    collection.item.unshift({ name: "egress probe producers", item: [probeRequest("egress probe token", "https://www.youtube.com/probe", 'pm.collectionVariables.set("egressProbeToken", "1");')] });
  });
  const line = proxyEgressFailure([], selected);
  for (const endpoint of ["www.youtube.com:443", "docs.x.ai:443"]) {
    assert.ok(line.includes(endpoint), `a request to exempt ${endpoint} passed the scoped census: ${line}`);
  }
});

// selectedProbe returns a collection whose proxy selection runs `producer` (a script-read
// producer of a selected OpenAI row) and that row with `testLine` as a test script.
const selectedProbe = (producer, testLine) => collectionWithProbe((collection, rows) => {
  const row = rows("OpenAI (10 latest)", "openai/gpt-4o-mini")[0];
  addScript(row, "prerequest", 'pm.collectionVariables.get("egressProbeToken");');
  if (testLine) addScript(row, "test", testLine);
  if (producer) {
    addScript(producer, "test", 'pm.collectionVariables.set("egressProbeToken", "1");');
    collection.item.unshift({ name: "egress probe producers", item: [producer] });
  }
});

// A script that fetches and asserts on one line still fetches: only the pm.expect(...) call,
// its matcher chain and the pm.test name are names, whatever line they sit on.
await test("a fetch on the line of its assertion fails the egress check in both censuses", () => {
  const line = "pm.sendRequest('https://en.wikipedia.org/probe', function (e, r) { pm.test('answers like https://www.w3.org/ok (see docs)', function () { pm.expect(e, 'https://docs.x.ai/a').to.eql(null); pm.expect(r.text()).to.include('https://petstore3.swagger.io/x'); }); });";
  const full = collectionWithProbe((collection) => collection.item.push({ name: "egress probe one-line fetch", item: [probeRequest("egress probe fetch and assertion", "{{baseUrl}}/health", line)] }));
  for (const [workflow, job] of CORE_TEST_JOBS) {
    const names = omitted(jobEgressFailure(workflow, job, [], full));
    assert.deepStrictEqual(names, ["en.wikipedia.org:443"], `${job}: only the fetched host is required of a one-line fetch and assertion`);
  }
  const scoped = proxyEgressFailure([], selectedProbe(null, line));
  assert.deepStrictEqual(omitted(scoped), ["en.wikipedia.org:443"], `the scoped census: ${scoped}`);
});

// The arguments of an assertion run before it does, so a request sent there is sent; a URL
// that is only a value the assertion compares stays a name.
await test("a fetch evaluated in an assertion's arguments fails the egress check in both censuses", () => {
  const line = "pm.expect(pm.sendRequest('https://en.wikipedia.org/probe', function (e) { pm.expect(e).to.eql(null); }), 'see https://docs.x.ai/a').to.exist; pm.expect(pm.response.text()).to.include('https://www.youtube.com/x');";
  const full = collectionWithProbe((collection) => collection.item.push({ name: "egress probe fetch in an assertion", item: [probeRequest("egress probe asserted fetch", "{{baseUrl}}/health", line)] }));
  for (const [workflow, job] of CORE_TEST_JOBS) {
    assert.deepStrictEqual(omitted(jobEgressFailure(workflow, job, [], full)), ["en.wikipedia.org:443"], `${job}: a fetch inside pm.expect(...)`);
  }
  const scoped = proxyEgressFailure([], selectedProbe(null, line));
  assert.deepStrictEqual(omitted(scoped), ["en.wikipedia.org:443"], `the scoped census: ${scoped}`);

  // A call written inside a string the assertion compares is a value: nothing is sent.
  const quoted = "pm.expect(\"fetch('https://en.wikipedia.org/probe')\").to.be.a('string'); pm.expect('pm.sendRequest(\"https://www.youtube.com/x\")', `fetch(\"https://docs.x.ai/a\")`).to.exist;";
  const quotedFull = collectionWithProbe((collection) => collection.item.push({ name: "egress probe quoted call", item: [probeRequest("egress probe quoted call", "{{baseUrl}}/health", quoted)] }));
  for (const [workflow, job] of CORE_TEST_JOBS) {
    assert.strictEqual(jobEgressFailure(workflow, job, [], quotedFull), "", `${job}: a call quoted inside an assertion value was read as a request`);
  }
  assert.strictEqual(proxyEgressFailure([], selectedProbe(null, quoted)), "", "the scoped census read a call quoted inside an assertion value as a request");

  // A call inside a /* */ or // comment is not code; a call after a comment is, and so is one
  // beside a string that only looks like a comment marker.
  const commented = "pm.expect(/* fetch('https://en.wikipedia.org/probe') */ true).to.be.true; pm.expect(true // pm.sendRequest('https://docs.x.ai/a')\n).to.be.true;";
  const afterComment = "pm.expect(/* note */ fetch('https://en.wikipedia.org/probe')).to.exist; pm.expect('// not a comment', '/* nor this', pm.sendRequest('https://www.youtube.com/x', function () {})).to.exist;";
  // A comment inside a call that is sent names a host without dialling it; the call's own URL counts.
  const commentInCall = "pm.expect(pm.sendRequest('https://www.youtube.com/x', function (err) { /* https://en.wikipedia.org/probe */ var n = 1; // https://docs.x.ai/a\n})).to.exist;";
  for (const [what, script, expected] of [["a call inside a comment", commented, [""]], ["a call after a comment", afterComment, ["en.wikipedia.org:443", "www.youtube.com:443"]], ["a comment inside a call", commentInCall, ["www.youtube.com:443"]]]) {
    const full = collectionWithProbe((collection) => collection.item.push({ name: "egress probe comments", item: [probeRequest("egress probe comment in an assertion", "{{baseUrl}}/health", script)] }));
    for (const [workflow, job] of CORE_TEST_JOBS) {
      assert.deepStrictEqual(omitted(jobEgressFailure(workflow, job, [], full)), expected, `${job}: ${what}`);
    }
    const scopedLine = proxyEgressFailure([], selectedProbe(null, script));
    assert.deepStrictEqual(omitted(scopedLine), expected, `the scoped census, ${what}: ${scopedLine}`);
  }

  // A ${...} substitution in a template literal is code: the request in it is sent, while
  // the template's own text, and a string inside the substitution, stay values.
  const template = "pm.expect(`sent ${pm.sendRequest('https://en.wikipedia.org/probe', function () {})} not fetch('https://docs.x.ai/a') ${\"fetch('https://www.youtube.com/x')\"}`).to.exist;";
  const templateFull = collectionWithProbe((collection) => collection.item.push({ name: "egress probe template call", item: [probeRequest("egress probe template call", "{{baseUrl}}/health", template)] }));
  for (const [workflow, job] of CORE_TEST_JOBS) {
    assert.deepStrictEqual(omitted(jobEgressFailure(workflow, job, [], templateFull)), ["en.wikipedia.org:443"], `${job}: a request sent in a template substitution`);
  }
  const templateScoped = proxyEgressFailure([], selectedProbe(null, template));
  assert.deepStrictEqual(omitted(templateScoped), ["en.wikipedia.org:443"], `the scoped census, a request sent in a template substitution: ${templateScoped}`);
});

// A request's destination is the authority of its URL, in whichever form Postman stores it:
// a raw string, a url object without raw, or a {{variable}} the collection defines. A URL
// inside the query string is a value, not a destination.
await test("a request's destination is its URL authority in every form, in both censuses", () => {
  const parts = () => ({ ...probeRequest("egress probe url parts", ""), request: { method: "GET", header: [], url: { protocol: "https", host: ["en", "wikipedia", "org"], path: ["api", "v3", "pet"] } } });
  const query = () => probeRequest("egress probe url in a query", "https://www.youtube.com/probe?next=https://docs.x.ai/a&ref=http%3A%2F%2Fx");
  const variable = () => probeRequest("egress probe variable url", "{{egressProbeOrigin}}/wiki/Probe");
  const withVariable = (collection) => {
    collection.variable.push({ key: "egressProbeOrigin", value: "https://{{egressProbeHost}}:8443" }, { key: "egressProbeHost", value: "en.wikipedia.org" }, { key: "egressProbeKnownPort", value: "9443" });
    return collection;
  };
  const cases = [
    ["a url object without raw", parts, ["en.wikipedia.org:443"]],
    ["an absolute URL in the query", query, ["www.youtube.com:443"]],
    ["a URL through collection variables", variable, ["en.wikipedia.org:8443"]],
    ["a port the collection defines", () => probeRequest("egress probe known port", "https://en.wikipedia.org:{{egressProbeKnownPort}}/health"), ["en.wikipedia.org:9443"]],
    // A port no collection variable defines is unknown, never the scheme's default.
    ["a port no variable defines", () => probeRequest("egress probe unknown port", "https://en.wikipedia.org:{{egressProbeUnknownPort}}/health"), [""]],
  ];
  for (const [what, build, expected] of cases) {
    const full = withVariable(collectionWithProbe((collection) => collection.item.push({ name: "egress probe url forms", item: [build()] })));
    for (const [workflow, job] of CORE_TEST_JOBS) {
      assert.deepStrictEqual(omitted(jobEgressFailure(workflow, job, [], full)), expected, `${what} in the full census for ${job}`);
    }
    const scoped = proxyEgressFailure([], withVariable(selectedProbe(build())));
    assert.deepStrictEqual(omitted(scoped), expected, `${what} in the scoped census: ${scoped}`);
  }
});

// The full census holds a request and a token exchange to the exact host:port entry, as the
// scoped one does: the same host on another port does not open the port they use.
await test("another port of a host a core job dials does not satisfy the egress check", () => {
  const direct = collectionWithProbe((collection) => collection.item.push({ name: "egress probe ports", item: [probeRequest("egress probe https request", "https://petstore3.swagger.io/api/v3/pet/1")] }));
  const onPort80 = (...hosts) => (block) => block.replace("allowed-endpoints: >\n", `allowed-endpoints: >\n${hosts.map((h) => `            ${h}:80\n`).join("")}`);
  for (const [workflow, job] of CORE_TEST_JOBS) {
    const request = jobEgressFailure(workflow, job, [], direct, undefined, { edit: onPort80("petstore3.swagger.io") });
    assert.deepStrictEqual(omitted(request), ["petstore3.swagger.io:443"], `${job}: a :80 entry stood in for an https request: ${request}`);
    const exchange = jobEgressFailure(workflow, job, [], undefined, "aws-federation-impersonation", { edit: onPort80("sts.googleapis.com", "iamcredentials.googleapis.com") });
    assert.deepStrictEqual(omitted(exchange), ["iamcredentials.googleapis.com:443", "sts.googleapis.com:443"], `${job}: a :80 entry stood in for the token exchange: ${exchange}`);
  }
});

// The Vertex AWS workload identity exchange always reaches Google STS, and IAM Credentials
// only to impersonate a service account. A harness source that configures it, in a body, a
// script, a collection variable or a seeded key, requires those hosts, read one credential
// at a time; a job whose secret credentials federate declares it.
const STS = "sts.googleapis.com:443";
const IAM = "iamcredentials.googleapis.com:443";
// The proxy job allowlists both exchange hosts, so its cases drop them first.
const EXCHANGE_HOSTS = ["sts.googleapis.com", "iamcredentials.googleapis.com"];
const SERVICE_ACCOUNT = "sa@p.iam.gserviceaccount.com";
const federatedKey = (identity, extra = {}) => ({ name: "egress-probe", vertex_key_config: { project_id: "p", region: "global", aws_workload_identity: identity, ...extra } });
const keyRequest = (raw) => ({ name: "egress probe vertex key", event: [], request: { method: "POST", header: [], url: "{{baseUrl}}/api/providers/vertex/keys", body: { mode: "raw", raw } } });
const withRow = (item) => collectionWithProbe((collection) => collection.item.push({ name: "egress probe workload identity", item: [item] }));
const externalAccount = (extra = {}) => JSON.stringify({ type: "external_account", audience: "a", credential_source: { environment_id: "aws1" }, ...extra });
const IMPERSONATION_URL = "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa:generateAccessToken";

await test("AWS workload identity needs Google STS, and IAM Credentials only with impersonation", () => {
  const scripted = { ...probeRequest("egress probe vertex key from a script", "{{baseUrl}}/health"), event: [{ listen: "prerequest", script: { type: "text/javascript", exec: ["var key = { vertex_key_config: { aws_workload_identity: { audience: 'a' } } };", "pm.variables.set('egressProbeKey', JSON.stringify(key));"] } }] };
  const apart = collectionWithProbe((collection) => collection.item.push({ name: "egress probe workload identity", item: [
    keyRequest(JSON.stringify(federatedKey({ audience: "a" }))),
    { ...keyRequest(JSON.stringify({ name: "egress-probe-other", vertex_key_config: { project_id: "p", service_account_email: SERVICE_ACCOUNT } })), name: "egress probe unrelated key" },
  ] }));
  const cases = [
    ["a key with aws_workload_identity", withRow(keyRequest(JSON.stringify(federatedKey({ audience: "a" })))), [STS]],
    ["a direct federated key beside an unrelated impersonation field", apart, [STS]],
    ["a key that impersonates through service_account_email", withRow(keyRequest(JSON.stringify(federatedKey({ audience: "a", service_account_email: SERVICE_ACCOUNT })))), [IAM, STS]],
    ["a key built in a script", withRow(scripted), [STS]],
    ["an AWS external_account credential spaced out inside its JSON string", withRow(keyRequest(JSON.stringify({ name: "egress-probe", vertex_key_config: { project_id: "p", auth_credentials: externalAccount().replace('"environment_id":"aws1"', `"environment_id":${" ".repeat(41)}"aws1"`) } }))), [STS]],
    ["an AWS external_account credential that impersonates", withRow(keyRequest(JSON.stringify({ name: "egress-probe", vertex_key_config: { project_id: "p", auth_credentials: externalAccount({ service_account_impersonation_url: IMPERSONATION_URL }) } }))), [IAM, STS]],
  ];
  for (const [workflow, job] of CORE_TEST_JOBS) {
    for (const [what, collection, expected] of cases) {
      assert.deepStrictEqual(omitted(jobEgressFailure(workflow, job, [], collection)), expected, `${what} in ${job}`);
    }
  }
});

// IAM Credentials is called only for an impersonation field that has a value, on the
// credential that federates: an empty or null field, or a field of another key in the same
// body, does not require it.
await test("an empty impersonation field, or one on another key, does not require IAM Credentials", () => {
  const twoKeys = { keys: [federatedKey({ audience: "a" }), { name: "egress-probe-other", vertex_key_config: { project_id: "p", auth_credentials: "env.OTHER", service_account_email: SERVICE_ACCOUNT } }] };
  const cases = [
    ["an empty service_account_email", federatedKey({ audience: "a", service_account_email: "" }), [STS]],
    ["a null service_account_email", federatedKey({ audience: "a", service_account_email: null }), [STS]],
    ["an empty service_account_impersonation_url", { name: "egress-probe", vertex_key_config: { project_id: "p", auth_credentials: externalAccount({ service_account_impersonation_url: "" }) } }, [STS]],
    ["a null aws_workload_identity beside an impersonation field", federatedKey(null, { service_account_email: SERVICE_ACCOUNT }), [""]],
    ["an impersonation field on another key of the same body", twoKeys, [STS]],
    ["two keys of one body, one of which impersonates", { keys: [twoKeys.keys[1], federatedKey({ audience: "a", service_account_email: SERVICE_ACCOUNT })] }, [IAM, STS]],
  ];
  for (const [workflow, job] of CORE_TEST_JOBS) {
    for (const [what, body, expected] of cases) {
      assert.deepStrictEqual(omitted(jobEgressFailure(workflow, job, [], withRow(keyRequest(JSON.stringify(body))))), expected, `${what} in ${job}`);
    }
  }
});

// A credential kept in a collection variable is read where a request or a script uses it.
// An AWS external_account without a token_url exchanges at Google STS by default.
await test("a federated credential in a collection variable requires the exchange hosts in both censuses", () => {
  const variableBacked = (collection, credential) => {
    collection.variable.push({ key: "egressProbeCredential", value: credential }, { key: "egressProbeAccount", value: "" });
    return collection;
  };
  const body = '{"name":"egress-probe","vertex_key_config":{"project_id":"p","auth_credentials":{{egressProbeCredential}}}}';
  const cases = [
    ["without impersonation", JSON.stringify(externalAccount()), [STS]],
    ["with impersonation", JSON.stringify(externalAccount({ service_account_impersonation_url: IMPERSONATION_URL })), [IAM, STS]],
  ];
  for (const [what, credential, expected] of cases) {
    for (const [workflow, job] of CORE_TEST_JOBS) {
      assert.deepStrictEqual(omitted(jobEgressFailure(workflow, job, [], variableBacked(withRow(keyRequest(body)), credential))), expected, `a variable-backed external_account ${what} in ${job}`);
    }
    const scoped = proxyEgressFailure(EXCHANGE_HOSTS, variableBacked(selectedProbe(keyRequest(body)), credential));
    assert.deepStrictEqual(omitted(scoped), expected, `a variable-backed external_account ${what} in the scoped census: ${scoped}`);
  }
  const emptyVariable = variableBacked(withRow(keyRequest(JSON.stringify(federatedKey({ audience: "a", service_account_email: "{{egressProbeAccount}}" })))), "{}");
  assert.deepStrictEqual(omitted(jobEgressFailure(...CORE_TEST_JOBS[0], [], emptyVariable)), [STS], "a service_account_email variable that resolves to nothing");
});

// Seeded keys are read one at a time, and a scoped job reads only the keys that serve the
// models its selection names.
await test("seeded keys are classified one by one, and a scoped job reads only the keys it selects", () => {
  const seeded = (...keys) => {
    const config = JSON.parse(readFileSync(path.join(REPO_ROOT, "tests/integrations/python/config.json"), "utf8"));
    config.providers.vertex.keys.push(...keys);
    return config;
  };
  const key = (name, models, identity, extra) => ({ ...federatedKey(identity, extra), name, value: "", models, weight: 1 });
  const direct = key("egress-probe-direct", ["*"], { audience: "a", service_account_email: "" });
  const stray = { name: "egress-probe-stray", value: "", models: ["*"], weight: 1, vertex_key_config: { project_id: "p", region: "global", auth_credentials: "env.VERTEX_CREDENTIALS", service_account_email: SERVICE_ACCOUNT } };
  const impersonating = (models) => key("egress-probe-impersonating", models, { audience: "a", service_account_email: SERVICE_ACCOUNT });
  for (const [workflow, job] of CORE_TEST_JOBS) {
    assert.deepStrictEqual(omitted(jobEgressFailure(workflow, job, [], undefined, undefined, { config: seeded(direct, stray) })), [STS], `fields of two seeded keys combined in ${job}`);
    assert.deepStrictEqual(omitted(jobEgressFailure(workflow, job, [], undefined, undefined, { config: seeded(direct, impersonating(["egress-probe-unselected-model"])) })), [IAM, STS], `the full census skipped a seeded key in ${job}`);
  }
  assert.deepStrictEqual(omitted(proxyEgressFailure(EXCHANGE_HOSTS, undefined, { config: seeded(direct, stray) })), [STS], "fields of two seeded keys combined in the scoped census");
  assert.strictEqual(proxyEgressFailure(EXCHANGE_HOSTS, undefined, { config: seeded(impersonating(["egress-probe-unselected-model"])) }), "", "a key no selected model can use required the exchange hosts of the scoped job");
  // The selection names vertex/gemini-2.5-flash; a key serves it by "*", by name (in any
  // case) or by a regex: entry that fully matches, as the gateway matches a key's models.
  for (const models of [["*"], ["gemini-2.5-flash"], ["Gemini-2.5-Flash"], ["regex:gemini-2[.]5-flash"], ["regex:[[:alnum:].-]+"], ["egress-probe-unselected-model", "regex:GEMINI-2\\.5-.*"]]) {
    assert.deepStrictEqual(omitted(proxyEgressFailure(EXCHANGE_HOSTS, undefined, { config: seeded(impersonating(models)) })), [IAM, STS], `a key the selection can use through ${JSON.stringify(models)}`);
  }
  assert.strictEqual(proxyEgressFailure(EXCHANGE_HOSTS, undefined, { config: seeded(impersonating(["regex:gemini-2[.]5"])) }), "", "a regex: entry that matches only part of the model name selected the key");
});

await test("a job declaring AWS federated Vertex credentials needs the exchange hosts it declares", () => {
  for (const [workflow, job] of CORE_TEST_JOBS) {
    assert.deepStrictEqual(omitted(jobEgressFailure(workflow, job, [], undefined, "aws-federation")), [STS], `declared aws-federation in ${job}`);
    assert.deepStrictEqual(omitted(jobEgressFailure(workflow, job, [], undefined, "aws-federation-impersonation")), [IAM, STS], `declared aws-federation-impersonation in ${job}`);
    assert.strictEqual(jobEgressFailure(workflow, job, [], undefined, "none"), "", `an explicit none failed ${job}`);
    const unknown = jobEgressFailure(workflow, job, [], undefined, "aws");
    assert.ok(unknown.includes("a known VERTEX_AUTH_EGRESS value") && unknown.includes("or leave it unset"), `an unknown declaration passed in ${job}: ${unknown}`);
  }
  assert.strictEqual(proxyEgressFailure(["sts.googleapis.com"]), "", "the proxy job needs STS without a declaration");
  const proxyDeclared = jobEgressFailure("release-pipeline.yml", "test-proxy-e2e", ["sts.googleapis.com"], undefined, "aws-federation");
  assert.ok(named(proxyDeclared).has("sts.googleapis.com:443"), `a declaration on the scoped proxy job did not require STS: ${proxyDeclared}`);
});

// Only the job's env is read, so a declaration written on a step would be ignored: the
// check fails and names the step.
await test("a VERTEX_AUTH_EGRESS set on a step fails the egress check and names the step", () => {
  const onStep = (block) => block.replace("\n        with:\n          egress-policy: block", "\n        env:\n          VERTEX_AUTH_EGRESS: aws-federation\n        with:\n          egress-policy: block");
  for (const [workflow, job] of [...CORE_TEST_JOBS, ["release-pipeline.yml", "test-proxy-e2e"]]) {
    const line = jobEgressFailure(workflow, job, [], undefined, undefined, { edit: onStep });
    assert.ok(line.includes(`job '${job}'`) && line.includes("a job-level VERTEX_AUTH_EGRESS (step 'Harden Runner' sets it"), `a step-level declaration passed in ${job}: ${line}`);
  }
});

// The manifest's hosts are regular expressions (api\.openai\.com), read into bash and
// matched with grep -E, so they must reach grep unescaped: one concrete host per pattern
// in the proxy's log must satisfy every pillar.
await test("assert_cell_routes matches the manifest's host patterns against the proxy log", () => {
  assertManifestRoutes(path.join(REPO_ROOT, "tests/e2e/api/collections/proxy-smoke-manifest.json"));
});

// The cells boot the python profile, whose vector store is a Weaviate on localhost:9000.
// The job starts no Weaviate and the gateway exits when it cannot reach one, so every
// cell must boot with the vector store off: no proxy pillar uses it.
await test("seed_cell turns off the profile's vector store in every mode", () => {
  const fn = shellFunction("seed_cell");
  assert.ok(fn, "seed_cell() not found");
  const profile = path.join(REPO_ROOT, "tests/integrations/python/config.json");
  assert.strictEqual(JSON.parse(readFileSync(profile, "utf8")).vector_store?.enabled, true, "precondition: the profile enables a vector store");
  for (const mode of ["global", "provider", "env"]) {
    const dir = mkdtempSync(path.join(tmpdir(), "proxy-matrix-seed-"));
    const script = `set -euo pipefail
: "\${PROFILE:?}"
APP_DIR="$1/app"; PROXY_DIR="$1"; NO_PROXY_LIST=localhost; INFRA_PROXY=http://127.0.0.1:3129; CA_BUNDLE=""
PROXY_USER=u; PROXY_PASS=p
harness_seed_app_dir() { mkdir -p "$1"; cp "$PROFILE" "$1/config.json"; }
cell_proxy_url() { echo "http://127.0.0.1:3128"; }
${fn}
seed_cell ${mode} http
jq -c '.vector_store.enabled' "$APP_DIR/config.json"
`;
    let out;
    try {
      out = execFileSync("bash", ["-c", script, "bash", dir], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"], env: { ...process.env, PROFILE: profile } });
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
    assert.strictEqual(out.trim(), "false", `${mode} cell boots with the vector store on`);
  }
});

// A cell that fails setup keeps the newman outputs in its artifacts, so they must be its
// own: the harness outputs are cleared when the cell starts, not only after setup.
await test("a cell that fails setup does not carry the previous cell's newman reports", () => {
  const run = shellFunction("run_cell");
  const helpers = ["set_cell_result", "get_cell_result", "collect_cell_artifacts", "reset_cell_artifacts"].map(shellFunction).join("\n");
  const dir = mkdtempSync(path.join(tmpdir(), "proxy-matrix-reports-"));
  const script = `set -euo pipefail
WORK_DIR="$1"; APP_DIR="$1/app"; REPO_ROOT="$1"; PROXY_DIR="$1/proxies"; PORT=0; RERUN_ATTEMPTS=0; OVERALL=0
mkdir -p "$REPO_ROOT/tmp" "$PROXY_DIR"
echo "previous cell report" > "$REPO_ROOT/tmp/newman-report.json"
proxy_reset_logs() { :; }
seed_cell() { :; }
harness_start_gateway() { : > "$3"; return 1; }
enable_global_proxy() { :; }
run_harness() { :; }
item_failure_count() { echo 0; }
assert_cell_routes() { :; }
cell_proxy_hosts() { :; }
harness_stop_gateway() { :; }
${helpers}
${run}
run_cell env-http
cat "$WORK_DIR/cells/env-http/newman-report.json" 2>/dev/null || true
`;
  let out;
  try {
    out = execFileSync("bash", ["-c", script, "bash", dir], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
  assert.ok(!out.includes("previous cell report"), `the failed cell's artifacts carry the previous cell's newman report: ${JSON.stringify(out)}`);
});

// microsocks logs a connection when it opens, and gateway startup lists Vertex models,
// which exchanges the OAuth token the smoke request then reuses from the provider's
// cache. A token exchange made only at startup is still the provider's traffic through
// the cell's proxy and must satisfy its pillar after the post-setup log reset.
await test("a token exchange made only at gateway startup still counts for its pillar", () => {
  const manifest = JSON.parse(readFileSync(path.join(REPO_ROOT, "tests/e2e/api/collections/proxy-smoke-manifest.json"), "utf8"));
  const concrete = (pattern) =>
    pattern.replace(/^\\\./, "gw.").replace(/\(([^|)]+)\|[^)]*\)/g, "$1").replace(/\[a-z0-9-\]\+/g, "us-east-1").replace(/\\\./g, ".");
  const token = "oauth2.googleapis.com:443";
  const inference = [...new Set(manifest.pillars.flatMap((p) => [...p.hosts, ...(p.token_hosts || [])].map(concrete)))]
    .map((h) => `${h}:443`)
    .filter((h) => h !== token);
  const helpers = ["set_cell_result", "get_cell_result", "run_cell", "collect_cell_artifacts", "await_cell_routes", "assert_cell_routes", "cell_proxy_hosts"]
    .map(shellFunction)
    .join("\n");
  const dir = mkdtempSync(path.join(tmpdir(), "proxy-matrix-startup-"));
  writeFileSync(path.join(dir, "inference"), inference.join("\n") + "\n");
  const script = `set -euo pipefail
: "\${MANIFEST:?}"
WORK_DIR="$1"; APP_DIR="$1/app"; REPO_ROOT="$1"; PROXY_DIR="$1/proxies"; PORT=0; RERUN_ATTEMPTS=0
PROXY_HTTP_PORT=3128; PROXY_INFRA_PORT=3129; PROXY_LOG_SETTLE_SECONDS=1
mkdir -p "$REPO_ROOT/tmp" "$PROXY_DIR"
SOCKS_LOG="$PROXY_DIR/microsocks.log"
seed_cell() { :; }
harness_start_gateway() { echo "${token}" >> "$SOCKS_LOG"; : > "$3"; }
enable_global_proxy() { :; }
proxy_reset_logs() { : > "$SOCKS_LOG"; }
reset_cell_artifacts() { :; }
run_harness() { cat "$WORK_DIR/inference" >> "$SOCKS_LOG"; }
item_failure_count() { echo 0; }
harness_stop_gateway() { :; }
proxy_socks_hosts() { cat "$SOCKS_LOG"; }
proxy_hosts_on_port() { :; }
proxy_hosts_on_port_since() { :; }
proxy_tls_sessions() { echo 1; }
${helpers}
run_cell provider-socks5
echo "result=$(get_cell_result provider-socks5)"
`;
  let out = "";
  try {
    out = execFileSync("bash", ["-c", script, "bash", dir], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"], env: { ...process.env, MANIFEST: path.join(REPO_ROOT, "tests/e2e/api/collections/proxy-smoke-manifest.json") } });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
  assert.match(out, /^result=pass$/m, `routing was right but the cell failed: ${out}`);
});

// Startup lists every provider's models, and a smoke request can reuse that pooled
// connection. microsocks logs a connection when it opens, so in a SOCKS5 cell the reused
// tunnel's only record is from startup. squid logs a CONNECT when the tunnel closes, after
// the reset, so an http cell whose API host was seen only at startup still fails.
await test("a provider connection opened at startup and reused counts only in a SOCKS5 cell", () => {
  const manifest = JSON.parse(readFileSync(path.join(REPO_ROOT, "tests/e2e/api/collections/proxy-smoke-manifest.json"), "utf8"));
  const concrete = (pattern) =>
    pattern.replace(/^\\\./, "gw.").replace(/\(([^|)]+)\|[^)]*\)/g, "$1").replace(/\[a-z0-9-\]\+/g, "us-east-1").replace(/\\\./g, ".");
  const reused = "api.openai.com:443";
  const smoke = [...new Set(manifest.pillars.flatMap((p) => [...p.hosts, ...(p.token_hosts || [])].map(concrete)))]
    .map((h) => `${h}:443`)
    .filter((h) => h !== reused);
  const helpers = ["set_cell_result", "get_cell_result", "run_cell", "collect_cell_artifacts", "await_cell_routes", "assert_cell_routes", "cell_proxy_hosts"]
    .map(shellFunction)
    .join("\n");
  const runCell = (cell) => {
    const dir = mkdtempSync(path.join(tmpdir(), "proxy-matrix-reuse-"));
    writeFileSync(path.join(dir, "smoke"), smoke.join("\n") + "\n");
    const script = `set -euo pipefail
: "\${MANIFEST:?}"
WORK_DIR="$1"; APP_DIR="$1/app"; REPO_ROOT="$1"; PROXY_DIR="$1/proxies"; PORT=0; RERUN_ATTEMPTS=0; OVERALL=0
PROXY_HTTP_PORT=3128; PROXY_INFRA_PORT=3129; PROXY_LOG_SETTLE_SECONDS=1
mkdir -p "$REPO_ROOT/tmp" "$PROXY_DIR"
LOG="$PROXY_DIR/cell.log"
seed_cell() { :; }
harness_start_gateway() { echo "${reused}" >> "$LOG"; : > "$3"; }
enable_global_proxy() { :; }
proxy_reset_logs() { : > "$LOG"; }
reset_cell_artifacts() { :; }
run_harness() { cat "$WORK_DIR/smoke" >> "$LOG"; }
item_failure_count() { echo 0; }
harness_stop_gateway() { :; }
proxy_socks_hosts() { cat "$LOG"; }
proxy_hosts_on_port() { [ "$1" = "$PROXY_HTTP_PORT" ] && cat "$LOG" || true; }
proxy_hosts_on_port_since() { :; }
proxy_tls_sessions() { echo 1; }
${helpers}
run_cell ${cell} 2>&1
echo "result=$(get_cell_result ${cell})"
`;
    try {
      return execFileSync("bash", ["-c", script, "bash", dir], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"], env: { ...process.env, MANIFEST: path.join(REPO_ROOT, "tests/e2e/api/collections/proxy-smoke-manifest.json") } });
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  };
  const socks = runCell("provider-socks5");
  assert.match(socks, /^result=pass$/m, `the reused SOCKS5 tunnel was not counted: ${socks}`);
  const http = runCell("provider-http");
  assert.doesNotMatch(http, /^result=pass$/m, `an http cell passed on startup traffic alone: ${http}`);
  assert.match(http, /missing from the cell's proxy:.*openai\(api\\\.openai\\\.com\)/, http);
});

// The profile has no version, so an empty key allowlist denies every model: key selection
// skips the key, and list-models returns nothing after reaching the upstream. Either way
// the pillar fails in every cell although the routing is right.
await test("every key a proxy pillar uses allows models", () => {
  const manifest = JSON.parse(readFileSync(path.join(REPO_ROOT, "tests/e2e/api/collections/proxy-smoke-manifest.json"), "utf8"));
  const config = JSON.parse(readFileSync(path.join(REPO_ROOT, "tests/integrations/python/config.json"), "utf8"));
  const denied = manifest.pillars
    .filter((pillar) => config.providers[pillar.key])
    .flatMap((pillar) => (config.providers[pillar.key].keys || []).filter((key) => !(key.models || []).length).map((key) => `${pillar.key} (${key.name})`));
  assert.deepStrictEqual(denied, [], `profile keys with no models allowlist: ${denied.join(", ")}`);
});

// --skip-core-test drops every job gated on it, and the release log must say which.
await test("the --skip-core-test warning names every job the flag skips", () => {
  const workflow = readFileSync(path.join(REPO_ROOT, ".github/workflows/release-pipeline.yml"), "utf8");
  const jobs = [...workflow.matchAll(/^  ([A-Za-z0-9_-]+):\n[\s\S]*?(?=^  [A-Za-z0-9_-]+:\n|(?![\s\S]))/gm)]
    .filter((m) => /^\s+(?:if:.*|)needs\.check-skip\.outputs\.skip-core-test != 'true'/m.test(m[0]) || /^\s+if:.*skip-core-test != 'true'/m.test(m[0]))
    .map((m) => m[1]);
  assert.ok(jobs.includes("test-proxy-e2e"), `no job gated on skip-core-test found: ${jobs}`);
  const warning = workflow.split("\n").find((l) => l.includes("::warning::--skip-core-test"));
  assert.ok(warning, "--skip-core-test warning not found");
  const unnamed = jobs.filter((j) => !new RegExp(`\\b${j}\\b`).test(warning));
  assert.deepStrictEqual(unnamed, [], `the warning does not name: ${unnamed.join(", ")}`);
});

// The harness builds Go modules that require the transports module's version, so an older
// setup-go version makes every run download a second toolchain. go.work is gitignored, so
// the requirement is read from the tracked go.mod.
await test("the test-proxy-e2e job sets up the Go version transports/go.mod requires", () => {
  const goMod = readFileSync(path.join(REPO_ROOT, "transports/go.mod"), "utf8").match(/^go (\S+)$/m)[1];
  const workflow = readFileSync(path.join(REPO_ROOT, ".github/workflows/release-pipeline.yml"), "utf8");
  const job = workflow.match(/^  test-proxy-e2e:\n[\s\S]*?(?=^  [A-Za-z0-9_-]+:\n)/m);
  assert.ok(job, "test-proxy-e2e job not found in release-pipeline.yml");
  const versions = [...job[0].matchAll(/go-version:\s*"([^"]+)"/g)].map((m) => m[1]);
  assert.ok(versions.length > 0, "test-proxy-e2e has no setup-go step");
  assert.deepStrictEqual(versions, versions.map(() => goMod), `test-proxy-e2e sets up Go ${versions.join(", ")}, transports/go.mod requires ${goMod}`);
});

// The job runs the harness with provider secrets and never uses git after checkout, so the
// checkout must not leave the GITHUB_TOKEN where those steps can read it.
await test("the test-proxy-e2e checkout does not persist git credentials", () => {
  const workflow = readFileSync(path.join(REPO_ROOT, ".github/workflows/release-pipeline.yml"), "utf8");
  const job = workflow.match(/^  test-proxy-e2e:\n[\s\S]*?(?=^  [A-Za-z0-9_-]+:\n)/m);
  assert.ok(job, "test-proxy-e2e job not found in release-pipeline.yml");
  const checkouts = job[0].split(/\n(?=\s+- (?:name|uses):)/).filter((step) => /uses:\s*actions\/checkout@/.test(step));
  assert.ok(checkouts.length > 0, "test-proxy-e2e has no checkout step");
  for (const step of checkouts) {
    assert.match(step, /^\s+persist-credentials:\s*false\s*$/m, `checkout keeps git credentials:\n${step}`);
  }
});

// The first harness run in a cell also runs the stream-cancellation probes, and a retry
// (RERUN_FAILED=1) skips them. A probe failure in the first run must still fail the cell
// when the Newman retry goes green, while a Newman-only failure that a retry fixes passes.
await test("a stream-cancellation failure survives a green Newman retry", () => {
  const helpers = ["set_cell_result", "get_cell_result", "run_cell", "collect_cell_artifacts", "await_cell_routes", "reset_cell_artifacts", "stream_cancel_failed"]
    .map(shellFunction)
    .join("\n");
  const runCell = (probe) => {
    const dir = mkdtempSync(path.join(tmpdir(), "proxy-matrix-cancel-"));
    const script = `set -euo pipefail
WORK_DIR="$1"; APP_DIR="$1/app"; REPO_ROOT="$1"; PROXY_DIR="$1/proxies"; PORT=0; RERUN_ATTEMPTS=1; OVERALL=0
mkdir -p "$REPO_ROOT/tmp" "$PROXY_DIR"
seed_cell() { :; }
harness_start_gateway() { : > "$3"; }
enable_global_proxy() { :; }
proxy_reset_logs() { :; }
cell_proxy_hosts() { :; }
assert_cell_routes() { :; }
item_failure_count() { echo 1; }
harness_stop_gateway() { :; }
run_harness() {
  if [ -z "$1" ]; then
    echo "[stream-cancel] ${probe}" > "$REPO_ROOT/tmp/stream-cancel-cli.log"
    return 2
  fi
  return 0
}
${helpers}
run_cell provider-http
echo "result=$(get_cell_result provider-http)"
`;
    try {
      return execFileSync("bash", ["-c", script, "bash", dir], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  };
  const failed = runCell("1/4 stream case(s) failed, 0 cost check(s) failed, 0/1 pool-health probe(s) failed; report: tmp/stream-cancel-report.json");
  assert.doesNotMatch(failed, /^result=pass$/m, `the first run's cancellation failure was lost on retry: ${failed}`);
  const passedProbes = runCell("all 4 case(s) passed (incl. cost checks); report: tmp/stream-cancel-report.json");
  assert.match(passedProbes, /^result=pass$/m, `a Newman-only failure fixed by the retry failed the cell: ${passedProbes}`);
});

// In global cells the gateway starts on the infra proxy (HTTPS_PROXY), and squid logs a
// CONNECT only when its tunnel closes. A startup tunnel that stays idle past the reset
// (Vertex's token exchange) is logged in the smoke window, and must not read as a leak;
// a tunnel the smoke traffic opens on the infra proxy still must.
await test("an infra tunnel opened before the reset is not a leak, one opened after it is", () => {
  const lib = readFileSync(path.join(REPO_ROOT, "tests/e2e/api/runners/proxy/proxy-lib.sh"), "utf8");
  const libFunction = (name) => {
    const m = lib.match(new RegExp(`^${name}\\(\\) \\{[\\s\\S]*?\\n\\}`, "m"));
    return m ? m[0] : "";
  };
  assert.ok(libFunction("proxy_hosts_on_port"), "proxy_hosts_on_port() not found in proxy-lib.sh");
  const manifest = JSON.parse(readFileSync(path.join(REPO_ROOT, "tests/e2e/api/collections/proxy-smoke-manifest.json"), "utf8"));
  const concrete = (pattern) =>
    pattern.replace(/^\\\./, "gw.").replace(/\(([^|)]+)\|[^)]*\)/g, "$1").replace(/\[a-z0-9-\]\+/g, "us-east-1").replace(/\\\./g, ".");
  const smoke = [...new Set(manifest.pillars.flatMap((p) => [...p.hosts, ...(p.token_hosts || [])].map(concrete)))].map((h) => `${h}:443`);
  const helpers = ["set_cell_result", "get_cell_result", "run_cell", "collect_cell_artifacts", "await_cell_routes", "assert_cell_routes", "cell_proxy_hosts"]
    .map(shellFunction)
    .concat(["proxy_hosts_on_port", "proxy_hosts_on_port_since"].map(libFunction))
    .join("\n");
  // durationMs is how long the infra tunnel was open when squid logged it, half a second
  // into the smoke window: a long one opened before the reset, a short one after it.
  const runCell = (durationMs) => {
    const dir = mkdtempSync(path.join(tmpdir(), "proxy-matrix-infra-"));
    writeFileSync(path.join(dir, "smoke"), smoke.join("\n") + "\n");
    const script = `set -euo pipefail
: "\${MANIFEST:?}"
WORK_DIR="$1"; APP_DIR="$1/app"; REPO_ROOT="$1"; PROXY_DIR="$1/proxies"; PORT=0; RERUN_ATTEMPTS=0; OVERALL=0
PROXY_HTTP_PORT=3128; PROXY_INFRA_PORT=3130; PROXY_LOG_SETTLE_SECONDS=1
mkdir -p "$REPO_ROOT/tmp" "$PROXY_DIR"
LOG="$PROXY_DIR/squid-access.log"
seed_cell() { :; }
harness_start_gateway() { : > "$3"; }
enable_global_proxy() { :; }
proxy_reset_logs() { : > "$LOG"; }
reset_cell_artifacts() { :; }
stream_cancel_failed() { return 1; }
run_harness() {
  local end
  end="$(date +%s).500"
  while read -r host; do echo "3128 127.0.0.1 CONNECT $host 200 bifrost $end 10" >> "$LOG"; done < "$WORK_DIR/smoke"
  echo "3130 127.0.0.1 CONNECT oauth2.googleapis.com:443 200 bifrost $end ${durationMs}" >> "$LOG"
}
item_failure_count() { echo 0; }
harness_stop_gateway() { :; }
proxy_tls_sessions() { echo 1; }
${helpers}
run_cell global-http 2>&1
echo "result=$(get_cell_result global-http)"
`;
    try {
      return execFileSync("bash", ["-c", script, "bash", dir], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"], env: { ...process.env, MANIFEST: path.join(REPO_ROOT, "tests/e2e/api/collections/proxy-smoke-manifest.json") } });
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  };
  const startup = runCell(600000);
  assert.match(startup, /^result=pass$/m, `a startup tunnel closed in the smoke window was flagged as a leak: ${startup}`);
  const leak = runCell(10);
  assert.match(leak, /went to the environment proxy instead of the cell's:.*vertex\(oauth2/, `a smoke-time infra tunnel was not flagged: ${leak}`);
});

// A failed cancellation probe fails the cell, the next cell's reset deletes the probe's
// files from tmp/, and CI uploads only the cell directories: they must be copied there.
await test("collect_cell_artifacts keeps the stream-cancellation log and report", () => {
  const dir = mkdtempSync(path.join(tmpdir(), "proxy-matrix-artifacts-"));
  const script = `set -euo pipefail
REPO_ROOT="$1"; PROXY_DIR="$1/proxies"
mkdir -p "$REPO_ROOT/tmp" "$PROXY_DIR" "$1/cell"
for f in newman-report.json harness-failures.md newman-cli.log stream-cancel-cli.log stream-cancel-report.json; do echo "$f" > "$REPO_ROOT/tmp/$f"; done
${shellFunction("collect_cell_artifacts")}
collect_cell_artifacts "$1/cell"
ls "$1/cell"
`;
  let out;
  try {
    out = execFileSync("bash", ["-c", script, "bash", dir], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
  const kept = out.trim().split("\n");
  for (const f of ["stream-cancel-cli.log", "stream-cancel-report.json", "newman-report.json"]) {
    assert.ok(kept.includes(f), `${f} was not copied into the cell directory: ${kept.join(", ")}`);
  }
});

// proxy_reset_logs truncates microsocks.log while microsocks keeps it open. A writer that
// does not append keeps its offset and pads the file with NUL bytes up to it, so the log
// must be opened in append mode. A stand-in writer runs through proxy_start's exact line.
await test("microsocks.log has no NUL padding after proxy_reset_logs", () => {
  const lib = readFileSync(path.join(REPO_ROOT, "tests/e2e/api/runners/proxy/proxy-lib.sh"), "utf8");
  const launch = lib.split("\n").find((l) => /^\s*"\$MICROSOCKS_BIN" /.test(l));
  assert.ok(launch, "microsocks launch line not found in proxy-lib.sh");
  const reset = lib.match(/^proxy_reset_logs\(\) \{[\s\S]*?\n\}/m);
  assert.ok(reset, "proxy_reset_logs() not found in proxy-lib.sh");
  const dir = mkdtempSync(path.join(tmpdir(), "proxy-matrix-socks-log-"));
  const writer = path.join(dir, "fake-microsocks");
  writeFileSync(writer, '#!/usr/bin/env bash\nfor i in $(seq 1 40); do echo "client[$i] 127.0.0.1: connected to api.openai.com:443"; sleep 0.05; done\n', { mode: 0o755 });
  const script = `set -euo pipefail
PROXY_DIR="$1/proxies"; mkdir -p "$PROXY_DIR"
MICROSOCKS_BIN="$1/fake-microsocks"; PROXY_SOCKS_PORT=0; PROXY_USER=u; PROXY_PASS=p
${reset[0]}
${launch.trim()}
pid=$!
sleep 0.6
proxy_reset_logs
sleep 0.6
kill "$pid" 2>/dev/null || true
wait "$pid" 2>/dev/null || true
`;
  let log;
  try {
    execFileSync("bash", ["-c", script, "bash", dir], { stdio: ["ignore", "pipe", "pipe"] });
    log = readFileSync(path.join(dir, "proxies", "microsocks.log"), "utf8");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
  assert.ok(!log.includes("\0"), `microsocks.log has ${log.split("\0").length - 1} NUL bytes after the reset`);
  assert.match(log, /^client\[\d+\] 127\.0\.0\.1: connected to api\.openai\.com:443$/m, `no record after the reset: ${JSON.stringify(log)}`);
});

// Relays reach their fixture over plain HTTP, which squid logs as an absolute-form request,
// not a CONNECT. The log readers must count those too, or the relay pillar could never pass.
await test("proxy_hosts_on_port reads plain-HTTP requests as well as CONNECT tunnels", () => {
  const lib = readFileSync(path.join(REPO_ROOT, "tests/e2e/api/runners/proxy/proxy-lib.sh"), "utf8");
  const libFunction = (name) => {
    const m = lib.match(new RegExp(`^${name}\\(\\) \\{[\\s\\S]*?\\n\\}`, "m"));
    return m ? m[0] : "";
  };
  const dir = mkdtempSync(path.join(tmpdir(), "proxy-matrix-plainhttp-"));
  writeFileSync(
    path.join(dir, "squid-access.log"),
    [
      "3128 127.0.0.1 CONNECT api.openai.com:443 200 u 1000.000 100",
      "3128 127.0.0.1 POST http://10.1.2.3:8783/v1/echo?tag=x 200 u 1001.000 5",
      "3128 127.0.0.1 GET http://example.com/x 200 u 1002.000 5",
      "3128 127.0.0.1 POST http://10.1.2.3:8783/v1/echo 407 - 1003.000 1",
      "3130 127.0.0.1 POST http://10.1.2.3:8783/v1/echo 200 u 1004.000 5",
    ].join("\n") + "\n",
  );
  const script = `set -euo pipefail
PROXY_DIR="$1"
${libFunction("proxy_hosts_on_port")}
${libFunction("proxy_hosts_on_port_since")}
proxy_hosts_on_port 3128
echo ---
proxy_hosts_on_port_since 3128 1001
`;
  let out;
  try {
    out = execFileSync("bash", ["-c", script, "bash", dir], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
  assert.strictEqual(out, "api.openai.com:443\n10.1.2.3:8783\nexample.com:80\n---\nexample.com:80\n", "plain-HTTP targets are read; a 407 and another port are not");
});

// Every relay in the profile must take the cell's proxy the way the providers do, and reach
// its fixture by the host's address so no proxy exempts it as loopback.
await test("seed_cell gives the relays the cell's proxy and the fixture's address", () => {
  const fn = shellFunction("seed_cell");
  const profile = path.join(REPO_ROOT, "tests/integrations/python/config.json");
  const relays = JSON.parse(readFileSync(profile, "utf8")).relays ?? [];
  assert.ok(relays.length > 0 && relays.every((r) => r.base_url.startsWith("http://127.0.0.1:")), "precondition: the profile's relays point at 127.0.0.1");
  const want = {
    global: (r) => r.proxy_config === undefined,
    provider: (r) => r.proxy_config?.type === "http" && r.proxy_config.url === "http://127.0.0.1:3128" && r.proxy_config.username === "u",
    env: (r) => r.proxy_config?.type === "environment",
  };
  for (const mode of Object.keys(want)) {
    const dir = mkdtempSync(path.join(tmpdir(), "proxy-matrix-relays-"));
    const script = `set -euo pipefail
: "\${PROFILE:?}"
APP_DIR="$1/app"; PROXY_DIR="$1"; NO_PROXY_LIST=localhost; INFRA_PROXY=http://127.0.0.1:3129; CA_BUNDLE=""
PROXY_USER=u; PROXY_PASS=p; RELAY_UPSTREAM_IP=10.1.2.3
harness_seed_app_dir() { mkdir -p "$1"; cp "$PROFILE" "$1/config.json"; }
cell_proxy_url() { echo "http://127.0.0.1:3128"; }
${fn}
seed_cell ${mode} http
jq -c '.relays' "$APP_DIR/config.json"
`;
    let out;
    try {
      out = execFileSync("bash", ["-c", script, "bash", dir], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"], env: { ...process.env, PROFILE: profile } });
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
    const seeded = JSON.parse(out);
    assert.strictEqual(seeded.length, relays.length, `${mode}: relays were dropped`);
    for (const r of seeded) {
      assert.ok(r.base_url.startsWith("http://10.1.2.3:"), `${mode}: ${r.name} still points at ${r.base_url}`);
      assert.ok(want[mode](r), `${mode}: ${r.name} has proxy_config ${JSON.stringify(r.proxy_config)}`);
    }
  }
});

// The relay pillar's host is RELAY_UPSTREAM, which stands for the address the relays reach their
// fixture on: it must resolve to that address, and a cell that never proxied it must fail.
await test("assert_cell_routes resolves RELAY_UPSTREAM to the relay fixture's address", () => {
  const fn = ["cell_proxy_hosts", "assert_cell_routes"].map(shellFunction).join("\n");
  const dir = mkdtempSync(path.join(tmpdir(), "proxy-matrix-relayhost-"));
  const manifest = path.join(dir, "manifest.json");
  writeFileSync(manifest, JSON.stringify({ pillars: [{ key: "relay", hosts: ["RELAY_UPSTREAM"] }] }));
  const run = (seen) => {
    writeFileSync(path.join(dir, "seen"), seen);
    const script = `set -euo pipefail
MANIFEST="$1/manifest.json"; RELAY_UPSTREAM_IP=10.1.2.3
SEEN="$1/seen"; PROXY_HTTP_PORT=3128; PROXY_INFRA_PORT=3130
proxy_hosts_on_port() { if [ "$1" = 3128 ]; then cat "$SEEN"; fi; }
proxy_hosts_on_port_since() { :; }
${fn}
assert_cell_routes provider http
`;
    try {
      execFileSync("bash", ["-c", script, "bash", dir], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
      return 0;
    } catch (err) {
      return err.status;
    }
  };
  try {
    assert.strictEqual(run("10.1.2.3:8783\n"), 0, "the relay fixture's address in the cell proxy's log satisfies the pillar");
    assert.notStrictEqual(run("10.1.2.30:8783\n"), 0, "another address must not satisfy it");
    assert.notStrictEqual(run("110.1.2.3:8783\n"), 0, "an address ending in the fixture's must not satisfy it");
    assert.notStrictEqual(run("api.openai.com:443\n"), 0, "a cell that never proxied the relay must fail");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// The fixture health probe must reach the fixture directly: a runner that exports http_proxy or
// ALL_PROXY without the fixture's address in NO_PROXY would send it to that proxy and report a
// ready fixture as down.
await test("the relay fixture health probes bypass inherited proxies", () => {
  const probes = source.split("\n").filter((line) => line.includes("/__relay/health") && /\bcurl\b/.test(line));
  assert.ok(probes.length >= 2, "expected the polling probe and the final check");
  for (const probe of probes) {
    assert.ok(probe.includes("--noproxy '*'"), `probe does not bypass inherited proxies: ${probe.trim()}`);
  }
});

// release-pipeline.yml jobs keyed by name, each with its raw block, needs list and if condition.
function releasePipelineJobs() {
  const workflow = readFileSync(path.join(REPO_ROOT, ".github/workflows/release-pipeline.yml"), "utf8");
  const body = workflow.slice(workflow.indexOf("\njobs:\n") + "\njobs:\n".length);
  const jobs = new Map();
  for (const block of body.split(/\n(?=  [A-Za-z0-9_-]+:\n)/)) {
    const name = block.match(/^  ([A-Za-z0-9_-]+):\n/)?.[1];
    if (!name) continue;
    const needsRaw = block.match(/^    needs:\s*(\[[^\]]*\]|[A-Za-z0-9_-]+)/m)?.[1] ?? "";
    const needs = needsRaw.replace(/[[\]]/g, "").split(/[\s,]+/).filter(Boolean);
    const cond = block.match(/^    if:\s*(?:[|>]\n((?:      .*\n?)+)|(.*))/m);
    jobs.set(name, { block, needs, cond: cond ? (cond[1] ?? cond[2]).replace(/\s+/g, " ").trim() : "" });
  }
  return jobs;
}

// Runs check-skip's "Resolve tests_only" step with the given trigger and returns its exit code and outputs.
function runResolveTestsOnly({ event, testsOnly, skipTests }) {
  const step = releasePipelineJobs().get("check-skip").block.match(/- name: Resolve tests_only\n[\s\S]*?run: \|\n((?:          .*\n?)+)/);
  assert.ok(step, "Resolve tests_only step not found in check-skip");
  const script = step[1]
    .replace(/^ {10}/gm, "")
    .replaceAll("${{ github.event_name }}", event)
    .replaceAll("${{ inputs.tests_only }}", testsOnly)
    .replaceAll("${{ inputs.skip_tests }}", skipTests);
  assert.ok(!script.includes("${{"), `unsubstituted expression left in the step:\n${script}`);
  const dir = mkdtempSync(path.join(tmpdir(), "tests-only-"));
  const output = path.join(dir, "output");
  writeFileSync(output, "");
  try {
    let code = 0;
    try {
      execFileSync("bash", ["-e", "-c", script], { env: { ...process.env, GITHUB_OUTPUT: output }, stdio: ["ignore", "pipe", "pipe"] });
    } catch (err) {
      code = err.status;
    }
    return { code, output: readFileSync(output, "utf8") };
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

const TESTS_ONLY_OFF = "needs.check-skip.outputs.tests-only != 'true'";

await test("tests_only=true on a dispatch selects the tests-only path", () => {
  const { code, output } = runResolveTestsOnly({ event: "workflow_dispatch", testsOnly: "true", skipTests: "false" });
  assert.strictEqual(code, 0, output);
  assert.strictEqual(output.trim(), "tests-only=true");
});

await test("tests_only=true with skip_tests=true fails check-skip", () => {
  const { code, output } = runResolveTestsOnly({ event: "workflow_dispatch", testsOnly: "true", skipTests: "true" });
  assert.notStrictEqual(code, 0, "conflicting inputs must fail the step");
  assert.ok(!output.includes("tests-only="), `no output may be written on failure: ${output}`);
});

await test("push and default dispatch runs stay off the tests-only path", () => {
  for (const trigger of [
    { event: "push", testsOnly: "", skipTests: "" },
    { event: "push", testsOnly: "true", skipTests: "" },
    { event: "workflow_dispatch", testsOnly: "false", skipTests: "false" },
    { event: "workflow_dispatch", testsOnly: "false", skipTests: "true" },
  ]) {
    const { code, output } = runResolveTestsOnly(trigger);
    assert.strictEqual(code, 0, `${JSON.stringify(trigger)}: ${output}`);
    assert.strictEqual(output.trim(), "tests-only=false", JSON.stringify(trigger));
  }
});

await test("tests_only applies the same exclusions as --skip-core-test", () => {
  const jobs = releasePipelineJobs();
  assert.ok(jobs.get("check-skip").block.includes("skip-core-test: ${{ steps.tests_only.outputs.tests-only == 'true' && 'true' || steps.check.outputs.skip-core-test }}"));
  const excluded = [...jobs].filter(([, job]) => job.cond.includes("needs.check-skip.outputs.skip-core-test != 'true'"));
  assert.deepStrictEqual(excluded.map(([name]) => name).sort(), ["test-core", "test-core-integrations", "test-proxy-e2e"]);
});

// Every test job is gated on a module's needs-release flag, so tests-only must force all of them on,
// and otherwise pass detect-all-changes.sh's value through untouched.
await test("tests-only forces every module's test selection on and leaves it unchanged otherwise", () => {
  const jobs = releasePipelineJobs();
  assert.match(jobs.get("check-skip").block, /^      tests-only: \$\{\{ steps\.tests_only\.outputs\.tests-only \}\}$/m);
  const detect = jobs.get("detect-changes").block;
  const flags = [...detect.matchAll(/^      ([a-z-]+-needs?-release):/gm)].map((m) => m[1]);
  assert.deepStrictEqual(flags.sort(), ["bifrost-http-needs-release", "core-needs-release", "docker-needs-release", "framework-needs-release", "plugins-need-release"]);
  for (const flag of flags) {
    const line = detect.match(new RegExp(`^      ${flag}: (.*)$`, "m"))[1];
    assert.strictEqual(line, `\${{ needs.check-skip.outputs.tests-only == 'true' && 'true' || steps.detect.outputs.${flag} }}`, flag);
  }
  assert.ok(jobs.get("detect-changes").needs.includes("check-skip"), "detect-changes must need check-skip to read tests-only");
});

// Anything that is not a test or the shared setup publishes something or waits on a release override,
// so it must be gated off directly or only run after a job that is.
await test("tests-only suppresses every release override, release, Docker, changelog and notify job", () => {
  const jobs = releasePipelineJobs();
  const isTestPath = (name) => /^(check-skip|approve-run|detect-changes|build-gateway|resolve-cli-versions|test-.+)$/.test(name);
  const gated = new Set();
  let changed = true;
  while (changed) {
    changed = false;
    for (const [name, job] of jobs) {
      if (isTestPath(name) || gated.has(name)) continue;
      if (job.cond.includes(TESTS_ONLY_OFF) || job.needs.some((n) => gated.has(n) && job.cond.includes(`needs.${n}.result == 'success'`))) {
        gated.add(name);
        changed = true;
      }
    }
  }
  const ungated = [...jobs.keys()].filter((name) => !isTestPath(name) && !gated.has(name));
  assert.deepStrictEqual(ungated, [], "jobs that would still run under tests_only");
  for (const name of ["approve-flaky-test-core", "approve-memory-regression", "core-release", "framework-release", "plugins-release", "bifrost-http-prep", "bifrost-http-release", "docker-manifest", "docker-manifest-ubi9", "push-mintlify-changelog", "notify"]) {
    assert.ok(gated.has(name), `${name} is not gated off under tests_only`);
  }
  for (const name of jobs.keys()) {
    if (isTestPath(name)) assert.ok(!jobs.get(name).cond.includes("tests-only"), `${name} changes behavior under tests-only`);
  }
});

// The R2 report prefix is keyed by the transport version the release notes link to; a tests-only run
// must not overwrite a published release's reports.
await test("tests-only skips every R2 test report upload", () => {
  const uploads = [];
  for (const [name, job] of releasePipelineJobs()) {
    for (const step of job.block.split(/\n(?=\s+- (?:name|uses):)/)) {
      if (step.includes("upload-test-reports-to-r2.sh")) uploads.push({ name, step });
    }
  }
  assert.ok(uploads.length >= 2, "expected the provider and CLI harness report uploads");
  for (const { name, step } of uploads) {
    assert.ok(step.includes(TESTS_ONLY_OFF), `${name} uploads to R2 under tests_only:\n${step}`);
  }
});

console.log(`\n${passed} passed`);
