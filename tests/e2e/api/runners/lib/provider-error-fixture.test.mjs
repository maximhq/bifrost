// Tests provider-error-fixture.mjs through a running instance. Run directly:
// `node provider-error-fixture.test.mjs`.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { dirname, join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const FIXTURE = join(dirname(fileURLToPath(import.meta.url)), "..", "provider-error-fixture.mjs");

// startFixture boots the fixture on a random port and resolves once it listens. The returned post
// sends one chat completion and, when the fixture does not answer, fails with what it printed on its
// way out.
async function startFixture(t) {
  const port = 20000 + Math.floor(Math.random() * 20000);
  const child = spawn(process.execPath, [FIXTURE], {
    env: { ...process.env, PROVIDER_ERROR_FIXTURE_PORT: String(port) },
    stdio: ["ignore", "pipe", "pipe"],
  });
  t.after(() => child.kill());
  let output = "";
  child.stderr.on("data", (c) => (output += c));
  await new Promise((resolve, reject) => {
    child.stdout.on("data", (c) => {
      output += c;
      if (output.includes("listening")) resolve();
    });
    child.on("exit", (code) => reject(new Error(`the fixture exited (${code}) before it listened: ${output}`)));
  });
  const post = async (body, path = "/v1/chat/completions", headers = {}) => {
    try {
      return await fetch(`http://127.0.0.1:${port}${path}`, {
        method: "POST",
        headers: { "Content-Type": "application/json", ...headers },
        body: JSON.stringify(body),
      });
    } catch (err) {
      assert.fail(`the fixture stopped answering (${err.cause?.code || err.message}): ${output}`);
    }
  };
  return post;
}

// The request's model picks the fixture's behaviour. A model that is not a string names none, so it
// gets the unknown-model answer; it must not stop the one fixture every folder-185 request shares.
test("a model that is not a string is an unknown model and the fixture keeps serving", async (t) => {
  const post = await startFixture(t);
  for (const model of [1, true, { name: "upstream-ok" }, ["upstream-ok"]]) {
    const res = await post({ model, messages: [{ role: "user", content: "hi" }] });
    assert.equal(res.status, 404, `model ${JSON.stringify(model)}`);
    assert.equal((await res.json()).error.code, "model_not_found", `model ${JSON.stringify(model)}`);
  }
  const ok = await post({ model: "upstream-ok", messages: [{ role: "user", content: "hi" }] });
  assert.equal(ok.status, 200, "a valid request after the malformed ones");
});

test("filtered Live create checks accounting events and unchanged command permissions", async (t) => {
  const post = await startFixture(t);
  const top = ["session.started", "session.updated", "session.closed", "session.usage.updated", "session.delegation.created", "session.input_transcript.delta", "session.output_transcript.delta", "error"];
  const nested = ["response.output_item.done", "response.completed", "response.incomplete", "response.failed"];
  const required = [...top.map((type) => ({ type })), ...nested.map((type) => ({ type: "response.event", response_event: type }))];
  const create = (events, commands = ["session.close"]) => post({
    session: {
      model: "gpt-live-1",
      instructions: "filtered-live-create-test",
      client: { data_channel: { allowed_server_events: events, allowed_client_events: commands } },
    },
    transport: { type: "webrtc", sdp: "offer" },
  }, "/v1/live/sessions");
  for (const events of [[], required.filter((event) => event.response_event !== "response.completed")]) {
    const response = await create(events);
    assert.equal(response.status, 400);
    assert.equal((await response.json()).error.code, "missing_gateway_events");
  }
  const changed = await create(required, "all");
  assert.equal(changed.status, 400);
  assert.equal((await changed.json()).error.code, "changed_client_permissions");
  const complete = await create(required);
  assert.equal(complete.status, 201);
  assert.equal((await complete.json()).transport.sdp, "invalid SDP answer");
});

test("upstream-zero-cost reports a zero usage.cost", async (t) => {
  const post = await startFixture(t);
  const plain = await post({ model: "upstream-zero-cost", messages: [{ role: "user", content: "hi" }] });
  assert.equal(plain.status, 200);
  assert.equal((await plain.json()).usage.cost, 0);
  const streamed = await post({ model: "upstream-zero-cost", messages: [{ role: "user", content: "hi" }], stream: true, stream_options: { include_usage: true } });
  assert.equal(streamed.status, 200);
  const usage = (await streamed.text()).split("\n")
    .filter((line) => line.startsWith("data: {"))
    .map((line) => JSON.parse(line.slice(6)))
    .find((chunk) => chunk.usage);
  assert.equal(usage && usage.usage.cost, 0);
});

test("embeddings take a string or a non-empty list of strings, and refuse a request without one", async (t) => {
  const post = await startFixture(t);
  for (const input of ["say hello", ["TIER=COMPLEX", "say hello"]]) {
    const res = await post({ model: "embed", input }, "/v1/embeddings");
    assert.equal(res.status, 200, JSON.stringify(input));
    const body = await res.json();
    assert.equal(body.data.length, Array.isArray(input) ? input.length : 1);
  }
  for (const body of [{ model: "embed" }, { model: "embed", input: [] }, { model: "embed", input: [1, 2] }, { model: "embed", input: null }]) {
    const res = await post(body, "/v1/embeddings");
    assert.equal(res.status, 400, JSON.stringify(body));
  }
});

test("the llm classifier's tier comes from the user message, not the system prompt", async (t) => {
  const post = await startFixture(t);
  const classify = async (messages) => {
    const res = await post({ model: "classify", messages });
    assert.equal(res.status, 200);
    return (await res.json()).choices[0].message.content;
  };
  assert.equal(await classify([{ role: "system", content: "classify this" }, { role: "user", content: "TIER=COMPLEX design a cache" }]), JSON.stringify({ tier: "COMPLEX" }));
  assert.equal(await classify([{ role: "system", content: "TIER=SIMPLE" }, { role: "user", content: "design a cache" }]), "no idea", "a marker only in the system prompt gives no tier");
});

test("the decision classifier's tier comes from the latest user message, not the questions", async (t) => {
  const post = await startFixture(t);
  const decide = async (body) => {
    const res = await post({ model: "decide", ...body }, "/v1/decisions");
    assert.equal(res.status, 200);
    return (await res.json()).answers[0].choice;
  };
  const questions = [{ type: "choice", name: "tier", instructions: "pick a tier" }];
  assert.equal(await decide({ input: [{ role: "user", content: "TIER=MEDIUM summarize this" }], questions }), "MEDIUM");
  assert.equal(
    await decide({ input: [{ role: "user", content: "summarize this" }], questions: [{ type: "choice", name: "tier", instructions: "TIER=COMPLEX" }] }),
    "UNKNOWN",
    "a marker only in the questions gives no tier",
  );
});

// The rerank route keys its hit count and error message on the model. One that is not a string,
// even an object whose toString is not callable, is an unknown model and the fixture keeps serving.
test("a rerank model that is not a string is an unknown model and the fixture keeps serving", async (t) => {
  const post = await startFixture(t);
  const auth = { Authorization: "Bearer test-key" };
  for (const model of [{ toString: null }, 1, ["upstream-rerank-voyage"]]) {
    const res = await post({ model, query: "q", documents: [] }, "/v1/rerank", auth);
    assert.equal(res.status, 404, `model ${JSON.stringify(model)}`);
    assert.equal((await res.json()).error.code, "model_not_found", `model ${JSON.stringify(model)}`);
  }
  const ok = await post({ model: "upstream-rerank-voyage", query: "q", documents: ["a", "b"] }, "/v1/rerank", auth);
  assert.equal(ok.status, 200, "a valid rerank after the malformed ones");
  assert.deepEqual((await ok.json()).data.map((d) => d.index), [1, 0]);
});

// A rerank body that parses but is not an object (null, a number, an array) is refused as invalid_body
// instead of being read for a model, and the fixture keeps serving.
test("a rerank body that is not a JSON object is refused and the fixture keeps serving", async (t) => {
  const post = await startFixture(t);
  const auth = { Authorization: "Bearer test-key" };
  for (const body of [null, 42, []]) {
    const res = await post(body, "/v1/rerank", auth);
    assert.equal(res.status, 400, `body ${JSON.stringify(body)}`);
    assert.equal((await res.json()).error.code, "invalid_body", `body ${JSON.stringify(body)}`);
  }
  const ok = await post({ model: "upstream-rerank-voyage", query: "q", documents: ["a", "b"] }, "/v1/rerank", auth);
  assert.equal(ok.status, 200, "a valid rerank after the malformed ones");
  assert.deepEqual((await ok.json()).data.map((d) => d.index), [1, 0]);
});

test("a realtime client secret is minted, and a session create is not answered", async (t) => {
  const post = await startFixture(t);
  const minted = await post({ session: { type: "realtime", model: "gpt-realtime" } }, "/v1/realtime/client_secrets");
  assert.equal(minted.status, 200);
  const secret = await minted.json();
  assert.equal(secret.value, "ek_fixture");
  assert.ok(secret.expires_at > Date.now() / 1000, "the secret has not expired");
  assert.equal((await post({}, "/v1/realtime/calls")).status, 404);
});

test("upstream-stall streams its first content chunk and then keeps the connection open", async (t) => {
  const post = await startFixture(t);
  const res = await post({ model: "upstream-stall~t1", messages: [{ role: "user", content: "hi" }], stream: true });
  assert.equal(res.status, 200);
  const reader = res.body.getReader();
  const decoder = new TextDecoder();
  let text = "";
  while (!text.includes('"content":"hello"')) {
    const { value, done } = await reader.read();
    assert.equal(done, false, `the stream ended before its first content chunk: ${text}`);
    text += decoder.decode(value, { stream: true });
  }
  assert.ok(!text.includes("[DONE]"), text);
  // Nothing more arrives, and the connection stays open, for well past a request deadline in the harness.
  const next = await Promise.race([reader.read().then(() => "data"), new Promise((r) => setTimeout(() => r("silent"), 1500))]);
  assert.equal(next, "silent");
  await reader.cancel();
});

// readUntil reads a streamed fixture answer through the end of the event marker starts (its
// terminating blank line), failing if the body ends first. It returns that text and, separately,
// whatever arrived after that blank line in the same reads (rest), so a caller can require the
// fixture to send nothing more, however the transport splits it.
async function readUntil(reader, marker) {
  const decoder = new TextDecoder();
  let text = "";
  const end = () => {
    const at = text.indexOf(marker);
    const blank = at === -1 ? -1 : text.indexOf("\n\n", at);
    return blank === -1 ? -1 : blank + 2;
  };
  while (end() === -1) {
    const { value, done } = await reader.read();
    assert.equal(done, false, `the stream ended before ${marker}: ${text}`);
    text += decoder.decode(value, { stream: true });
  }
  const at = end();
  return { text: text.slice(0, at), rest: text.slice(at) };
}

test("upstream-responses-tool-stall streams one complete function call and then stays open before the response completes", async (t) => {
  const post = await startFixture(t);
  const res = await post({ model: "upstream-responses-tool-stall~t1", input: "hi", stream: true }, "/v1/responses");
  assert.equal(res.status, 200);
  const reader = res.body.getReader();
  const { text, rest } = await readUntil(reader, "event: response.output_item.done\n");
  assert.ok(text.includes('"arguments":"{}"') && text.includes('"name":"list"'), text);
  assert.ok(!text.includes("response.completed"), text);
  assert.equal(rest, "", "the fixture sent more after the function call");
  const next = await Promise.race([reader.read().then(() => "data"), new Promise((r) => setTimeout(() => r("silent"), 1500))]);
  assert.equal(next, "silent");
  await reader.cancel();
});

test("upstream-image-error streams a partial image and then an error event; upstream-image-stall stays open after the partial image", async (t) => {
  const post = await startFixture(t);
  const failed = await post({ model: "upstream-image-error~t1", prompt: "a red square", stream: true }, "/v1/images/generations");
  assert.equal(failed.status, 200);
  const body = await failed.text();
  const events = body.split("\n\n").filter(Boolean).map((e) => e.split("\n")[0]);
  assert.deepEqual(events, ["event: image_generation.partial_image", "event: error"], body);
  assert.ok(body.includes('"code":"image_generation_failed"'), body);
  const stalled = await post({ model: "upstream-image-stall~t1", prompt: "a red square", stream: true }, "/v1/images/generations");
  const reader = stalled.body.getReader();
  const { rest } = await readUntil(reader, "event: image_generation.partial_image\n");
  assert.equal(rest, "", "the fixture sent more after the partial image");
  const next = await Promise.race([reader.read().then(() => "data"), new Promise((r) => setTimeout(() => r("silent"), 1500))]);
  assert.equal(next, "silent");
  await reader.cancel();
  const unknown = await post({ model: "upstream-ok", prompt: "a red square", stream: true }, "/v1/images/generations");
  assert.equal(unknown.status, 404);
});
