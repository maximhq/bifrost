// Unit tests for provider attribution. Run directly: `node provider-attribution.test.mjs`.
// No test framework needed (the tests/e2e/api dir has no test runner configured), same shape as
// chained-vars.test.mjs next door.
import assert from "node:assert";
import { makeMatchProvider, providerOfFolder, providerOfItem, providerOfLogLine, providerOfRowTag } from "./provider-attribution.mjs";

let passed = 0;
function test(name, fn) {
  fn();
  passed++;
  console.log(`  ok - ${name}`);
}

// The providers a sequential run tracks.
const match = makeMatchProvider((p) => ["openai", "anthropic", "bedrock", "gemini", "vertex", "azure", "huggingface"].includes(p));

// A direct Vertex row, exactly as provider-harness.json carries it: the model
// is a collection variable, and 46 rows look like this.
const vertexRow = {
  name: "vertex/gemini-2.5-pro",
  request: { url: { raw: "{{baseUrl}}/genai/v1beta/models/{{vertexModel}}:generateContent" } },
};
const VERTEX_FOLDER = "7. Vertex (via /genai)";

// What newman prints for that same row once the variables are substituted. The
// literal "vertex" the raw URL matched on is simply gone from this string.
const vertexLogLine = "post http://localhost:8080/genai/v1beta/models/gemini-2.5-pro:generatecontent [200 ok, 1.2kb, 340ms]";

// The bug this file exists for: totals counted under one provider, results
// recorded under another, so vertex can never reach its own total and gemini
// reports passes for requests it never made.
test("a vertex row is attributed the same before and after variable substitution", () => {
  const denominator = providerOfItem(vertexRow, [VERTEX_FOLDER], match);
  const numerator = providerOfLogLine(vertexLogLine, VERTEX_FOLDER, match);
  assert.strictEqual(denominator, "vertex", "denominator should own the row");
  assert.strictEqual(numerator, denominator, "numerator and denominator disagree, so the row is double-booked");
});

// Gemini's own rows travel the same /genai path, so the fix must not simply
// hand every /genai row to vertex.
test("a genuine gemini row is still gemini", () => {
  const geminiRow = {
    name: "gemini/gemini-2.5-flash",
    request: { url: { raw: "{{baseUrl}}/genai/v1beta/models/gemini-2.5-flash:generateContent" } },
  };
  const folder = "10. Feature Variations (per-provider) / Gemini";
  const denominator = providerOfItem(geminiRow, ["Gemini", "GenAI Features"], match);
  const numerator = providerOfLogLine(
    "post http://localhost:8080/genai/v1beta/models/gemini-2.5-flash:generatecontent [200 ok, 1.2kb, 12ms]",
    "GenAI Features",
    match
  );
  assert.strictEqual(denominator, "gemini");
  assert.strictEqual(numerator, "gemini");
  assert.ok(folder);
});

// A row under a heading that names no provider has to keep working off its own
// text, or every cross-cut folder loses attribution entirely.
test("an unattributable folder falls back to the row's own signals", () => {
  const row = {
    name: "openai/gpt-4o-mini",
    request: { url: { raw: "{{baseUrl}}/openai/v1/chat/completions" } },
  };
  const folder = "8.1 Text Chat (non-streaming)";
  assert.strictEqual(providerOfItem(row, [folder], match), "openai");
  assert.strictEqual(
    providerOfLogLine("post http://localhost:8080/openai/v1/chat/completions [200 ok, 1kb, 9ms]", folder, match),
    "openai"
  );
});

test("a Hugging Face folder is attributed to its harness partition", () => {
  const folder = "61. Hugging Face Baseten model discovery (#6631)";
  const row = {
    name: "Hugging Face Baseten models appear in /v1/models - #6631",
    request: { url: { raw: "{{baseUrl}}/v1/models?provider=huggingface" } },
  };
  assert.strictEqual(providerOfItem(row, [folder], match), "huggingface");
  assert.strictEqual(providerOfLogLine("get http://localhost:8080/v1/models?provider=huggingface [200 ok]", folder, match), "huggingface");
});

// Ordering still has to keep the more specific provider ahead of the broader
// one when both keywords are present in a single heading.
test("a Vertex heading that also mentions Gemini stays with vertex", () => {
  assert.strictEqual(
    providerOfLogLine("post http://x/y [200 ok, 1kb, 9ms]", "Vertex Backlog Round 2 (Gemini-on-Vertex variants)", match),
    "vertex"
  );
});

// Baseten rows reach the gateway through /anthropic and name OpenAI-only fields; they belong to
// the baseten partition filter-collection.mjs forks, while Hugging Face's Baseten-hosted rows stay
// with huggingface.
test("Baseten rows stay with baseten and Hugging Face Baseten rows with huggingface", () => {
  const withBaseten = makeMatchProvider((p) => ["openai", "anthropic", "huggingface", "baseten"].includes(p));
  const folder = "337. Baseten provider (baseten provider)";
  const anthropicRoute = {
    name: "/anthropic/v1/messages - Anthropic SDK shape routed to baseten/zai-org/GLM-5.3",
    request: { url: { raw: "{{baseUrl}}/anthropic/v1/messages" } },
  };
  assert.strictEqual(providerOfItem(anthropicRoute, [folder], withBaseten), "baseten");
  assert.strictEqual(providerOfLogLine("post http://localhost:8080/anthropic/v1/messages [200 ok]", folder, withBaseten), "baseten");
  assert.strictEqual(withBaseten("/v1/chat/completions - openai-only fields are dropped - baseten/zai-org/glm-5.3"), "baseten");
  assert.strictEqual(providerOfFolder("61. Hugging Face Baseten model discovery (#6631)", withBaseten), "huggingface");
});

// A [PROVIDER:x] folder is attributed to x alone, the same way filter-collection selects it, even when
// its rows name other providers; an inactive tagged provider stays unattributed rather than falling to
// a keyword owner.
test("a [PROVIDER:x] folder is attributed to its tag", () => {
  const folder = "440.D bedrock_mantle (disable store) [SERIAL] [PROVIDER:bedrock_mantle]";
  const withMantle = makeMatchProvider((p) => ["openai", "bedrock", "bedrock_mantle"].includes(p));
  const row = { name: "440.15 bedrock_mantle/openai.gpt-5.6-terra /v1/responses store true", request: { url: { raw: "{{baseUrl}}/v1/responses" } } };
  assert.strictEqual(providerOfItem(row, ["440. openai_config.disable_store", folder], withMantle), "bedrock_mantle");
  assert.strictEqual(providerOfLogLine("post http://localhost/v1/responses [200 ok]", folder, withMantle), "bedrock_mantle");
  const fireworksFolder = "440.B fireworks (disable store) [SERIAL] [PROVIDER:fireworks]";
  assert.strictEqual(providerOfFolder(fireworksFolder, withMantle), null, "an inactive tagged provider must not fall to openai");
  assert.strictEqual(providerOfItem({ name: "fireworks setup: turn on openai_config.disable_store", request: { url: { raw: "{{baseUrl}}/api/providers/fireworks" } } }, [fireworksFolder], withMantle), null);
});

test("a tag resolves by exact identity against the active providers", () => {
  const withFireworks = makeMatchProvider((p) => ["openai", "fireworks"].includes(p));
  const fwFolder = "440.B fireworks (disable store) [SERIAL] [PROVIDER:fireworks]";
  const fwRow = { name: "440.6 fireworks setup: turn on openai_config.disable_store", request: { url: { raw: "{{baseUrl}}/api/providers/fireworks" } } };
  assert.strictEqual(providerOfItem(fwRow, [fwFolder], withFireworks), "fireworks", "an active tag outside MATCH_ORDER still owns its rows");
  assert.strictEqual(providerOfFolder(fwFolder, withFireworks), "fireworks");
  const bedrockOnly = makeMatchProvider((p) => ["openai", "bedrock"].includes(p));
  const mantleFolder = "440.D bedrock_mantle (disable store) [SERIAL] [PROVIDER:bedrock_mantle]";
  const mantleRow = { name: "440.15 bedrock_mantle/openai.gpt-5.6-terra", request: { url: { raw: "{{baseUrl}}/v1/responses" } } };
  assert.strictEqual(providerOfFolder(mantleFolder, bedrockOnly), null, "an inactive mantle tag must not fall to bedrock by keyword");
  assert.strictEqual(providerOfItem(mantleRow, [mantleFolder], bedrockOnly), null);
});

test("a row's own tag outranks its folder's on both the item and the log side", () => {
  const m = makeMatchProvider((p) => ["openai", "vertex"].includes(p));
  const folder = "mixed (x) [PROVIDER:openai]";
  const row = { name: "vertex row [PROVIDER:vertex]", request: { url: { raw: "{{baseUrl}}/v1/responses" } } };
  const denominator = providerOfItem(row, [folder], m);
  const numerator = providerOfRowTag(row.name, m) || providerOfLogLine("post http://localhost/v1/responses [200 ok]", folder, m);
  assert.strictEqual(denominator, "vertex");
  assert.strictEqual(numerator, denominator, "the log side must credit the row's tag, not the folder's");
  assert.strictEqual(providerOfRowTag("untagged row", m), undefined, "an untagged row falls through to the folder");
  assert.strictEqual(providerOfRowTag("row [PROVIDER:fireworks]", m), null, "an inactive row tag is unattributed");
});

test("a log line under an untracked tagged folder is no one's, even when its URL names a tracked provider", () => {
  const bedrockOnly = makeMatchProvider((p) => ["openai", "bedrock"].includes(p));
  const folder = "455.D bedrock_mantle (disable store) [SERIAL] [PROVIDER:bedrock_mantle]";
  assert.strictEqual(providerOfLogLine("post http://localhost/bedrock/v1/responses [200 ok]", folder, bedrockOnly), null);
  assert.strictEqual(providerOfLogLine("post http://localhost/bedrock/v1/responses [200 ok]", "bedrock rows", bedrockOnly), "bedrock", "an untagged folder still falls back to the URL");
});

// Alchemy rows embed upstream vendor names in model ids (such as
// alchemy/openai/whisper-large-v3-turbo), so openai must not claim them.
test("Alchemy rows stay with alchemy even when the model id names openai", () => {
  const withAlchemy = makeMatchProvider((p) => ["openai", "anthropic", "alchemy"].includes(p));
  const folder = "451. Alchemy provider (alchemy provider)";
  const whisperRow = {
    name: "/v1/audio/transcriptions - transcribe audio through Alchemy - alchemy/openai/whisper-large-v3-turbo",
    request: { url: { raw: "{{baseUrl}}/v1/audio/transcriptions" } },
  };
  assert.strictEqual(providerOfItem(whisperRow, [folder], withAlchemy), "alchemy");
  assert.strictEqual(
    providerOfLogLine("post http://localhost:8080/v1/audio/transcriptions [200 ok]", folder, withAlchemy),
    "alchemy"
  );
  assert.strictEqual(
    withAlchemy("/v1/audio/transcriptions - transcribe audio through alchemy - alchemy/openai/whisper-large-v3-turbo"),
    "alchemy"
  );
  assert.strictEqual(
    withAlchemy("/v1/chat/completions - answer through the alchemy chat api - alchemy/zai-org/glm-5.3"),
    "alchemy"
  );
});

test("UncensoredLabs rows stay with uncensoredlabs even when model ids contain deepseek", () => {
  const withUncensoredLabs = makeMatchProvider((p) => ["openai", "deepseek", "uncensoredlabs"].includes(p));
  const folder = "600. UncensoredLabs provider (uncensoredlabs provider)";
  const chatRow = {
    name: "/v1/chat/completions - answer through the UncensoredLabs chat API - uncensoredlabs/deepseek-v4.1-flash-1214",
    request: { url: { raw: "{{baseUrl}}/v1/chat/completions" } },
  };
  assert.strictEqual(providerOfItem(chatRow, [folder], withUncensoredLabs), "uncensoredlabs");
  assert.strictEqual(providerOfLogLine("post http://localhost:8080/v1/chat/completions [200 ok]", folder, withUncensoredLabs), "uncensoredlabs");
  assert.strictEqual(withUncensoredLabs("/v1/chat/completions - uncensoredlabs/deepseek-v4.1-flash-1214"), "uncensoredlabs");
  assert.strictEqual(withUncensoredLabs("/v1/chat/completions - deepseek/deepseek-chat"), "deepseek");
  assert.strictEqual(withUncensoredLabs("/v1/chat/completions - openai/gpt-4o-mini mentioning uncensoredlabs"), "openai");
});

console.log(`\n${passed} passed`);

// Body prose is not identity: an OpenAI row whose prompt mentions Alchemy stays with openai,
// matching filter-collection.mjs, while a body that names an alchemy/ model still counts.
test("a prompt that mentions Alchemy does not move a row to alchemy", () => {
  const m = makeMatchProvider((p) => ["openai", "alchemy"].includes(p));
  const row = (model) => ({
    name: "cross-cut chat row",
    request: {
      url: { raw: "{{baseUrl}}/v1/chat/completions" },
      body: { mode: "raw", raw: JSON.stringify({ model, messages: [{ role: "user", content: "Explain Alchemy Inference" }] }) },
    },
  });
  assert.strictEqual(providerOfItem(row("openai/gpt-4o-mini"), ["cross-cut"], m), "openai");
  assert.strictEqual(providerOfItem(row("alchemy/zai-org/GLM-5.3"), ["cross-cut"], m), "alchemy");
  const form = {
    name: "cross-cut transcription row",
    request: {
      url: { raw: "{{baseUrl}}/v1/audio/transcriptions" },
      body: { mode: "formdata", formdata: [{ key: "model", value: "alchemy/openai/whisper-large-v3-turbo" }] },
    },
  };
  assert.strictEqual(providerOfItem(form, ["cross-cut"], m), "alchemy");
});
