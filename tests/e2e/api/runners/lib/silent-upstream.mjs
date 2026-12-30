#!/usr/bin/env node
// A loopback TCP upstream that accepts every connection and never answers, so a
// provider pointed at it hangs until its own deadline on any host, whatever the
// network policy. Prints its base URL on stdout once listening; exits on
// SIGTERM/SIGINT.
//
//   node silent-upstream.mjs [--port N]   (default: an ephemeral port)

import { createServer } from "node:net";

const portArg = process.argv.indexOf("--port");
const port = portArg >= 0 ? Number(process.argv[portArg + 1]) : 0;

const sockets = new Set();
const server = createServer((socket) => {
  sockets.add(socket);
  socket.on("error", () => {});
  socket.on("close", () => sockets.delete(socket));
  // Read and discard the request; never write a response.
  socket.resume();
});

server.listen(port, "127.0.0.1", () => {
  process.stdout.write(`http://127.0.0.1:${server.address().port}\n`);
});

function stop() {
  for (const socket of sockets) socket.destroy();
  server.close(() => process.exit(0));
}
process.on("SIGTERM", stop);
process.on("SIGINT", stop);
