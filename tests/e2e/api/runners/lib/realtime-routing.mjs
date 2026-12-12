// Newman sends the virtual key to a loopback probe. The other end of the
// same server stands in for the provider so a denied request must make zero dials.
import { spawn } from "node:child_process";
import { once } from "node:events";
import { createServer } from "node:http";
import { WebSocket, WebSocketServer } from "ws";

const [port, command, ...args] = process.argv.slice(2);
if (!/^\d+$/.test(port)) throw new Error("expected a local gateway port");
const gateway = "127.0.0.1:" + port;
const model = "prisma-v3.0";
const realtimeModel = "gpt-realtime";
// A data-only offer reaches the provider exchange. The fixture refuses the
// exchange deliberately, before either peer needs to establish a media path.
const offer = [
  "v=0", "o=- 1 1 IN IP4 127.0.0.1", "s=-", "t=0 0", "a=group:BUNDLE 0",
  "m=application 9 UDP/DTLS/SCTP webrtc-datachannel", "c=IN IP4 0.0.0.0",
  "a=ice-ufrag:AAAA", "a=ice-pwd:AAAAAAAAAAAAAAAAAAAAAA",
  "a=fingerprint:sha-256 " + Array(32).fill("00").join(":"),
  "a=setup:actpass", "a=mid:0", "a=sctp-port:5000", "",
].join("\r\n");
let active;
const server = createServer(async (req, res) => {
  if (req.method === "GET" && req.url === "/v1/models") {
    res.writeHead(200, { "Content-Type": "application/json" });
    res.end(JSON.stringify({ object: "list", data: [{ id: realtimeModel, object: "model", owned_by: "openai" }] }));
    return;
  }
  if (req.method === "POST" && req.url.startsWith("/v1/realtime/calls") && active) {
    active.dials++;
    active.selected = req.headers.authorization === "Bearer fixture-selected";
    res.writeHead(403, { "Content-Type": "application/json" });
    res.end(JSON.stringify({ error: { type: "invalid_request_error", message: "fixture received SDP" } }));
    return;
  }
  const token = req.headers["x-bf-vk"];
  if (req.method !== "POST" || !["/probe", "/query", "/webrtc"].includes(req.url) || !token) {
    res.writeHead(404).end();
    return;
  }
  if (active) {
    res.writeHead(409).end();
    return;
  }
  const probe = { dials: 0, selected: false };
  active = probe;
  let client;
  const timer = setTimeout(() => finish(504), 15000);
  function finish(status, event) {
    if (active !== probe) return;
    active = undefined;
    clearTimeout(timer);
    res.writeHead(status, { "Content-Type": "application/json" });
    res.end(JSON.stringify({ event, ...probe }));
    client?.terminate();
  }
  const query = "?model=openai/" + realtimeModel;
  if (req.url === "/webrtc") {
    try {
      const reply = await fetch("http://" + gateway + "/v1/realtime/calls" + query, {
        method: "POST", headers: { "x-bf-vk": token, "Content-Type": "application/sdp" },
        body: offer, signal: AbortSignal.timeout(12000),
      });
      const { error } = await reply.json();
      finish(200, { status: reply.status, error });
    } catch {
      finish(502);
    }
    return;
  }
  const transcription = req.url === "/probe";
  client = new WebSocket("ws://" + gateway + "/v1/realtime" + (transcription ? "?intent=transcription" : query), {
    headers: { "x-bf-vk": token }, handshakeTimeout: 5000,
  });
  client.on("error", () => finish(502));
  client.on("close", () => finish(502));
  if (transcription) client.once("open", () => {
    const input = { transcription: { model: "gnani/" + model, language: "en" } };
    client.send(JSON.stringify({ type: "session.update", session: { type: "transcription", audio: { input } } }));
  });
  client.once("message", (data) => {
    try {
      finish(200, JSON.parse(data));
    } catch {
      finish(502);
    }
  });
});

const upstream = new WebSocketServer({ server });
upstream.on("connection", (socket, req) => {
  socket.on("error", () => socket.terminate());
  if (!active) return socket.terminate();
  active.dials++;
  if (req.url === "/stt/v3/stream") {
    active.selected = req.headers.model === model && req.headers["x-api-key-id"] === "fixture-selected";
    socket.send(JSON.stringify({ type: "connected" }));
  } else if (req.url === "/v1/realtime?model=" + realtimeModel) {
    active.selected = req.headers.authorization === "Bearer fixture-selected";
    socket.send(JSON.stringify({ type: "session.created", session: { model: realtimeModel, id: "fixture" } }));
  } else {
    socket.terminate();
  }
});

server.listen(0, "127.0.0.1");
await once(server, "listening");
try {
  const url = "http://127.0.0.1:" + server.address().port;
  const child = spawn(command, [...args, "--env-var", "realtimeFixture=" + url], { stdio: "inherit" });
  for (const signal of ["SIGINT", "SIGTERM"]) process.once(signal, () => child.kill(signal));
  const [code] = await once(child, "exit");
  process.exitCode = code ?? 1;
} finally {
  for (const socket of upstream.clients) socket.terminate();
  upstream.close();
  server.close();
}
