import { createServer } from "node:http";

// Emulate vLLM started with --served-model-name alias-a alias-b.
const servedNames = ["alias-a", "alias-b"];
const server = createServer(async (req, res) => {
  if (req.method === "GET" && req.url === "/v1/models") {
    res.writeHead(200, { "content-type": "application/json" });
    res.end(JSON.stringify({
      object: "list",
      data: servedNames.map((id) => ({ id, object: "model", owned_by: "vllm" })),
    }));
    return;
  }
  if (req.method === "POST" && req.url === "/v1/chat/completions") {
    try {
      const chunks = [];
      for await (const chunk of req) chunks.push(chunk);
      const { model } = JSON.parse(Buffer.concat(chunks).toString());
      if (servedNames.includes(model)) {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({
          id: "vllm-fixture-completion",
          object: "chat.completion",
          model,
          choices: [{ index: 0, message: { role: "assistant", content: "hello" }, finish_reason: "stop" }],
        }));
        return;
      }
    } catch {
      res.writeHead(400);
      res.end();
      return;
    }
  }
  res.writeHead(404);
  res.end();
});
server.listen(0, "127.0.0.1", () => {
  console.log(`http://127.0.0.1:${server.address().port}`);
});
