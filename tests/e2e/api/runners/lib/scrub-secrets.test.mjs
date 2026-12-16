import test from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, mkdirSync, readFileSync, readdirSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import {
  REDACTED,
  collectSecretPatterns,
  scrubFile,
  scrubPaths,
} from "./scrub-secrets.mjs";

const SCRIPT_PATH = join(dirname(fileURLToPath(import.meta.url)), "scrub-secrets.mjs");

function withTempDir(fn) {
  const dir = mkdtempSync(join(tmpdir(), "scrub-secrets-test-"));
  return Promise.resolve()
    .then(() => fn(dir))
    .finally(() => {
      try {
        rmSync(dir, { recursive: true, force: true });
      } catch (err) {
        console.error(`[scrub-secrets.test] could not remove ${dir}: ${err.message}`);
      }
    });
}

test("replaces secret values in a file and prefers longest match first", async () => {
  await withTempDir(async (dir) => {
    const file = join(dir, "report.json");
    const shortKey = "sk-test-1234";
    const longKey = "sk-test-1234-extended-value";
    writeFileSync(file, `{"short":"${shortKey}","long":"${longKey}","ok":"plain"}`);

    const res = await scrubPaths([file], {
      env: {
        OPENAI_API_KEY: shortKey,
        ANTHROPIC_API_KEY: longKey,
      },
    });

    assert.equal(res.filesScanned, 1);
    assert.equal(res.filesModified, 1);
    assert.equal(res.replacements, 2);
    const out = readFileSync(file, "utf8");
    assert.equal(out, `{"short":"${REDACTED}","long":"${REDACTED}","ok":"plain"}`);
    assert.ok(!out.includes(shortKey));
    assert.ok(!out.includes(longKey));
  });
});

test("replaces a secret split across chunk boundaries using a tiny chunk size", async () => {
  await withTempDir(async (dir) => {
    const file = join(dir, "chunked.log");
    const secret = "sk-boundary-secret-9876543210";
    const shorter = "boundary-secret";
    const content = `prefix-${secret}-mid-${shorter}-tail-${secret}`;
    writeFileSync(file, content);

    // Test several tiny chunk sizes so the secret lands across different offsets.
    for (const chunkSize of [3, 4, 7, 11]) {
      writeFileSync(file, content);
      const res = await scrubFile(file, [secret, shorter], { chunkSize });
      assert.equal(res.modified, true);
      assert.equal(res.replacements, 3);
      assert.equal(
        readFileSync(file, "utf8"),
        `prefix-${REDACTED}-mid-${REDACTED}-tail-${REDACTED}`
      );
    }
  });
});

test("replaces both raw and JSON-string-escaped forms of multiline credentials", async () => {
  await withTempDir(async (dir) => {
    const file = join(dir, "vertex.json");
    const rawCred = '{"type":"service_account","private_key":"-----BEGIN KEY-----\\nABC\\n-----END KEY-----"}';
    const payload = JSON.stringify({
      environment: { values: [{ key: "vertexCreds", value: rawCred }] },
      note: "keep this text",
    });
    writeFileSync(file, payload);

    const res = await scrubPaths([file], {
      env: { VERTEX_CREDENTIALS: rawCred },
      chunkSize: 16,
    });

    assert.equal(res.replacements, 1);
    const out = readFileSync(file, "utf8");
    assert.ok(!out.includes("BEGIN KEY"));
    assert.ok(!out.includes("service_account"));
    // The scrubbed file must remain valid JSON.
    const parsed = JSON.parse(out);
    assert.equal(parsed.environment.values[0].value, REDACTED);
    assert.equal(parsed.note, "keep this text");
  });
});

test("recurses into nested directories and skips symlinks", async () => {
  await withTempDir(async (dir) => {
    const nested = join(dir, "harness-attempts", "attempt-0");
    mkdirSync(nested, { recursive: true });

    const secret = "akia-secret-value-001122";
    const f1 = join(dir, "newman-cli.log");
    const f2 = join(nested, "newman-report.json");
    const clean = join(nested, "notes.md");
    const link = join(nested, "link.log");

    writeFileSync(f1, `Authorization: Bearer ${secret}\n`);
    writeFileSync(f2, `{"value":"${secret}"}`);
    writeFileSync(clean, "no credentials here\n");
    symlinkSync(f1, link);

    const res = await scrubPaths([dir], {
      env: { AWS_ACCESS_KEY_ID: secret },
    });

    assert.equal(res.filesScanned, 3);
    assert.equal(res.filesModified, 2);
    assert.equal(res.replacements, 2);
    assert.equal(readFileSync(f1, "utf8"), `Authorization: Bearer ${REDACTED}\n`);
    assert.equal(readFileSync(f2, "utf8"), `{"value":"${REDACTED}"}`);
    assert.equal(readFileSync(clean, "utf8"), "no credentials here\n");
  });
});

test("leaves short values, non-matching env names, and excluded suffixes untouched", async () => {
  await withTempDir(async (dir) => {
    const file = join(dir, "env-filter.txt");
    const env = {
      OPENAI_API_KEY: "short77",
      AWS_REGION: "us-east-1-very-long-region",
      ACTIONS_ID_TOKEN_REQUEST_URL: "https://token.actions.example/request",
      BIFROST_SECRET_REDACTION_CANARY: "synthetic-canary-value-12345",
      AWS_ACCESS_KEY_ID: "AKIAIOSFODNN7EXAMPLE",
    };

    const patterns = collectSecretPatterns(env);
    assert.deepEqual(patterns, ["AKIAIOSFODNN7EXAMPLE"]);

    const text = [
      env.OPENAI_API_KEY,
      env.AWS_REGION,
      env.ACTIONS_ID_TOKEN_REQUEST_URL,
      env.BIFROST_SECRET_REDACTION_CANARY,
      env.AWS_ACCESS_KEY_ID,
    ].join("\n");
    writeFileSync(file, text);

    const res = await scrubPaths([file], { env });
    assert.equal(res.replacements, 1);
    const out = readFileSync(file, "utf8");
    assert.ok(out.includes(env.OPENAI_API_KEY));
    assert.ok(out.includes(env.AWS_REGION));
    assert.ok(out.includes(env.ACTIONS_ID_TOKEN_REQUEST_URL));
    assert.ok(out.includes(env.BIFROST_SECRET_REDACTION_CANARY));
    assert.ok(!out.includes(env.AWS_ACCESS_KEY_ID));
  });
});

test("CLI prints no output when there is nothing to redact", async () => {
  await withTempDir(async (dir) => {
    const file = join(dir, "clean.json");
    writeFileSync(file, '{"status":"ok"}');

    const stdout = execFileSync(process.execPath, [SCRIPT_PATH, file], {
      env: { PATH: process.env.PATH, HOME: process.env.HOME, AWS_REGION: "us-east-1-long" },
      encoding: "utf8",
    });

    assert.equal(stdout, "");
    assert.equal(readFileSync(file, "utf8"), '{"status":"ok"}');
  });
});

test("CLI prints one-line summary without leaking secrets and exits non-zero on I/O error", async () => {
  await withTempDir(async (dir) => {
    const file = join(dir, "report.json");
    const secret = "sk-cli-super-secret-value-xyz";
    writeFileSync(file, `{"key":"${secret}"}`);

    const stdout = execFileSync(process.execPath, [SCRIPT_PATH, file], {
      env: { PATH: process.env.PATH, OPENAI_API_KEY: secret },
      encoding: "utf8",
    });

    const lines = stdout.trim().split("\n");
    assert.equal(lines.length, 1);
    assert.match(lines[0], /scanned 1 file\(s\), 1 replacement\(s\)/);
    assert.ok(!stdout.includes(secret));
    assert.equal(readFileSync(file, "utf8"), `{"key":"${REDACTED}"}`);

    assert.throws(
      () =>
        execFileSync(process.execPath, [SCRIPT_PATH, join(dir, "does-not-exist.json")], {
          env: { PATH: process.env.PATH, OPENAI_API_KEY: secret },
          stdio: "pipe",
        }),
      (err) => err.status !== 0
    );
  });
});

test("scrubPaths sorts explicit patterns so a longer secret is replaced whole", async () => {
  await withTempDir(async (dir) => {
    const file = join(dir, "report.json");
    writeFileSync(file, "a=short-key-extended b=short-key");
    const res = await scrubPaths([file], { patterns: ["short-key", "short-key-extended"], chunkSize: 4 });
    assert.equal(res.replacements, 2);
    assert.equal(readFileSync(file, "utf8"), `a=${REDACTED} b=${REDACTED}`);
  });
});

test("a failed rename removes the temp file and leaves the original untouched", async () => {
  await withTempDir(async (dir) => {
    const file = join(dir, "report.json");
    writeFileSync(file, "token=secret-value-123");
    await assert.rejects(
      scrubFile(file, ["secret-value-123"], {
        _rename: async () => {
          throw new Error("rename failed");
        },
      }),
      /rename failed/
    );
    assert.deepEqual(readdirSync(dir), ["report.json"]);
    assert.equal(readFileSync(file, "utf8"), "token=secret-value-123");
  });
});

test("a failed temp cleanup is logged and the original error is kept", async () => {
  await withTempDir(async (dir) => {
    const file = join(dir, "report.json");
    writeFileSync(file, "token=secret-value-123");
    const logged = [];
    const origError = console.error;
    console.error = (msg) => logged.push(String(msg));
    try {
      await assert.rejects(
        scrubFile(file, ["secret-value-123"], {
          _rename: async () => {
            throw new Error("rename failed");
          },
          _unlink: async () => {
            throw Object.assign(new Error("unlink failed"), { code: "EACCES" });
          },
        }),
        /rename failed/
      );
    } finally {
      console.error = origError;
    }
    assert.equal(logged.length, 1);
    assert.match(logged[0], /could not remove temp file .*unlink failed/);
  });
});

test("a character outside the BMP at a chunk boundary is written intact", async () => {
  await withTempDir(async (dir) => {
    const file = join(dir, "report.json");
    const secret = "secret-value-123";
    const text = `${secret} ${"\u{1F600}x".repeat(40)} ${secret}`;
    writeFileSync(file, text);
    for (const chunkSize of [1, 2, 3, 5, 7]) {
      writeFileSync(file, text);
      const res = await scrubFile(file, [secret], { chunkSize });
      assert.equal(res.replacements, 2);
      const out = readFileSync(file, "utf8");
      assert.ok(!out.includes("\uFFFD"), `chunkSize ${chunkSize} produced U+FFFD`);
      assert.equal(out, text.replaceAll(secret, REDACTED));
    }
  });
});

test("a failed temp cleanup on a file with no secret does not stop the scrub", async () => {
  await withTempDir(async (dir) => {
    const file = join(dir, "clean.json");
    writeFileSync(file, "nothing to hide here");
    const logged = [];
    const origError = console.error;
    console.error = (msg) => logged.push(String(msg));
    let res;
    try {
      res = await scrubFile(file, ["secret-value-123"], {
        _unlink: async () => {
          throw Object.assign(new Error("unlink failed"), { code: "EACCES" });
        },
      });
    } finally {
      console.error = origError;
    }
    assert.deepEqual(res, { replacements: 0, modified: false });
    assert.equal(readFileSync(file, "utf8"), "nothing to hide here");
    assert.equal(logged.length, 1);
    assert.match(logged[0], /could not remove temp file .*unlink failed/);
  });
});
