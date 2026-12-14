#!/usr/bin/env node
// Multi-region object storage, end to end across two gateways.
//
// Two bifrost-http processes share one logs database and each has its own S3 bucket (lib/fake-s3.mjs),
// configured as object_storage on one and as an object_storage_peers entry on the other. This is the
// deployment the hybrid store's peer support exists for: a request logged in one region, read, listed
// and deleted from the other. The Go tests in framework/logstore run both regions in one process over
// in-memory buckets; this runner proves the same contract across real processes, real config.json
// files, the S3 wire format and the HTTP API.
//
// For each direction (eu -> us, us -> eu) it:
//   1. sends a chat and a relay request to the origin gateway, and waits until the rows are offloaded
//      to the origin bucket with object_store_id set to the origin;
//   2. reads both rows through the other gateway and checks that content only the origin object holds
//      comes back: the database row keeps the chat's last user message and a 2 KiB relay body
//      preview, so the check looks for an earlier chat turn and for a relay body tail past the
//      preview, while nothing is written to the reader's bucket;
//   3. deletes both rows through the other gateway and checks the objects are gone from the origin
//      bucket and the rows from the database.
// It also checks each gateway's startup log for the peer being reachable, and that the DB rows name
// the origin store.
//
// Environment (set by run-log-store-matrix.mjs for its multi-region cell):
//   BIFROST_E2E_REGION_EU_URL / BIFROST_E2E_REGION_US_URL   the two gateways
//   BIFROST_E2E_FAKE_S3_EU_URL / BIFROST_E2E_FAKE_S3_US_URL  their buckets (inspected over /__fake-s3/objects)
//   BIFROST_E2E_REGION_EU_LOG / BIFROST_E2E_REGION_US_LOG    their server logs
//   BIFROST_LOGS_DB_URL                                      the shared logs database (postgresql://)
//   BIFROST_E2E_SETUP_TOKEN                                  the setup token both gateways accept
import { randomBytes } from "node:crypto";
import fs from "node:fs";
import { addEchoProvider, addEchoRelay, createEchoUpstream, ECHO_MODEL } from "./lib/echo-upstream.mjs";
import { closeServer, gatewayClient, listen, poll } from "./lib/gateway-api.mjs";
import { openLogsDb } from "./lib/logs-db.mjs";

const setupToken = (process.env.BIFROST_E2E_SETUP_TOKEN || process.env.BIFROST_SETUP_TOKEN || "bifrost-e2e-setup-token").trim();

function need(name) {
	const v = process.env[name];
	if (!v) throw new Error(`${name} is not set`);
	return v;
}

const regions = {
	eu: { id: "eu", api: gatewayClient({ baseURL: need("BIFROST_E2E_REGION_EU_URL"), setupToken }), s3: need("BIFROST_E2E_FAKE_S3_EU_URL"), log: process.env.BIFROST_E2E_REGION_EU_LOG || "" },
	us: { id: "us", api: gatewayClient({ baseURL: need("BIFROST_E2E_REGION_US_URL"), setupToken }), s3: need("BIFROST_E2E_FAKE_S3_US_URL"), log: process.env.BIFROST_E2E_REGION_US_LOG || "" },
};

const runTag = `mr${process.pid}${Date.now().toString(36)}`;
const providerName = `mr-provider-${runTag}`;
const relayName = `mr-relay-${runTag}`;
const requestedModel = `${providerName}/${ECHO_MODEL}`;

function marker() {
	return `m${randomBytes(8).toString("hex")}`;
}

// bucketObjects lists what a fake bucket holds whose key contains needle (a log id).
async function bucketObjects(region, needle) {
	const res = await fetch(`${region.s3}/__fake-s3/objects`);
	if (!res.ok) throw new Error(`fake S3 ${region.id} inspection failed with ${res.status}`);
	const { objects } = await res.json();
	return objects.filter((o) => o.key.includes(needle));
}

// RELAY_PAD pushes the relay bodies past the 2048-rune preview the database keeps, so a tail marker
// after it can only be read from the stored object.
const RELAY_PAD = "x".repeat(4096);

// chat sends two user turns: the database row keeps only the last one, so the earlier marker proves
// the read came from the object.
async function chat(region, requestID, earlierMarker, promptMarker) {
	const messages = [
		{ role: "user", content: `context-${earlierMarker}` },
		{ role: "assistant", content: "noted" },
		{ role: "user", content: `prompt-${promptMarker}` },
	];
	const res = await region.api.request("POST", "/v1/chat/completions", { model: requestedModel, messages }, { "x-request-id": requestID });
	if (res.status !== 200) throw new Error(`chat ${requestID} on ${region.id} returned ${res.status}: ${res.text}`);
	const content = res.json?.choices?.[0]?.message?.content;
	if (content !== `reply-${promptMarker}`) throw new Error(`chat ${requestID} on ${region.id} got ${JSON.stringify(content)} from the echo provider`);
}

async function relayCall(region, requestID, promptMarker, tailMarker) {
	const res = await region.api.request("POST", `/relay/${relayName}/call`, { prompt: `prompt-${promptMarker}`, pad: RELAY_PAD, tail: `tail-${tailMarker}` }, { "x-request-id": requestID });
	if (res.status !== 200) throw new Error(`relay ${requestID} on ${region.id} returned ${res.status}: ${res.text}`);
	if (res.json?.reply !== `reply-${promptMarker}`) throw new Error(`relay ${requestID} on ${region.id} got ${res.text.slice(0, 400)} from the echo upstream`);
}

async function readLog(region, requestID) {
	const res = await region.api.request("GET", `/api/logs/${encodeURIComponent(requestID)}`);
	if (res.status === 404) return null;
	if (!res.ok) throw new Error(`GET /api/logs/${requestID} on ${region.id} failed with ${res.status}: ${res.text}`);
	return res.json;
}

// readRelayLog lists the row by request id, then reads it by id so the hybrid store hydrates it.
async function readRelayLog(region, requestID) {
	const listed = await region.api.mustRequest("GET", `/api/relay-logs?request_id=${encodeURIComponent(requestID)}`);
	const row = listed.json?.logs?.[0];
	if (!row) return null;
	const res = await region.api.mustRequest("GET", `/api/relay-logs/${encodeURIComponent(row.id)}`);
	return res.json;
}

// waitOffloaded waits until the row has its object in the origin store, as the database records it.
async function waitOffloaded(logsDb, table, column, value, origin) {
	return poll(`${table} row ${value} offloaded to ${origin.id}`, 30000, async () => {
		const row = await logsDb.read(table, column, value);
		if (!row || !row.has_object) return null;
		if (row.object_store_id !== origin.id) throw new Error(`${table} row ${value}: object_store_id=${JSON.stringify(row.object_store_id)}, want ${origin.id}`);
		return row;
	});
}

function check(failures, ok, message) {
	if (!ok) failures.push(message);
}

// direction logs on origin and reads and deletes through reader.
async function direction(origin, reader, logsDb) {
	const failures = [];
	const chatID = `${runTag}-${origin.id}-chat`;
	const relayID = `${runTag}-${origin.id}-relay`;
	const chatMarker = marker();
	const earlierMarker = marker();
	const relayMarker = marker();
	const tailMarker = marker();

	await chat(origin, chatID, earlierMarker, chatMarker);
	await relayCall(origin, relayID, relayMarker, tailMarker);
	const chatRow = await waitOffloaded(logsDb, "logs", "id", chatID, origin);
	const relayRow = await waitOffloaded(logsDb, "relay_logs", "request_id", relayID, origin);

	const originChatObjects = await bucketObjects(origin, chatID);
	const originRelayObjects = await bucketObjects(origin, relayRow.id);
	check(failures, originChatObjects.length === 1, `origin bucket ${origin.id} holds ${originChatObjects.length} objects for chat ${chatID}, want 1`);
	check(failures, originRelayObjects.length === 1, `origin bucket ${origin.id} holds ${originRelayObjects.length} objects for relay ${relayRow.id}, want 1`);
	check(failures, (await bucketObjects(reader, chatID)).length === 0, `reader bucket ${reader.id} must not hold the chat object before any read`);

	// Reads through the other region hydrate from the origin bucket: the full prompt and reply live
	// only there, the database keeps previews.
	const chatRead = await readLog(reader, chatID);
	check(failures, chatRead !== null, `GET /api/logs/${chatID} on ${reader.id} returned 404`);
	if (chatRead) {
		const input = JSON.stringify(chatRead.input_history ?? null);
		const output = JSON.stringify(chatRead.output_message ?? null);
		check(failures, input.includes(`context-${earlierMarker}`), `${reader.id} read of chat ${chatID} lacks the earlier turn, which only the ${origin.id} object holds: ${input.slice(0, 200)}`);
		check(failures, input.includes(`prompt-${chatMarker}`), `${reader.id} read of chat ${chatID} lacks the prompt: ${input.slice(0, 200)}`);
		check(failures, output.includes(`reply-${chatMarker}`), `${reader.id} read of chat ${chatID} lacks the reply from the ${origin.id} object: ${output.slice(0, 200)}`);
	}
	const relayRead = await readRelayLog(reader, relayID);
	check(failures, relayRead !== null, `relay log ${relayID} not listed on ${reader.id}`);
	if (relayRead) {
		const requestBody = String(relayRead.request_body ?? "");
		const responseBody = String(relayRead.response_body ?? "");
		check(failures, requestBody.includes(`prompt-${relayMarker}`), `${reader.id} read of relay ${relayID} lacks the request body`);
		check(failures, requestBody.includes(`tail-${tailMarker}`), `${reader.id} read of relay ${relayID} stops at the database preview; the tail past it is only in the ${origin.id} object`);
		check(failures, responseBody.includes(`reply-${relayMarker}`), `${reader.id} read of relay ${relayID} lacks the response body`);
		check(failures, responseBody.includes(`tail-${tailMarker}`), `${reader.id} read of relay ${relayID} has a truncated response body; the echoed tail is only in the ${origin.id} object`);
	}
	const listed = await reader.api.mustRequest("GET", `/api/logs?limit=50&request_id=${encodeURIComponent(chatID)}`);
	const listedIDs = (listed.json?.logs ?? []).map((l) => l.id);
	check(failures, listedIDs.includes(chatID), `${reader.id} list does not include chat ${chatID}: ${JSON.stringify(listedIDs).slice(0, 200)}`);

	// A read never copies: the reader's bucket stays empty and the rows keep naming the origin.
	check(failures, (await bucketObjects(reader, chatID)).length === 0, `reader bucket ${reader.id} gained an object for chat ${chatID} on read`);
	const chatRowAfter = await logsDb.read("logs", "id", chatID);
	check(failures, chatRowAfter?.object_store_id === origin.id, `chat row ${chatID} names ${JSON.stringify(chatRowAfter?.object_store_id)} after a read from ${reader.id}, want ${origin.id}`);

	// Deletes through the other region remove the objects from the origin bucket.
	await reader.api.mustRequest("DELETE", "/api/logs", { ids: [chatID] });
	await reader.api.mustRequest("DELETE", "/api/relay-logs", { ids: [relayRow.id] });
	const gone = async (name, fn) => {
		try {
			await poll(name, 15000, fn);
		} catch (err) {
			failures.push(err.message);
		}
	};
	await gone(`chat ${chatID} object deleted from ${origin.id} bucket by ${reader.id}`, async () => (await bucketObjects(origin, chatID)).length === 0);
	await gone(`relay ${relayRow.id} object deleted from ${origin.id} bucket by ${reader.id}`, async () => (await bucketObjects(origin, relayRow.id)).length === 0);
	check(failures, (await logsDb.read("logs", "id", chatID)) === null, `chat row ${chatID} still in the database after the delete from ${reader.id}`);
	check(failures, (await logsDb.read("relay_logs", "id", relayRow.id)) === null, `relay row ${relayRow.id} still in the database after the delete from ${reader.id}`);
	check(failures, (await readLog(reader, chatID)) === null, `GET /api/logs/${chatID} on ${reader.id} still answers after the delete`);
	void chatRow;
	return failures;
}

async function attempt(fn) {
	try {
		return await fn();
	} catch (err) {
		return [err.message];
	}
}

function peerProbeFailures(region, peer) {
	if (!region.log) return [];
	const text = fs.readFileSync(region.log, "utf8");
	const failures = [];
	if (/peer object store .* is not reachable yet/.test(text)) failures.push(`${region.id} logged its peer ${peer.id} as unreachable at startup`);
	return failures;
}

async function main() {
	console.log("Running multi-region object storage check (two gateways, one database, one bucket each)...");
	console.log(`  eu: ${regions.eu.api.baseURL}  bucket ${regions.eu.s3}`);
	console.log(`  us: ${regions.us.api.baseURL}  bucket ${regions.us.s3}`);
	const logsDb = await openLogsDb();
	console.log(`  Logs DB: ${logsDb.label}`);

	const echo = createEchoUpstream();
	const echoPort = await listen(echo, "127.0.0.1");
	const echoURL = `http://127.0.0.1:${echoPort}`;
	const added = [];
	// Each region's relay id, from its create answer: the management API deletes a relay by its id.
	const relayIds = new Map();
	const results = [];
	try {
		for (const region of [regions.eu, regions.us]) {
			await addEchoProvider(region.api, providerName, echoURL);
			relayIds.set(region.id, (await addEchoRelay(region.api, relayName, echoURL))?.id || "");
			added.push(region);
		}
		results.push({ name: "eu startup sees its us peer", failures: peerProbeFailures(regions.eu, regions.us) });
		results.push({ name: "us startup sees its eu peer", failures: peerProbeFailures(regions.us, regions.eu) });
		results.push({ name: "logged in eu, read and deleted from us", failures: await attempt(() => direction(regions.eu, regions.us, logsDb)) });
		results.push({ name: "logged in us, read and deleted from eu", failures: await attempt(() => direction(regions.us, regions.eu, logsDb)) });
	} catch (err) {
		results.push({ name: "run", failures: [err.message] });
	} finally {
		for (const region of added) {
			const relayId = relayIds.get(region.id);
			for (const [method, path] of [
				...(relayId ? [["DELETE", `/api/relays/${encodeURIComponent(relayId)}`]] : []),
				["DELETE", `/api/providers/${encodeURIComponent(providerName)}`],
			]) {
				const res = await region.api.request(method, path).catch((e) => ({ ok: false, text: e.message }));
				if (!res.ok) console.warn(`WARNING: cleanup ${method} ${path} on ${region.id}: ${res.text}`);
			}
		}
		await Promise.all([closeServer(echo), logsDb.close().catch(() => {})]);
	}

	let failed = 0;
	for (const r of results) {
		console.log(`  ${r.failures.length === 0 ? "ok  " : "FAIL"} ${r.name}${r.failures.length ? ` -> ${r.failures.join("; ")}` : ""}`);
		if (r.failures.length) failed++;
	}
	console.log(`\nMulti-region: ${results.length - failed} ok, ${failed} failed`);
	if (failed) process.exitCode = 1;
}

main().catch((err) => {
	console.error(err.stack || err.message);
	process.exitCode = 1;
});
