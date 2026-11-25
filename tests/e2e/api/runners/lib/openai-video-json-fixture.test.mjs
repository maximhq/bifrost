import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { readFileSync } from "node:fs";
import test from "node:test";
import { fileURLToPath } from "node:url";

const fixture = fileURLToPath(new URL("../openai-video-json-fixture.mjs", import.meta.url));
const profile = JSON.parse(readFileSync(new URL("../../../../integrations/python/config.json", import.meta.url), "utf8"));
const provider = profile.providers["openai-video-json-fixture"];
const model = "fixture-video";

test("the shared test profile configures the OpenAI JSON video fixture", () => {
  assert.equal(provider.network_config.base_url, "http://127.0.0.1:9097");
  assert.equal(provider.custom_provider_config.base_provider_type, "openai");
  assert.equal(provider.custom_provider_config.allowed_requests.video_generation, true);
  assert.equal(provider.openai_config.video_generation_json, true);
  assert.deepEqual(provider.keys[0].models, [model]);
});

test("the JSON video fixture validates the request and accepts a queued job", { timeout: 5000 }, async (t) => {
  const child = spawn(process.execPath, [fixture], {
    env: { ...process.env, OPENAI_VIDEO_JSON_FIXTURE_PORT: "0" },
    stdio: ["ignore", "pipe", "pipe"],
  });
  t.after(() => child.kill());
  let output = "";
  const baseURL = await new Promise((resolve, reject) => {
    child.stdout.on("data", (chunk) => {
      output += chunk;
      const match = output.match(/listening on (http:\/\/127\.0\.0\.1:\d+)/);
      if (match) resolve(match[1]);
    });
    child.stderr.on("data", (chunk) => { output += chunk; });
    child.once("error", reject);
    child.once("exit", (code) => reject(new Error(`Fixture exited with status ${code}: ${output}`)));
  });

  const list = await fetch(`${baseURL}/v1/models`);
  assert.equal(list.status, 200);
  assert.deepEqual((await list.json()).data.map(({ id }) => id), [model]);
  const post = (body, contentType = "application/json") => fetch(`${baseURL}/v1/videos`, {
    method: "POST",
    headers: { "Content-Type": contentType },
    body: JSON.stringify(body),
  });
  const request = {
    model,
    prompt: "loopback video fixture",
    size: "3840x2160",
    seconds: "5",
    seed: 41,
    image_reference: [{ file_id: "ref-fixture" }],
    input_video: { job_id: "draft-fixture" },
    sampler: "fixture-three-step",
  };
  assert.equal((await post(request, "multipart/form-data")).status, 415);
  assert.equal((await post({ ...request, size: "720x1280" })).status, 422);
  assert.equal((await post({ ...request, extra_params: {} })).status, 422);
  const queued = await post(request);
  assert.equal(queued.status, 202);
  const job = await queued.json();
  assert.match(job.id, /^video_fixture_[0-9a-f]{32}$/);
  assert.equal(job.status, "queued");
  assert.equal(job.size, request.size);
});
