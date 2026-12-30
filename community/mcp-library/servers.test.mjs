import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const { servers } = JSON.parse(readFileSync(new URL("./servers.json", import.meta.url), "utf8"));

test("Atomic Mail prompts each user for the inbox key on the hosted HTTP endpoint", () => {
  const matches = servers.filter((server) => server.name === "Atomic Mail");
  assert.equal(matches.length, 1);
  const [server] = matches;
  assert.equal(server.connection_type, "http");
  assert.equal(server.connection_url, "https://mcp.atomicmail.ai/mcp");
  assert.equal(server.auth_type, "per_user_headers");
  assert.deepEqual(server.required_header_keys, ["X-API-Key"]);
});
