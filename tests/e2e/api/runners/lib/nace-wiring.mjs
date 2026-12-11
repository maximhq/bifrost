// Nace serves decision requests and discovery as a built-in provider.
import { catalogReadyAssertLines, cleanupTest, events, folderPrerequest, item, mutationTest,
  pollPrerequest, pollTest, request, singleTest, url } from "./collection-builder.mjs";

export function naceWiring(kind) {
  const catalog = kind === "catalog";
  const id = catalog ? "nace-decision-catalog" : "nace-decision-classifier";
  const cleanup = catalog ? "Remove Nace catalog provider" : "Remove Nace classifier router";
  const rows = [];
  const router = "nace-{{run_id}}";
  const canonical = "drex-max-v2-{{run_id}}";
  const nativeAlias = "drex-latest-{{run_id}}";
  const keyAlias = "my-drex-{{run_id}}";
  const overrides = ["api", "models", "datasheet", "overrides"];
  const pricingRows = [
    { name: "canonical", model: canonical, price: 0.000004, limit: 64000 },
    { name: "stale", model: nativeAlias, price: 0.000009, limit: 4096 },
  ];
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
    name: "nace-wiring-{{run_id}}", value: catalog ? "nace-catalog-{{run_id}}" : "nace-fixture",
    ...(catalog ? { aliases: { [keyAlias]: { model_id: nativeAlias } } } : {}), models: ["*"], enabled: true, weight: 1,
  });
  if (catalog) {
    const query = [{ key: "provider", value: "nace" }];
    const name = "Discover Drex Max v2 in the decision picker";
    add(name, "GET", ["api", "models"], null,
      pollTest(name, catalogReadyAssertLines("'nace'", ["drex-max-v2", canonical, nativeAlias, keyAlias]), cleanup),
      [...query, { key: "decisions", value: "true" }], pollPrerequest(0));
    // Run-scoped targets allow this scenario to supply conflicting catalog rows
    // without touching the operator's pricing for actual Drex models.
    for (const { name: label, model, price, limit } of pricingRows) {
      const save = "Seed " + label + " Nace datasheet row";
      add(save, "PUT", overrides, { provider: "nace", model, mode: "decisions", is_custom: true,
        pricing_patch: { input_cost_per_token: price, max_input_tokens: limit } }, [
        ...mutationTest(save, [200], cleanup),
        `if (pm.response.code === 200) pm.collectionVariables.set('nace_${label}_row', pm.response.json().override.id);`,
      ]);
    }
    const ids = `var [canonical, nativeAlias, keyAlias] = ${JSON.stringify([canonical, nativeAlias, keyAlias])}.map(m => pm.variables.replaceIn(m));`;
    const published = "List Nace aliases with their advertised names and canonical pricing";
    add(published, "GET", ["v1", "models"], null, singleTest(published, [
      "pm.expect(pm.response.code, pm.response.text()).to.equal(200);", ids,
      "var rows = pm.response.json().data;",
      "for (const id of [canonical, nativeAlias, keyAlias]) {",
      "  const row = rows.find(r => r.id === 'nace/' + id);",
      "  pm.expect(row, id).to.exist;",
      "  pm.expect(Number(row.pricing.prompt)).to.equal(0.000004);",
      "  pm.expect(row.max_input_tokens).to.equal(64000);",
      "  if (id !== canonical) pm.expect(row.canonical_slug).to.equal(canonical);",
      "  if (id !== canonical) pm.expect(row.alias).to.equal(id === keyAlias ? nativeAlias : canonical);",
      "}",
    ], cleanup), query);
    const details = "Read canonical Nace pricing and limits from management details";
    add(details, "GET", ["api", "models", "details"], null, singleTest(details, [
      "pm.expect(pm.response.code, pm.response.text()).to.equal(200);", ids,
      "var rows = pm.response.json().models;",
      "for (const id of [canonical, nativeAlias, keyAlias]) {",
      "  const row = rows.find(r => r.name === id && r.provider === 'nace');",
      "  pm.expect(row, id).to.exist;",
      "  pm.expect(row.input_cost_per_token, id).to.equal(0.000004);",
      "  pm.expect(row.max_input_tokens, id).to.equal(64000);",
      "}",
    ], cleanup), query);
    const decide = "Send a decision through the configured alias to the native wire ID";
    add(decide, "POST", ["v1", "decisions"], { model: "nace/" + keyAlias, input: "hello",
      questions: [{ name: "greeting", type: "predicate", instructions: "Is this a greeting?" }] }, singleTest(decide, [
      "pm.expect(pm.response.code, pm.response.text()).to.equal(200);", ids,
      "var result = pm.response.json();",
      "pm.expect(result.model).to.equal(canonical);",
      "pm.expect(result.answers[0].name).to.equal('greeting');",
      "pm.expect(result.answers[0].probability).to.equal(0.9);",
    ], cleanup));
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
  if (catalog) {
    for (const { name: label } of pricingRows) {
      const remove = "Remove " + label + " Nace datasheet row";
      const variable = "nace_" + label + "_row";
      add(remove, "DELETE", [...overrides, "{{" + variable + "}}"], null, cleanupTest(remove), null,
        [`if (!pm.collectionVariables.get('${variable}')) pm.execution.skipRequest();`]);
    }
  }
  return { name: id, description: "Native Nace discovery and decisions against the local scripted upstream.",
    event: events(folderPrerequest(["wiring_fixture_url"]), null), item: rows };
}
