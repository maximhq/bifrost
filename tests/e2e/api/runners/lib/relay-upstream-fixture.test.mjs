// Pins the relay upstream fixture's own behaviour the harness relies on.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import http from "node:http";
import { after, before, test } from "node:test";
import { fileURLToPath } from "node:url";
import { DEFAULT_LIMITS, bounded, fixtureLimits, helperURL } from "./relay-fixture-bounds.mjs";

// Unique per process, so a parallel run's tagged calls never share a counter with ours.
const inflightTag = `inflight-${process.pid}-${Date.now()}`;
// Lowered bounds for this fixture, so the above-limit cases stay small and fast.
const TEST_WAIT_MS = 1000;
const TEST_PAD_BYTES = 4096;
let base;
let child;

// Port 0 gives this process its own fixture; the bound port comes from its startup line.
before(async () => {
	const script = fileURLToPath(new URL("../relay-upstream-fixture.mjs", import.meta.url));
	child = spawn(process.execPath, [script], { env: { ...process.env, RELAY_UPSTREAM_FIXTURE_PORT: "0", RELAY_UPSTREAM_FIXTURE_HOST: "127.0.0.1", RELAY_UPSTREAM_FIXTURE_BODY_READ_MS: "1500", RELAY_UPSTREAM_FIXTURE_MAX_WAIT_MS: String(TEST_WAIT_MS), RELAY_UPSTREAM_FIXTURE_MAX_PAD_BYTES: String(TEST_PAD_BYTES) }, stdio: ["ignore", "pipe", "inherit"] });
	const port = await new Promise((resolve, reject) => {
		let out = "";
		const timer = setTimeout(() => reject(new Error(`fixture did not report a port: ${out}`)), 5000);
		child.once("exit", (code) => reject(new Error(`fixture exited with ${code}: ${out}`)));
		child.stdout.on("data", (chunk) => {
			out += chunk;
			const m = /listening on http:\/\/127\.0\.0\.1:(\d+)/.exec(out);
			if (m) {
				clearTimeout(timer);
				resolve(Number(m[1]));
			}
		});
	});
	base = `http://127.0.0.1:${port}`;
	const health = await fetch(`${base}/__relay/health`);
	assert.equal(health.status, 200, await health.text());
});
after(() => child?.kill());

// text returns a reply's body once its status is the one expected (200 unless given); any other
// status fails with the body in the message, so no check of a body passes on an error reply.
const text = async (res, want = 200) => {
	const body = await res.text();
	assert.equal(res.status, want, body);
	return body;
};
// json is text, parsed.
const json = async (res, want = 200) => JSON.parse(await text(res, want));

const start = async (id) => text(await fetch(`${base}/v1/jobs2/start`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ id }) }));

test("a job id that starts with status is read from the path", async () => {
	await start("status-1");
	assert.equal((await fetch(`${base}/v1/jobs2/check/status-1`)).status, 200);
});

test("the status endpoints still read their id from the query or a header", async () => {
	await start("j-q");
	assert.equal((await fetch(`${base}/v1/jobs2/check/status?job=j-q`)).status, 200);
	assert.equal((await fetch(`${base}/v1/jobs2/check/status-h`, { headers: { "X-Job-Id": "j-q" } })).status, 200);
});

test("an XML id is decoded once, so an escaped entity stays literal", async () => {
	await start("a&lt;b");
	const literal = await fetch(`${base}/v1/jobs2/check/status-x`, { method: "POST", headers: { "Content-Type": "application/xml" }, body: "<Get><JobId>a&amp;lt;b</JobId></Get>" });
	assert.equal(literal.status, 200);
	await start("a&b");
	const amp = await fetch(`${base}/v1/jobs2/check/status-x`, { method: "POST", headers: { "Content-Type": "application/xml" }, body: "<Get><JobId>a&amp;b</JobId></Get>" });
	assert.equal(amp.status, 200);
});

test("a body stall delays the body, not the headers", async () => {
	const began = Date.now();
	const res = await fetch(`${base}/v1/program/stall?reply=${encodeURIComponent(JSON.stringify({ stall_ms: 800 }))}`);
	const headersAfter = Date.now() - began;
	await text(res);
	assert.ok(headersAfter < 600, `headers took ${headersAfter}ms`);
	assert.ok(Date.now() - began >= 750, "the body still waits for the stall");
});

test("a chunked reply sends its headers before a delayed first chunk", async () => {
	const began = Date.now();
	const res = await fetch(`${base}/v1/program/chunked?reply=${encodeURIComponent(JSON.stringify({ chunks: [{ data: "x", delay_ms: 800 }] }))}`);
	const headersAfter = Date.now() - began;
	assert.equal(await text(res), "x");
	assert.ok(headersAfter < 600, `headers took ${headersAfter}ms`);
	assert.ok(Date.now() - began >= 750, "the body still waits for the chunk");
});

test("an empty event stream sends its headers before the stall", async () => {
	const began = Date.now();
	const res = await fetch(`${base}/v1/program/sse?reply=${encodeURIComponent(JSON.stringify({ events: [], stall_ms: 800 }))}`);
	const headersAfter = Date.now() - began;
	await text(res);
	assert.ok(headersAfter < 600, `headers took ${headersAfter}ms`);
	assert.equal(res.headers.get("content-type"), "text/event-stream");
});

test("reply=null reads as an empty config and echoes the request", async () => {
	const res = await fetch(`${base}/v1/program/null?reply=null`);
	assert.equal(res.status, 200);
	assert.equal((await res.json()).path, "/v1/program/null");
	const viaBody = await fetch(`${base}/v1/program/null`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ __reply: null }) });
	assert.equal(viaBody.status, 200);
	assert.equal((await viaBody.json()).method, "POST");
});

test("a valid reply config sets the status and body", async () => {
	const res = await fetch(`${base}/v1/program/ok?reply=${encodeURIComponent(JSON.stringify({ status: 201, body: { ok: true } }))}`);
	assert.equal(res.status, 201);
	assert.deepEqual(await res.json(), { ok: true });
});

test("inflight counts a tagged call until it is answered", async () => {
	// Held until released, so the count is read while the call is surely open.
	const pending = fetch(`${base}/v1/slow?hold=1&tag=${inflightTag}`);
	const count = async () => (await json(await fetch(`${base}/__relay/inflight?tag=${inflightTag}`))).inflight;
	for (let i = 0; i < 100 && (await count()) !== 1; i++) await new Promise((r) => setTimeout(r, 10));
	assert.equal(await count(), 1);
	assert.equal((await json(await fetch(`${base}/__relay/release?tag=${inflightTag}`, { method: "POST" }))).released, true);
	assert.equal((await pending).status, 200);
	await text(await pending);
	for (let i = 0; i < 100 && (await count()) !== 0; i++) await new Promise((r) => setTimeout(r, 10));
	assert.equal(await count(), 0);
});

test("hits records the latest tagged body and query, so a case can check what was forwarded", async () => {
	const tag = `body-${process.pid}-${Date.now()}`;
	// The job is unknown, so the check answers 404; the tagged call is counted all the same.
	await text(await fetch(`${base}/v1/jobs2/check/status-j?tag=${tag}`, { method: "POST", headers: { "Content-Type": "application/json" }, body: '{"JobId":"x","include_usage":true}' }), 404);
	const h = await json(await fetch(`${base}/__relay/hits?tag=${tag}`));
	assert.equal(h.hits, 1);
	assert.equal(h.last_body, '{"JobId":"x","include_usage":true}');
	assert.equal(h.last_query, `?tag=${tag}`);
});

test("fetch helpers refuse a target that is not a local gateway", async () => {
	for (const route of ["send", "metrics"]) {
		const res = await fetch(`${base}/__relay/${route}`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ url: "http://169.254.169.254/latest" }) });
		assert.equal(res.status, 403, await res.text());
	}
});

test("fetch helpers answer a redirect off the machine as is, without following it", async () => {
	// A local URL whose reply points somewhere a helper must never fetch.
	const reply = { status: 302, headers: { Location: "http://169.254.169.254/latest" }, body: "moved" };
	const url = `${base}/v1/program/redirect?reply=${encodeURIComponent(JSON.stringify(reply))}`;
	const send = await json(await fetch(`${base}/__relay/send`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ url }) }));
	assert.equal(send.status, 302, JSON.stringify(send));
	assert.equal(send.body, "moved");
	const metrics = await json(await fetch(`${base}/__relay/metrics`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ url }) }));
	assert.equal(metrics.status, 302, JSON.stringify(metrics));
});

test("fetch helpers still reach a local target directly", async () => {
	const out = await json(await fetch(`${base}/__relay/send`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ url: `${base}/v1/echo`, json: { q: 1 } }) }));
	assert.equal(out.status, 200, JSON.stringify(out));
	assert.equal(JSON.parse(JSON.parse(out.body).body).q, 1);
});

test("health identifies the fixture, so the runner can reuse a listener on its port", async () => {
	const health = await json(await fetch(`${base}/__relay/health`));
	assert.equal(health.fixture, "relay-upstream");
});

const program = (cfg) => fetch(`${base}/v1/program/p?reply=${encodeURIComponent(JSON.stringify(cfg))}`);

// The status of a request that announces a body of declared bytes, sends only the first one and
// waits; null when nothing answered within ms.
const stalledBody = (declared, ms) =>
	new Promise((resolve) => {
		const req = http.request(`${base}/v1/echo`, { method: "POST", headers: { "Content-Type": "application/json", "Content-Length": String(declared) } }, (res) => {
			res.resume();
			resolve(res.statusCode);
			req.destroy();
		});
		req.on("error", () => resolve(null));
		req.write("{");
		setTimeout(() => {
			resolve(null);
			req.destroy();
		}, ms);
	});

test("a request body that stops arriving is answered 408 once the read time passes", async () => {
	assert.equal(await stalledBody(10, 4000), 408);
	// The fixture still answers afterwards.
	assert.equal((await fetch(`${base}/__relay/health`)).status, 200);
});

test("a request body over the size bound is answered 413, and one under it is echoed", async () => {
	const big = await fetch(`${base}/v1/echo`, { method: "POST", headers: { "Content-Type": "text/plain" }, body: Buffer.alloc(33 * 1024 * 1024, 120) });
	assert.equal(big.status, 413, await big.text());
	const ok = await fetch(`${base}/v1/echo`, { method: "POST", headers: { "Content-Type": "text/plain" }, body: Buffer.alloc(3 * 1024 * 1024, 120) });
	assert.equal(ok.status, 200);
	assert.equal((await ok.json()).body.length, 3 * 1024 * 1024);
});

test("a negative or unreadable pad size sends no padding, and a valid one pads in full", async () => {
	for (const pad_bytes of [-1, "many"]) {
		const res = await program({ pad_bytes, body: { usage: { n: 1 } } });
		assert.equal(res.status, 200, String(pad_bytes));
		assert.deepEqual(await res.json(), { pad: "", usage: { n: 1 } });
	}
	const padded = await json(await program({ pad_bytes: 1024, body: { n: 1 } }));
	assert.equal(padded.pad.length, 1024);
});

test("a negative or unreadable delay answers at once", async () => {
	for (const delay_ms of [-5, "soon"]) {
		const began = Date.now();
		const res = await program({ delay_ms, status: 202 });
		assert.equal(res.status, 202);
		await res.text();
		assert.ok(Date.now() - began < 500, String(delay_ms));
	}
});

test("a held call ends when released, and releasing an unknown tag reports nothing released", async () => {
	const tag = `hold-${process.pid}-${Date.now()}`;
	const pending = fetch(`${base}/v1/slow?hold=1&tag=${tag}`);
	const count = async () => (await json(await fetch(`${base}/__relay/inflight?tag=${tag}`))).inflight;
	for (let i = 0; i < 100 && (await count()) !== 1; i++) await new Promise((r) => setTimeout(r, 10));
	assert.equal((await json(await fetch(`${base}/__relay/release?tag=${tag}`, { method: "POST" }))).released, true);
	assert.deepEqual(await json(await pending), { slow: true, ms: TEST_WAIT_MS, data: [] });
	for (const t of [`${tag}-none`, "constructor", "__proto__"]) {
		const res = await fetch(`${base}/__relay/release?tag=${t}`, { method: "POST" });
		assert.equal(res.status, 200, t);
		assert.equal((await res.json()).released, false, t);
	}
});

test("a ?ms= slow call answers after that many milliseconds", async () => {
	const began = Date.now();
	assert.deepEqual(await json(await fetch(`${base}/v1/slow?ms=300`)), { slow: true, ms: 300, data: [] });
	assert.ok(Date.now() - began >= 280);
});

test("a slow call's default, ?ms= and hold waits all end at the wait bound", async () => {
	// The reply's ms is the wait the call was given, and the hold ends unreleased.
	for (const query of ["", "?ms=5000", `?hold=1&tag=cap-${process.pid}-${Date.now()}`]) {
		const began = Date.now();
		const out = await json(await fetch(`${base}/v1/slow${query}`));
		const took = Date.now() - began;
		assert.deepEqual(out, { slow: true, ms: TEST_WAIT_MS, data: [] }, query);
		assert.ok(took >= TEST_WAIT_MS - 50 && took < TEST_WAIT_MS + 1500, `${query}: waited ${took}ms`);
	}
});

test("a fetch helper that cannot reach its local target answers 502 with a fixed message", async () => {
	// A port nothing listens on: the fixture's own port after it is closed is not known, so bind one and free it.
	const free = await new Promise((resolve) => {
		const s = http.createServer().listen(0, "127.0.0.1", () => {
			const p = s.address().port;
			s.close(() => resolve(p));
		});
	});
	for (const route of ["send", "metrics"]) {
		const res = await fetch(`${base}/__relay/${route}`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ url: `http://127.0.0.1:${free}/x` }) });
		assert.equal(res.status, 502);
		assert.deepEqual(await res.json(), { error: `the ${route} request failed`, data: [] });
	}
});

test("fetch helpers refuse a url that is not http(s), and a path that starts with // stays on the local target", async () => {
	const ftp = await fetch(`${base}/__relay/send`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ url: "ftp://localhost/x" }) });
	assert.equal(ftp.status, 403, await ftp.text());
	const out = await json(await fetch(`${base}/__relay/send`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ url: `${base}//example.invalid/v1/program/x?q=1` }) }));
	assert.equal(out.status, 200, JSON.stringify(out));
	// The echo came from this fixture, which received the path and query as written.
	assert.equal(JSON.parse(out.body).url, "//example.invalid/v1/program/x?q=1");
});

// Structured values a caller may send where a size or wait is expected. The last one cannot be
// converted to a number at all: converting it throws.
const MALFORMED = [{ n: 1 }, [5], true, { toString: 1, valueOf: 1 }];

test("a structured pad or delay value reads as none, and the fixture keeps answering", async () => {
	for (const v of MALFORMED) {
		const began = Date.now();
		const res = await program({ pad_bytes: v, delay_ms: v, body: { n: 1 } });
		assert.equal(res.status, 200, JSON.stringify(v));
		assert.deepEqual(await res.json(), { pad: "", n: 1 }, JSON.stringify(v));
		assert.ok(Date.now() - began < 500, JSON.stringify(v));
		const chunked = await fetch(`${base}/v1/program/p?reply=${encodeURIComponent(JSON.stringify({ chunks: [{ data: "x", delay_ms: v }], stall_ms: v }))}`);
		assert.equal(await text(chunked), "x", JSON.stringify(v));
	}
	assert.equal((await fetch(`${base}/__relay/health`)).status, 200);
});

test("a pad, wait or blob above its bound is cut to the bound, and a negative blob sends none", async () => {
	const padded = await json(await program({ pad_bytes: TEST_PAD_BYTES * 4, body: { n: 1 } }));
	assert.equal(padded.pad.length, TEST_PAD_BYTES);
	const began = Date.now();
	const res = await program({ delay_ms: 60000, status: 202 });
	assert.equal(res.status, 202);
	await res.text();
	const took = Date.now() - began;
	assert.ok(took >= TEST_WAIT_MS - 50 && took < TEST_WAIT_MS + 1500, `waited ${took}ms`);
	const blob = async (blob_bytes) => {
		const out = await json(await fetch(`${base}/__relay/send`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ url: `${base}/v1/echo`, blob_bytes, json: { q: 1 } }) }));
		assert.equal(out.status, 200, JSON.stringify(out));
		return JSON.parse(JSON.parse(out.body).body);
	};
	assert.equal((await blob(TEST_PAD_BYTES * 4)).blob.length, TEST_PAD_BYTES);
	assert.deepEqual(await blob(-1), { blob: "", q: 1 });
	for (const v of MALFORMED) assert.deepEqual(await blob(v), { blob: "", q: 1 }, JSON.stringify(v));
	assert.equal((await fetch(`${base}/__relay/health`)).status, 200);
});

test("bounded accepts only numbers and numeric text, never converting another value", () => {
	assert.equal(bounded(5, 0, 10), 5);
	assert.equal(bounded("7", 0, 10), 7);
	assert.equal(bounded(" 2.5 ", 0, 10), 2.5);
	assert.equal(bounded(50, 0, 10), 10);
	assert.equal(bounded("50", 0, 10), 10);
	for (const v of [-1, 0, "-3", "0", NaN, "1e3", "0x10", "", "many", null, undefined, ...MALFORMED]) assert.equal(bounded(v, 9, 10), 9, String(JSON.stringify(v)));
});

test("the fixture's bounds default to 32 MB bodies read within 60 s, 30 s waits and 16 MB pads, and a variable only lowers them", () => {
	assert.deepEqual(fixtureLimits({}), { MAX_BODY_BYTES: 32 * 1024 * 1024, BODY_READ_MS: 60000, MAX_WAIT_MS: 30000, MAX_PAD_BYTES: 16 * 1024 * 1024 });
	assert.deepEqual(fixtureLimits({}), DEFAULT_LIMITS);
	const lowered = fixtureLimits({ RELAY_UPSTREAM_FIXTURE_BODY_READ_MS: "1500", RELAY_UPSTREAM_FIXTURE_MAX_WAIT_MS: "1000", RELAY_UPSTREAM_FIXTURE_MAX_PAD_BYTES: "4096" });
	assert.deepEqual(lowered, { ...DEFAULT_LIMITS, BODY_READ_MS: 1500, MAX_WAIT_MS: 1000, MAX_PAD_BYTES: 4096 });
	for (const v of ["999999999", "0", "-1", "soon", ""]) {
		assert.deepEqual(fixtureLimits({ RELAY_UPSTREAM_FIXTURE_MAX_WAIT_MS: v, RELAY_UPSTREAM_FIXTURE_MAX_PAD_BYTES: v, RELAY_UPSTREAM_FIXTURE_BODY_READ_MS: v }), DEFAULT_LIMITS, v);
	}
});

test("a fetch helper URL is rebuilt from fixed scheme and host text, keeping only the port, path and query", () => {
	assert.deepEqual(helperURL("http://user:secret@localhost:8080/v1/x?q=1#frag"), { target: "http://localhost:8080/v1/x?q=1" });
	assert.deepEqual(helperURL("HTTPS://LOCALHOST:0443/a"), { target: "https://localhost/a" });
	assert.deepEqual(helperURL("http://[::1]:9/p"), { target: "http://[::1]:9/p" });
	assert.deepEqual(helperURL("http://127.0.0.1:8080//example.invalid/x"), { target: "http://127.0.0.1:8080//example.invalid/x" });
	for (const [url, refused] of [
		["ftp://localhost/x", "url must be an http(s) URL"],
		["http://localhost.example.invalid/x", "url must point at a local gateway"],
		["http://169.254.169.254/latest", "url must point at a local gateway"],
		["/relative", "url must be an absolute URL"],
		[undefined, "url must be an absolute URL"],
	]) assert.deepEqual(helperURL(url), { refused }, String(url));
});

test("a chunk with repeat is written that many times, and an unreadable repeat writes it once", async () => {
	const reply = (repeat) => `${base}/v1/program/p?reply=${encodeURIComponent(JSON.stringify({ chunks: [{ data: "ab", repeat }, { data: "c" }] }))}`;
	assert.equal(await text(await fetch(reply(3))), "abababc");
	assert.equal(await text(await fetch(reply(-2))), "abc");
	assert.equal(await text(await fetch(reply("x"))), "abc");
});
