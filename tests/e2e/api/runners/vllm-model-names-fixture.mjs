import { createServer } from "node:http";

// Emulate vLLM started with --served-model-name alias-a alias-b.
const server = createServer((req, res) => {
  if (req.method !== "GET" || req.url !== "/v1/models") {
    res.writeHead(404);
    res.end();
    return;
  }
  res.writeHead(200, { "content-type": "application/json" });
  res.end(JSON.stringify({
    object: "list",
    data: ["alias-a", "alias-b"].map((id) => ({ id, object: "model", owned_by: "vllm" })),
  }));
});
server.listen(0, "127.0.0.1", () => {
  console.log(`http://127.0.0.1:${server.address().port}`);
});
