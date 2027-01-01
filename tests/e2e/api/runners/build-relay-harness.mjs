#!/usr/bin/env node
// Generate the relay harness Postman collection (collections/relay-harness.json).
//
// One folder per relay topic, run in order: later folders read counters and logs that earlier ones
// leave behind. The cases live in runners/relay-harness/, one module per topic, and the shared
// builders, tables and collection scripts in lib/relay-harness.mjs.
// runners/individual/run-newman-relay-harness-tests.sh generates the collection at the start of each
// run, starts the upstream fixture and a Bifrost loaded with the profile's harness-relay-* relays,
// and runs it. The collection is not committed: edit the case modules.
//
//   node tests/e2e/api/runners/build-relay-harness.mjs [--out <path>] [--fixture-port <port>]
//   FOLDERS="Access|Routing" node tests/e2e/api/runners/build-relay-harness.mjs --out <path>   # folders whose names start with these
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { resolveOutPath, writeCollection } from "./lib/collection-builder.mjs";
import { COLLECTION_PRE, COLLECTION_TEST, FIXTURE_PORT, SETUP_TOKEN_VAR, finishCollection, retargetFixture } from "./lib/relay-harness.mjs";
import { accessGrants } from "./relay-harness/access.mjs";
import { disabledRoutes, globalHeaderFilter, headerMatchers, headerMatcherNames, routing } from "./relay-harness/routes.mjs";
import { formulaCost, measures } from "./relay-harness/pricing.mjs";
import { budget, rateLimit, governance } from "./relay-harness/governance.mjs";
import { forcedFields, previewedBody, relayLevelFields, routeOptOut, savedRelay, jsonTypes } from "./relay-harness/body-overrides.mjs";
import { textractJobs, jobEdgeCases, statusChecks } from "./relay-harness/async-jobs.mjs";
import { callerOverrides, auth, perUserOAuth, perUserHeaders } from "./relay-harness/auth.mjs";
import { errorsAndLimits, timeouts } from "./relay-harness/network.mjs";
import { liveMatching, previewCases } from "./relay-harness/usage-preview.mjs";
import { streaming } from "./relay-harness/streaming.mjs";
import { relayLogs } from "./relay-harness/relay-logs.mjs";
import { management, validation } from "./relay-harness/management-api.mjs";

const HERE = dirname(fileURLToPath(import.meta.url));
const OUT = resolveOutPath(join(HERE, "..", "collections", "relay-harness.json"));
const argv = process.argv.slice(2);
const portAt = argv.indexOf("--fixture-port");
const PORT = portAt >= 0 && argv[portAt + 1] ? Number(argv[portAt + 1]) : FIXTURE_PORT;
if (!Number.isInteger(PORT) || PORT <= 0) throw new Error("--fixture-port must be a port number");

// Run order. A folder may rely on state an earlier one set up (budgets, rate windows, logs).
const FOLDERS = [
  accessGrants, disabledRoutes, headerMatchers, formulaCost, budget, rateLimit, headerMatcherNames, globalHeaderFilter,
  forcedFields, previewedBody, relayLevelFields, routeOptOut, savedRelay, textractJobs, callerOverrides,
  errorsAndLimits, liveMatching, jobEdgeCases, auth, perUserOAuth, perUserHeaders, routing, measures, streaming, timeouts, jsonTypes,
  statusChecks, governance, relayLogs, management, validation, previewCases,
];

const ONLY = process.env.FOLDERS ? process.env.FOLDERS.split("|").map((p) => p.trim()).filter(Boolean) : null;
let folders = FOLDERS;
if (ONLY) {
  const missing = ONLY.filter((p) => !FOLDERS.some((f) => f.name.startsWith(p)));
  if (missing.length) throw new Error("FOLDERS names no folder starting with: " + missing.join(", "));
  folders = FOLDERS.filter((f) => ONLY.some((p) => f.name.startsWith(p)));
}

let collection = {
  info: {
    _postman_id: "bifrost-relay-harness",
    name: "Bifrost Relay Harness",
    description:
      "End-to-end tests for Relays (/relay/{name}/{path}), raw HTTP relays to non-LLM APIs. Every relay points at the local upstream fixture runners/relay-upstream-fixture.mjs, so no third party is called. Each relay request mints its own id in its pre-request script and sends it as x-request-id, which the Relay Logs row records as request_id, and as ?tag=, which the fixture counts, so a refused call can be proven never to have reached the upstream. Folders run in order (budget and rate-limit counters, log polling). Run with `make run-relay-harness-test`, which boots its own Bifrost on the harness-relay-* relays of tests/integrations/python/config.json.",
    schema: "https://schema.getpostman.com/json/collection/v2.1.0/collection.json",
  },
  event: [
    { listen: "prerequest", script: { type: "text/javascript", exec: COLLECTION_PRE } },
    { listen: "test", script: { type: "text/javascript", exec: COLLECTION_TEST } },
  ],
  variable: [
    { key: "baseUrl", value: "http://localhost:8794" },
    { key: SETUP_TOKEN_VAR, value: process.env.BIFROST_SETUP_TOKEN || "bifrost-e2e-setup-token" },
  ],
  item: folders,
};

const { guards, tokenScripts } = finishCollection(collection);
collection = retargetFixture(collection, PORT);
writeCollection(OUT, collection, collection.item.map((f) => f.name));
const count = (items) => items.reduce((n, i) => n + (i.item ? count(i.item) : 1), 0);
console.log(`requests: ${count(collection.item)}, chained-var guards: ${guards}, scripts sending the setup token: ${tokenScripts}, fixture port: ${PORT}`);
