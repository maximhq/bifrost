#!/usr/bin/env node
// Streaming secret scrubber for CI harness artifacts.
//
// Replaces every occurrence of secret environment variable values (and their
// JSON-string-escaped forms) with "[redacted]" in place. Files are processed
// in fixed-size chunks via a sibling temp file and atomic rename so 500MB+
// Newman reports never exceed V8's string limit or blow runner memory.
//
// Usage:
//   node scrub-secrets.mjs <file-or-dir> [<file-or-dir> ...]

import { createReadStream, createWriteStream } from "node:fs";
import { lstat, readdir, rename, unlink } from "node:fs/promises";
import { randomBytes } from "node:crypto";
import { once } from "node:events";
import { basename, dirname, join, resolve } from "node:path";
import { StringDecoder } from "node:string_decoder";
import { fileURLToPath } from "node:url";

export const REDACTED = "[redacted]";

const DEFAULT_CHUNK_SIZE = 1024 * 1024;
const MIN_SECRET_LENGTH = 8;

const SECRET_NAME_RE = /(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL)/i;
// Non-secret env vars whose names happen to contain one of the keywords above
// (for example ACTIONS_ID_TOKEN_REQUEST_URL or synthetic test canaries).
const NON_SECRET_NAME_RE = /(?:_URL|_FILE|_PATH|_DIR|_CANARY)$/i;

const escapeRegExp = (str) => str.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");

// collectSecretPatterns gathers secret values from env, adds each value's
// JSON-string-escaped form when it differs, deduplicates, and sorts longest
// first so a longer secret always wins over a shorter prefix or substring.
export function collectSecretPatterns(env = process.env) {
  const seen = new Set();
  for (const [name, raw] of Object.entries(env || {})) {
    if (typeof raw !== "string" || raw.length < MIN_SECRET_LENGTH) continue;
    if (!SECRET_NAME_RE.test(name) || NON_SECRET_NAME_RE.test(name)) continue;
    seen.add(raw);
    const jsonEscaped = JSON.stringify(raw).slice(1, -1);
    if (jsonEscaped !== raw) {
      seen.add(jsonEscaped);
    }
  }
  return Array.from(seen).sort((a, b) => b.length - a.length);
}

function buildPatternRegex(patterns) {
  return new RegExp(patterns.map(escapeRegExp).join("|"), "g");
}

const isHighSurrogate = (code) => code >= 0xd800 && code <= 0xdbff;

// removeTempFile deletes a temp file and logs, rather than throws, on failure.
async function removeTempFile(unlinkFile, tmpPath) {
  try {
    await unlinkFile(tmpPath);
  } catch (err) {
    if (err?.code !== "ENOENT") {
      console.error(`[scrub-secrets] could not remove temp file ${tmpPath}: ${err.message}`);
    }
  }
}

async function writeChunk(stream, data) {
  if (!data) return;
  if (!stream.write(data)) {
    await once(stream, "drain");
  }
}

// scrubFile streams filePath in chunks, replacing every match of patterns with
// REDACTED. Writes to a sibling temp file and renames only if at least one
// replacement occurred.
export async function scrubFile(filePath, patterns, options = {}) {
  if (!patterns || patterns.length === 0) {
    return { replacements: 0, modified: false };
  }

  const chunkSize = options.chunkSize ?? DEFAULT_CHUNK_SIZE;
  // Tests override these to force a failed rename or cleanup.
  const renameFile = options._rename ?? rename;
  const unlinkFile = options._unlink ?? unlink;
  if (!Number.isInteger(chunkSize) || chunkSize < 1) {
    throw new RangeError(`chunkSize must be a positive integer, got ${chunkSize}`);
  }

  const stat = await lstat(filePath);
  const sortedPatterns = options._regex
    ? patterns
    : [...patterns].sort((a, b) => b.length - a.length);
  const maxLen = sortedPatterns[0].length;
  const regex = options._regex || buildPatternRegex(sortedPatterns);

  const tmpPath = join(
    dirname(filePath),
    `.${basename(filePath)}.scrub-${process.pid}-${randomBytes(6).toString("hex")}.tmp`
  );

  const readStream = createReadStream(filePath, { highWaterMark: chunkSize });
  const writeStream = createWriteStream(tmpPath, { mode: stat.mode });
  let writeErr = null;
  writeStream.once("error", (err) => {
    writeErr = err;
  });
  const decoder = new StringDecoder("utf8");

  let pending = "";
  let replacements = 0;

  try {
    for await (const chunk of readStream) {
      if (writeErr) throw writeErr;
      pending += decoder.write(chunk);
      if (pending.length < maxLen) continue;

      // Every index before safeEnd has at least maxLen characters available in
      // pending, so any pattern starting before safeEnd is fully visible and
      // longest-first matching is guaranteed across chunk boundaries.
      let safeEnd = pending.length - (maxLen - 1);
      // Never cut between the two halves of a surrogate pair: a lone half is
      // written as U+FFFD. Keeping one more code unit only widens the lookahead.
      if (isHighSurrogate(pending.charCodeAt(safeEnd - 1))) safeEnd--;
      regex.lastIndex = 0;
      let cursor = 0;
      let out = "";
      let match;

      while ((match = regex.exec(pending)) !== null) {
        if (match.index >= safeEnd) break;
        out += pending.slice(cursor, match.index) + REDACTED;
        replacements++;
        cursor = match.index + match[0].length;
        if (cursor >= safeEnd) break;
      }

      if (cursor < safeEnd) {
        out += pending.slice(cursor, safeEnd);
        pending = pending.slice(safeEnd);
      } else {
        pending = pending.slice(cursor);
      }

      await writeChunk(writeStream, out);
    }

    if (writeErr) throw writeErr;
    pending += decoder.end();
    if (pending.length > 0) {
      regex.lastIndex = 0;
      let cursor = 0;
      let out = "";
      let match;

      while ((match = regex.exec(pending)) !== null) {
        out += pending.slice(cursor, match.index) + REDACTED;
        replacements++;
        cursor = match.index + match[0].length;
      }
      out += pending.slice(cursor);
      await writeChunk(writeStream, out);
    }

    writeStream.end();
    await once(writeStream, "finish");
    if (writeErr) throw writeErr;

    if (replacements > 0) {
      await renameFile(tmpPath, filePath);
      return { replacements, modified: true };
    }
    // The temp file is a plain copy of a file with no secret in it, so failing
    // to remove it must not stop the scrub of the remaining files.
    await removeTempFile(unlinkFile, tmpPath);
    return { replacements: 0, modified: false };
  } catch (err) {
    readStream.destroy();
    writeStream.destroy();
    await removeTempFile(unlinkFile, tmpPath);
    throw err;
  }
}

async function collectFiles(targetPath, out) {
  const st = await lstat(targetPath);
  if (st.isSymbolicLink()) return;
  if (st.isFile()) {
    out.push(targetPath);
    return;
  }
  if (st.isDirectory()) {
    const entries = await readdir(targetPath);
    entries.sort();
    for (const entry of entries) {
      await collectFiles(join(targetPath, entry), out);
    }
  }
}

// scrubPaths scrubs every file in paths (recursing into directories) using
// patterns derived from options.env (or process.env) unless options.patterns
// is provided explicitly.
export async function scrubPaths(paths, options = {}) {
  // Longest first, so a secret that starts with a shorter secret is replaced
  // whole and the chunk lookahead covers the longest value.
  const patterns = options.patterns
    ? [...options.patterns].sort((a, b) => b.length - a.length)
    : collectSecretPatterns(options.env ?? process.env);
  if (patterns.length === 0 || !paths || paths.length === 0) {
    return { filesScanned: 0, filesModified: 0, replacements: 0 };
  }

  const files = [];
  for (const p of paths) {
    await collectFiles(p, files);
  }

  const regex = buildPatternRegex(patterns);
  let filesModified = 0;
  let replacements = 0;

  for (const file of files) {
    const res = await scrubFile(file, patterns, {
      chunkSize: options.chunkSize,
      _regex: regex,
    });
    if (res.modified) filesModified++;
    replacements += res.replacements;
  }

  return { filesScanned: files.length, filesModified, replacements };
}

async function main() {
  const targets = process.argv.slice(2);
  if (targets.length === 0) return;

  const patterns = collectSecretPatterns(process.env);
  if (patterns.length === 0) return;

  const result = await scrubPaths(targets, { patterns });
  console.log(
    `[scrub-secrets] scanned ${result.filesScanned} file(s), ${result.replacements} replacement(s)`
  );
}

const isDirectRun =
  process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url);

if (isDirectRun) {
  main().catch((err) => {
    console.error(`[scrub-secrets] error: ${err.message}`);
    process.exit(1);
  });
}
