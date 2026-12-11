// Nace serves decision requests and discovery as a built-in provider.
import { catalogReadyAssertLines, cleanupTest, events, folderPrerequest, item, mutationTest,
  pollPrerequest, pollTest, request, singleTest, url } from "./collection-builder.mjs";

export function naceWiring(kind) {
  const catalog = kind === "catalog";
  const id = catalog ? "nace-decision-catalog" : "nace-decision-classifier";
  const cleanup = catalog ? "Remove Nace catalog provider" : "Remove Nace classifier router";
  const rows = [];
  const router = "nace-{{run_id}}";
  const routers = ["api", "routing", "model-routers"];
  const provider = ["api", "providers", "nace"];
  function add(name, method, path, body, test, query, pre) {
    rows.push(item(id + "-" + rows.length, name, request(method, url(path, query), body), events(pre, test)));
  }
  function create(name, path, body) {
    add(name, "POST", path, body, mutationTest(name, [200, 201], cleanup));
  }
  create("Configure native Nace", ["api", "providers"], { provider: "nace", network_config: {
    base_url: "{{wiring_fixture_url}}", allow_private_network: true, max_retries: 0,
  } });
  create("Add wildcard discovery key", [...provider, "keys"], {
    name: "nace-wiring-{{run_id}}", value: "nace-fixture", models: ["*"], enabled: true, weight: 1,
  });
  if (catalog) {
    const name = "Discover Drex Max v2 in the decision picker";
    add(name, "GET", ["api", "models"], null,
      pollTest(name, catalogReadyAssertLines("'nace'", ["drex-max-v2", "drex-latest"]), cleanup),
      [{ key: "provider", value: "nace" }, { key: "decisions", value: "true" }], pollPrerequest(0));
  } else {
    create("Configure Drex Max v2 as the classifier", routers, {
      id: router, name: "Nace fixture", classifier: "decision", decision: { provider: "nace", model: "drex-max-v2" },
      keywords: { simple_keywords: ["simple"], medium_keywords: ["medium"], complex_keywords: ["complex"] },
    });
    for (const [name, text, assertions] of [
      ["Publish the Drex decision tier", "What is two plus two?", [
        "pm.expect(result.tier).to.equal('SIMPLE');", "pm.expect(result.mechanism).to.equal('decision');",
        "pm.expect(result.model).to.equal('nace/drex-max-v2');",
      ]],
      ["Skip the failed Drex classification", "Trigger fixture refusal", [
        "pm.expect(result.tier).to.be.undefined;", "pm.expect(result.mechanism).to.equal('skipped');",
        "pm.expect(JSON.stringify(result.trace)).to.include('fixture refusal');",
      ]],
    ]) {
      add(name, "POST", [...routers, router, "classify"], { inputs: [{ text }] }, singleTest(name, [
        "pm.expect(pm.response.code, pm.response.text()).to.equal(200);",
        "var result = pm.response.json().results[0];", ...assertions,
      ], cleanup));
    }
    add(cleanup, "DELETE", [...routers, router], null, cleanupTest(cleanup));
  }
  const remove = catalog ? cleanup : "Remove Nace classifier provider";
  add(remove, "DELETE", provider, null, cleanupTest(remove));
  return { name: id, description: "Native Nace discovery and decisions against the local scripted upstream.",
    event: events(folderPrerequest(["wiring_fixture_url"]), null), item: rows };
}
