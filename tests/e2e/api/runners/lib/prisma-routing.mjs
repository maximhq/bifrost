// Newman sends the virtual key to a loopback probe. The other end of the
// same server stands in for Prisma so a denied request must make zero dials.
import { spawn } from "node:child_process";
import { once } from "node:events";
import { createServer } from "node:http";
import { WebSocket, WebSocketServer } from "ws";

const [port, command, ...args] = process.argv.slice(2);
if (!/^\d+$/.test(port)) throw new Error("expected a local gateway port");
const model = "prisma-v3.0";
let active;
const server = createServer((req, res) => {
  const token = req.headers["x-bf-vk"];
  if (req.method !== "POST" || req.url !== "/probe" || !token) {
    res.writeHead(404).end();
    return;
  }
  if (active) {
    res.writeHead(409).end();
    return;
  }
  const probe = { dials: 0, selected: false };
  active = probe;
  const client = new WebSocket("ws://127.0.0.1:" + port + "/v1/realtime?intent=transcription", {
    headers: { "x-bf-vk": token }, handshakeTimeout: 5000,
  });
  const timer = setTimeout(() => finish(504), 10000);
  function finish(status, event) {
    if (active !== probe) return;
    active = undefined;
    clearTimeout(timer);
    res.writeHead(status, { "Content-Type": "application/json" });
    res.end(JSON.stringify({ event, ...probe }));
    client.terminate();
  }
  client.on("error", () => finish(502));
  client.on("close", () => finish(502));
  client.once("open", () => {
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

const upstream = new WebSocketServer({ server, path: "/stt/v3/stream" });
upstream.on("connection", (socket, req) => {
  if (!active) return socket.terminate();
  active.dials++;
  active.selected = req.headers.model === model && req.headers["x-api-key-id"] === "fixture-selected";
  socket.on("error", () => socket.terminate());
  socket.send(JSON.stringify({ type: "connected" }));
});

server.listen(0, "127.0.0.1");
await once(server, "listening");
try {
  const url = "http://127.0.0.1:" + server.address().port;
  const child = spawn(command, [...args, "--env-var", "prismaFixture=" + url], { stdio: "inherit" });
  for (const signal of ["SIGINT", "SIGTERM"]) process.once(signal, () => child.kill(signal));
  const [code] = await once(child, "exit");
  process.exitCode = code ?? 1;
} finally {
  for (const socket of upstream.clients) socket.terminate();
  upstream.close();
  server.close();
}
