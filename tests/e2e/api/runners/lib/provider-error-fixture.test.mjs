// Tests provider-error-fixture.mjs through a running instance. Run directly:
// `node provider-error-fixture.test.mjs`.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { connect } from "node:net";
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
  post.base = `http://127.0.0.1:${port}`;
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

// A background client answers its start once upstream-marked holds its request and its finish with the
// response, while other requests on the same model are answered in between.
test("a background client's request is held until it is finished", async (t) => {
  const post = await startFixture(t);
  const auth = { Authorization: "Bearer test-key" };
  const chat = (text) => ({ model: "upstream-marked~t", messages: [{ role: "user", content: text }] });
  const start = (name, text) => post({ url: `${post.base}/v1/chat/completions`, headers: auth, body: JSON.stringify(chat(text)) }, `/__clients/${name}/start`);
  assert.equal((await start("slow", "HOLD=slow FAIL")).status, 200);
  assert.equal((await post(chat("hello"), undefined, auth)).status, 200, "another request is answered while one is held");
  assert.equal((await post({}, "/__clients/slow/finish")).status, 503);
  assert.equal((await post({}, "/__clients/slow/finish")).status, 404, "a finished client is gone");
  assert.equal((await start("early", "hello")).status, 409, "a request that is not held is reported");
});

// The client's WebSocket turns against the fixture's own Responses WebSocket, whose refusal of an
// unknown event is worded as the gateway's, including a message that needs a 16-bit frame length.
test("a client's WebSocket turns complete or fail by their text", async (t) => {
  const post = await startFixture(t);
  const turn = async (input) => {
    const res = await post({ url: `${post.base}/v1/responses`, headers: { Authorization: "Bearer test-key~k1" }, event: { type: "response.create", model: "upstream-marked~t", input } }, "/__clients/ws/turn");
    return res.json();
  };
  assert.equal((await turn("hello")).response.id, "resp_ws_k1_1");
  assert.equal((await turn("x".repeat(3000))).response.id, "resp_ws_k1_2");
  assert.equal((await turn("FAIL")).error.message, "WebSocket turn failed on k1");
  assert.equal((await turn("hello")).response.id, "resp_ws_k1_4", "the connection outlives a failed turn");
});

// A name stays with its client: replacing a held request would leave it waiting with nothing to release it.
test("a client's name is not taken over while it is in use", async (t) => {
  const post = await startFixture(t);
  const auth = { Authorization: "Bearer test-key~k1" };
  const start = (name) =>
    post({ url: `${post.base}/v1/chat/completions`, headers: auth, body: JSON.stringify({ model: "upstream-marked~t", messages: [{ role: "user", content: `HOLD=${name} hello` }] }) }, `/__clients/${name}/start`);
  const turn = (name) =>
    post({ url: `${post.base}/v1/responses`, headers: auth, event: { type: "response.create", model: "upstream-marked~t", input: "hello" } }, `/__clients/${name}/turn`);
  assert.equal((await start("held")).status, 200);
  assert.equal((await start("held")).status, 409, "a second start");
  assert.equal((await turn("held")).status, 409, "a turn on a held request");
  assert.equal((await post({}, "/__clients/held/finish")).status, 200, "the first request is still the one released");
  assert.equal((await start("held")).status, 200, "a finished client's name is free again");
  assert.equal((await turn("ws")).status, 200);
  assert.equal((await start("ws")).status, 409, "a start on a WebSocket");
  assert.equal((await post({}, "/__clients/ws/finish")).status, 409, "a finish on a WebSocket");
  const held = await post({ model: "upstream-marked", messages: [{ role: "user", content: "HOLD=ws hello" }] }, "/v1/chat/completions", auth);
  assert.equal(held.status, 409, "a request held by a WebSocket");
  assert.equal((await held.json()).error.code, "client_conflict");
  assert.equal((await turn("ws")).status, 200, "the WebSocket is still open");
});

test("a malformed client request or WebSocket message is refused and the fixture keeps serving", { timeout: 10000 }, async (t) => {
  const post = await startFixture(t);
  const headers = { Authorization: "Bearer test-key~k1" };
  for (const action of ["start", "turn"]) {
    for (const body of ["", "{", "null"]) {
      const res = await fetch(`${post.base}/__clients/bad/${action}`, { method: "POST", body });
      assert.equal(res.status, 400, `${action} with body ${JSON.stringify(body)}`);
      assert.equal((await res.json()).error.code, "bad_client_request");
    }
  }
  const ws = new WebSocket(`${post.base.replace("http", "ws")}/v1/responses`, { headers });
  t.after(() => ws.close());
  await new Promise((resolve, reject) => {
    ws.addEventListener("open", resolve, { once: true });
    ws.addEventListener("error", reject, { once: true });
  });
  const badFields = ['{"type":{"toString":null}}', '{"type":"response.create"}', '{"type":"response.create","model":{"toString":null}}'];
  for (const message of ["{", "null", ...badFields]) {
    const answer = new Promise((resolve) => ws.addEventListener("message", ({ data }) => resolve(JSON.parse(data)), { once: true }));
    ws.send(message);
    assert.equal((await answer).error.code, "invalid_event", `message ${message}`);
  }
  assert.equal((await post({}, "/__clients/bad/finish")).status, 404, "no refused request left a client");
});

test("a WebSocket turn split into several frames is answered once", { timeout: 10000 }, async (t) => {
  const post = await startFixture(t);
  const { hostname, port } = new URL(post.base);
  const socket = connect(Number(port), hostname);
  t.after(() => socket.destroy());
  let received = Buffer.alloc(0);
  const until = (done) =>
    new Promise((resolve, reject) => {
      const fail = (why) => reject(new Error(`${why}: ${received.toString("latin1")}`));
      setTimeout(fail, 5000, "the fixture did not answer in time").unref();
      socket.once("close", () => fail("the fixture closed the socket"));
      const check = () => done() && resolve();
      socket.on("data", check);
      check();
    });
  socket.on("data", (c) => (received = Buffer.concat([received, c])));
  socket.write(
    "GET /v1/responses HTTP/1.1\r\nHost: fixture\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
      "Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nAuthorization: Bearer test-key~k1\r\n\r\n",
  );
  await until(() => received.includes("\r\n\r\n"));
  received = Buffer.alloc(0);
  // The whole frames received so far, by opcode and text. The fixture's are unmasked and under 64 KiB.
  const frames = () => {
    const out = [];
    for (let at = 0; at + 2 <= received.length; ) {
      const long = received[at + 1] === 126;
      const from = at + (long ? 4 : 2);
      if (received.length < from) break;
      const end = from + (long ? received.readUInt16BE(at + 2) : received[at + 1]);
      if (received.length < end) break;
      out.push({ opcode: received[at] & 15, text: received.toString("utf8", from, end) });
      at = end;
    }
    return out;
  };
  // A client masks its frames; a mask of zeros leaves the payload as it is.
  const send = (first, payload) => {
    const size = Buffer.alloc(2);
    size.writeUInt16BE(payload.length);
    socket.write(Buffer.concat([Buffer.from([first, 0x80 | 126]), size, Buffer.alloc(4), payload]));
  };
  const turn = Buffer.from(JSON.stringify({ type: "response.create", model: "upstream-marked", input: "é".repeat(5000) }));
  // The second cut falls inside a two-byte character; a ping may come between the frames.
  const cut = turn.indexOf("é") + 4001;
  send(0x01, turn.subarray(0, 20));
  send(0x00, turn.subarray(20, cut));
  send(0x89, Buffer.from("between"));
  send(0x80, turn.subarray(cut));
  // Frames are answered in order, so once this ping is, nothing more follows for the turn.
  send(0x89, Buffer.from("after"));
  await until(() => frames().some((f) => f.opcode === 10 && f.text === "after"));
  const [between, answer, ...rest] = frames();
  assert.deepEqual(between, { opcode: 10, text: "between" }, "no frame of the turn is answered on its own");
  assert.equal(answer.opcode, 1);
  const event = JSON.parse(answer.text);
  assert.equal(event.type, "response.completed", answer.text);
  assert.equal(event.response.id, "resp_ws_k1_1", "the turn counts once");
  assert.deepEqual(rest, [{ opcode: 10, text: "after" }], "the turn is answered once");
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
