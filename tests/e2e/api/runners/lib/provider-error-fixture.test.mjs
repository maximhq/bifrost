// Tests provider-error-fixture.mjs through a running instance. Run directly:
// `node provider-error-fixture.test.mjs`.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import http from "node:http";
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
        body: typeof body === "string" ? body : JSON.stringify(body),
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
  assert.equal((await post({}, "/v1/realtime/calls?model=gpt-realtime")).status, 404);
});

// signalCall opens a call on model and startSession a WebSocket on url, each through the fixture.
const KEY = { Authorization: "Bearer test-key" };
const signalCall = (post, model, headers = KEY) => post("v=0", `/v1/realtime/calls?model=${model}`, { ...headers, "Content-Type": "application/sdp" });
const startSession = (post, session) => post({ headers: KEY, until: "response.done", ...session }, "/__realtime");

test("a realtime-ok model answers a call, its sideband and a session of its own", async (t) => {
  const post = await startFixture(t);
  const call = await signalCall(post, "realtime-ok~a");
  assert.equal(call.status, 201);
  assert.equal(await call.text(), "v=0\r\ns=realtime-ok~a\r\n");
  const callID = call.headers.get("location").match(/^\/v1\/realtime\/calls\/(rtc_.+)$/)[1];

  const run = async (query, session) => {
    const url = `${call.url.split("/v1/")[0]}/v1/realtime?${query}`;
    return (await (await startSession(post, { url, ...session })).json()).data[0];
  };
  for (const [query, attached] of [["model=realtime-ok~a", undefined], [`model=realtime-ok~a&call_id=${callID}`, callID]]) {
    const ran = await run(query);
    assert.equal(ran.status, 101, query);
    assert.deepEqual(ran.events.map((e) => e.type), ["session.created", "response.created", "response.done"], query);
    assert.equal(ran.events[0].session.model, "realtime-ok~a", query);
    assert.equal(ran.events[0].session.call_id, attached, query);
    assert.equal(ran.events[2].response.usage.total_tokens, 30, query);
  }
  for (const [query, status, session] of [
    ["model=gpt-realtime", 404],
    ["model=realtime-ok~a&call_id=rtc_unknown", 404],
    ["model=realtime-ok~a&call_id=", 404],
    ["model=realtime-ok~a", 401, { headers: {} }],
  ]) {
    const refused = await run(query, session);
    assert.equal(refused.status, status, query);
    assert.deepEqual(refused.events, [], query);
  }
  assert.equal((await signalCall(post, "realtime-ok~a", {})).status, 401);
  assert.equal((await post({}, "/v1/realtime/calls?model=realtime-ok~a", KEY)).status, 400);
});

// A session that cannot run is answered, and the fixture, which other scenarios share, keeps running.
test("a session that fails is answered and the fixture keeps serving", async (t) => {
  const post = await startFixture(t);
  const upstream = http.createServer().on("upgrade", (_req, socket) => {
    socket.on("error", () => {});
    socket.write("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n");
    socket.write(Buffer.concat([Buffer.from([0x81, 1]), Buffer.from("{")]));
  });
  await new Promise((resolve) => upstream.listen(0, "127.0.0.1", resolve));
  t.after(() => upstream.close());
  const port = upstream.address().port;

  for (const url of ["nope", "ws://127.0.0.1:1/"]) {
    const res = await startSession(post, { url });
    assert.equal(res.status, 400, url);
    assert.match((await res.json()).error.message, /^the session did not start: /, url);
  }
  // The upstream speaks no TLS, so the https request reaches it and fails in the handshake.
  const overTLS = (await (await startSession(post, { url: `https://127.0.0.1:${port}/` })).json()).data[0];
  assert.equal(overTLS.status, 0);
  assert.notEqual(overTLS.body, "");
  const garbled = (await (await startSession(post, { url: `http://127.0.0.1:${port}/` })).json()).data[0];
  assert.equal(garbled.status, 101);
  assert.match(garbled.body, /JSON/);
  assert.equal((await signalCall(post, "realtime-ok~a")).status, 201, "a call after the failed sessions");
});
