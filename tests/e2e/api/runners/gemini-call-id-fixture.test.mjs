import assert from "node:assert/strict";
import { once } from "node:events";
import { test } from "node:test";
import { createServer } from "node:http";
import { handleGeminiRequest } from "./gemini-call-id-fixture.mjs";

test("malformed Gemini contents return 400 without breaking the next request", async t => {
  const server = createServer(handleGeminiRequest).listen(0, "127.0.0.1");
  t.after(() => server.close());
  await once(server, "listening");
  const post = contents => fetch(`http://127.0.0.1:${server.address().port}/generateContent`, {
    method: "POST",
    body: JSON.stringify({ contents }),
  });

  for (const contents of [null, [], [{}], [{ parts: {} }], [{ parts: [null] }], [{ parts: [{ functionCall: {} }] }]]) {
    const response = await post(contents);
    assert.equal(response.status, 400, JSON.stringify(contents));
    assert.equal(await response.text(), "Expected Gemini contents");
  }
  const valid = await post([{ parts: [{ text: "whole" }] }]);
  assert.equal(valid.status, 200);
  assert.equal((await valid.json()).candidates[0].content.parts.length, 2);
});
