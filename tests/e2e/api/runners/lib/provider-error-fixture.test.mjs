// Tests provider-error-fixture.mjs through a running instance. Run directly:
// `node provider-error-fixture.test.mjs`.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { dirname, join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const FIXTURE = join(dirname(fileURLToPath(import.meta.url)), "..", "provider-error-fixture.mjs");

// startFixture boots the fixture on a random port and resolves once it listens. The returned post
// sends one request (a chat completion unless path and method say otherwise; a GET sends no body)
// and, when the fixture does not answer, fails with what it printed on its way out.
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
  const post = async (body, path = "/v1/chat/completions", headers = {}, method = "POST") => {
    try {
      return await fetch(`http://127.0.0.1:${port}${path}`, {
        method,
        headers: { "Content-Type": "application/json", ...headers },
        body: method === "GET" ? undefined : JSON.stringify(body),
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

// upstream-malformed-json answers with a body that is not JSON, streamed or not, and the fixture keeps serving.
test("upstream-malformed-json answers its body on a streamed request and the fixture keeps serving", async (t) => {
  const post = await startFixture(t);
  const body = '{"id": "chatcmpl-x", malformed-payload-marker not json';
  const streamed = await post({ model: "upstream-malformed-json", stream: true, messages: [{ role: "user", content: "hi" }] });
  assert.equal(streamed.status, 200);
  assert.equal(await streamed.text(), body);
  const unary = await post({ model: "upstream-malformed-json", messages: [{ role: "user", content: "hi" }] });
  assert.equal(unary.status, 200);
  assert.equal(await unary.text(), body);
  const ok = await post({ model: "upstream-ok", messages: [{ role: "user", content: "hi" }] });
  assert.equal(ok.status, 200, "a valid request after the streamed malformed one");
});

// The Anthropic batch msgbatch_malformed_line has one result line and one line that is not JSON.
test("the malformed-line batch results answer one result line and one line that is not JSON", async (t) => {
  const post = await startFixture(t);
  const res = await post(undefined, "/v1/messages/batches/msgbatch_malformed_line/results", {}, "GET");
  assert.equal(res.status, 200);
  const lines = (await res.text()).split("\n");
  assert.equal(lines.length, 3, "two lines and a final newline");
  assert.equal(JSON.parse(lines[0]).custom_id, "r1");
  assert.equal(lines[1], '{"custom_id": "r2", malformed-line-marker not json');
  assert.equal(lines[2], "");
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

// The error-body models answer their status with the body each declares: an encoding
// the gateway does not decode, a body past 600 KiB, and a body that stops arriving.
test("the error-body models answer their status and body, and the stalled one stops sending", async (t) => {
  const post = await startFixture(t);
  const encoded = await post({ model: "upstream-error-encoding", stream: true, messages: [{ role: "user", content: "hi" }] });
  assert.equal(encoded.status, 502);
  assert.equal(encoded.headers.get("content-encoding"), "compress");
  await encoded.body.cancel();

  const oversized = await post({ model: "upstream-error-oversized", stream: true, messages: [{ role: "user", content: "hi" }] });
  assert.equal(oversized.status, 400);
  const message = (await oversized.json()).error.message;
  assert.ok(message.startsWith("oversized-error-marker "), message.slice(0, 40));
  assert.ok(message.length > 600 * 1024, `message is ${message.length} bytes`);

  const stalled = await post({ model: "upstream-error-stalled", stream: true, messages: [{ role: "user", content: "hi" }] });
  assert.equal(stalled.status, 502);
  assert.equal(stalled.headers.get("content-length"), "1000");
  const reader = stalled.body.getReader();
  const marker = '{"error":{"message":"stalled upstream error body marker';
  const decoder = new TextDecoder();
  let received = "";
  while (received.length < marker.length) {
    const chunk = await reader.read();
    assert.ok(!chunk.done, `the body ended after ${JSON.stringify(received)}`);
    received += decoder.decode(chunk.value, { stream: true });
  }
  assert.equal(received, marker);
  const next = await Promise.race([reader.read().then(() => "more"), new Promise((resolve) => setTimeout(() => resolve("stalled"), 500))]);
  assert.equal(next, "stalled", "the body went on arriving");
  await reader.cancel();

  const ok = await post({ model: "upstream-ok", messages: [{ role: "user", content: "hi" }] });
  assert.equal(ok.status, 200, "a valid request after the error-body models");
});
