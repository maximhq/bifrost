// Unit tests for the newman environment file helper. Run directly: `node newman-env.test.mjs`.
// No network, no Bifrost, no credentials: every value is a fake marker.
//
// Assumed interface of ./newman-env.mjs:
//   CREDENTIAL_VARS: object mapping each Postman variable name to the environment variable it is read from
//   writeNewmanEnvironment(dir, env = process.env) -> path of <dir>/newman-env.json, created exclusively, mode 0600
//   stripReportCredentials(reportPath, env = process.env) -> rewrites the newman JSON export in place
//   CLI: `node newman-env.mjs write <dir>` prints the path; `node newman-env.mjs strip <report>`.
import assert from "node:assert";
import { spawnSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const HERE = dirname(fileURLToPath(import.meta.url));
const HELPER = join(HERE, "newman-env.mjs");

let passed = 0;
let failed = 0;
let skipped = 0;
// A case throws Skip when a tool it needs is missing; it is counted as skipped,
// never as passed.
class Skip extends Error {}
async function test(name, fn) {
  try {
    await fn();
    passed++;
    console.log(`  ok - ${name}`);
  } catch (err) {
    if (err instanceof Skip) {
      skipped++;
      console.log(`  skip - ${name} (${err.message})`);
      return;
    }
    failed++;
    console.log(`  not ok - ${name}\n    ${String(err && err.message).split("\n").slice(0, process.env.FULL ? 400 : 1).join("\n    ")}`);
  }
}

const FAKE_ENV = {
  OPENAI_API_KEY: "fake-openai-marker-1001",
  ANTHROPIC_API_KEY: "fake-anthropic-marker-1002",
  GEMINI_API_KEY: "fake-gemini-marker-1003",
  CHATGPT_ACCESS_TOKEN: "fake-chatgpt-marker-1004",
  AWS_ACCESS_KEY_ID: "fake-aws-id-marker-1005",
  AWS_SECRET_ACCESS_KEY: "fake-aws-secret-marker-1006",
  VERTEX_ACCESS_TOKEN_VAL: "fake-vertex-marker-1007",
};
const MARKERS = Object.values(FAKE_ENV);

const mod = existsSync(HELPER) ? await import(HELPER) : null;

const scratch = () => mkdtempSync(join(tmpdir(), "newman-env-test-"));

// Removes a scratch path. A removal that fails is reported and the run goes on, so
// cleanup in a finally block never replaces the case's own result.
function removeQuietly(path) {
  try {
    rmSync(path, { recursive: true, force: true });
  } catch (err) {
    console.error(`  could not remove ${path}: ${err && err.message}`);
  }
}

// Throws Skip when a tool a case runs is missing; under CI, where the tools are
// installed, a missing one fails the case instead.
function requireTools(label, ...tools) {
  for (const tool of tools) {
    const probe = spawnSync("sh", ["-c", `command -v ${tool}`], { encoding: "utf8" });
    if (probe.status === 0) continue;
    if (process.env.CI) throw new Error(`${tool} is required in CI for ${label}`);
    throw new Skip(`${tool} not installed`);
  }
}

await test("the helper module exists", () => {
  assert.ok(mod, `missing ${HELPER}`);
});

await test("every credential the harness passes is read from the environment", () => {
  assert.ok(mod, "helper missing");
  const sources = Object.values(mod.CREDENTIAL_VARS);
  for (const name of Object.keys(FAKE_ENV)) {
    assert.ok(sources.includes(name), `CREDENTIAL_VARS does not read ${name}`);
  }
});

await test("the environment file holds the credentials under their Postman names", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const path = mod.writeNewmanEnvironment(dir, FAKE_ENV);
    const doc = JSON.parse(readFileSync(path, "utf8"));
    const byKey = Object.fromEntries((doc.values || []).map((v) => [v.key, v.value]));
    assert.strictEqual(byKey.openaiKey, FAKE_ENV.OPENAI_API_KEY);
    assert.strictEqual(byKey.anthropicKey, FAKE_ENV.ANTHROPIC_API_KEY);
    assert.strictEqual(byKey.genaiKey, FAKE_ENV.GEMINI_API_KEY);
    assert.strictEqual(byKey.bedrockDirectSecretAccessKey, FAKE_ENV.AWS_SECRET_ACCESS_KEY);
    assert.strictEqual(byKey.vertexAccessToken, FAKE_ENV.VERTEX_ACCESS_TOKEN_VAL);
  } finally {
    removeQuietly(dir);
  }
});

await test("an unset variable is left out rather than written empty", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const path = mod.writeNewmanEnvironment(dir, { OPENAI_API_KEY: "fake-only-one" });
    const keys = (JSON.parse(readFileSync(path, "utf8")).values || []).map((v) => v.key);
    assert.deepStrictEqual(keys, ["openaiKey"]);
  } finally {
    removeQuietly(dir);
  }
});

await test("the environment file is private (0600) even under a permissive umask", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  const old = process.umask(0o000);
  try {
    const path = mod.writeNewmanEnvironment(dir, FAKE_ENV);
    assert.strictEqual((statSync(path).mode & 0o777).toString(8), "600");
  } finally {
    process.umask(old);
    removeQuietly(dir);
  }
});

await test("an existing file at the target path is never overwritten", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const first = mod.writeNewmanEnvironment(dir, FAKE_ENV);
    writeFileSync(first, "planted");
    assert.throws(() => mod.writeNewmanEnvironment(dir, FAKE_ENV), /EEXIST|exist/i);
    assert.strictEqual(readFileSync(first, "utf8"), "planted");
  } finally {
    removeQuietly(dir);
  }
});

await test("the CLI prints the path and never the credentials", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const r = spawnSync(process.execPath, [HELPER, "write", dir], {
      env: { PATH: process.env.PATH, ...FAKE_ENV },
      encoding: "utf8",
    });
    assert.strictEqual(r.status, 0, r.stderr);
    const out = r.stdout + r.stderr;
    for (const m of MARKERS) assert.ok(!out.includes(m), `CLI output carries ${m}`);
    assert.ok(existsSync(r.stdout.trim()), `printed path does not exist: ${r.stdout}`);
  } finally {
    removeQuietly(dir);
  }
});

// Newman's JSON reporter copies the environment, globals and resolved request
// headers into its export, so the export is cleaned after each pass.
await test("an exported report holds no credential after stripping, and is private", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const report = join(dir, "report.json");
    writeFileSync(
      report,
      JSON.stringify({
        environment: { values: MARKERS.map((v, i) => ({ key: `k${i}`, value: v })) },
        globals: { values: [{ key: "g", value: FAKE_ENV.OPENAI_API_KEY }] },
        collection: { variable: [{ key: "openaiKey", value: FAKE_ENV.OPENAI_API_KEY }] },
        run: {
          executions: [
            {
              item: { name: "openai/chat" },
              request: {
                url: { raw: `https://gw/v1beta/models/x?key=${FAKE_ENV.GEMINI_API_KEY}` },
                header: [
                  { key: "Authorization", value: `Bearer ${FAKE_ENV.OPENAI_API_KEY}` },
                  { key: "Content-Type", value: "application/json" },
                ],
              },
              response: { code: 200, header: [{ key: "Content-Type", value: "application/json" }] },
              assertions: [{ assertion: "status is 200" }],
            },
          ],
        },
      }),
      { mode: 0o644 }
    );
    mod.stripReportCredentials(report, FAKE_ENV);
    const text = readFileSync(report, "utf8");
    for (const m of MARKERS) assert.ok(!text.includes(m), `report still carries ${m}`);
    assert.strictEqual((statSync(report).mode & 0o777).toString(8), "600");
    // Regression: the rest of the report stays usable for the viewer and the merge.
    const doc = JSON.parse(text);
    assert.strictEqual(doc.run.executions[0].item.name, "openai/chat");
    assert.strictEqual(doc.run.executions[0].response.code, 200);
    assert.strictEqual(doc.run.executions[0].request.header[1].value, "application/json");
    assert.strictEqual(doc.run.executions[0].assertions[0].assertion, "status is 200");
  } finally {
    removeQuietly(dir);
  }
});

// A caller's ENV_FILE is the base: its other keys stay, and a credential set in the
// environment replaces the same key, as --env-var replaced it before.
await test("a base environment keeps its other keys and a credential replaces its own", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const base = join(dir, "base.json");
    writeFileSync(base, JSON.stringify({ name: "mine", values: [
      { key: "bedrockModel", value: "model-x" },
      { key: "openaiKey", value: "stale-value-from-file" },
    ] }));
    const path = mod.writeNewmanEnvironment(dir, FAKE_ENV, { base, only: ["openaiKey"] });
    const doc = JSON.parse(readFileSync(path, "utf8"));
    const byKey = Object.fromEntries(doc.values.map((v) => [v.key, v.value]));
    assert.strictEqual(doc.name, "mine");
    assert.strictEqual(byKey.bedrockModel, "model-x");
    assert.strictEqual(byKey.openaiKey, FAKE_ENV.OPENAI_API_KEY);
    assert.ok(!("anthropicKey" in byKey), "--only keeps only the listed keys");
  } finally {
    removeQuietly(dir);
  }
});

// A runner whose collection names credentials differently passes its own mapping,
// and strip takes the same mapping.
await test("the CLI takes --var mappings for write and strip", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const env = { PATH: process.env.PATH, BIFROST_BEDROCK_SECRET_KEY: "fake-bedrock-secret-2001" };
    const w = spawnSync(process.execPath, [HELPER, "write", dir, "--file", "b.json", "--var", "bedrock_secret_key=BIFROST_BEDROCK_SECRET_KEY"], { env, encoding: "utf8" });
    assert.strictEqual(w.status, 0, w.stderr);
    const doc = JSON.parse(readFileSync(w.stdout.trim(), "utf8"));
    assert.deepStrictEqual(doc.values.map((v) => [v.key, v.value]), [["bedrock_secret_key", "fake-bedrock-secret-2001"]]);
    const report = join(dir, "r.html");
    writeFileSync(report, "<td>fake-bedrock-secret-2001</td>");
    const s = spawnSync(process.execPath, [HELPER, "strip", "--var", "bedrock_secret_key=BIFROST_BEDROCK_SECRET_KEY", report], { env, encoding: "utf8" });
    assert.strictEqual(s.status, 0, s.stderr);
    assert.ok(!readFileSync(report, "utf8").includes("fake-bedrock-secret-2001"));
  } finally {
    removeQuietly(dir);
  }
});

// Reports are stripped in chunks; a value that straddles a chunk edge is still found,
// in its raw, JSON-escaped and URL-encoded spellings.
await test("a credential across a chunk boundary and in escaped spellings is removed", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const secret = "fake/aws+secret=3001";
    const report = join(dir, "big.html");
    const pad = "x".repeat(8 * 1024 * 1024 - 7);
    writeFileSync(report, pad + secret + " " + JSON.stringify(secret).replace(/\//g, "\\/") + " " + encodeURIComponent(secret) + " tail");
    mod.stripReportCredentials(report, { AWS_SECRET_ACCESS_KEY: secret });
    const out = readFileSync(report, "utf8");
    assert.ok(!out.includes(secret), "raw value left");
    assert.ok(!out.includes(encodeURIComponent(secret)), "URL-encoded value left");
    assert.ok(!out.includes("fake\\/aws+secret=3001"), "slash-escaped value left");
    assert.ok(out.startsWith(pad) && out.endsWith(" tail"), "the rest of the file is kept");
  } finally {
    removeQuietly(dir);
  }
});

// The effective environment is the file newman got: a credential that came only
// from ENV_FILE, and a short one, are removed too; the environment and globals
// blocks of a JSON export go entirely.
await test("strip removes every value of the environment file and the environment blocks", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const base = join(dir, "base.json");
    writeFileSync(base, JSON.stringify({ values: [
      { key: "bedrockSessionKey", value: "base-only-secret-7001", type: "secret" },
      { key: "shortKey", value: "s3cr", type: "secret" },
      { key: "region", value: "us-east-1" },
    ] }));
    const envFile = mod.writeNewmanEnvironment(dir, { OPENAI_API_KEY: "fake-openai-7002" }, { base });
    const report = join(dir, "report.json");
    writeFileSync(report, JSON.stringify({
      environment: { values: [{ key: "region", value: "kept-only-in-env-block" }] },
      globals: { values: [{ key: "g", value: "kept-only-in-globals" }] },
      run: { executions: [{ item: { name: "x" }, request: { header: [
        { key: "x-session", value: "base-only-secret-7001" },
        { key: "x-short", value: "s3cr" },
        { key: "Authorization", value: "Bearer fake-openai-7002" },
      ] } }] },
    }));
    mod.stripReportCredentials(report, {}, undefined, envFile);
    const text = readFileSync(report, "utf8");
    for (const leaked of ["base-only-secret-7001", "s3cr", "fake-openai-7002", "kept-only-in-env-block", "kept-only-in-globals"]) {
      assert.ok(!text.includes(leaked), `report still carries ${leaked}`);
    }
    const doc = JSON.parse(text);
    assert.ok(!("environment" in doc) && !("globals" in doc), "the environment blocks were kept");
    assert.strictEqual(doc.run.executions[0].item.name, "x");
  } finally {
    removeQuietly(dir);
  }
});

// HTML exports escape = & " ' and the backtick, so a value holding them appears in
// its escaped spelling.
await test("strip removes the HTML-escaped spelling of a value", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const secret = "tok&en'x`y=end==";
    const escaped = "tok&amp;en&#x27;x&#x60;y&#x3D;end&#x3D;&#x3D;";
    const report = join(dir, "report.html");
    writeFileSync(report, `<td>${escaped}</td>`);
    mod.stripReportCredentials(report, { AWS_SECRET_ACCESS_KEY: secret });
    assert.ok(!readFileSync(report, "utf8").includes("tok&amp;en"), readFileSync(report, "utf8"));
  } finally {
    removeQuietly(dir);
  }
});

// A JSON export that cannot be read is not passed on as if it were clean.
await test("strip fails on a JSON export it cannot parse", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const report = join(dir, "report.json");
    writeFileSync(report, '{"environment": {"values": [');
    assert.throws(() => mod.stripReportCredentials(report, {}));
  } finally {
    removeQuietly(dir);
  }
});

// exec runs a command with the pairs it reads on stdin in a private environment
// file merged over the command's own -e file, so no value reaches any argv, and
// removes the file when the command ends.
await test("exec hands stdin pairs to the command through a private environment file", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const base = join(dir, "base.json");
    writeFileSync(base, JSON.stringify({ name: "b", values: [{ key: "base_url", value: "http://gw" }, { key: "setup_token", value: "old" }] }));
    const stub = join(dir, "stub.mjs");
    writeFileSync(stub, `import { readFileSync, writeFileSync } from "node:fs";
const args = process.argv.slice(2);
const i = args.indexOf("--environment");
writeFileSync(${JSON.stringify(join(dir, "seen.json"))}, JSON.stringify({ args, env: JSON.parse(readFileSync(args[i + 1], "utf8")), path: args[i + 1] }));
process.exit(7);
`);
    const r = spawnSync(process.execPath, [HELPER, "exec", "--", process.execPath, stub, "run", "c.json", "-e", base, "--env-var", "x=1"], {
      input: "setup_token=fake-setup-8001\0admin_password=fake-pass-8002\0",
      encoding: "utf8",
    });
    assert.strictEqual(r.status, 7, r.stderr);
    const seen = JSON.parse(readFileSync(join(dir, "seen.json"), "utf8"));
    const byKey = Object.fromEntries(seen.env.values.map((v) => [v.key, v.value]));
    assert.strictEqual(byKey.setup_token, "fake-setup-8001");
    assert.strictEqual(byKey.admin_password, "fake-pass-8002");
    assert.strictEqual(byKey.base_url, "http://gw");
    assert.ok(!seen.args.includes("-e") && !seen.args.includes(base), `the command still got its own -e: ${seen.args}`);
    assert.ok(seen.args.includes("--env-var") && seen.args.includes("x=1"), "other arguments were lost");
    assert.ok(!JSON.stringify(seen.args).includes("fake-"), "a value reached the command line");
    assert.ok(!existsSync(seen.path), "the environment file was left behind");
  } finally {
    removeQuietly(dir);
  }
});

// One rule for every runner script: no secret reaches any command line, newman's
// or another command's. A variable may appear in a --env-var value, a reporter
// option, a curl header or an env assignment only when it is on this list of
// values that are never secret; everything else goes through stdin (exec, curl -K).
const NON_SECRET_VARS = new Set([
  "base_url", "BASE_URL", "BIFROST_BASE_URL", "PORT", "port", "provider", "model", "chat_model",
  "responses_model", "text_completion_model", "embedding_model", "speech_model", "transcription_model",
  "image_model", "model_invoke", "REPORT_DIR", "report_dir", "report_prefix", "CHAOS_PORT", "CHAOS_DIR",
  "INPUT_PORT", "APPS_PORT", "WELLKNOWN_AS_PORT", "LLM_FIXTURE_PORT", "RECEIVER_PORT", "HARNESS_PORT",
  "FIXTURE_PORT", "FIXTURE_URL", "VLLM_FIXTURE_URL", "SILENT_UPSTREAM_URL", "WARP_MODEL",
  "WARP_EMBEDDING_MODEL", "WARP_NAMESPACE", "AWS_S3_BUCKET", "AWS_BEDROCK_ROLE_ARN",
  "BIFROST_BEDROCK_REGION", "PLUGIN_PATH_ABS", "enforce_flag", "admin_flag", "admin_exists",
  "admin_username", "ADMIN_USERNAME", "RUN_SEED", "store", "e2e_seed_prefix", "DB_CONFIG_PATH",
  "SCRIPT_DIR", "API_DIR", "REPO_ROOT", "WORK_DIR", "report_suffix",
]);

// variablesIn lists the shell variables a fragment expands ($X, ${X...}, $((X + 1))).
function variablesIn(fragment) {
  const names = [];
  for (const m of fragment.matchAll(/\$\{?([A-Za-z_][A-Za-z0-9_]*)/g)) names.push(m[1]);
  for (const m of fragment.matchAll(/\$\(\(([^)]*)\)\)/g)) {
    for (const n of m[1].matchAll(/[A-Za-z_][A-Za-z0-9_]*/g)) names.push(n[0]);
  }
  return names;
}

// shellFiles lists every .sh file below dir.
function shellFiles(dir) {
  return readdirSync(dir, { withFileTypes: true }).flatMap((e) =>
    e.isDirectory() ? shellFiles(join(dir, e.name)) : e.name.endsWith(".sh") ? [join(dir, e.name)] : []
  );
}

await test("no runner passes a secret on any command line", () => {
  const runners = join(HERE, "..");
  const offending = [];
  for (const f of shellFiles(runners)) {
    const rel = f.slice(runners.length + 1);
    readFileSync(f, "utf8").split("\n").forEach((line, i) => {
      if (/^\s*#/.test(line)) return;
      const places = [];
      for (const m of line.matchAll(/--env-var[ =]+("[^"]*"|\S+)/g)) places.push(m[1]);
      for (const m of line.matchAll(/--reporter-[a-z0-9-]+[ =]+("[^"]*"|\S+)/g)) places.push(m[1]);
      if (/\bcurl\b/.test(line) || /-H "/.test(line)) {
        for (const m of line.matchAll(/(?:-H|--header)[ =]+("[^"]*"|\S+)/g)) places.push(m[1]);
      }
      for (const m of line.matchAll(/\benv\s+((?:-\S+\s+)*(?:[A-Za-z_][A-Za-z0-9_]*=("[^"]*"|\S+)\s+)+)/g)) places.push(m[1]);
      if (/\benv\s+"\$\{[A-Za-z_]+\[@\]\}"/.test(line)) places.push("$ENV_ARRAY");
      const bad = places.flatMap(variablesIn).filter((v) => !NON_SECRET_VARS.has(v));
      if (bad.length) offending.push(`${rel}:${i + 1}: ${[...new Set(bad)].join(", ")}`);
    });
  }
  const readme = readFileSync(join(runners, "..", "README.md"), "utf8");
  readme.split("\n").forEach((line, i) => {
    for (const m of line.matchAll(/--env-var[ =]+("[^"]*"|\S+)/g)) {
      const bad = variablesIn(m[1]).filter((v) => !NON_SECRET_VARS.has(v));
      if (bad.length) offending.push(`README.md:${i + 1}: ${bad.join(", ")}`);
    }
  });
  assert.deepStrictEqual(offending, []);
});

// Names of shell variables that hold a credential, or a value built from one (a URL or
// a header carrying it). Counters, statuses, paths and file names that only share a
// word with one are not credentials.
const CREDENTIAL_NAME = /(pass(word|wd)?|token|secret|auth|dsn|api_?key|access_key|session|cred|infra_proxy)/i;
const NOT_A_CREDENTIAL = /(passed|count|exit|collection|_file|_dir|_path|_mode|_enabled|_rc|_pid|helper)$/i;

// Commands that only use a value inside the shell, so it never reaches another
// process's argument list.
const SHELL_ONLY = new Set(["printf", "echo", "[", "[[", "test", "local", "export", "readonly", "declare", "case", "return", ":"]);

// Words after which a new command starts.
const KEYWORDS = new Set(["if", "then", "elif", "else", "do", "while", "until", "!", "{", "}", "time"]);

// The one command that cannot take its credential any other way: microsocks reads
// its password only from -P. Its password is a random value made for each run.
const ARGV_ONLY = [{ file: "proxy/proxy-lib.sh", command: '"$MICROSOCKS_BIN"', variable: "PROXY_PASS" }];

/**
 * Lists where each credential variable is used in a shell script and which command
 * receives it. The scan follows quoting (nothing inside single quotes is expanded),
 * command separators, command substitutions and process substitutions (each a new
 * command), array assignments and heredoc bodies (stdin). For every expansion of a
 * credential variable it reports the receiving command: "" for the value of an
 * assignment or of a NAME=value prefix (an environment variable, not an argument),
 * "<<<" for a here-string, "array:NAME" for an array element, else the command word.
 * @param {string} text
 * @returns {{line: number, name: string, command: string}[]}
 */
function credentialUses(text) {
  const uses = [];
  const lines = text.split("\n");
  let heredoc = null;
  // A context is one command being read: {words, word, array, inAssignValue}.
  const newContext = (array = null) => ({ words: [], word: "", array });
  let stack = [newContext()];
  let quote = null; // "'" | '"'
  for (let n = 0; n < lines.length; n++) {
    let line = lines[n];
    if (heredoc) {
      if (line.replace(/^\t+/, "") === heredoc) heredoc = null;
      continue;
    }
    if (quote === null && /^\s*#/.test(line)) continue;
    const continued = /\\$/.test(line) && quote === null;
    if (continued) line = line.slice(0, -1);
    const pendingHeredoc = quote === null ? line.match(/<<-?\s*['"]?([A-Za-z_]+)['"]?/) : null;
    let i = 0;
    const ctx = () => stack[stack.length - 1];
    const endWord = () => {
      const c = ctx();
      if (c.word !== "") {
        c.words.push(c.word);
        if (KEYWORDS.has(c.word) && c.words.length === 1 + c.words.slice(0, -1).length) {
          // A keyword in command position starts a new command.
          const only = c.words.every((w) => KEYWORDS.has(w));
          if (only) c.words = [];
        }
      }
      c.word = "";
    };
    const receiver = () => {
      const c = ctx();
      if (c.word.startsWith("<<<")) return "<<<";
      if (c.array) return `array:${c.array}`;
      const words = [...c.words];
      const k = words.findIndex((w) => !/^[A-Za-z_][A-Za-z0-9_]*\+?=/.test(w));
      if (k === -1) return "";
      return words[k];
    };
    while (i < line.length) {
      const ch = line[i];
      if (quote === "'") {
        if (ch === "'") quote = null;
        ctx().word += ch;
        i++;
        continue;
      }
      if (quote === null && ch === "#" && (i === 0 || /\s/.test(line[i - 1]))) break;
      if (ch === "\\") {
        ctx().word += line.slice(i, i + 2);
        i += 2;
        continue;
      }
      if (ch === "$" && (line[i + 1] === "(" && line[i + 2] !== "(")) {
        ctx().word += "$(";
        stack.push(newContext());
        stack[stack.length - 1].quoteOuter = quote;
        quote = null;
        i += 2;
        continue;
      }
      if (quote === null && (ch === "<" || ch === ">") && line[i + 1] === "(") {
        ctx().word += ch + "(";
        stack.push(newContext());
        stack[stack.length - 1].quoteOuter = null;
        i += 2;
        continue;
      }
      if (ch === "$") {
        const m = line.slice(i).match(/^\$\{?([A-Za-z_][A-Za-z0-9_]*)/);
        if (m) {
          const name = m[1];
          if (CREDENTIAL_NAME.test(name) && !NOT_A_CREDENTIAL.test(name)) {
            uses.push({ line: n + 1, name, command: receiver() });
          }
          ctx().word += m[0];
          i += m[0].length;
          continue;
        }
      }
      if (quote === '"') {
        if (ch === '"') quote = null;
        ctx().word += ch;
        i++;
        continue;
      }
      // Unquoted.
      if (ch === "'" || ch === '"') {
        quote = ch;
        ctx().word += ch;
        i++;
        continue;
      }
      if (ch === "(") {
        const c = ctx();
        const arrayName = c.word.match(/^([A-Za-z_][A-Za-z0-9_]*)\+?=$/);
        if (arrayName) {
          c.word += "(";
          stack.push(newContext(arrayName[1]));
        } else {
          endWord();
          stack.push(newContext());
        }
        stack[stack.length - 1].quoteOuter = null;
        i++;
        continue;
      }
      if (ch === ")") {
        endWord();
        if (stack.length > 1) {
          const done = stack.pop();
          if (done.quoteOuter) quote = done.quoteOuter;
          ctx().word += ")";
        }
        i++;
        continue;
      }
      if (ch === "|" || ch === ";" || ch === "&") {
        endWord();
        if (!ctx().array) ctx().words = [];
        i += line[i + 1] === ch ? 2 : 1;
        continue;
      }
      if (/\s/.test(ch)) {
        endWord();
        i++;
        continue;
      }
      ctx().word += ch;
      i++;
    }
    if (!continued && quote === null) {
      endWord();
      // A newline ends every command still open except arrays and substitutions.
      const c = ctx();
      if (!c.array) c.words = [];
    } else if (!continued && quote !== null) {
      ctx().word += "\n";
    } else {
      endWord();
    }
    if (pendingHeredoc) heredoc = pendingHeredoc[1];
  }
  return uses;
}

await test("no runner passes a credential to any command", () => {
  const runners = join(HERE, "..");
  const offending = [];
  const files = shellFiles(runners);
  const defined = (text) => [...text.matchAll(/^\s*([A-Za-z_][A-Za-z0-9_]*)\(\)\s*\{/gm)].map((m) => m[1]);
  for (const f of files) {
    const rel = f.slice(runners.length + 1);
    const text = readFileSync(f, "utf8");
    // A shell function runs in the same shell, whether the file defines it or sources
    // the runner file that does.
    const functions = new Set();
    const seen = new Set();
    const collect = (body) => {
      defined(body).forEach((n) => functions.add(n));
      for (const m of body.matchAll(/^\s*(?:source|\.)\s+.*\/([A-Za-z0-9_.-]+\.sh)"?\s*$/gm)) {
        for (const g of files.filter((x) => x.endsWith(`/${m[1]}`) && !seen.has(x))) {
          seen.add(g);
          collect(readFileSync(g, "utf8"));
        }
      }
    };
    collect(text);
    for (const { line, name, command } of credentialUses(text)) {
      if (NON_SECRET_VARS.has(name)) continue;
      if (command === "" || command === "<<<") continue;
      if (/^array:[A-Za-z0-9_]*pairs$/.test(command)) continue;
      const bare = command.replace(/^"|"$/g, "");
      if (SHELL_ONLY.has(bare) || functions.has(bare)) continue;
      if (ARGV_ONLY.some((e) => e.file === rel && e.command === command && e.variable === name)) continue;
      offending.push(`${rel}:${line}: ${name} reaches ${command}`);
    }
    // A request body a runner builds can carry a credential, so it goes to curl on
    // stdin (--data @-), never as the option's value.
    text.split("\n").forEach((l, i) => {
      if (/^\s*#/.test(l)) return;
      if (/--data(?:-raw|-binary|-urlencode)?[ =]+"?\$/.test(l)) offending.push(`${rel}:${i + 1}: a request body built in the script reaches curl as an argument`);
    });
  }
  assert.deepStrictEqual([...new Set(offending)], []);
});

// The scanner itself: each way a credential reaches another process is reported,
// and each way that keeps it inside the shell or on stdin is not.
await test("the credential scan tells arguments from stdin and environment", () => {
  const uses = (s) => credentialUses(s).map((u) => `${u.name}>${u.command}`);
  assert.deepStrictEqual(uses('curl -x "http://u:$PASS@h" x'), ["PASS>curl"]);
  assert.deepStrictEqual(uses('jq --arg p "$PROXY_PASS" .'), ["PROXY_PASS>jq"]);
  assert.deepStrictEqual(uses('sg grp -c "curl -x http://$U:$PROXY_PASS@h"'), ["PROXY_PASS>sg"]);
  assert.deepStrictEqual(uses('h="$(openssl passwd -apr1 "$PROXY_PASS")"'), ["PROXY_PASS>openssl"]);
  assert.deepStrictEqual(uses('cmd+=(--env-var "t=$TOKEN")'), ["TOKEN>array:cmd"]);
  assert.deepStrictEqual(uses('run --x \\\n  "$TOKEN"'), ["TOKEN>run"]);
  assert.deepStrictEqual(uses('PGPASSWORD="$DB_PASS" psql -c x'), ["DB_PASS>"]);
  assert.deepStrictEqual(uses('h="$(openssl passwd -apr1 -stdin <<<"$PROXY_PASS")"'), ["PROXY_PASS><<<"]);
  assert.deepStrictEqual(uses("jq -n '{p: $ENV.PROXY_PASS}'"), []);
  assert.deepStrictEqual(uses('private_pairs+=("secret:t=$TOKEN")'), ["TOKEN>array:private_pairs"]);
  assert.deepStrictEqual(uses('X="${A_TOKEN:-${B_TOKEN:-d}}"'), ["A_TOKEN>", "B_TOKEN>"]);
  assert.deepStrictEqual(uses('cat > f <<EOF\n"password": "$PASS"\nEOF\ncurl "$TOKEN"'), ["TOKEN>curl"]);
  assert.deepStrictEqual(uses('if [ -n "$TOKEN" ]; then curl -H "a: $TOKEN"; fi'), ["TOKEN>[", "TOKEN>curl"]);
  assert.deepStrictEqual(uses('x < <(printf "t=%s" "$TOKEN")'), ["TOKEN>printf"]);
});

// The microsocks password is never one a caller passes in: it is made for each run.
await test("the argv-only proxy password is a fresh random value", () => {
  const lib = readFileSync(join(HERE, "..", "proxy", "proxy-lib.sh"), "utf8");
  assert.match(lib, /^PROXY_PASS="\$\(openssl rand -hex \d+\)"$/m);
  assert.ok(!/\$\{PROXY_PASS:-/.test(lib), "proxy-lib.sh takes the proxy password from the caller");
});

// Cleaning works on the parsed document: ordinary configuration stays readable,
// literals and keys keep their types, credentials of any length and type go from
// every string and from the byte arrays newman stores response bodies in.
await test("a cleaned report parses, keeps ordinary values and loses every credential", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const envFile = join(dir, "env.json");
    writeFileSync(envFile, JSON.stringify({ values: [
      { key: "base_url", value: "http://localhost:8080" },
      { key: "provider", value: "openai" },
      { key: "flag", value: "true" },
      { key: "port", value: 8080 },
      { key: "pin", value: "Q7", type: "secret" },
      { key: "adminPassword", value: "hunter2pass" },
      { key: "numericSecret", value: 4711, type: "secret" },
    ] }));
    const body = JSON.stringify({ echo: "hunter2pass", n: 4711 });
    const report = join(dir, "report.json");
    writeFileSync(report, JSON.stringify({
      environment: { values: [{ key: "flag", value: "true" }] },
      globals: { values: [] },
      run: { executions: [{
        passed: true,
        provider: "openai",
        pinNumber: 4711,
        request: { url: { raw: "http://localhost:8080/v1/chat?pin=Q7" }, header: [{ key: "x-pin", value: "Q7" }] },
        response: { code: 200, stream: { type: "Buffer", data: [...Buffer.from(body)] } },
      }] },
    }));
    mod.stripReportCredentials(report, {}, undefined, envFile);
    const doc = JSON.parse(readFileSync(report, "utf8"));
    const ex = doc.run.executions[0];
    assert.strictEqual(ex.passed, true, "a boolean literal changed");
    assert.strictEqual(ex.provider, "openai");
    assert.ok(ex.request.url.raw.startsWith("http://localhost:8080/v1/chat?pin="), ex.request.url.raw);
    assert.ok(!ex.request.url.raw.includes("Q7") && ex.request.header[0].value !== "Q7", "a two-character credential survived");
    assert.notStrictEqual(ex.pinNumber, 4711, "a numeric credential survived");
    assert.strictEqual(ex.response.code, 200);
    const decoded = Buffer.from(ex.response.stream.data).toString("utf8");
    assert.ok(!decoded.includes("hunter2pass") && !decoded.includes("4711"), `the decoded body still holds a credential: ${decoded}`);
    assert.ok(!("environment" in doc) && !("globals" in doc));
  } finally {
    removeQuietly(dir);
  }
});

// An export that cannot be cleaned in memory, or that is empty or missing, fails:
// nothing is passed on uncleaned.
await test("strip fails on an oversized, empty or missing export", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const big = join(dir, "big.json");
    writeFileSync(big, JSON.stringify({ run: { executions: [] }, pad: "x".repeat(64) }));
    const empty = join(dir, "empty.json");
    writeFileSync(empty, "");
    assert.throws(() => mod.stripReportCredentials(empty, {}), /empty/);
    assert.throws(() => mod.stripReportCredentials(join(dir, "missing.json"), {}), /missing|not found|no such/i);
  } finally {
    removeQuietly(dir);
  }
});

// exec stages every reporter export in its private directory, cleans it against
// the environment newman ran with, and publishes it 0600 in place of any older file.
await test("exec cleans the exports the command writes and publishes them private", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const finalReport = join(dir, "report.json");
    writeFileSync(finalReport, "old report", { mode: 0o644 });
    const stub = join(dir, "stub.mjs");
    writeFileSync(stub, `import { readFileSync, writeFileSync } from "node:fs";
const args = process.argv.slice(2);
const out = args[args.indexOf("--reporter-json-export") + 1];
const env = JSON.parse(readFileSync(args[args.indexOf("--environment") + 1], "utf8"));
writeFileSync(out, JSON.stringify({ environment: env, run: { executions: [{ request: { header: [{ key: "x-setup", value: "fake-setup-9001" }] } }] } }));
`);
    const r = spawnSync(process.execPath, [HELPER, "exec", "--", process.execPath, stub, "run", "c.json", "--reporter-json-export", finalReport], {
      input: "setup_token=fake-setup-9001\0",
      encoding: "utf8",
    });
    assert.strictEqual(r.status, 0, r.stderr);
    const text = readFileSync(finalReport, "utf8");
    assert.ok(!text.includes("fake-setup-9001"), `the published export holds the credential: ${text}`);
    assert.ok(!("environment" in JSON.parse(text)), "the published export holds the environment");
    assert.strictEqual((statSync(finalReport).mode & 0o777).toString(8), "600");

    const silent = join(dir, "silent.mjs");
    writeFileSync(silent, "process.exit(0);\n");
    const missing = spawnSync(process.execPath, [HELPER, "exec", "--", process.execPath, silent, "--reporter-json-export", join(dir, "never.json")], { input: "", encoding: "utf8" });
    assert.notStrictEqual(missing.status, 0, "a missing export passed");
  } finally {
    removeQuietly(dir);
  }
});

// Through a real runner entry point: the Bedrock runner, with a stub newman that
// copies the environment it was given into both exports, publishes reports that
// hold no credential, are 0600 and replace an older world-readable report.
await test("the Bedrock runner publishes cleaned private reports", () => {
  // The runner resolves its collection, environments and reports from the API
  // directory above its own, so a copy in a scratch tree runs with its own paths
  // and never touches the repository's reports or collections.
  const api = join(HERE, "..", "..");
  const dir = scratch();
  try {
    const tree = join(dir, "api");
    mkdirSync(join(tree, "runners", "individual"), { recursive: true });
    mkdirSync(join(tree, "runners", "lib"), { recursive: true });
    mkdirSync(join(tree, "collections"), { recursive: true });
    mkdirSync(join(tree, "provider_config"), { recursive: true });
    const runner = join(tree, "runners", "individual", "run-newman-bedrock-integration.sh");
    writeFileSync(runner, readFileSync(join(api, "runners", "individual", "run-newman-bedrock-integration.sh")));
    writeFileSync(join(tree, "runners", "lib", "newman-env.mjs"), readFileSync(HELPER));
    writeFileSync(join(tree, "collections", "bifrost-bedrock-integration.postman_collection.json"), JSON.stringify({ info: { name: "stub" }, item: [] }));
    writeFileSync(join(tree, "bifrost-v1.postman_environment.json"), readFileSync(join(api, "bifrost-v1.postman_environment.json")));
    const bedrockEnv = "bifrost-v1-bedrock.postman_environment.json";
    writeFileSync(join(tree, "provider_config", bedrockEnv), readFileSync(join(api, "provider_config", bedrockEnv)));
    const reportDir = join(tree, "newman-reports", "bedrock-integration");
    const finals = ["report_bedrock.json", "report_bedrock.html"].map((n) => join(reportDir, n));
    mkdirSync(reportDir, { recursive: true });
    writeFileSync(finals[0], "older report", { mode: 0o644 });
    const bin = join(dir, "bin");
    mkdirSync(bin);
    writeFileSync(join(bin, "newman"), `#!/usr/bin/env node
const { readFileSync, writeFileSync } = require("node:fs");
const args = process.argv.slice(2);
const at = (flag) => args[args.indexOf(flag) + 1];
const env = readFileSync(at("--environment"), "utf8");
writeFileSync(at("--reporter-json-export"), JSON.stringify({ environment: JSON.parse(env), run: { executions: [{ request: { header: [{ key: "x-amz", value: "fake-bedrock-9101" }] } }] } }));
writeFileSync(at("--reporter-html-export"), "<pre>" + env + "</pre>");
`, { mode: 0o755 });
    const r = spawnSync("bash", [runner, "--env", "bedrock", "--all-reports"], {
      env: { ...process.env, PATH: `${bin}:${process.env.PATH}`, BIFROST_BEDROCK_SECRET_KEY: "fake-bedrock-9101" },
      encoding: "utf8",
    });
    assert.strictEqual(r.status, 0, `the runner failed: ${r.stdout}${r.stderr}`);
    for (const f of finals) {
      assert.ok(existsSync(f), `${f} was not published: ${r.stdout}${r.stderr}`);
      assert.ok(!readFileSync(f, "utf8").includes("fake-bedrock-9101"), `${f} holds the credential`);
      assert.strictEqual((statSync(f).mode & 0o777).toString(8), "600", `${f} is not private`);
    }
    assert.ok(!("environment" in JSON.parse(readFileSync(finals[0], "utf8"))), "the JSON report holds the environment");
  } finally {
    removeQuietly(dir);
  }
});

// The extra-fields runner writes a temporary globals file; a run it stops early
// (a setup token with a line break, an unknown option, an environment it cannot
// find) removes that file before it exits. A setup token with a line break is
// refused before the file is created; the other two stop after it was created,
// for their own reason, and the file is gone when the runner exits.
await test("the extra-fields runner leaves no temporary file when it stops early", () => {
  // The runner stops before it writes the file when curl or jq is missing.
  requireTools("the extra-fields runner case", "curl", "jq", "mktemp");
  const realMktemp = spawnSync("sh", ["-c", "command -v mktemp"], { encoding: "utf8" }).stdout.trim();
  const api = join(HERE, "..", "..");
  const dir = scratch();
  try {
    const tree = join(dir, "api");
    mkdirSync(join(tree, "runners", "individual"), { recursive: true });
    mkdirSync(join(tree, "runners", "lib"), { recursive: true });
    mkdirSync(join(tree, "collections"), { recursive: true });
    const name = "run-newman-extra-fields-placement-tests.sh";
    const runner = join(tree, "runners", "individual", name);
    writeFileSync(runner, readFileSync(join(api, "runners", "individual", name)));
    writeFileSync(join(tree, "runners", "lib", "curl-config.sh"), readFileSync(join(api, "runners", "lib", "curl-config.sh")));
    writeFileSync(join(tree, "collections", "bifrost-v1-extra-fields-placement.postman_collection.json"), JSON.stringify({ item: [] }));
    writeFileSync(join(tree, "provider-capabilities.json"), "{}");
    const bin = join(dir, "bin");
    mkdirSync(bin);
    writeFileSync(join(bin, "newman"), "#!/bin/sh\nexit 0\n", { mode: 0o755 });
    // mktemp is wrapped so the case sees every temporary file the runner created.
    const created = join(dir, "created.log");
    writeFileSync(
      join(bin, "mktemp"),
      `#!/bin/sh\nf=$('${realMktemp}' "$@") || exit $?\nprintf '%s\\n' "$f" >> '${created}'\nprintf '%s\\n' "$f"\n`,
      { mode: 0o755 },
    );
    const tmp = join(dir, "tmp");
    mkdirSync(tmp);
    const cases = [
      ["a setup token with a line break", [], { BIFROST_E2E_SETUP_TOKEN: "tok\nurl = http://127.0.0.1:1/" }, "holds a line break", false],
      ["an unknown option", ["--no-such-option"], {}, "Unknown option: --no-such-option", true],
      ["an environment it cannot find", ["--env", "no-such-provider"], {}, "Could not find environment file for: no-such-provider", true],
    ];
    const problems = [];
    for (const [label, args, env, reason, createsFile] of cases) {
      writeFileSync(created, "");
      const r = spawnSync("bash", [runner, ...args], {
        env: { ...process.env, PATH: `${bin}:${process.env.PATH}`, TMPDIR: tmp, ...env },
        encoding: "utf8",
      });
      const output = `${r.stdout}${r.stderr}`;
      if (r.status === 0) problems.push(`${label}: the runner did not stop: ${output}`);
      if (!output.includes(reason)) problems.push(`${label}: the runner stopped for another reason: ${output}`);
      const made = readFileSync(created, "utf8").split("\n").filter(Boolean);
      if (createsFile && made.length === 0) problems.push(`${label}: the runner stopped before it created its temporary file`);
      if (!createsFile && made.length > 0) problems.push(`${label}: the runner created a temporary file before it refused the value: ${made.join(", ")}`);
      const left = made.filter((f) => existsSync(f));
      const files = readdirSync(tmp);
      if (left.length || files.length) problems.push(`${label}: left behind ${[...left, ...files].join(", ")}`);
      for (const f of files) removeQuietly(join(tmp, f));
    }
    assert.deepStrictEqual(problems, []);
  } finally {
    removeQuietly(dir);
  }
});

// A report too large to parse in memory is cleaned by streaming, with the same
// result as the in-memory path: valid JSON, environment and globals removed,
// credentials gone from strings, from byte-array bodies (the slimmed shape with its
// truncation flags included) and from numbers, ordinary values kept.
for (const [label, jsonLimit] of [["in memory", undefined], ["streamed", 64]]) {
  await test(`cleaning ${label} handles slimmed bodies and keeps the report readable`, () => {
    assert.ok(mod, "helper missing");
    const dir = scratch();
    try {
      const envFile = join(dir, "env.json");
      writeFileSync(envFile, JSON.stringify({ values: [
        { key: "base_url", value: "http://localhost:8080" },
        { key: "pin", value: "Q7", type: "secret" },
        { key: "apiToken", value: "tok-head-5501" },
        { key: "numericSecret", value: 4711, type: "secret" },
      ] }));
      const head = Buffer.from('{"echo":"tok-head-5501","pad":"');
      const tail = Buffer.from('","n":4711}');
      const report = join(dir, "report.json");
      writeFileSync(report, JSON.stringify({
        environment: { values: [{ key: "flag", value: "true" }] },
        globals: { values: [] },
        run: { executions: [{
          passed: true,
          pinNumber: 4711,
          request: { url: { raw: "http://localhost:8080/v1/chat?pin=Q7" }, header: [{ key: "x-pin", value: "Q7" }] },
          response: { code: 200, stream: { type: "Buffer", data: [...head, ...tail], truncated: true, truncatedMiddle: true } },
        }] },
      }));
      mod.stripReportCredentials(report, {}, undefined, envFile, { jsonLimit });
      const doc = JSON.parse(readFileSync(report, "utf8"));
      const ex = doc.run.executions[0];
      assert.strictEqual(ex.passed, true);
      assert.ok(ex.request.url.raw.startsWith("http://localhost:8080/v1/chat?pin="), ex.request.url.raw);
      assert.ok(!JSON.stringify(ex.request).includes("Q7"), "a two-character credential survived");
      assert.notStrictEqual(ex.pinNumber, 4711, "a numeric credential survived");
      assert.strictEqual(ex.response.stream.truncated, true, "the truncation flags were lost");
      const decoded = Buffer.from(ex.response.stream.data).toString("utf8");
      assert.ok(!decoded.includes("tok-head-5501") && !decoded.includes("4711"), `a slimmed body still holds a credential: ${decoded}`);
      assert.ok(!("environment" in doc) && !("globals" in doc));
    } finally {
      removeQuietly(dir);
    }
  });
}

// The streamed path produces exactly the document the in-memory path does.
await test("streamed and in-memory cleaning give the same document", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const envFile = join(dir, "env.json");
    writeFileSync(envFile, JSON.stringify({ values: [{ key: "k", value: "s3cr3t-val", type: "secret" }, { key: "n", value: 12, type: "secret" }] }));
    const doc = {
      globals: { values: [1] },
      run: { executions: [
        { name: "a \"quoted\" s3cr3t-val \u00e9", list: [1, 12, -3.5e2, true, null, "x"], nested: { environment: "kept below the top" },
          body: { type: "Buffer", data: [...Buffer.from("pre s3cr3t-val post é")] }, odd: { type: "Buffer", data: [1, 2, "three"] } },
      ] },
      environment: { values: [] },
      tail: [],
    };
    const a = join(dir, "a.json");
    const b = join(dir, "b.json");
    writeFileSync(a, JSON.stringify(doc, null, 2));
    writeFileSync(b, JSON.stringify(doc, null, 2));
    mod.stripReportCredentials(a, {}, undefined, envFile);
    mod.stripReportCredentials(b, {}, undefined, envFile, { jsonLimit: 8 });
    assert.deepStrictEqual(JSON.parse(readFileSync(b, "utf8")), JSON.parse(readFileSync(a, "utf8")));
    assert.ok(!readFileSync(b, "utf8").includes("s3cr3t-val"));
  } finally {
    removeQuietly(dir);
  }
});

// A body several cleaning windows long, with credentials straddling a window
// boundary, at the very end and as binary bytes around them, is cleaned the same
// way streamed and in memory, and every other byte is kept.
await test("a long body is cleaned across window boundaries, binary bytes kept", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const envFile = join(dir, "env.json");
    writeFileSync(envFile, JSON.stringify({ values: [{ key: "k", value: "boundary-secret-77", type: "secret" }] }));
    const window = 1024 * 1024;
    const body = Buffer.alloc(3 * window + 100, 0xff);
    body.write("boundary-secret-77", window - 5);
    body.write("boundary-secret-77", body.length - 18);
    const doc = { run: { body: { type: "Buffer", data: [...body], truncated: true } } };
    const a = join(dir, "a.json");
    const b = join(dir, "b.json");
    writeFileSync(a, JSON.stringify(doc));
    writeFileSync(b, JSON.stringify(doc));
    mod.stripReportCredentials(a, {}, undefined, envFile);
    mod.stripReportCredentials(b, {}, undefined, envFile, { jsonLimit: 1024 });
    const left = Buffer.from(JSON.parse(readFileSync(a, "utf8")).run.body.data);
    const right = Buffer.from(JSON.parse(readFileSync(b, "utf8")).run.body.data);
    assert.ok(left.equals(right), "streamed and in-memory bodies differ");
    assert.strictEqual(left.indexOf("boundary-secret-77"), -1);
    const marker = Buffer.from("[redacted-credential]");
    const expected = Buffer.concat([body.subarray(0, window - 5), marker, body.subarray(window + 13, body.length - 18), marker]);
    assert.ok(left.equals(expected), "bytes other than the credentials changed");
  } finally {
    removeQuietly(dir);
  }
});

// A report that went through the merge program's slimming (its long streams keep a
// head and a tail and gain truncation flags) is still cleaned: a credential in the
// retained head or tail of a body is removed.
await test("a report slimmed by the merge program is cleaned in its retained head and tail", () => {
  assert.ok(mod, "helper missing");
  requireTools("the slimming case", "jq");
  const dir = scratch();
  try {
    const envFile = join(dir, "env.json");
    writeFileSync(envFile, JSON.stringify({ values: [{ key: "k", value: "head-tail-secret-31", type: "secret" }] }));
    const body = Buffer.alloc(30000, 0x61);
    body.write("head-tail-secret-31", 10);
    body.write("head-tail-secret-31", body.length - 40);
    const report = join(dir, "report.json");
    writeFileSync(report, JSON.stringify({ run: { executions: [{ item: { name: "s" }, response: { code: 200, stream: { type: "Buffer", data: [...body] } } }] } }));
    const slim = spawnSync("jq", ["-c", "-s", "-f", join(HERE, "newman-merge.jq"), report], { encoding: "utf8", maxBuffer: 64 << 20 });
    assert.strictEqual(slim.status, 0, slim.stderr);
    writeFileSync(report, slim.stdout);
    const slimmed = JSON.parse(slim.stdout).run.executions[0].response.stream;
    assert.strictEqual(slimmed.truncated, true, "the merge program did not slim the stream");
    mod.stripReportCredentials(report, {}, undefined, envFile);
    const stream = JSON.parse(readFileSync(report, "utf8")).run.executions[0].response.stream;
    assert.strictEqual(Buffer.from(stream.data).indexOf("head-tail-secret-31"), -1, "a credential survived in a slimmed body");
    assert.strictEqual(stream.truncatedMiddle, true);
  } finally {
    removeQuietly(dir);
  }
});

// A value marked secret that is an object or an array is hidden wherever it was
// resolved: its serialized form and every string leaf.
await test("a structured secret is redacted in its serialized form and its leaves", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const envFile = join(dir, "env.json");
    const secret = { client: "client-id-7101", key: "client-key-7102" };
    writeFileSync(envFile, JSON.stringify({ values: [{ key: "serviceAccount", value: secret, type: "secret" }] }));
    const report = join(dir, "report.json");
    writeFileSync(report, JSON.stringify({ run: { executions: [{ request: { body: { raw: JSON.stringify(secret) }, header: [{ key: "x-c", value: "client-key-7102" }] } }] } }));
    mod.stripReportCredentials(report, {}, undefined, envFile);
    const text = readFileSync(report, "utf8");
    assert.ok(!text.includes("client-id-7101") && !text.includes("client-key-7102"), text);
  } finally {
    removeQuietly(dir);
  }
});

// exec stages an export given in the inline form too, and cleans a JSON reporter's
// export as JSON whatever its file name; pairs are secret only when the caller says
// so (or the name is a credential name), so an ordinary seed value stays readable.
await test("exec handles inline export options, cleans by reporter and keeps plain pairs", () => {
  assert.ok(mod, "helper missing");
  const dir = scratch();
  try {
    const finalReport = join(dir, "report.out");
    const stub = join(dir, "stub.mjs");
    writeFileSync(stub, `import { readFileSync, writeFileSync } from "node:fs";
const args = process.argv.slice(2);
// exec hands newman the separate form of the option, pointing at its staging path.
const out = args[args.indexOf("--reporter-json-export") + 1];
const env = JSON.parse(readFileSync(args[args.indexOf("--environment") + 1], "utf8"));
writeFileSync(out, JSON.stringify({ environment: env, run: { executions: [{ item: { name: "seed e2e-run-42" }, request: { header: [{ key: "x-s", value: "opaque-secret-9301" }] } }] } }));
`);
    const r = spawnSync(process.execPath, [HELPER, "exec", "--", process.execPath, stub, `--reporter-json-export=${finalReport}`], {
      input: "secret:x_opaque=opaque-secret-9301\0e2e_seed_prefix=e2e-run-42\0",
      encoding: "utf8",
    });
    assert.strictEqual(r.status, 0, r.stderr);
    const doc = JSON.parse(readFileSync(finalReport, "utf8"));
    assert.ok(!("environment" in doc), "an extensionless JSON export was not cleaned as JSON");
    const text = JSON.stringify(doc);
    assert.ok(!text.includes("opaque-secret-9301"), "a pair marked secret survived");
    assert.ok(text.includes("e2e-run-42"), "an ordinary seed value was redacted");
    assert.strictEqual((statSync(finalReport).mode & 0o777).toString(8), "600");
  } finally {
    removeQuietly(dir);
  }
});

// The harness recipe hands newman the file, so a credential never reaches argv,
// where any local user can read it from the process table.
await test("no newman invocation in the Makefile passes a credential with --env-var", () => {
  const makefile = readFileSync(join(HERE, "../../../../../Makefile"), "utf8");
  const credentialSources = [...Object.keys(FAKE_ENV), "AWS_SESSION_TOKEN", "AZURE_API_KEY"];
  const offending = makefile
    .split("\n")
    .map((line, i) => ({ line, n: i + 1 }))
    .filter(({ line }) => line.includes("--env-var") && credentialSources.some((v) => line.includes(`$$${v}`)));
  assert.deepStrictEqual(
    offending.map(({ n, line }) => `${n}: ${line.trim()}`),
    [],
    "credential passed on the newman command line"
  );
});

console.log(`\n${passed} passed, ${failed} failed, ${skipped} skipped`);
process.exitCode = failed ? 1 : 0;
