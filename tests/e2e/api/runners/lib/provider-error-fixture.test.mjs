// Tests provider-error-fixture.mjs through a running instance. Run directly:
// `node provider-error-fixture.test.mjs`.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { request } from "node:http";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { buffer } from "node:stream/consumers";
import test from "node:test";
import { connect } from "node:tls";
import { fileURLToPath } from "node:url";
import { gunzipSync } from "node:zlib";

const FIXTURE = join(dirname(fileURLToPath(import.meta.url)), "..", "provider-error-fixture.mjs");

async function startFixtureProcess(t, args, env) {
  const child = spawn(process.execPath, args, {
    env: { ...process.env, ...env },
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
  return () => output;
}

// startFixture returns the listening URL and a JSON POST helper for decoded responses.
async function startFixture(t) {
  const port = 20000 + Math.floor(Math.random() * 20000);
  const getOutput = await startFixtureProcess(t, [FIXTURE], { PROVIDER_ERROR_FIXTURE_PORT: String(port) });
  const baseUrl = `http://127.0.0.1:${port}`;
  const post = async (body, path = "/v1/chat/completions", headers = {}, signal) => {
    try {
      return await fetch(baseUrl + path, {
        method: "POST",
        headers: { "Content-Type": "application/json", ...headers },
        body: JSON.stringify(body),
        signal,
      });
    } catch (err) {
      assert.fail(`the fixture stopped answering (${err.cause?.code || err.message}): ${getOutput()}`);
    }
  };
  return { baseUrl, post };
}

test("an aborted fixture POST reports the original error and fixture output", async (t) => {
  const { post } = await startFixture(t);
  const signal = AbortSignal.abort(new Error("cancelled by the test"));
  await assert.rejects(post({}, "/v1/chat/completions", {}, signal), /cancelled by the test.*provider-error-fixture listening/s);
});

// The request's model picks the fixture's behaviour. A model that is not a string names none, so it
// gets the unknown-model answer; it must not stop the one fixture every folder-185 request shares.
test("a model that is not a string is an unknown model and the fixture keeps serving", async (t) => {
  const { post } = await startFixture(t);
  for (const model of [1, true, { name: "upstream-ok" }, ["upstream-ok"]]) {
    const res = await post({ model, messages: [{ role: "user", content: "hi" }] });
    assert.equal(res.status, 404, `model ${JSON.stringify(model)}`);
    assert.equal((await res.json()).error.code, "model_not_found", `model ${JSON.stringify(model)}`);
  }
  const ok = await post({ model: "upstream-ok", messages: [{ role: "user", content: "hi" }] });
  assert.equal(ok.status, 200, "a valid request after the malformed ones");
});

test("filtered Live create checks accounting events and unchanged command permissions", async (t) => {
  const { post } = await startFixture(t);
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

// These are genuine failed reads with usable HTTP headers, not complete JSON errors.
test("lifecycle rejection models send auth/rate-limit statuses before a body decoding failure", async (t) => {
  const { post } = await startFixture(t);
  for (const [model, status, header, hint, readError] of [
    ["body-lifecycle-reject-401", 401, null, null, "UND_ERR_SOCKET"],
    ["body-lifecycle-reject-403-gzip", 403, null, null, "Z_DATA_ERROR"],
    ["body-lifecycle-reject-429", 429, "retry-after", "7", "UND_ERR_SOCKET"],
  ]) {
    for (const path of ["/v1/chat/completions", "/v1/responses"]) {
      const deadline = AbortSignal.timeout(3000);
      const response = await post({ model, stream: true, messages: [{ role: "user", content: "hi" }] }, path, {}, deadline);
      assert.equal(response.status, status, model);
      if (header) assert.equal(response.headers.get(header), hint, model);
      if (status === 429) assert.equal(response.headers.get("transfer-encoding"), "chunked", model);
      await assert.rejects(response.text(), (err) => !deadline.aborted && err.cause?.code === readError,
        `${path} must fail body decoding for ${model}`);
    }
  }
});

test("the truncated gzip rejection has a complete HTTP body on both routes", async (t) => {
  const { baseUrl } = await startFixture(t);
  for (const path of ["/v1/chat/completions", "/v1/responses"]) {
    const req = request(baseUrl + path, {
      method: "POST", headers: { "Content-Type": "application/json" }, signal: AbortSignal.timeout(3000),
    });
    const response = once(req, "response");
    req.end(JSON.stringify({ model: "body-lifecycle-reject-503-gzip", stream: true }));
    const [res] = await response;
    const encoded = await buffer(res);
    assert.equal(res.statusCode, 503);
    assert.equal(res.headers["retry-after-ms"], "2500");
    assert.equal(res.headers["content-encoding"], "gzip");
    assert.equal(Number(res.headers["content-length"]), encoded.length);
    assert.throws(() => gunzipSync(encoded), { code: "Z_BUF_ERROR" });
  }
});

// Execute the actual collection scripts: JSON syntax validation alone cannot catch
// exceptions that bypass fixture cleanup. Postman records pm.test failures and continues.
test("lifecycle harness skips disabled requests and cleans up enabled providers", async (t) => {
  const collection = JSON.parse(readFileSync(new URL("../../collections/provider-harness.json", import.meta.url), "utf8"));
  const folder = collection.item.find((item) => item.name.includes("Stream body lifecycle (stream-body-lifecycle)"));
  assert.equal(folder.item.length, 10);
  const largeUnary = folder.item.find((item) => item.name.includes("body-lifecycle-large-unary"));
  assert.ok(largeUnary);
  await t.test("skips before creating a provider when the fixture or large response handoff is disabled", () => {
    const event = folder.event.find((event) => event.listen === "prerequest");
    const setup = new Function("pm", event.script.exec.join("\n"));
    for (const [item, settings] of [
      [folder.item[0], {}],
      [folder.item[0], { providerErrorFixture: "0" }],
      [folder.item[0], { providerErrorFixtureUrl: "http://fixture.test" }],
      [largeUnary, { largePayloadOptimization: "1" }],
      [largeUnary, { providerErrorFixture: "1" }],
      [largeUnary, { providerErrorFixture: "1", largePayloadOptimization: "0" }],
    ]) {
      const variables = new Map(Object.entries(settings));
      let skipped = false;
      setup({
        info: { requestName: item.name },
        variables,
        execution: { skipRequest: () => { skipped = true; } },
        sendRequest: () => assert.fail("disabled fixture must not create a provider"),
      });
      assert.ok(skipped);
      assert.ok(!variables.has("bodyLifecycleProvider"));
    }
  });
  for (const item of folder.item) {
    const status = Number(item.name.match(/\[EXPECT-(\d+)\]/)[1]);
    const body = item === largeUnary
      ? JSON.stringify({ choices: [{ message: { content: "x".repeat(2 * 1024 * 1024 - 4) + "TAIL" } }], usage: { fixture_raw_body: true } })
      : item.name.includes("body-lifecycle-gzip-limit")
      ? JSON.stringify({ error: { message: "provider error response body exceeds 512 KiB" }, extra_fields: { retry_after_ms: 7000 } })
      : item.name.includes("body-lifecycle-empty-gzip")
      ? JSON.stringify({ error: { message: "unauthorized (401)" } })
      : item.name.includes("body-lifecycle-reject-")
      ? JSON.stringify({
        is_bifrost_error: false,
        error: { message: "failed to decode response body", error: "unexpected EOF" },
        extra_fields: { retry_after_ms: status === 429 ? 7000 : status === 503 ? 2500 : 0 },
      })
      : item.name.includes("body-lifecycle-gzip ") ? "stream idle timeout"
      : status === 504 ? JSON.stringify({ error: { message: "request timed out", error: "stream idle timeout" } }) : "hello fixture cleanup error";
    const script = (phase) => [...(folder.event || []), ...(item.event || [])]
      .filter((event) => event.listen === phase).map((event) => event.script.exec.join("\n")).join("\n");
    for (const scenario of [
      { name: "expected response", body, status, deleteStatus: 200, passes: true },
      ...(item === largeUnary
        ? [{ name: "complete buffered response", body: JSON.stringify({ ...JSON.parse(body), usage: {} }), status, deleteStatus: 200 }]
        : []),
      ...(item.name.includes("body-lifecycle-error ")
        ? [{ name: "request deadline instead of idle timeout", body: JSON.stringify({ error: { message: "request timed out", error: "context deadline exceeded" } }), status, deleteStatus: 200 }]
        : []),
      { name: "custom fixture URL", body, status, deleteStatus: 200, passes: true, fixtureUrl: "http://fixture.test:9876" },
      { name: "plain-text gateway failure", body: "Bad Gateway", status: 502, deleteStatus: 200 },
      { name: "truncated JSON", body: '{"error":', status, deleteStatus: 200 },
      { name: "JSON null", body: "null", status, deleteStatus: 200 },
      { name: "unexpected JSON shape", body: "{}", status, deleteStatus: 200 },
      { name: "wrong status with expected body", body, status: 502, deleteStatus: 200 },
      { name: "cleanup failure", body, status, deleteStatus: 503 },
    ]) {
      await t.test(`${item.name}: ${scenario.name}`, () => {
        const failures = [];
        const requests = [];
        const assertions = [];
        const variables = new Map([["baseUrl", "http://gateway.test"], ["providerErrorFixture", "1"]]);
        if (item === largeUnary) variables.set("largePayloadOptimization", "1");
        if (scenario.fixtureUrl) variables.set("providerErrorFixtureUrl", scenario.fixtureUrl);
        const pm = {
          info: { requestName: item.name },
          response: {
            code: scenario.status,
            responseTime: 100,
            text: () => scenario.body,
            json: () => JSON.parse(scenario.body),
          },
          variables,
          test: (name, fn) => {
            assertions.push(name);
            try { fn(); } catch (error) { failures.push({ name, error }); }
          },
          expect: (actual, message) => ({ to: {
            eql: (expected) => assert.deepEqual(actual, expected, message),
            include: (expected) => assert.ok(actual.includes(expected), message),
            not: { include: (expected) => assert.ok(!actual.includes(expected), message) },
            be: { below: (expected) => assert.ok(actual < expected, message) },
          } }),
          sendRequest: (request, callback) => {
            requests.push(request);
            if (requests.length === 1) {
              assert.equal(request.method, "POST");
              assert.equal(request.url, "http://gateway.test/api/providers");
            }
            callback(null, { code: requests.length === 1 ? 200 : scenario.deleteStatus, text: () => "fixture response" });
          },
        };
        new Function("pm", script("prerequest"))(pm);
        assert.equal(requests.length, 1, "create one fixture provider per request");
        const config = JSON.parse(requests[0].body.raw);
        assert.equal(config.network_config.base_url, scenario.fixtureUrl ?? "http://127.0.0.1:8791");
        const provider = config.provider;
        const request = JSON.parse(item.request.body.raw.replace(/\{\{(\w+)\}\}/g, (_, key) => variables.get(key)));
        assert.equal(request.model, provider + "/" + item.name.split(" ")[0].slice("openai/".length));
        let scriptError;
        try { new Function("pm", script("test"))(pm); } catch (error) { scriptError = error; }
        assert.equal(requests.length, 2, "cleanup must run exactly once even when parsing or assertions fail");
        assert.equal(requests[1].method, "DELETE");
        assert.equal(requests[1].url, "http://gateway.test/api/providers/" + encodeURIComponent(provider));
        assert.equal(scriptError, undefined, "response errors must be reported as failed assertions");
        assert.ok(assertions.includes("fixture provider removed"));
        assert.ok(assertions.includes("original upstream HTTP rejection") || assertions.includes("exact gateway status"));
        if (scenario.passes) assert.deepEqual(failures, []);
        else assert.ok(failures.length > 0, "an invalid response or failed cleanup must fail the case");
        if (scenario.deleteStatus !== 200) assert.ok(failures.some(({ name }) => name === "fixture provider removed"));
      });
    }
  }
});

test("Vertex lifecycle follow-ups require the replacement bearer on custom and publisher endpoints", async (t) => {
  const dir = mkdtempSync(join(tmpdir(), "vertex-lifecycle-"));
  t.after(() => {
    try {
      rmSync(dir, { recursive: true, force: true });
    } catch (err) {
      console.error(`Could not remove Vertex fixture directory ${dir}`, err);
    }
  });
  const port = 20000 + Math.floor(Math.random() * 20000);
  await startFixtureProcess(t, [
    join(dirname(FIXTURE), "vertex-endpoint-fixture.mjs"), "--app-dir", dir, "--body-lifecycle", "--port", String(port),
  ], { TMPDIR: dir });
  const ca = JSON.parse(readFileSync(join(dir, "config.json"), "utf8")).providers.vertex.proxy_config.ca_cert_pem;
  const exchange = async () => {
    const res = await fetch(`http://127.0.0.1:${port}/token`, { method: "POST" });
    assert.equal(res.status, 200);
    return (await res.json()).access_token;
  };
  // Send the same authenticated requests as the gateway through the fixture's local TLS proxy.
  const post = async (path, body, token) => {
    const signal = AbortSignal.timeout(5000);
    const tunnel = request({ host: "127.0.0.1", port, method: "CONNECT", path: "vertex.test:443", signal });
    const connected = once(tunnel, "connect");
    tunnel.end();
    const [, socket] = await connected;
    const tls = connect({ socket, ca, servername: "vertex.test", signal });
    await once(tls, "secureConnect");
    const req = request({
      host: "vertex.test", method: "POST", path, signal,
      createConnection: () => tls,
      headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
    });
    const response = once(req, "response");
    req.end(JSON.stringify(body));
    const [res] = await response;
    await buffer(res);
    return res.statusCode;
  };
  for (const [path, status, payload] of [
    ["/endpoints/2222222222:rawPredict", 401, (content) => ({ model: "1234567890", messages: [{ role: "user", content }] })],
    ["/endpoints/3333333333/chat/completions", 403, (content) => ({ model: "claude-custom", messages: [{ role: "user", content }] })],
    ["/publishers/openai/v1/responses/compact", 401, (content) => ({ model: "gpt-6.2-sol", input: [{ content }] })],
  ]) {
    const rejected = await exchange();
    assert.equal(await post(path, payload(`body-lifecycle-auth-${status}`), rejected), status);
    assert.equal(await post(path, payload("hi"), rejected), 400);
    const replacement = await exchange();
    assert.notEqual(replacement, rejected);
    assert.equal(await post(path, payload("hi"), rejected), 400);
    assert.equal(await post(path, payload("hi"), replacement), 200);
  }
});

// The response status alone passed before the fix; the OAuth exchange count must catch the stale cache.
test("Vertex lifecycle harness detects a retained rejected token source", async (t) => {
  const collection = JSON.parse(readFileSync(new URL("../../collections/provider-harness.json", import.meta.url), "utf8"));
  const folder = collection.item.find((item) => item.name.includes("Vertex error-body credential eviction (vertex body lifecycle)"));
  assert.equal(folder.item.length, 5);
  const script = folder.event.find((event) => event.listen === "test").script.exec.join("\n");
  for (const item of folder.item) {
    for (const refreshed of [false, true]) {
      await t.test(`${item.name}: refreshed=${refreshed}`, () => {
        const failures = [];
        let calls = 0;
        const scope = new Map(collection.variable.map(({ key, value }) => [key, value]));
        scope.set("baseUrl", "http://gateway.test");
        const counterUrl = refreshed ? "http://vertex-fixture.test:18792/__tokens" : "http://127.0.0.1:8792/__tokens";
        if (refreshed) scope.set("vertexOAuthCounterUrl", counterUrl);
        const replaceIn = (s) => s.replace(/\{\{(\w+)\}\}/g, (_, key) => scope.get(key));
        const headers = new Map(item.request.header.map(({ key, value }) => [key, value]));
        const original = JSON.parse(replaceIn(item.request.body.raw));
        // The rejection and its follow-up are separate API payloads.
        const raw = JSON.stringify({ ...original, metadata: { initialRequest: "only" } });
        headers.set("Content-Length", String(Buffer.byteLength(raw)));
        const pm = {
          info: { requestName: item.name },
          variables: { get: (k) => scope.get(k), replaceIn },
          request: { url: { toString: () => item.request.url.raw }, body: { raw }, headers },
          response: { code: Number(item.name.match(/\[EXPECT-(\d+)\]/)[1]), text: () => "gzip: invalid header" },
          test: (name, fn) => { try { fn(); } catch (error) { failures.push({ name, error }); } },
          expect: (actual, message) => ({ to: { equal: (expected) => assert.equal(actual, expected, message), include: (expected) => assert.ok(actual.includes(expected), message) } }),
          sendRequest: (req, cb) => {
            calls++;
            if (calls === 2) {
              assert.equal(req.method, item.request.method);
              assert.equal(req.url, pm.variables.replaceIn(item.request.url.raw));
              assert.deepEqual(req.header, { "Content-Type": "application/json", "x-bf-api-key": headers.get("x-bf-api-key") });
              const expected = { model: original.model };
              if (Object.hasOwn(original, "stream")) expected.stream = false;
              if (item.request.url.path.includes("responses")) expected.input = "hi";
              else expected.messages = [{ role: "user", content: "hi" }];
              assert.equal(req.body.raw, JSON.stringify(expected));
              cb(null, { code: 200, text: () => "hello" });
            } else {
              assert.equal(req, counterUrl);
              cb(null, { code: 200, json: () => ({ data: [{ requests: calls === 1 ? 5 : refreshed ? 6 : 5 }] }) });
            }
          },
        };
        new Function("pm", script)(pm);
        assert.equal(calls, 3);
        assert.equal(failures.length, refreshed ? 0 : 1);
        if (!refreshed) assert.equal(failures[0].name, "the rejected token source was rebuilt exactly once");
      });
    }
  }
});

test("upstream-zero-cost reports a zero usage.cost", async (t) => {
  const { post } = await startFixture(t);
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
  const { post } = await startFixture(t);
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
  const { post } = await startFixture(t);
  const classify = async (messages) => {
    const res = await post({ model: "classify", messages });
    assert.equal(res.status, 200);
    return (await res.json()).choices[0].message.content;
  };
  assert.equal(await classify([{ role: "system", content: "classify this" }, { role: "user", content: "TIER=COMPLEX design a cache" }]), JSON.stringify({ tier: "COMPLEX" }));
  assert.equal(await classify([{ role: "system", content: "TIER=SIMPLE" }, { role: "user", content: "design a cache" }]), "no idea", "a marker only in the system prompt gives no tier");
});

test("the decision classifier's tier comes from the latest user message, not the questions", async (t) => {
  const { post } = await startFixture(t);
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
  const { post } = await startFixture(t);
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
  const { post } = await startFixture(t);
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
  const { post } = await startFixture(t);
  const minted = await post({ session: { type: "realtime", model: "gpt-realtime" } }, "/v1/realtime/client_secrets");
  assert.equal(minted.status, 200);
  const secret = await minted.json();
  assert.equal(secret.value, "ek_fixture");
  assert.ok(secret.expires_at > Date.now() / 1000, "the secret has not expired");
  assert.equal((await post({}, "/v1/realtime/calls")).status, 404);
});
