// Deterministic Gemini upstream for the provider harness. Different SSE frames
// reproduce an explicit ID that arrives after a fallback has already been sent.
import { createServer } from "node:http";
import { pathToFileURL } from "node:url";

const call = (id, city, signature) => ({
  functionCall: { name: "lookup", id, args: { city } },
  thoughtSignature: signature,
});

function hasDistinctIDs(items) {
  return items.every(item => typeof item.id === "string" && item.id.trim() !== "") &&
    new Set(items.map(item => item.id)).size === items.length;
}

function isObject(value) {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

function validPart(part) {
  return isObject(part) &&
    (!("functionCall" in part) || isObject(part.functionCall?.args)) &&
    (!("functionResponse" in part) || isObject(part.functionResponse));
}

export async function handleGeminiRequest(req, res) {
  if (req.method === "GET") {
    const { pathname, searchParams } = new URL(req.url, "http://localhost");
    res.setHeader("Content-Type", "application/json");
    // A fresh gateway loads both datasheets before serving requests.
    if (pathname === "/pricing.json" || pathname === "/model-parameters.json") return res.end("{}");
    if (pathname !== "/models" || searchParams.get("pageSize") !== "1000") return res.writeHead(400).end();
    const page = req.headers["x-goog-api-key"] + ":" + (searchParams.get("pageToken") || "");
    const send = (names, nextPageToken) => res.end(JSON.stringify({
      models: names.map(name => ({ name: "models/" + name })), nextPageToken,
    }));
    switch (page) {
      case "A:": return send(["alpha", "shared"], "A+/=&?");
      case "A:A+/=&?":
        if (req.headers["fixture-scenario"] === "fail-a") {
          return res.writeHead(503).end(JSON.stringify({ error: { code: 503, message: "unavailable" } }));
        }
        return send(["delta"]);
      case "B:": return send(["beta"], "B-1");
      case "B:B-1": return send([], "B-2");
      case "B:B-2": return send(["shared", "gamma"]);
      default: return res.writeHead(400).end();
    }
  }
  if (req.method !== "POST") return res.writeHead(404).end();
  let body = "";
  for await (const chunk of req) body += chunk;
  let parts;
  try {
    const { contents } = JSON.parse(body);
    if (!Array.isArray(contents) || !contents.length ||
        !contents.every(c => Array.isArray(c?.parts) && c.parts.length && c.parts.every(validPart))) {
      return res.writeHead(400).end("Expected Gemini contents");
    }
    parts = contents.flatMap(c => c.parts);
  } catch {
    return res.writeHead(400).end("Expected Gemini contents");
  }
  const prompt = parts[0]?.text;
  const replay = parts.find(p => p.functionCall);
  let output;
  if (replay && (prompt === "whole" || prompt === "partial")) {
    const calls = parts.filter(p => p.functionCall);
    const results = parts.filter(p => p.functionResponse).map(p => p.functionResponse);
    const ok = calls.length === 2 && results.length === 2 &&
      hasDistinctIDs(calls.map(p => p.functionCall)) && hasDistinctIDs(results) &&
      calls[0].thoughtSignature === "c2ln" &&
      (prompt === "partial" ? calls[1].thoughtSignature === "dHdv" :
        !calls[1].thoughtSignature || calls[1].thoughtSignature === "skip_thought_signature_validator") &&
      calls.every(({ functionCall: c }) =>
        results.some(r => r.id === c.id && r.response?.output === c.args.city));
    output = [{ text: ok ? "paired" : "wrong signature or result" }];
  } else if (replay) {
    const result = parts.find(p => p.functionResponse)?.functionResponse;
    const ok = replay.thoughtSignature === "c2ln" &&
      result?.id && replay.functionCall.id === result.id && /^[a-zA-Z0-9_-]+$/.test(result.id);
    output = [{ text: ok ? "paired" : "missing signature or wrong call ID" }];
  } else if (prompt === "mixed") {
    output = [
      call("lookup", "Paris", "c2ln"),
      call(undefined, "Rome", "dHdv"),
      ...["Paris", "Rome"].map(city => ({ functionResponse: { name: "lookup", response: { output: city } } })),
    ];
  } else if (prompt === "long") {
    const name = "X".repeat(64);
    output = [
      { functionCall: { name, args: { city: "Paris" } } },
      { functionCall: { name, id: name, args: { city: "Rome" } } },
    ];
  } else if (prompt === "unsafe" || prompt === "separator") {
    output = [call(prompt === "unsafe" ? "lookup:Paris.1" : "lookup:Paris.ts.1", "Paris", "c2ln")];
  } else {
    output = [call(undefined, "Paris", "c2ln")];
    if (prompt === "partial") {
      output.push(
        { functionCall: { name: "lookup", id: "lookup", willContinue: true }, thoughtSignature: "dHdv" },
        { functionCall: { partialArgs: [{ jsonPath: "$.city", stringValue: "Rome" }] } },
      );
    } else {
      output.push(call("lookup", "Rome"));
    }
  }
  const pack = (parts, last) => ({
    candidates: [{ index: 0, content: { role: "model", parts }, finishReason: last ? "STOP" : undefined }],
    modelVersion: "gemini-3.7-flash",
    usageMetadata: last ? { promptTokenCount: 5, candidatesTokenCount: 8, totalTokenCount: 13 } : undefined,
  });
  if (req.url.includes(":streamGenerateContent")) {
    res.writeHead(200, { "Content-Type": "text/event-stream" });
    output.forEach((part, i) => res.write(`data: ${JSON.stringify(pack([part], i === output.length - 1))}\n\n`));
    res.end();
  } else {
    res.writeHead(200, { "Content-Type": "application/json" });
    res.end(JSON.stringify(pack(output, true)));
  }
}

if (process.argv[1] && pathToFileURL(process.argv[1]).href === import.meta.url) {
  createServer(handleGeminiRequest).listen(18088, "127.0.0.1");
}
