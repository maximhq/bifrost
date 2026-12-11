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
    const targetProvider = "nace-chat-{{run_id}}";
    const originalModel = "upstream-ok";
    const simpleModel = "upstream-zero-cost";
    create("Configure fixture chat targets", ["api", "providers"], {
      provider: targetProvider, custom_provider_config: { base_provider_type: "openai" },
      network_config: { base_url: "{{wiring_fixture_url}}", allow_private_network: true },
    });
    create("Add fixture chat key", ["api", "providers", targetProvider, "keys"], {
      name: "chat-{{run_id}}", value: "test-key", models: [originalModel, simpleModel], weight: 1,
    });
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
    const targetsName = "Set the SIMPLE inference target";
    add(targetsName, "PUT", [...routers, router, "targets"], {
      targets: [{ tier: "SIMPLE", provider: targetProvider, model: simpleModel, weight: 1 }],
    }, mutationTest(targetsName, [200], cleanup));
    const enableName = "Enable routing for fixture chats";
    add(enableName, "PUT", [...routers, router, "routing"], {
      enabled: true, scope: "global", cel_expression: `provider == "${targetProvider}"`,
    }, mutationTest(enableName, [200], cleanup));
    for (const [name, text, expected] of [
      ["SIMPLE classification serves the tier target", "What is two plus two?", simpleModel],
      ["Classifier refusal serves the original chat model", "Trigger fixture refusal", originalModel],
    ]) {
      add(name, "POST", ["v1", "chat", "completions"], {
        model: targetProvider + "/" + originalModel, messages: [{ role: "user", content: text }],
      }, singleTest(name, [
        "pm.expect(pm.response.code, pm.response.text()).to.equal(200);",
        "var body = pm.response.json();",
        `pm.expect(body.model).to.equal('${expected}');`,
        `pm.expect(body.extra_fields.routing_info.model).to.equal('${expected}');`,
        `pm.expect(body.extra_fields.routing_info.provider).to.equal(pm.variables.replaceIn('${targetProvider}'));`,
      ], cleanup));
    }
    add(cleanup, "DELETE", [...routers, router], null, cleanupTest(cleanup));
    const removeTarget = "Remove fixture chat provider";
    add(removeTarget, "DELETE", ["api", "providers", targetProvider], null, cleanupTest(removeTarget));
  }
  const remove = catalog ? cleanup : "Remove Nace classifier provider";
  add(remove, "DELETE", provider, null, cleanupTest(remove));
  return { name: id, description: "Native Nace discovery and decisions against the local scripted upstream.",
    event: events(folderPrerequest(["wiring_fixture_url"]), null), item: rows };
}
