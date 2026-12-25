// Guards provider partitions where a model id names another vendor.
//
// MachGen rows carry the original vendor in the model id ("machgen/MiniMax-H3",
// "machgen/FLUX.2-dev"), so the minimax and replicate keyword partitions would claim
// them too and send those runs to MachGen without its key. filter-collection.mjs routes
// them exclusively to machgen; this runs the real augment + filter steps and checks
// every partition, so a keyword change that breaks that routing fails here.
//
// No network, no Bifrost, no credentials. Run directly: `node filter-collection.test.mjs`.
import assert from "node:assert";
import { execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

let passed = 0;
// Runs one check and counts it; a failed assertion throws and stops the file.
function test(name, fn) {
  fn();
  passed++;
  console.log(`  ok - ${name}`);
}

const HERE = dirname(fileURLToPath(import.meta.url));
const REPO = resolve(HERE, "../../../../..");
const SOURCE = join(REPO, "tests/e2e/api/collections/provider-harness.json");
const AUGMENT = join(REPO, "tests/e2e/api/runners/augment-provider-harness.mjs");
const FILTER = join(REPO, "tests/e2e/api/runners/filter-collection.mjs");

// Lists every request in a collection as "folder / name".
const rowNames = (collection) => {
  const names = [];
  const walk = (items, folder = "") => {
    for (const it of items) {
      if (Array.isArray(it.item)) walk(it.item, it.name);
      else names.push(`${folder} / ${it.name}`);
    }
  };
  walk(collection.item || []);
  return names;
};

const scratch = mkdtempSync(join(tmpdir(), "filter-collection-"));
const partitions = {};
let machgenRows;
let coreweaveRows;
try {
  const augmented = join(scratch, "augmented.json");
  execFileSync("node", [AUGMENT, "--source", SOURCE, "--out", augmented], { stdio: "pipe" });
  machgenRows = rowNames(JSON.parse(readFileSync(augmented, "utf8"))).filter((n) => n.includes("MachGen Provider Coverage"));
  coreweaveRows = rowNames(JSON.parse(readFileSync(augmented, "utf8"))).filter((n) => n.includes("CoreWeave Forge provider"));
  for (const provider of ["machgen", "minimax", "replicate", "runware", "gemini", "openai", "coreweave_forge"]) {
    const out = join(scratch, `${provider}.json`);
    execFileSync("node", [FILTER, "--source", augmented, "--out", out, "--provider", provider], { stdio: "pipe" });
    partitions[provider] = rowNames(JSON.parse(readFileSync(out, "utf8")));
  }
} finally {
  rmSync(scratch, { recursive: true, force: true });
}

test("the harness has MachGen rows to route", () => {
  assert.ok(machgenRows.length > 0, "no rows found in the MachGen Provider Coverage folder");
});

test("the machgen partition selects every MachGen row", () => {
  const missing = machgenRows.filter((n) => !partitions.machgen.includes(n));
  assert.deepEqual(missing, [], "MachGen rows dropped from the machgen partition");
});

test("an OpenAI row that replays Gemini items is OpenAI's", () => {
  const rows = (provider) => partitions[provider].filter((n) => n.includes(" / 383.21 "));
  assert.deepEqual(rows("gemini"), [], "383.21 calls OpenAI");
  assert.equal(rows("openai").length, 1, "383.21 is in the openai partition");
});

test("MachGen rows stay out of the partitions their model ids name", () => {
  for (const provider of ["minimax", "replicate", "runware"]) {
    const leaked = machgenRows.filter((n) => partitions[provider].includes(n));
    assert.deepEqual(leaked, [], `MachGen rows claimed by the ${provider} partition`);
  }
});

test("the coreweave_forge partition selects every CoreWeave Forge row", () => {
  assert.ok(coreweaveRows.length > 0, "no rows found in the CoreWeave Forge provider folder");
  const missing = coreweaveRows.filter((n) => !partitions.coreweave_forge.includes(n));
  assert.deepEqual(missing, [], "CoreWeave Forge rows dropped from the coreweave_forge partition");
});

test("CoreWeave Forge rows stay out of the openai partition their model ids name", () => {
  const leaked = coreweaveRows.filter((n) => partitions.openai.includes(n));
  assert.deepEqual(leaked, [], "CoreWeave Forge rows claimed by the openai partition");
});

// A Files API call on the OpenAI-compatible route names its real provider in a "provider" form
// field (upload) or query parameter (delete). The URL still contains "/openai", so without reading
// the declared provider an openai run would claim the Azure pair too: it runs twice, and the openai
// fork needs Azure credentials. The delete consumes the upload's id, so if it stayed in the openai
// partition, chain expansion would pull the upload back in with it.
const declaredProviderFixture = {
  info: { name: "declared provider fixture", schema: "https://schema.getpostman.com/json/collection/v2.1.0/collection.json" },
  item: [
    {
      name: "Files on the OpenAI-compatible route",
      item: [
        {
          name: "upload a file to the openai route",
          event: [{ listen: "test", script: { exec: ["pm.collectionVariables.set('fxOpenaiFileId', pm.response.json().id);"] } }],
          request: { method: "POST", url: { raw: "{{baseUrl}}/openai/v1/files" }, body: { mode: "formdata", formdata: [{ key: "purpose", value: "user_data", type: "text" }] } },
        },
        {
          name: "upload a file to azure through the openai route",
          event: [{ listen: "test", script: { exec: ["pm.collectionVariables.set('fxAzureFileId', pm.response.json().id);"] } }],
          request: {
            method: "POST",
            url: { raw: "{{baseUrl}}/openai/v1/files" },
            body: { mode: "formdata", formdata: [{ key: "purpose", value: "user_data", type: "text" }, { key: "provider", value: "azure", type: "text" }] },
          },
        },
        {
          name: "delete the azure file through the openai route",
          request: {
            method: "DELETE",
            url: { raw: "{{baseUrl}}/openai/v1/files/{{fxAzureFileId}}?provider=azure", query: [{ key: "provider", value: "azure" }] },
          },
        },
      ],
    },
  ],
};

const declaredPartitions = {};
const declaredScratch = mkdtempSync(join(tmpdir(), "filter-collection-declared-"));
try {
  const source = join(declaredScratch, "fixture.json");
  writeFileSync(source, JSON.stringify(declaredProviderFixture));
  for (const provider of ["openai", "azure"]) {
    const out = join(declaredScratch, `${provider}.json`);
    execFileSync("node", [FILTER, "--source", source, "--out", out, "--provider", provider], { stdio: "pipe" });
    declaredPartitions[provider] = rowNames(JSON.parse(readFileSync(out, "utf8"))).map((n) => n.split(" / ")[1]);
  }
} finally {
  rmSync(declaredScratch, { recursive: true, force: true });
}

test("a declared provider puts an upload and its delete only in that provider's partition", () => {
  const azurePair = ["upload a file to azure through the openai route", "delete the azure file through the openai route"];
  assert.deepEqual(declaredPartitions.azure, azurePair, "the azure partition must hold the azure upload and its delete");
  assert.deepEqual(declaredPartitions.openai, ["upload a file to the openai route"], "the openai partition must not claim the azure pair");
});

// A prompt that mentions another provider is not identity: an OpenAI chat row whose body text names
// coreweave_forge still calls OpenAI, so it stays in the openai partition and out of coreweave_forge's.
const proseFixture = {
  info: { name: "prose fixture", schema: "https://schema.getpostman.com/json/collection/v2.1.0/collection.json" },
  item: [
    {
      name: "OpenAI chat",
      item: [
        {
          name: "openai chat whose prompt names another provider",
          request: {
            method: "POST",
            url: { raw: "{{baseUrl}}/v1/chat/completions" },
            body: { mode: "raw", raw: JSON.stringify({ model: "openai/gpt-4o-mini", messages: [{ role: "user", content: "Compare openai and coreweave_forge" }] }) },
          },
        },
      ],
    },
  ],
};
const prosePartitions = {};
const proseScratch = mkdtempSync(join(tmpdir(), "filter-collection-prose-"));
try {
  const source = join(proseScratch, "fixture.json");
  writeFileSync(source, JSON.stringify(proseFixture));
  for (const provider of ["openai", "coreweave_forge"]) {
    const out = join(proseScratch, `${provider}.json`);
    execFileSync("node", [FILTER, "--source", source, "--out", out, "--provider", provider], { stdio: "pipe" });
    prosePartitions[provider] = rowNames(JSON.parse(readFileSync(out, "utf8")));
  }
} finally {
  rmSync(proseScratch, { recursive: true, force: true });
}

test("a provider named only in a prompt does not claim the row", () => {
  assert.equal(prosePartitions.openai.length, 1, "the openai row stays in the openai partition");
  assert.deepEqual(prosePartitions.coreweave_forge, [], "the coreweave_forge partition must not claim it");
});

// The Interactions folders mix three kinds of rows: native Gemini creates on /genai, translated creates
// whose raw model names openai/, and a Gemini turn sent through the OpenAI SDK route. Each must land in
// the partition of the provider it reaches, and a filtered run must keep the cleanup step that deletes
// what its producer stored, unless the caller excluded cleanup outright.
const interactionsScratch = mkdtempSync(join(tmpdir(), "filter-collection-interactions-"));
const interactions = {};
try {
  const augmented = join(interactionsScratch, "augmented.json");
  execFileSync("node", [AUGMENT, "--source", SOURCE, "--out", augmented], { stdio: "pipe" });
  const run = (label, args) => {
    const out = join(interactionsScratch, `${label}.json`);
    execFileSync("node", [FILTER, "--source", augmented, "--out", out, ...args], { stdio: "pipe" });
    interactions[label] = rowNames(JSON.parse(readFileSync(out, "utf8"))).map((n) => n.split(" / ")[1].split(" ")[0]);
  };
  run("gemini", ["--provider", "gemini"]);
  run("openai", ["--provider", "openai"]);
  run("cancel", ["--feature", "384.10 gemini"]);
  run("cancelNoCleanup", ["--feature", "384.10 gemini", "--exclude-feature-any", "interactions cleanup:"]);
} finally {
  rmSync(interactionsScratch, { recursive: true, force: true });
}

test("translated Interactions creates run only in the openai partition", () => {
  for (const id of ["384.13", "384.14", "384.15", "384.21"]) {
    assert.ok(interactions.openai.includes(id), `${id} missing from the openai partition`);
    assert.ok(!interactions.gemini.includes(id), `${id} leaked into the gemini partition`);
  }
});

test("a Gemini turn on the OpenAI SDK route runs only in the gemini partition", () => {
  assert.ok(interactions.gemini.includes("382.16"), "382.16 missing from the gemini partition");
  assert.ok(!interactions.openai.includes("382.16"), "382.16 leaked into the openai partition");
});

test("a filtered Interactions run keeps the cleanup of what its producer stored", () => {
  assert.ok(interactions.cancel.includes("384.9"), "the producer is kept");
  assert.ok(interactions.cancel.includes("384.19"), "the cleanup that deletes the producer's run is kept");
});

test("an excluded cleanup step is not added back", () => {
  assert.ok(interactions.cancelNoCleanup.includes("384.10"), "the selected case is kept");
  assert.ok(!interactions.cancelNoCleanup.includes("384.19"), "--exclude-feature-any must drop the cleanup step");
});

test("Gemini-first refusals with an openai fallback stay in the gemini partition", () => {
  for (const id of ["384.20", "384.22"]) {
    assert.ok(interactions.gemini.includes(id), `${id} missing from gemini`);
    assert.ok(!interactions.openai.includes(id), `${id} leaked into openai`);
  }
});

// A filtered run of any folder pulls in the setup and creates its selection reads from, so it must
// also keep the later "cleanup:" rows whose every producer runs, or the run-scoped keys and stored
// objects it made are never deleted. Cleanup of a producer that did not run stays out.
const cleanupScratch = mkdtempSync(join(tmpdir(), "filter-collection-cleanup-"));
let storedResponseOwner;
try {
  const augmented = join(cleanupScratch, "augmented.json");
  execFileSync("node", [AUGMENT, "--source", SOURCE, "--out", augmented], { stdio: "pipe" });
  const out = join(cleanupScratch, "stored-response-owner.json");
  execFileSync("node", [FILTER, "--source", augmented, "--out", out, "--feature", "stored-response-owner,retrieve with key a"], { stdio: "pipe" });
  storedResponseOwner = rowNames(JSON.parse(readFileSync(out, "utf8"))).map((n) => n.split(" / ")[1]);
} finally {
  rmSync(cleanupScratch, { recursive: true, force: true });
}

test("a filtered run keeps every cleanup whose producers it runs", () => {
  assert.ok(storedResponseOwner.includes("openai responses retrieve with key A reads its own response - stored-response-owner"), "the selected case is kept");
  assert.ok(storedResponseOwner.includes("cleanup: openai responses delete with key A - stored-response-owner"), "the cleanup that deletes the created response is kept");
  assert.ok(storedResponseOwner.includes("cleanup: delete run-scoped openai virtual key A - stored-response-owner"), "the cleanup that deletes key A is kept");
  assert.ok(!storedResponseOwner.includes("cleanup: delete run-scoped openai virtual key B - stored-response-owner"), "key B was never created, so its cleanup stays out");
  assert.ok(!storedResponseOwner.includes("cleanup: openai responses delete of the streamed response with key A - stored-response-owner"), "the streamed create did not run, so its cleanup stays out");
});

// A [PROVIDER:x] tag pins a sequence to x even when its names, URLs and models carry another provider's
// keywords: a fireworks openai_config setup row mentions "openai" but must never run in the openai
// partition. Checked on a fixture and on every tagged folder in the real collection, so a new tagged
// sequence is covered without a row here.
const taggedFixture = {
  item: [
    {
      name: "tagged fixture (disable store) [SERIAL] [PROVIDER:fireworks]",
      item: [
        { name: "fireworks setup: turn on openai_config.disable_store", request: { method: "PUT", url: { raw: "{{baseUrl}}/api/providers/fireworks" } } },
        { name: "fireworks/gpt-oss-120b responses", request: { method: "POST", url: { raw: "{{baseUrl}}/v1/responses" }, body: { mode: "raw", raw: "{\"model\": \"fireworks/gpt-oss-120b\"}" } } },
      ],
    },
    { name: "untagged openai row", request: { method: "POST", url: { raw: "{{baseUrl}}/v1/responses" }, body: { mode: "raw", raw: "{\"model\": \"openai/gpt-5.4-mini\"}" } } },
  ],
};
const tagged = {};
const taggedReal = {};
const taggedFolders = [];
const taggedRows = [];
const rowPartitions = {};
const taggedScratch = mkdtempSync(join(tmpdir(), "filter-collection-tagged-"));
try {
  const source = join(taggedScratch, "fixture.json");
  writeFileSync(source, JSON.stringify(taggedFixture));
  for (const provider of ["openai", "fireworks"]) {
    const out = join(taggedScratch, `${provider}.json`);
    execFileSync("node", [FILTER, "--source", source, "--out", out, "--provider", provider], { stdio: "pipe" });
    tagged[provider] = rowNames(JSON.parse(readFileSync(out, "utf8"))).map((n) => n.split(" / ")[1]);
  }
  const augmented = join(taggedScratch, "augmented.json");
  execFileSync("node", [AUGMENT, "--source", SOURCE, "--out", augmented], { stdio: "pipe" });
  const walk = (items) => {
    for (const it of items) {
      if (!Array.isArray(it.item)) continue;
      const m = it.name.match(/\[PROVIDER:([a-z0-9_-]+)\]/i);
      if (m) taggedFolders.push({ name: it.name, provider: m[1].toLowerCase(), rows: rowNames({ item: it.item }).map((n) => n.split(" / ")[1]) });
      else {
        for (const row of it.item) {
          const r = !Array.isArray(row.item) && row.name.match(/\[PROVIDER:([a-z0-9_-]+)\]/i);
          if (r) taggedRows.push({ name: row.name, provider: r[1].toLowerCase() });
        }
        walk(it.item);
      }
    }
  };
  walk(JSON.parse(readFileSync(SOURCE, "utf8")).item || []);
  for (const provider of new Set(taggedFolders.map((f) => f.provider))) {
    const out = join(taggedScratch, `real-${provider}.json`);
    execFileSync("node", [FILTER, "--source", augmented, "--out", out, "--provider", provider, "--only-serial"], { stdio: "pipe" });
    taggedReal[provider] = rowNames(JSON.parse(readFileSync(out, "utf8"))).map((n) => n.split(" / ")[1]);
  }
  // Row tags apply outside the serial pass too, and must beat a keyword in the parent folder's name.
  for (const provider of new Set([...taggedRows.map((r) => r.provider), "openai", "anthropic", "bedrock", "bedrock_mantle", "vertex", "gemini", "fireworks"])) {
    const out = join(taggedScratch, `rows-${provider}.json`);
    execFileSync("node", [FILTER, "--source", augmented, "--out", out, "--provider", provider], { stdio: "pipe" });
    rowPartitions[provider] = rowNames(JSON.parse(readFileSync(out, "utf8"))).map((n) => n.split(" / ").pop());
  }
} finally {
  rmSync(taggedScratch, { recursive: true, force: true });
}

test("every tagged row in the harness is selected by its own provider and by no other", () => {
  assert.ok(taggedRows.length > 0, "the harness has no [PROVIDER:x] rows");
  for (const row of taggedRows) {
    assert.ok(rowPartitions[row.provider].includes(row.name), `${row.name} missing from the ${row.provider} partition`);
    for (const [provider, rows] of Object.entries(rowPartitions)) {
      if (provider !== row.provider) assert.ok(!rows.includes(row.name), `${row.name} leaked into the ${provider} partition`);
    }
  }
});

test("a [PROVIDER:x] folder runs only in x's partition", () => {
  assert.deepEqual(tagged.fireworks, ["fireworks setup: turn on openai_config.disable_store", "fireworks/gpt-oss-120b responses"]);
  assert.deepEqual(tagged.openai, ["untagged openai row"], "the openai keyword must not claim a fireworks-tagged row");
});

test("every tagged folder in the harness is selected whole by its own provider and by no other", () => {
  assert.ok(taggedFolders.length > 0, "the harness has no [PROVIDER:x] folders");
  for (const folder of taggedFolders) {
    for (const row of folder.rows) {
      assert.ok(taggedReal[folder.provider].includes(row), `${row} missing from the ${folder.provider} partition`);
      for (const [provider, rows] of Object.entries(taggedReal)) {
        if (provider !== folder.provider) assert.ok(!rows.includes(row), `${row} (${folder.name}) leaked into the ${provider} partition`);
      }
    }
  }
});

// RERUN_FAILED replays rows that failed. A row tagged [EXPECT-<status>] that got that status passed, so it
// stays out; the same row with another status, an untagged 4xx, an assertion failure, and a script error
// newman lists only in run.failures come back.
const rerunNames = ["expected 404 that got it [EXPECT-404]", "expected 404 that got 500 [EXPECT-404]", "untagged row that got 404", "200 with a failed assertion", "plain pass", "expected 404 with a script error [EXPECT-404]"];
let rerunSelected;
const rerunScratch = mkdtempSync(join(tmpdir(), "filter-collection-rerun-"));
try {
  const source = join(rerunScratch, "fixture.json");
  const report = join(rerunScratch, "report.json");
  const out = join(rerunScratch, "out.json");
  writeFileSync(source, JSON.stringify({ item: rerunNames.map((name) => ({ name, request: { method: "GET", url: { raw: "{{baseUrl}}/health" } } })) }));
  const exec = (name, code, error) => ({ item: { name }, response: { code }, assertions: error ? [{ assertion: "x", error: { message: "boom" } }] : [{ assertion: "x" }] });
  writeFileSync(report, JSON.stringify({ run: { executions: [exec(rerunNames[0], 404), exec(rerunNames[1], 500), exec(rerunNames[2], 404), exec(rerunNames[3], 200, true), exec(rerunNames[4], 200), exec(rerunNames[5], 404)], failures: [{ source: { name: rerunNames[5] }, error: { name: "JSONError", message: "Unexpected token 'N'" }, at: "test-script" }] } }));
  execFileSync("node", [FILTER, "--source", source, "--out", out, "--rerun-failed", "--report", report], { stdio: "pipe" });
  rerunSelected = rowNames(JSON.parse(readFileSync(out, "utf8"))).map((n) => n.split(" / ")[1]);
} finally {
  rmSync(rerunScratch, { recursive: true, force: true });
}

test("a rerun skips rows that got their [EXPECT-<status>] and replays real failures", () => {
  assert.deepEqual(rerunSelected, ["expected 404 that got 500 [EXPECT-404]", "untagged row that got 404", "200 with a failed assertion", "expected 404 with a script error [EXPECT-404]"]);
});

// Explicit "model": "uncensoredlabs/..." ownership must beat keyword-only folder shortcuts such as
// "OpenRouter compatibility", while actual openrouter/... rows stay in the openrouter partition
// and non-UncensoredLabs requests with UncensoredLabs fallbacks stay in their primary provider's partition.
const uncensoredLabsFixture = {
  info: { name: "uncensoredlabs partition fixture", schema: "https://schema.getpostman.com/json/collection/v2.1.0/collection.json" },
  item: [
    {
      name: "OpenRouter compatibility",
      item: [
        {
          name: "uncensoredlabs chat in conflicting OpenRouter folder",
          request: {
            method: "POST",
            url: { raw: "{{baseUrl}}/v1/chat/completions" },
            body: { mode: "raw", raw: JSON.stringify({ model: "uncensoredlabs/deepseek-v4.1-flash-1214", messages: [{ role: "user", content: "hi" }] }) },
          },
        },
        {
          name: "openrouter chat in OpenRouter folder",
          request: {
            method: "POST",
            url: { raw: "{{baseUrl}}/v1/chat/completions" },
            body: { mode: "raw", raw: JSON.stringify({ model: "openrouter/deepseek/deepseek-chat", messages: [{ role: "user", content: "hi" }] }) },
          },
        },
      ],
    },
    {
      name: "UncensoredLabs compatibility",
      item: [
        {
          name: "openrouter chat in UncensoredLabs folder",
          request: {
            method: "POST",
            url: { raw: "{{baseUrl}}/v1/chat/completions" },
            body: { mode: "raw", raw: JSON.stringify({ model: "openrouter/openai/gpt-4o", messages: [{ role: "user", content: "hi" }] }) },
          },
        },
      ],
    },
    {
      name: "OpenAI fallback",
      item: [
        {
          name: "openai primary with uncensoredlabs fallback",
          request: {
            method: "POST",
            url: { raw: "{{baseUrl}}/v1/chat/completions" },
            body: {
              mode: "raw",
              raw: JSON.stringify({
                model: "openai/gpt-4o-mini",
                fallbacks: [{ provider: "uncensoredlabs", model: "uncensoredlabs/glm-5.3-abliterated" }],
                messages: [{ role: "user", content: "hi" }],
              }),
            },
          },
        },
      ],
    },
    {
      name: "Interactions SDK fallback ordering",
      item: [
        {
          name: "interactions openai responses with fallback listed before model",
          request: {
            method: "POST",
            url: { raw: "{{baseUrl}}/openai/v1/responses" },
            body: {
              mode: "raw",
              raw: JSON.stringify({
                fallbacks: [{ provider: "uncensoredlabs", model: "uncensoredlabs/glm-5.3-abliterated" }],
                model: "openai/gpt-4o-mini",
                input: "hi",
              }),
            },
          },
        },
        {
          name: "interactions uncensoredlabs responses on openai sdk route",
          request: {
            method: "POST",
            url: { raw: "{{baseUrl}}/openai/v1/responses" },
            body: {
              mode: "raw",
              raw: JSON.stringify({
                fallbacks: [{ provider: "openai", model: "openai/gpt-4o-mini" }],
                model: "uncensoredlabs/glm-5.3-abliterated",
                input: "hi",
              }),
            },
          },
        },
      ],
    },
  ],
};

const ulPartitions = {};
const ulHarnessPartitions = {};
let ulHarnessRows;
const ulScratch = mkdtempSync(join(tmpdir(), "filter-collection-uncensoredlabs-"));
try {
  const fixturePath = join(ulScratch, "fixture.json");
  writeFileSync(fixturePath, JSON.stringify(uncensoredLabsFixture));
  for (const provider of ["uncensoredlabs", "openrouter", "deepseek", "openai"]) {
    const out = join(ulScratch, `fixture-${provider}.json`);
    execFileSync("node", [FILTER, "--source", fixturePath, "--out", out, "--provider", provider], { stdio: "pipe" });
    ulPartitions[provider] = rowNames(JSON.parse(readFileSync(out, "utf8"))).map((n) => n.split(" / ")[1]);
  }
  const augmented = join(ulScratch, "augmented.json");
  execFileSync("node", [AUGMENT, "--source", SOURCE, "--out", augmented], { stdio: "pipe" });
  ulHarnessRows = rowNames(JSON.parse(readFileSync(augmented, "utf8"))).filter((n) => /uncensoredlabs/i.test(n));
  for (const provider of ["uncensoredlabs", "deepseek", "openrouter", "openai", "anthropic"]) {
    const out = join(ulScratch, `harness-${provider}.json`);
    execFileSync("node", [FILTER, "--source", augmented, "--out", out, "--provider", provider], { stdio: "pipe" });
    ulHarnessPartitions[provider] = rowNames(JSON.parse(readFileSync(out, "utf8")));
  }
} finally {
  rmSync(ulScratch, { recursive: true, force: true });
}

test("explicit uncensoredlabs/ model beats conflicting OpenRouter folder while openrouter/... stays in openrouter", () => {
  assert.deepEqual(
    ulPartitions.uncensoredlabs,
    [
      "uncensoredlabs chat in conflicting OpenRouter folder",
      "interactions uncensoredlabs responses on openai sdk route",
    ],
    "only rows whose top-level model targets uncensoredlabs/ belong in the uncensoredlabs partition",
  );
  assert.deepEqual(
    ulPartitions.openrouter,
    ["openrouter chat in OpenRouter folder", "openrouter chat in UncensoredLabs folder"],
    "openrouter/... rows must remain in the openrouter partition",
  );
  assert.deepEqual(ulPartitions.deepseek, [], "uncensoredlabs/deepseek-... and openrouter/deepseek/... must not leak into deepseek");
  assert.deepEqual(
    ulPartitions.openai,
    [
      "openai primary with uncensoredlabs fallback",
      "interactions openai responses with fallback listed before model",
    ],
    "openai primary rows with uncensoredlabs fallbacks (including fallback-first Interactions SDK routes) must remain in openai",
  );
});

test("real harness UncensoredLabs rows route exclusively to uncensoredlabs", () => {
  assert.ok(ulHarnessRows.length >= 5, `expected at least 5 UncensoredLabs harness rows, got ${ulHarnessRows.length}`);
  const missing = ulHarnessRows.filter((n) => !ulHarnessPartitions.uncensoredlabs.includes(n));
  assert.deepEqual(missing, [], "UncensoredLabs harness rows dropped from uncensoredlabs partition");
  for (const provider of ["deepseek", "openrouter", "openai", "anthropic"]) {
    const leaked = ulHarnessRows.filter((n) => ulHarnessPartitions[provider].includes(n));
    assert.deepEqual(leaked, [], `UncensoredLabs harness rows leaked into ${provider}`);
  }
});

console.log(`${passed} passed`);
