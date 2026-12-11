// Tests provider-error-fixture.mjs through a running instance. Run directly:
// `node provider-error-fixture.test.mjs`.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { dirname, join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const FIXTURE = join(dirname(fileURLToPath(import.meta.url)), "..", "provider-error-fixture.mjs");

// startFixture boots the fixture on port 0, as the routing wiring runner does, and resolves with the
// port its listening line reports. The returned post sends one chat completion and, when the fixture
// does not answer, fails with what it printed on its way out.
async function startFixture(t) {
  const child = spawn(process.execPath, [FIXTURE], {
    env: { ...process.env, PROVIDER_ERROR_FIXTURE_PORT: "0" },
    stdio: ["ignore", "pipe", "pipe"],
  });
  t.after(() => child.kill());
  let output = "";
  child.stderr.on("data", (c) => (output += c));
  const port = await new Promise((resolve, reject) => {
    child.stdout.on("data", (c) => {
      output += c;
      const listening = output.match(/listening on http:\/\/127\.0\.0\.1:(\d+)\n/);
      if (listening) resolve(Number(listening[1]));
    });
    child.on("exit", (code) => reject(new Error(`the fixture exited (${code}) before it listened: ${output}`)));
  });
  assert.ok(port > 0, `the fixture reported port ${port}`);
  const post = async (body, path = "/v1/chat/completions") => {
    try {
      return await fetch(`http://127.0.0.1:${port}${path}`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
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

// The routing wiring's Nadir scenario drives the complexity router through /v1/decisions: a marker in
// the user turn picks the tier, "slow" answers after the classifier's timeout, and an input with no
// marker is refused rather than classified.
test("/v1/decisions answers the marked tier to the request's question, slow late, and refuses no marker", async (t) => {
  const post = await startFixture(t);
  const decision = (text) => ({
    model: "nadir-complexity",
    input: [{ role: "user", content: text }],
    questions: [{ type: "choice", name: "complexity_tier", choices: [{ value: "SIMPLE" }, { value: "MEDIUM" }, { value: "COMPLEX" }] }],
  });
  for (const tier of ["SIMPLE", "MEDIUM", "COMPLEX"]) {
    const res = await post(decision(`[fixture-tier:${tier}] a task`), "/v1/decisions");
    assert.equal(res.status, 200, tier);
    const body = await res.json();
    assert.equal(body.model, "nadir-complexity", tier);
    assert.deepEqual(body.answers.map((a) => [a.type, a.name, a.choice]), [["choice", "complexity_tier", tier]], tier);
  }
  const started = Date.now();
  const slow = await post(decision("[fixture-tier:slow] a task"), "/v1/decisions");
  assert.equal(slow.status, 200, "slow");
  assert.equal((await slow.json()).answers[0].choice, "COMPLEX", "slow");
  assert.ok(Date.now() - started >= 1900, `slow answered after ${Date.now() - started}ms, expected about 2000ms`);
  const unmarked = await post(decision("a task with no marker"), "/v1/decisions");
  assert.equal(unmarked.status, 400, "no marker");
  assert.equal((await unmarked.json()).error.code, "no_tier_marker", "no marker");
});

// With previous_message_count > 0 the router sends earlier user turns before the latest one, and its
// question carries structured instructions and a description per choice. Only the latest user turn's
// marker counts.
test("/v1/decisions reads the marker from the latest user turn only", async (t) => {
  const post = await startFixture(t);
  const decision = (input) => ({
    model: "nadir-complexity",
    input,
    questions: [{
      type: "choice",
      name: "complexity_tier",
      instructions: { question: "What is the task complexity of the latest human request?", tier_order: ["SIMPLE", "MEDIUM", "COMPLEX"] },
      choices: ["SIMPLE", "MEDIUM", "COMPLEX"].map((value) => ({ value, description: { definition: `a ${value} task [fixture-tier:COMPLEX]` } })),
    }],
  });
  const answer = async (input) => {
    const res = await post(decision(input), "/v1/decisions");
    const body = await res.json();
    return res.status === 200 ? body.answers[0].choice : body.error.code;
  };
  const earlier = { role: "user", content: "[fixture-tier:COMPLEX] an earlier task" };
  assert.equal(await answer([earlier, { role: "user", content: "[fixture-tier:SIMPLE] the latest task" }]), "SIMPLE");
  assert.equal(await answer([earlier, { role: "user", content: "[fixture-tier:MEDIUM] the latest task" }, { role: "assistant", content: "[fixture-tier:COMPLEX]" }]), "MEDIUM");
  assert.equal(await answer([earlier, { role: "user", content: [{ type: "input_text", text: "[fixture-tier:SIMPLE] the latest task" }] }]), "SIMPLE");
  assert.equal(await answer([earlier, { role: "user", content: "the latest task, unmarked" }]), "no_tier_marker");
  assert.equal(await answer("[fixture-tier:MEDIUM] a task sent as text"), "MEDIUM");
});
