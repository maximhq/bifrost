#!/usr/bin/env node
// Hands provider credentials to newman through a private Postman environment
// file instead of `--env-var` arguments, which any local user can read from the
// process table, and removes those credentials from the reports newman exports.
//
//   node newman-env.mjs write <dir> [--file <name>] [--only <key,...>] [--base <environment.json>] [--var <key>=<ENV>]...
//       Writes <dir>/<name> (default newman-env.json) with mode 0600, refusing to
//       replace an existing file, and prints its path. Each credential is read from
//       the environment variable CREDENTIAL_VARS names; an unset or empty one is left
//       out. --only keeps the listed Postman keys. --base starts from the values of
//       another Postman environment file, and a credential replaces a base value
//       of the same key, the way `--env-var` overrides `--environment` in newman.
//       --var (repeatable) replaces CREDENTIAL_VARS with the listed mappings, for a
//       runner whose collection names its credentials differently.
//   node newman-env.mjs strip [--environment <env.json>] [--var <key>=<ENV>]... <file>...
//       Cleans each export in place and leaves it a fresh 0600 file. The
//       credentials are the values of the credential variables read from the
//       environment and every entry of the --environment file (the environment
//       newman ran with) that is typed secret or named like a credential, at any
//       length and of any type; ordinary configuration stays readable. A JSON
//       export is parsed: its environment and globals blocks are removed and the
//       credentials are replaced inside string values and inside the byte arrays
//       newman stores bodies in (slimmed bodies included), so the result always
//       parses; one larger than JSON_PARSE_LIMIT is cleaned the same way by
//       streaming. A JSON export that does not parse, an empty one and a missing
//       one fail. Other exports (HTML) have every spelling of each credential (raw,
//       JSON-escaped, slash-escaped, URL-encoded, HTML-escaped) replaced on bytes.
//   node newman-env.mjs exec -- <command> <args>...
//       Reads NUL-separated [secret:]KEY=VALUE pairs from stdin (a pair is a
//       credential when marked secret: or when its name is a credential name;
//       others are ordinary values and stay readable), writes them into a private
//       environment file (0600, in a fresh 0700 directory) merged over the
//       command's own -e/--environment file (a pair replaces the same key, as
//       --env-var does), runs the command with that file in place of its own, and
//       removes the file when the command ends, a signal included. Every
//       --reporter-*-export path (separate or "=path") is written by the command
//       into the same private directory, cleaned as strip does (as JSON for the
//       json reporter, on bytes for the others) and
//       published at the requested path as a fresh 0600 file; an export that is
//       missing or cannot be cleaned is not published and makes the exit status
//       non-zero. Otherwise exits with the command's status. No value ever reaches
//       a command line.

import { spawn } from "node:child_process";
import { closeSync, existsSync, mkdtempSync, openSync, readFileSync, readSync, renameSync, rmSync, statSync, writeSync, chmodSync, constants } from "node:fs";
import { tmpdir } from "node:os";
import { StringDecoder } from "node:string_decoder";
import { basename, dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

/** Postman variable name -> environment variable it is read from. */
export const CREDENTIAL_VARS = Object.freeze({
  openaiKey: "OPENAI_API_KEY",
  chatgptAccessToken: "CHATGPT_ACCESS_TOKEN",
  anthropicKey: "ANTHROPIC_API_KEY",
  genaiKey: "GEMINI_API_KEY",
  bedrockDirectAccessKeyId: "AWS_ACCESS_KEY_ID",
  bedrockDirectSecretAccessKey: "AWS_SECRET_ACCESS_KEY",
  vertexAccessToken: "VERTEX_ACCESS_TOKEN_VAL",
});

/** JSON exports up to this size are parsed in memory; larger ones are cleaned by streaming. */
const JSON_PARSE_LIMIT = 32 * 1024 * 1024;
/** Key names that hold a credential, whatever their type in the environment file. */
const CREDENTIAL_KEY = /(key|token|secret|password|passwd|credential|auth|session)/i;
const REDACTED = "[redacted-credential]";
const CHUNK = 8 * 1024 * 1024;

/**
 * Builds the Postman environment values for the credentials set in env.
 * @param {Record<string, string|undefined>} env
 * @param {string[]|undefined} only Postman keys to keep; all when undefined.
 * @returns {{key: string, value: string, type: string, enabled: boolean}[]}
 */
export function credentialValues(env = process.env, only, vars = CREDENTIAL_VARS) {
  const keep = only ? new Set(only) : null;
  const out = [];
  for (const [key, source] of Object.entries(vars)) {
    if (keep && !keep.has(key)) continue;
    const value = env[source];
    if (typeof value !== "string" || value === "") continue;
    out.push({ key, value, type: "secret", enabled: true });
  }
  return out;
}

/**
 * Writes the environment file inside dir, created exclusively with mode 0600.
 * @param {string} dir directory to write into (the caller makes it private)
 * @param {Record<string, string|undefined>} env source of the credential values
 * @param {{file?: string, only?: string[], base?: string, vars?: Record<string, string>}} [opts]
 * @returns {string} path of the written file
 */
export function writeNewmanEnvironment(dir, env = process.env, opts = {}) {
  const file = opts.file || "newman-env.json";
  if (basename(file) !== file) throw new Error(`--file must be a plain file name: ${file}`);
  const creds = credentialValues(env, opts.only, opts.vars || CREDENTIAL_VARS);
  let values = creds;
  let name = "bifrost-harness";
  if (opts.base) {
    const base = JSON.parse(readFileSync(opts.base, "utf8"));
    if (typeof base.name === "string") name = base.name;
    const credKeys = new Set(creds.map((c) => c.key));
    const kept = (Array.isArray(base.values) ? base.values : []).filter((v) => v && !credKeys.has(v.key));
    values = [...kept, ...creds];
  }
  const path = join(dir, file);
  const fd = openSync(path, constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL, 0o600);
  try {
    // The mode passed to open is reduced by the umask; set it explicitly.
    chmodSync(path, 0o600);
    writeSync(fd, JSON.stringify({ name, values }));
  } finally {
    closeSync(fd);
  }
  return path;
}

/**
 * Lists the credentials to hide, as strings: values of CREDENTIAL_VARS read from
 * env, every entry of the environment file at envFile that is typed secret or
 * named like a credential, and every value in extra. Any length, any type.
 * @param {Record<string, string|undefined>} env
 * @param {Record<string, string>} vars Postman key -> environment variable
 * @param {string|undefined} envFile path of the Postman environment file newman used
 * @param {unknown[]} extra values the caller passed as credentials
 * @returns {string[]} longest first, so a value never leaves part of a longer one
 */
function credentialsToHide(env, vars, envFile, extra = []) {
  const values = new Set();
  // A structured value is hidden in its serialized form and in every leaf.
  const add = (v) => {
    if (v === undefined || v === null) return;
    if (typeof v === "object") {
      values.add(JSON.stringify(v));
      for (const leaf of Array.isArray(v) ? v : Object.values(v)) add(leaf);
      return;
    }
    const text = String(v);
    if (text !== "") values.add(text);
  };
  for (const source of Object.values(vars)) add(env[source]);
  if (envFile) {
    const doc = JSON.parse(readFileSync(envFile, "utf8"));
    for (const entry of Array.isArray(doc.values) ? doc.values : []) {
      if (!entry) continue;
      if (entry.type === "secret" || CREDENTIAL_KEY.test(String(entry.key || ""))) add(entry.value);
    }
  }
  for (const v of extra) add(v);
  return [...values].sort((a, b) => b.length - a.length);
}

/**
 * Escapes text the way an HTML report template escapes an expression.
 * @param {string} text
 * @returns {string}
 */
function htmlEscape(text) {
  const map = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#x27;", "`": "&#x60;", "=": "&#x3D;" };
  return text.replace(/[&<>"'`=]/g, (c) => map[c]);
}

/**
 * Replaces every credential in a decoded string, raw or URL-encoded.
 * @param {string} text
 * @param {string[]} secrets longest first
 * @returns {string}
 */
function cleanString(text, secrets) {
  let out = text;
  for (const secret of secrets) {
    for (const spelling of new Set([secret, encodeURIComponent(secret)])) {
      if (out.includes(spelling)) out = out.split(spelling).join(REDACTED);
    }
  }
  return out;
}

/** The marker as bytes, for byte-array bodies. */
const REDACTED_BYTES = Buffer.from(REDACTED, "utf8");

/** Byte-array bodies are cleaned in windows of this many bytes. */
const BYTE_WINDOW = 1024 * 1024;

/**
 * Returns the byte spellings of each credential searched for in a body: its UTF-8
 * bytes and the UTF-8 bytes of its URL-encoded form.
 * @param {string[]} secrets
 * @returns {Buffer[]}
 */
function byteNeedles(secrets) {
  const out = [];
  for (const secret of secrets) {
    for (const spelling of new Set([secret, encodeURIComponent(secret)])) out.push(Buffer.from(spelling, "utf8"));
  }
  return out.filter((b) => b.length > 0);
}

/**
 * ByteCleaner replaces every credential spelling in a stream of body bytes with the
 * marker, leftmost match first and the longest spelling at a position, without
 * decoding the bytes, so a binary body keeps every byte that is not a credential.
 * It holds at most BYTE_WINDOW bytes plus one spelling's length, whatever the body
 * size, and gives the same result whether the body arrives in one piece or many.
 */
class ByteCleaner {
  /**
   * @param {Buffer[]} needles
   * @param {(bytes: Buffer) => void} emit receives the cleaned bytes in order
   */
  constructor(needles, emit) {
    this.needles = needles;
    this.maxLen = needles.reduce((m, n) => Math.max(m, n.length), 0);
    this.emit = emit;
    this.buf = Buffer.allocUnsafe(BYTE_WINDOW + this.maxLen);
    this.len = 0;
    this.changed = false;
  }

  /**
   * Adds one byte.
   * @param {number} byte
   */
  push(byte) {
    this.buf[this.len++] = byte;
    if (this.len === this.buf.length) this.drain(false);
  }

  /** Cleans and emits everything still held. */
  end() {
    this.drain(true);
  }

  /**
   * Emits the held bytes with credentials replaced, keeping back the last
   * maxLen - 1 bytes (where a spelling may still be completed) unless final.
   * @param {boolean} final
   */
  drain(final) {
    const data = this.buf.subarray(0, this.len);
    const limit = final ? data.length : data.length - Math.max(this.maxLen - 1, 0);
    let i = 0;
    while (i < limit) {
      let at = -1;
      let hit = null;
      for (const n of this.needles) {
        const p = data.indexOf(n, i);
        if (p === -1 || p >= limit) continue;
        if (at === -1 || p < at || (p === at && n.length > hit.length)) {
          at = p;
          hit = n;
        }
      }
      if (at === -1) break;
      if (at > i) this.emit(Buffer.from(data.subarray(i, at)));
      this.emit(REDACTED_BYTES);
      this.changed = true;
      i = at + hit.length;
    }
    const keepFrom = Math.max(i, limit);
    if (keepFrom > i) this.emit(Buffer.from(data.subarray(i, keepFrom)));
    data.copy(this.buf, 0, keepFrom);
    this.len = data.length - keepFrom;
  }
}

/**
 * Returns the bytes of a body with every credential spelling replaced (ByteCleaner),
 * or null when it holds none.
 * @param {number[]} bytes
 * @param {Buffer[]} needles
 * @returns {number[]|null}
 */
function cleanBytes(bytes, needles) {
  const parts = [];
  const cleaner = new ByteCleaner(needles, (b) => parts.push(b));
  for (const b of bytes) cleaner.push(b);
  cleaner.end();
  return cleaner.changed ? [...Buffer.concat(parts)] : null;
}

/**
 * Returns whether node is a serialized Buffer, the form newman stores request and
 * response bodies in: {type: "Buffer", data: [bytes]}, optionally with boolean
 * flags such as the truncated and truncatedMiddle the report slimming adds.
 * @param {unknown} node
 * @returns {boolean}
 */
function isBufferJSON(node) {
  if (!node || node.type !== "Buffer" || !Array.isArray(node.data)) return false;
  for (const [key, value] of Object.entries(node)) {
    if (key !== "type" && key !== "data" && typeof value !== "boolean") return false;
  }
  return node.data.every((b) => Number.isInteger(b) && b >= 0 && b <= 255);
}

/**
 * Cleans a parsed report in place: string values lose their credentials, the
 * bodies newman keeps as byte arrays are decoded, cleaned and encoded again, and a
 * number or boolean equal to a credential becomes the marker. Keys and every
 * other value keep their type, so the result serializes to valid JSON.
 * @param {unknown} node
 * @param {string[]} secrets
 * @returns {unknown} the cleaned node
 */
function cleanNode(node, secrets, needles = byteNeedles(secrets)) {
  if (typeof node === "string") return cleanString(node, secrets);
  if (typeof node === "number" || typeof node === "boolean") {
    return secrets.includes(String(node)) ? REDACTED : node;
  }
  if (Array.isArray(node)) {
    for (let i = 0; i < node.length; i++) node[i] = cleanNode(node[i], secrets, needles);
    return node;
  }
  if (node && typeof node === "object") {
    if (isBufferJSON(node)) {
      const cleaned = cleanBytes(node.data, needles);
      if (cleaned) node.data = cleaned;
      return node;
    }
    for (const key of Object.keys(node)) node[key] = cleanNode(node[key], secrets, needles);
  }
  return node;
}

/**
 * Cleans a JSON export too large to parse in memory, reading it in chunks and
 * writing the cleaned document to the open file out. The result is what the
 * in-memory path produces, compact: the top-level environment and globals members
 * are dropped, every string value is cleaned (cleanString), the byte-array bodies
 * of Buffer objects (a "type": "Buffer" member before "data", with or without
 * truncation flags) are cleaned as bytes in bounded windows (ByteCleaner), and a
 * number or literal
 * equal to a credential becomes the marker. Keys keep their spelling. Malformed
 * JSON throws.
 * @param {string} reportPath
 * @param {number} out file descriptor
 * @param {string[]} secrets longest first
 */
function cleanJsonStream(reportPath, out, secrets) {
  const pending = [];
  let pendingBytes = 0;
  const write = (text) => {
    pending.push(text);
    pendingBytes += text.length;
    if (pendingBytes > 1 << 20) flush();
  };
  const flush = () => {
    if (pending.length) writeSync(out, pending.join(""));
    pending.length = 0;
    pendingBytes = 0;
  };
  const fail = () => {
    throw new Error(`${basename(reportPath)} is not valid JSON`);
  };
  // startBody moves the held bytes of a Buffer's data array into a ByteCleaner that
  // writes the cleaned bytes as comma-separated numbers.
  const startBody = () => {
    const body = collecting;
    body.cleaner = new ByteCleaner(needles, (bytes) => {
      if (bytes.length === 0) return;
      write((body.written > 0 ? "," : "") + bytes.join(","));
      body.written += bytes.length;
    });
    const held = body.pending;
    body.pending = null;
    for (const b of held) body.cleaner.push(b);
  };

  // Containers: {type: "obj"|"arr", expect, emitted, key, isBuffer}. The root is
  // a pseudo-container that takes exactly one value.
  const stack = [{ type: "root", expect: "value", emitted: 0 }];
  let skipDepth = 0; // > 0 while dropping a nested environment/globals value
  const needles = byteNeedles(secrets);
  // While a Buffer's data array is read: {cleaner, count, sep, pending}. Its bytes go
  // through a ByteCleaner, so memory stays bounded whatever the body size. Until the
  // array holds a non-byte value it is treated as a body; the first bytes are held
  // (pending) so an array that turns out not to be one is written unchanged.
  let collecting = null;

  const top = () => stack[stack.length - 1];
  const scalarText = (raw) => (secrets.includes(String(JSON.parse(raw))) ? JSON.stringify(REDACTED) : raw);
  // beginValue writes the separator a value needs and reports whether to keep it.
  const beginValue = () => {
    const c = top();
    if (c.type === "arr") {
      if (c.expect !== "value" && c.expect !== "valueOrEnd") fail();
      if (c.emitted++ > 0) write(",");
      c.expect = "commaOrEnd";
      return true;
    }
    if (c.type === "obj") {
      if (c.expect !== "value") fail();
      c.expect = "commaOrEnd";
      return !c.skipValue;
    }
    if (c.expect !== "value") fail();
    c.expect = "done";
    return true;
  };

  const onToken = (kind, raw) => {
    if (skipDepth > 0) {
      if (kind === "{" || kind === "[") skipDepth++;
      else if (kind === "}" || kind === "]") skipDepth--;
      return;
    }
    if (collecting) {
      const wantValue = collecting.count === 0 || collecting.sep;
      if (kind === "scalar" && /^\d+$/.test(raw) && Number(raw) <= 255) {
        if (!wantValue) fail();
        collecting.count++;
        collecting.sep = false;
        if (collecting.pending) {
          collecting.pending.push(Number(raw));
          if (collecting.pending.length >= BYTE_WINDOW) startBody();
        } else {
          collecting.cleaner.push(Number(raw));
        }
        return;
      }
      if (kind === ",") {
        if (wantValue) fail();
        collecting.sep = true;
        return;
      }
      if (kind === "]") {
        if (collecting.sep) fail();
        if (collecting.pending) startBody();
        collecting.cleaner.end();
        write("]");
        collecting = null;
        top().expect = "commaOrEnd";
        return;
      }
      // Not a byte array after all: continue it as an ordinary array. Only an
      // array still held in pending can turn out this way; a body already
      // streamed with a non-byte value later is refused.
      if (!collecting.pending) fail();
      const values = collecting.pending;
      const expect = values.length === 0 ? "valueOrEnd" : collecting.sep ? "value" : "commaOrEnd";
      collecting = null;
      stack.push({ type: "arr", expect, emitted: values.length });
      write(values.map((v) => scalarText(String(v))).join(","));
    }
    const c = top();
    switch (kind) {
      case "string": {
        if (c.type === "obj" && (c.expect === "key" || c.expect === "keyOrEnd")) {
          const key = JSON.parse(raw);
          c.key = key;
          c.expect = "colon";
          c.skipValue = stack.length === 2 && (key === "environment" || key === "globals");
          if (!c.skipValue) {
            if (c.emitted++ > 0) write(",");
            write(JSON.stringify(key));
            write(":");
          }
          return;
        }
        const keep = beginValue();
        const value = JSON.parse(raw);
        if (c.type === "obj" && c.key === "type" && value === "Buffer") c.isBuffer = true;
        if (keep) write(JSON.stringify(cleanString(value, secrets)));
        return;
      }
      case "scalar": {
        if (!/^(-?\d+(\.\d+)?([eE][+-]?\d+)?|true|false|null)$/.test(raw)) fail();
        if (beginValue()) write(scalarText(raw));
        return;
      }
      case "{":
      case "[": {
        if (!beginValue()) {
          skipDepth = 1;
          return;
        }
        if (kind === "[" && c.type === "obj" && c.isBuffer && c.key === "data") {
          write("[");
          collecting = { count: 0, sep: false, pending: [], cleaner: null, written: 0 };
          return;
        }
        write(kind);
        stack.push(kind === "{" ? { type: "obj", expect: "keyOrEnd", emitted: 0 } : { type: "arr", expect: "valueOrEnd", emitted: 0 });
        return;
      }
      case ":":
        if (c.type !== "obj" || c.expect !== "colon") fail();
        c.expect = "value";
        return;
      case ",":
        if (c.type === "root" || c.expect !== "commaOrEnd") fail();
        c.expect = c.type === "obj" ? "key" : "value";
        return;
      case "}":
      case "]": {
        const want = kind === "}" ? "obj" : "arr";
        if (c.type !== want || !(c.expect === "commaOrEnd" || c.expect === "keyOrEnd" || c.expect === "valueOrEnd")) fail();
        stack.pop();
        write(kind);
        return;
      }
      default:
        fail();
    }
  };

  // Tokenizer: strings (escapes included) and scalars may cross chunk boundaries.
  const decoder = new StringDecoder("utf8");
  const input = openSync(reportPath, "r");
  const chunk = Buffer.allocUnsafe(CHUNK);
  let token = null; // {kind: "string"|"scalar", text}
  let escaped = false;
  const feed = (text) => {
    for (let i = 0; i < text.length; i++) {
      const ch = text[i];
      if (token && token.kind === "string") {
        token.text += ch;
        if (escaped) escaped = false;
        else if (ch === "\\") escaped = true;
        else if (ch === '"') {
          onToken("string", token.text);
          token = null;
        }
        continue;
      }
      if (token && token.kind === "scalar") {
        if (/[A-Za-z0-9.+\-]/.test(ch)) {
          token.text += ch;
          continue;
        }
        onToken("scalar", token.text);
        token = null;
      }
      if (ch === '"') token = { kind: "string", text: ch };
      else if ("{}[]:,".includes(ch)) onToken(ch, ch);
      else if (/[A-Za-z0-9\-]/.test(ch)) token = { kind: "scalar", text: ch };
      else if (!/\s/.test(ch)) fail();
    }
  };
  try {
    for (;;) {
      const n = readSync(input, chunk, 0, CHUNK, null);
      if (n === 0) break;
      feed(decoder.write(chunk.subarray(0, n)));
    }
    feed(decoder.end());
  } finally {
    closeSync(input);
  }
  if (token && token.kind === "scalar") onToken("scalar", token.text);
  else if (token) fail();
  if (stack.length !== 1 || stack[0].expect !== "done" || collecting || skipDepth) fail();
  flush();
}

/**
 * Lists every byte spelling of each credential, for exports that are not JSON.
 * @param {string[]} secrets
 * @returns {Buffer[]} longest first
 */
function needles(secrets) {
  const set = new Set();
  for (const v of secrets) {
    const json = JSON.stringify(v).slice(1, -1);
    set.add(v);
    set.add(json);
    set.add(json.replace(/\//g, "\\/"));
    set.add(encodeURIComponent(v));
    set.add(htmlEscape(v));
  }
  return [...set].filter(Boolean).map((s) => Buffer.from(s, "utf8")).sort((a, b) => b.length - a.length);
}

/**
 * Replaces every needle in buf with the marker.
 * @param {Buffer} buf
 * @param {Buffer[]} list
 * @returns {Buffer}
 */
function replaceAll(buf, list) {
  const marker = Buffer.from(REDACTED, "utf8");
  let cur = buf;
  for (const n of list) {
    let at = cur.indexOf(n);
    if (at < 0) continue;
    const parts = [];
    let from = 0;
    while (at >= 0) {
      parts.push(cur.subarray(from, at), marker);
      from = at + n.length;
      at = cur.indexOf(n, from);
    }
    parts.push(cur.subarray(from));
    cur = Buffer.concat(parts);
  }
  return cur;
}

/**
 * Writes data to dest as a fresh 0600 file: a private temporary file next to dest,
 * then a rename over it, so an older file at dest (whatever its mode) is replaced.
 * @param {string} dest
 * @param {(fd: number) => void} write writes the content to the open file
 */
function publishPrivate(dest, write) {
  const tmp = join(dirname(dest), `.${basename(dest)}.clean-${process.pid}-${Date.now()}`);
  const fd = openSync(tmp, constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL, 0o600);
  try {
    chmodSync(tmp, 0o600);
    write(fd);
  } catch (err) {
    closeSync(fd);
    rmSync(tmp, { force: true });
    throw err;
  }
  closeSync(fd);
  renameSync(tmp, dest);
  chmodSync(dest, 0o600);
}

/**
 * Cleans a report export and writes the result to dest (the report itself by
 * default) as a fresh 0600 file. A JSON export (opts.format "json", or a .json
 * file name when no format is given) loses its environment and globals blocks and
 * has its credentials replaced inside its values only (see cleanNode), so the
 * result always parses; one larger than opts.jsonLimit bytes is cleaned the same
 * way by streaming (cleanJsonStream), and one that does not parse fails. Any other
 * export (HTML) has every spelling of each credential replaced on its bytes, in
 * chunks. A missing or empty export fails: nothing is passed on uncleaned.
 * @param {string} reportPath
 * @param {Record<string, string|undefined>} env
 * @param {Record<string, string>} [vars] Postman key -> environment variable, CREDENTIAL_VARS by default
 * @param {string} [envFile] the Postman environment file newman ran with
 * @param {{extra?: unknown[], jsonLimit?: number, dest?: string, format?: "json"|"bytes"}} [opts]
 */
export function stripReportCredentials(reportPath, env = process.env, vars = CREDENTIAL_VARS, envFile = undefined, opts = {}) {
  if (!existsSync(reportPath)) throw new Error(`${basename(reportPath)} is missing`);
  const size = statSync(reportPath).size;
  if (size === 0) throw new Error(`${basename(reportPath)} is empty`);
  const secrets = credentialsToHide(env, vars, envFile, opts.extra || []);
  const dest = opts.dest || reportPath;
  const format = opts.format || (reportPath.endsWith(".json") ? "json" : "bytes");
  if (format === "json") {
    const limit = opts.jsonLimit || JSON_PARSE_LIMIT;
    if (size > limit) {
      publishPrivate(dest, (fd) => cleanJsonStream(reportPath, fd, secrets));
      return;
    }
    let doc;
    try {
      doc = JSON.parse(readFileSync(reportPath, "utf8"));
    } catch {
      throw new Error(`${basename(reportPath)} is not valid JSON`);
    }
    if (doc && typeof doc === "object" && !Array.isArray(doc)) {
      delete doc.environment;
      delete doc.globals;
    }
    const cleaned = JSON.stringify(cleanNode(doc, secrets));
    publishPrivate(dest, (fd) => writeSync(fd, cleaned));
    return;
  }
  const list = needles(secrets);
  publishPrivate(dest, (fd) => copyReplacing(reportPath, fd, list));
}

/**
 * Copies reportPath to the open file out in chunks, replacing every needle.
 * @param {string} reportPath
 * @param {number} out file descriptor
 * @param {Buffer[]} list
 */
function copyReplacing(reportPath, out, list) {
  const keep = list.length ? list[0].length - 1 : 0;
  const input = openSync(reportPath, "r");
  try {
    const chunk = Buffer.allocUnsafe(CHUNK);
    let carry = Buffer.alloc(0);
    for (;;) {
      const n = readSync(input, chunk, 0, CHUNK, null);
      if (n === 0) break;
      const cleaned = replaceAll(Buffer.concat([carry, chunk.subarray(0, n)]), list);
      // A value that starts in the last keep bytes may continue in the next chunk.
      const cut = Math.max(0, cleaned.length - keep);
      writeSync(out, cleaned.subarray(0, cut));
      carry = Buffer.from(cleaned.subarray(cut));
    }
    if (carry.length) writeSync(out, replaceAll(carry, list));
  } finally {
    closeSync(input);
  }
}

/** A newman reporter option that names a file the reporter writes, with or without "=path". */
const REPORTER_EXPORT = /^--reporter-([a-z0-9-]+)-export(?:=(.*))?$/;

/**
 * Runs command with args, giving it the pairs in a private environment file and
 * cleaning the reports it exports (see the usage above).
 * @param {string[]} commandLine the command and its arguments
 * @param {string} pairsText NUL-separated KEY=VALUE pairs
 * @returns {Promise<number>} the exit status to use
 */
export function execWithEnvironment(commandLine, pairsText) {
  const [command, ...args] = commandLine;
  if (!command) throw new Error("exec needs a command after --");
  // "secret:KEY=VALUE" marks a credential; "KEY=VALUE" is an ordinary value, unless
  // its name is a credential name. Only credentials are hidden in the exports.
  const pairs = [];
  for (let record of pairsText.split("\0")) {
    if (record === "" || record === "\n") continue;
    const marked = record.startsWith("secret:");
    if (marked) record = record.slice("secret:".length);
    const eq = record.indexOf("=");
    if (eq < 1) throw new Error("exec reads [secret:]KEY=VALUE pairs on stdin");
    const key = record.slice(0, eq);
    const secret = marked || CREDENTIAL_KEY.test(key);
    pairs.push({ key, value: record.slice(eq + 1), type: secret ? "secret" : "default", enabled: true });
  }
  const dir = mkdtempSync(join(tmpdir(), "bifrost-newman-env-"));
  const removeDir = () => rmSync(dir, { recursive: true, force: true });
  process.on("exit", removeDir);
  let base = null;
  const rest = [];
  const exports = [];
  for (let i = 0; i < args.length; i++) {
    const a = args[i];
    if (a === "-e" || a === "--environment") {
      base = args[++i];
    } else if (a.startsWith("--environment=")) {
      base = a.slice("--environment=".length);
    } else if (REPORTER_EXPORT.test(a)) {
      // The reporter writes into this run's private directory; the cleaned copy is
      // published at the requested path once the command ends. The reporter decides
      // how the export is cleaned: the json reporter's as JSON, any other on bytes.
      const [, reporter, inline] = REPORTER_EXPORT.exec(a);
      let finalPath = inline;
      if (finalPath === undefined) {
        if (i + 1 >= args.length) throw new Error(`${a} needs a path`);
        finalPath = args[++i];
      }
      if (!finalPath) throw new Error(`${a} needs a path`);
      const staged = join(dir, `export-${exports.length}-${basename(finalPath)}`);
      exports.push({ finalPath, staged, format: reporter === "json" ? "json" : "bytes" });
      rest.push(`--reporter-${reporter}-export`, staged);
    } else {
      rest.push(a);
    }
  }
  let values = pairs;
  let name = "bifrost-runner";
  if (base) {
    const doc = JSON.parse(readFileSync(base, "utf8"));
    if (typeof doc.name === "string") name = doc.name;
    const keys = new Set(pairs.map((p) => p.key));
    values = [...(Array.isArray(doc.values) ? doc.values : []).filter((v) => v && !keys.has(v.key)), ...pairs];
  }
  const path = join(dir, "newman-env.json");
  const fd = openSync(path, constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL, 0o600);
  try {
    writeSync(fd, JSON.stringify({ name, values }));
  } finally {
    closeSync(fd);
  }
  return new Promise((resolve) => {
    const child = spawn(command, [...rest, "--environment", path], { stdio: ["ignore", "inherit", "inherit"] });
    for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"]) {
      process.on(signal, () => child.kill(signal));
    }
    child.once("error", (error) => {
      process.stderr.write(`newman-env: could not start ${command}: ${error.code || error.message}\n`);
      removeDir();
      resolve(127);
    });
    child.once("exit", (status, signal) => {
      const numbers = { SIGINT: 2, SIGTERM: 15, SIGHUP: 1, SIGKILL: 9 };
      let result = status ?? 128 + (numbers[signal] || 1);
      for (const { finalPath, staged, format } of exports) {
        try {
          stripReportCredentials(staged, process.env, CREDENTIAL_VARS, path, { dest: finalPath, format });
        } catch (err) {
          process.stderr.write(`newman-env: ${basename(finalPath)} was not published: ${err.message}\n`);
          if (result === 0) result = 1;
        }
      }
      removeDir();
      resolve(result);
    });
  });
}

/**
 * Parses a `<key>=<ENV>` mapping into vars.
 * @param {Record<string, string>} vars
 * @param {string} spec
 */
function addVar(vars, spec) {
  const eq = spec.indexOf("=");
  if (eq < 1 || eq === spec.length - 1) throw new Error(`--var must be <key>=<ENV>: ${spec}`);
  vars[spec.slice(0, eq)] = spec.slice(eq + 1);
}

/**
 * Parses subcommand options; arguments that are not options are returned in rest.
 * @param {string[]} args
 * @param {boolean} allowRest whether plain arguments are accepted
 * @returns {{file?: string, only?: string[], base?: string, vars?: Record<string, string>, rest: string[]}}
 */
function parseOptions(args, allowRest) {
  const opts = { rest: [] };
  for (let i = 0; i < args.length; i++) {
    const a = args[i];
    const next = () => {
      if (i + 1 >= args.length) throw new Error(`${a} needs a value`);
      return args[++i];
    };
    if (a === "--file") opts.file = next();
    else if (a === "--only") opts.only = next().split(",").map((s) => s.trim()).filter(Boolean);
    else if (a === "--base") opts.base = next();
    else if (a === "--environment") opts.environment = next();
    else if (a === "--var") addVar((opts.vars ||= {}), next());
    else if (allowRest && !a.startsWith("--")) opts.rest.push(a);
    else throw new Error(`unknown option: ${a}`);
  }
  return opts;
}

/**
 * Runs the command line interface.
 * @param {string[]} argv
 * @returns {number} exit status
 */
function main(argv) {
  const [cmd, ...rest] = argv;
  try {
    if (cmd === "write" && rest.length >= 1) {
      const [dir, ...flags] = rest;
      if (!statSync(dir).isDirectory()) throw new Error(`not a directory: ${dir}`);
      process.stdout.write(writeNewmanEnvironment(dir, process.env, parseOptions(flags, false)) + "\n");
      return 0;
    }
    if (cmd === "exec") {
      const dash = rest.indexOf("--");
      const commandLine = dash === -1 ? rest : rest.slice(dash + 1);
      const pairsText = process.stdin.isTTY ? "" : readFileSync(0, "utf8");
      execWithEnvironment(commandLine, pairsText).then(
        (status) => process.exit(status),
        (err) => {
          process.stderr.write(`newman-env: ${err && err.message}\n`);
          process.exit(1);
        },
      );
      return null;
    }
    if (cmd === "strip" && rest.length >= 1) {
      const opts = parseOptions(rest, true);
      for (const f of opts.rest) stripReportCredentials(f, process.env, opts.vars || CREDENTIAL_VARS, opts.environment);
      return 0;
    }
  } catch (err) {
    process.stderr.write(`newman-env: ${err && err.message}\n`);
    return 1;
  }
  process.stderr.write("Usage: newman-env.mjs write <dir> [--file <name>] [--only <key,...>] [--base <env.json>] [--var <key>=<ENV>]... | strip [--environment <env.json>] [--var <key>=<ENV>]... <file>...\n");
  return 2;
}

if (process.argv[1] && fileURLToPath(import.meta.url) === process.argv[1]) {
  const status = main(process.argv.slice(2));
  if (status !== null) process.exitCode = status;
}
