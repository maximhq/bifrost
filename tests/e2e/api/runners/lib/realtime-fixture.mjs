// The realtime half of provider-error-fixture.mjs: a provider that signals realtime calls itself and
// serves the realtime WebSocket, and a WebSocket client for collections, since newman has none.
import { createHash, randomBytes, randomUUID } from "node:crypto";
import http from "node:http";
import https from "node:https";

// The provider answers models named "realtime-ok" with an optional "~tag" suffix, and no others.
export const servesRealtime = (model) => String(model).split("~")[0] === "realtime-ok";

const TEXT = 1;
const CLOSE = 8;
const PING = 9;
const PONG = 10;
const acceptFor = (key) => createHash("sha1").update(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").digest("base64");

// frame encodes one unfragmented WebSocket frame. A client masks its frames, a server does not.
const frame = (opcode, payload, mask) => {
	const data = Buffer.from(payload);
	const head = data.length < 126 ? Buffer.from([0x80 | opcode, data.length]) : Buffer.from([0x80 | opcode, 126, data.length >> 8, data.length & 255]);
	if (!mask) return Buffer.concat([head, data]);
	head[1] |= 0x80;
	const key = randomBytes(4);
	return Buffer.concat([head, key, data.map((b, i) => b ^ key[i % 4])]);
};

// readFrames calls onFrame(opcode, payload) for each frame the socket brings, after the bytes in head.
// The events exchanged here are small and unfragmented, so a 64-bit length ends the connection. So does
// a frame onFrame throws on: the socket's error handler gets the reason.
const readFrames = (socket, head, onFrame) => {
	let buffered = Buffer.alloc(0);
	const take = (chunk) => {
		buffered = Buffer.concat([buffered, chunk]);
		while (buffered.length >= 2) {
			let size = buffered[1] & 127;
			let at = 2;
			if (size === 127) return socket.destroy();
			if (size === 126) {
				if (buffered.length < 4) return;
				size = buffered.readUInt16BE(2);
				at = 4;
			}
			const masked = (buffered[1] & 0x80) !== 0;
			const start = at + (masked ? 4 : 0);
			if (buffered.length < start + size) return;
			const key = buffered.subarray(at, start);
			const payload = Buffer.from(buffered.subarray(start, start + size));
			if (masked) payload.forEach((b, i) => (payload[i] = b ^ key[i % 4]));
			const opcode = buffered[0] & 15;
			buffered = buffered.subarray(start + size);
			try {
				onFrame(opcode, payload);
			} catch (err) {
				return socket.destroy(err);
			}
		}
	};
	socket.on("data", take);
	take(head);
};

// The provider key every request has to carry, as elsewhere in the fixture.
const authorized = (req) => req.headers.authorization === "Bearer test-key";

// The calls answerCall opened, which are the ones a sideband can attach to.
const calls = new Set();

// answerCall answers POST /v1/realtime/calls as a provider that signals its own calls does: 201, an SDP
// answer and the call in Location. The answer's session name is the model the call runs on. A request
// without the provider key is answered 401, and one whose body is not an SDP offer 400.
export const answerCall = (req, res, model) => {
	const chunks = [];
	req.on("data", (c) => chunks.push(c));
	req.on("end", () => {
		const offer = req.headers["content-type"] === "application/sdp" && Buffer.concat(chunks).toString().startsWith("v=0");
		if (!authorized(req) || !offer) {
			res.writeHead(offer ? 401 : 400, { "Content-Type": "application/json" });
			return res.end(JSON.stringify({ error: { message: offer ? "wrong provider key" : "the body is not an SDP offer" } }));
		}
		const id = `rtc_${randomUUID()}`;
		calls.add(id);
		res.writeHead(201, { "Content-Type": "application/sdp", Location: `/v1/realtime/calls/${id}` });
		res.end(`v=0\r\ns=${model}\r\n`);
	});
};

// acceptRealtime serves GET /v1/realtime. It announces the model it was asked for in session.created, with
// the call the session is attached to when call_id names one, and answers each response.create with a
// response.done of 30 tokens. A call_id answerCall did not issue is refused.
export const acceptRealtime = (req, socket, head) => {
	const target = new URL(req.url, "http://localhost");
	const model = target.searchParams.get("model") || "";
	socket.on("error", () => socket.destroy());
	const callID = target.searchParams.get("call_id");
	const refuse = (status) => socket.end(`HTTP/1.1 ${status} ${http.STATUS_CODES[status]}\r\nContent-Length: 0\r\nConnection: close\r\n\r\n`);
	if (!authorized(req)) return refuse(401);
	if (target.pathname !== "/v1/realtime" || !servesRealtime(model) || (callID !== null && !calls.has(callID))) return refuse(404);
	const protocol = String(req.headers["sec-websocket-protocol"] || "").split(",")[0].trim();
	socket.write(`HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: ${acceptFor(req.headers["sec-websocket-key"])}\r\n${protocol ? `Sec-WebSocket-Protocol: ${protocol}\r\n` : ""}\r\n`);
	const send = (event) => socket.write(frame(TEXT, JSON.stringify(event)));
	send({ type: "session.created", event_id: `event_${randomUUID()}`, session: { id: `sess_${randomUUID()}`, object: "realtime.session", type: "realtime", model, ...(callID !== null && { call_id: callID }) } });
	readFrames(socket, head, (opcode, payload) => {
		if (opcode === CLOSE) return socket.end(frame(CLOSE, payload));
		if (opcode === PING) return socket.write(frame(PONG, payload));
		if (opcode !== TEXT || JSON.parse(payload).type !== "response.create") return;
		const id = `resp_${randomUUID()}`;
		send({ type: "response.created", event_id: `event_${randomUUID()}`, response: { id, object: "realtime.response", status: "in_progress", output: [] } });
		send({ type: "response.done", event_id: `event_${randomUUID()}`, response: { id, object: "realtime.response", status: "completed", output: [], usage: { total_tokens: 30, input_tokens: 10, output_tokens: 20 } } });
	});
};

// runSession opens a WebSocket to url, asks for one response and resolves with what the client saw: the
// handshake status, the body of a refused handshake, the events and the close code. It ends at the
// first event of type until, at the close, or after ten seconds (timed_out). When the connection fails,
// status is 0 or the events stop short, and body says why: a certificate Node does not trust is such a
// failure (NODE_EXTRA_CA_CERTS names a CA to trust). It rejects when url is not an http or https URL.
export const runSession = ({ url, headers, until }) =>
	new Promise((resolve) => {
		const seen = { status: 0, body: "", events: [], close_code: null, timed_out: false };
		const key = randomBytes(16).toString("base64");
		const req = (new URL(url).protocol === "https:" ? https : http).request(url, { headers: { ...headers, Connection: "Upgrade", Upgrade: "websocket", "Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": key } });
		let connection;
		const finish = () => {
			clearTimeout(timer);
			resolve(seen);
			if (connection && !connection.destroyed) connection.end(frame(CLOSE, [3, 232], true));
			else req.destroy();
		};
		const timer = setTimeout(() => {
			seen.timed_out = true;
			finish();
		}, 10000);
		const failed = (err) => {
			seen.body ||= String(err.message);
			finish();
		};
		req.on("error", failed);
		req.on("response", (res) => {
			seen.status = res.statusCode;
			res.setEncoding("utf8");
			res.on("data", (c) => (seen.body += c));
			res.on("close", finish);
		});
		req.on("upgrade", (res, socket, head) => {
			connection = socket;
			seen.status = res.statusCode;
			socket.on("error", failed);
			socket.on("close", finish);
			socket.write(frame(TEXT, JSON.stringify({ type: "response.create" }), true));
			readFrames(socket, head, (opcode, payload) => {
				if (opcode === PING) return socket.write(frame(PONG, payload, true));
				if (opcode === CLOSE) {
					seen.close_code = payload.length >= 2 ? payload.readUInt16BE(0) : 1005;
					return finish();
				}
				if (opcode !== TEXT) return;
				const event = JSON.parse(payload);
				seen.events.push(event);
				if (event.type === until) finish();
			});
		});
		req.end();
	});
