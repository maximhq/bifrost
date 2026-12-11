// Unit tests for the content-logging permutation table. Run directly:
// `node content-logging-matrix.test.mjs`. No network, no Bifrost.
//
// The rows below are written out by hand from the documented contract rather than derived from
// expectedOutcome, so a change to the rule has to change both places on purpose.
import assert from "node:assert";
import { ADMIN_TIERS, allCases, callbackEndpoints, caseID, DEFAULT_LOG_RETENTION_DAYS, expectedOutcome, groupByConfig, headerValue, layerDisableValue, logRowFailures, normaliseRetentionDays, OSS_AXES, relayRowFailures, resolveAdmin } from "./content-logging-matrix.mjs";

let passed = 0;
function test(name, fn) {
	fn();
	passed++;
	console.log(`  ok - ${name}`);
}

const LOG = (c) => expectedOutcome(c).logStoresContent;
const OTEL = (c) => expectedOutcome(c).connectorExportsContent;
const base = { connector: "on", override: "blocked", header: "absent" };

test("the matrix is the full cross product, each case once", () => {
	const cases = allCases();
	assert.deepStrictEqual(OSS_AXES, ["team", "vk", "providerKey"]);
	assert.strictEqual(cases.length, 3 * 3 * 3 * 2 * 2 * 2 * 3);
	assert.strictEqual(new Set(cases.map((c) => c.id)).size, cases.length);
});

test("cases are grouped into the eight gateway configurations", () => {
	const groups = groupByConfig(allCases());
	assert.strictEqual(groups.length, 8);
	for (const g of groups) assert.strictEqual(g.cases.length, 3 * 3 * 3 * 3);
});

test("the admin tiers mirror the Go resolver: org hierarchy above the credential", () => {
	assert.deepStrictEqual(ADMIN_TIERS, [["bu"], ["team"], ["user"], ["providerKey", "vk", "accessProfile"]]);
});

test("admin layers resolve top down; the first tier that decides wins", () => {
	// layers                                           -> resolved
	const rows = [
		[{}, "inherit"],
		[{ vk: "off" }, "off"],
		[{ team: "off", vk: "on" }, "off"],
		[{ team: "on", vk: "off" }, "on"],
		[{ team: "on", providerKey: "off" }, "on"],
		[{ bu: "on", team: "off" }, "on"],
		[{ team: "off", user: "on" }, "off"],
		[{ user: "on", vk: "off", providerKey: "off" }, "on"],
		[{ team: "inherit", vk: "on" }, "on"],
	];
	for (const [layers, want] of rows) assert.strictEqual(resolveAdmin(layers), want, JSON.stringify(layers));
});

test("inside the credential tier any off wins", () => {
	assert.strictEqual(resolveAdmin({ vk: "on", providerKey: "off" }), "off");
	assert.strictEqual(resolveAdmin({ vk: "off", providerKey: "on" }), "off");
	assert.strictEqual(resolveAdmin({ vk: "on", accessProfile: "off", providerKey: "on" }), "off");
	assert.strictEqual(resolveAdmin({ vk: "on", providerKey: "on" }), "on");
});

test("log store and connector follow the resolved layers", () => {
	// team off over a key on: nothing stored, OTel stripped.
	assert.strictEqual(LOG({ ...base, team: "off", vk: "on", global: "on" }), false);
	assert.strictEqual(OTEL({ ...base, team: "off", vk: "on", global: "on" }), false);
	// team on over a provider key off: stored even with the client off, and OTel is not tightened.
	assert.strictEqual(LOG({ ...base, team: "on", providerKey: "off", global: "off" }), true);
	assert.strictEqual(OTEL({ ...base, team: "on", providerKey: "off", global: "on" }), true);
	// provider key off beside a key on: off.
	assert.strictEqual(LOG({ ...base, vk: "on", providerKey: "off", global: "on" }), false);
	assert.strictEqual(OTEL({ ...base, vk: "on", providerKey: "off", global: "on" }), false);
});

test("log store: the key overrides the client flag in both directions", () => {
	// vk        global  -> stored
	const rows = [
		["inherit", "on", true],
		["inherit", "off", false],
		["on", "on", true],
		["on", "off", true],
		["off", "on", false],
		["off", "off", false],
	];
	for (const [vk, global, want] of rows) {
		assert.strictEqual(LOG({ ...base, vk, global }), want, `vk=${vk} global=${global}`);
	}
});

test("log store: an allowed header overrides the key and the client flag", () => {
	for (const vk of ["inherit", "on", "off"]) {
		for (const global of ["on", "off"]) {
			const c = { vk, global, connector: "on", override: "allowed" };
			assert.strictEqual(LOG({ ...c, header: "on" }), true, `header on over vk=${vk} global=${global}`);
			assert.strictEqual(LOG({ ...c, header: "off" }), false, `header off over vk=${vk} global=${global}`);
		}
	}
});

test("log store: a blocked header is ignored", () => {
	for (const header of ["on", "off"]) {
		assert.strictEqual(LOG({ ...base, vk: "off", global: "on", header }), false);
		assert.strictEqual(LOG({ ...base, vk: "on", global: "off", header }), true);
		assert.strictEqual(LOG({ ...base, vk: "inherit", global: "off", header }), false);
	}
});

test("connector: a key set to off strips content; a key set to on never loosens it", () => {
	// vk        connector -> exported
	const rows = [
		["inherit", "on", true],
		["inherit", "off", false],
		["on", "on", true],
		["on", "off", false],
		["off", "on", false],
		["off", "off", false],
	];
	for (const [vk, connector, want] of rows) {
		assert.strictEqual(OTEL({ ...base, vk, connector, global: "on" }), want, `vk=${vk} connector=${connector}`);
	}
});

test("connector: the client flag and the request header never reach it", () => {
	for (const global of ["on", "off"]) {
		for (const override of ["allowed", "blocked"]) {
			for (const header of ["absent", "on", "off"]) {
				assert.strictEqual(OTEL({ vk: "inherit", global, connector: "on", override, header }), true);
				assert.strictEqual(OTEL({ vk: "inherit", global, connector: "off", override, header }), false);
			}
		}
	}
});

test("wire values for the key field and the header", () => {
	assert.strictEqual(layerDisableValue("inherit"), undefined);
	assert.strictEqual(layerDisableValue("on"), false);
	assert.strictEqual(layerDisableValue("off"), true);
	assert.strictEqual(headerValue("absent"), undefined);
	assert.strictEqual(headerValue("on"), "false");
	assert.strictEqual(headerValue("off"), "true");
	assert.strictEqual(
		caseID({ team: "on", vk: "off", providerKey: "inherit", global: "on", connector: "on", override: "allowed", header: "absent" }),
		"team-on.providerKey-inherit.vk-off.global-on.connector-on.override-allowed.header-absent",
	);
});

test("an unset retention is written back as the cleaner's default, never as one day", () => {
	// The log cleaner treats anything below 1 as its 365-day default; writing 1 instead would
	// make it delete everything older than a day.
	assert.strictEqual(DEFAULT_LOG_RETENTION_DAYS, 365);
	assert.strictEqual(normaliseRetentionDays(0), 365);
	assert.strictEqual(normaliseRetentionDays(undefined), 365);
	assert.strictEqual(normaliseRetentionDays(null), 365);
	assert.strictEqual(normaliseRetentionDays(30), 30);
	assert.strictEqual(normaliseRetentionDays(1), 1);
});

test("raw log row: disabled content leaves the marker in no column", () => {
	const m = "m0123456789abcdef";
	const clean = { id: "req-1", content_hidden: 1, input_history: "", output_message: null, params: "{}" };
	assert.deepStrictEqual(logRowFailures(clean, m, false), []);
	// Any column carrying the marker is a leak, named in the failure; sqlite/pg booleans both count.
	const leaked = { id: "req-1", content_hidden: true, input_history: "", raw_request: `{"messages":[{"content":"prompt-${m}"}]}` };
	const failures = logRowFailures(leaked, m, false);
	assert.strictEqual(failures.length, 1);
	assert.match(failures[0], /raw_request/);
	// A row not marked hidden is a failure of its own.
	assert.ok(logRowFailures({ id: "req-1", content_hidden: 0 }, m, false).some((f) => /content_hidden/.test(f)));
	// Buffers (sqlite blobs) are scanned too.
	assert.strictEqual(logRowFailures({ content_hidden: 1, blob: Buffer.from(`x${m}x`) }, m, false).length, 1);
});

test("raw log row: stored content holds the marker in input_history and content_summary and is not hidden", () => {
	const m = "m0123456789abcdef";
	const stored = { content_hidden: false, input_history: `[{"role":"user","content":"prompt-${m}"}]`, content_summary: `prompt-${m}` };
	assert.deepStrictEqual(logRowFailures(stored, m, true), []);
	assert.ok(logRowFailures({ ...stored, input_history: "" }, m, true).some((f) => /input_history/.test(f)));
	// An empty summary leaves the row unsearchable even though its preview is there.
	assert.ok(logRowFailures({ ...stored, content_summary: "" }, m, true).some((f) => /content_summary/.test(f)));
	assert.ok(logRowFailures({ ...stored, content_hidden: true }, m, true).some((f) => /content_hidden/.test(f)));
});

test("raw relay row: stored content holds the marker in both bodies and is not hidden", () => {
	const m = "m0123456789abcdef";
	const stored = { content_hidden: 0, request_body: `{"prompt":"prompt-${m}"}`, response_body: `{"reply":"reply-${m}"}` };
	assert.deepStrictEqual(relayRowFailures(stored, m, true), []);
	assert.ok(relayRowFailures({ ...stored, response_body: null }, m, true).some((f) => /response_body/.test(f)));
	assert.ok(relayRowFailures({ ...stored, content_hidden: 1 }, m, true).some((f) => /content_hidden/.test(f)));
});

test("raw relay row: dropped content leaves no marker in any column, including the path", () => {
	const m = "m0123456789abcdef";
	assert.deepStrictEqual(relayRowFailures({ content_hidden: true, request_body: null, path: "/x" }, m, false), []);
	const leaked = relayRowFailures({ content_hidden: true, request_body: null, path: `/x?q=${m}` }, m, false);
	assert.ok(leaked.some((f) => /path/.test(f)));
	assert.ok(relayRowFailures({ content_hidden: false }, m, false).some((f) => /not content_hidden/.test(f)));
});

test("callback endpoints default to loopback for a colocated gateway", () => {
	for (const callbackHost of [undefined, "", "127.0.0.1"]) {
		assert.deepStrictEqual(callbackEndpoints({ callbackHost, providerPort: 4001, collectorPort: 4002 }), {
			listenHost: "127.0.0.1",
			providerBaseURL: "http://127.0.0.1:4001",
			collectorURL: "http://127.0.0.1:4002/v1/traces",
		});
	}
});

test("a callback host makes the mocks reachable from a gateway on another host or container", () => {
	// The gateway dials the host it is given; the mocks must accept connections from outside
	// loopback for that to land.
	assert.deepStrictEqual(callbackEndpoints({ callbackHost: "host.docker.internal", providerPort: 4001, collectorPort: 4002 }), {
		listenHost: "0.0.0.0",
		providerBaseURL: "http://host.docker.internal:4001",
		collectorURL: "http://host.docker.internal:4002/v1/traces",
	});
});

console.log(`content-logging-matrix: ${passed} passed`);
