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
  const alternateWire = "alternate-{{run_id}}";
  const alternateCanonical = "alternate-version-{{run_id}}";
  const pricedAlias = "priced-drex-{{run_id}}";
  const keyID = "nace-catalog-key-{{run_id}}";
  const updatedNames = [keyAlias, "updated-{{run_id}}"];
  const overrides = ["api", "models", "datasheet", "overrides"];
  const pricingRows = [
    { name: "canonical", model: canonical, price: 0.000004, limit: 64000 },
    { name: "alternate", model: alternateCanonical, price: 0.000007, limit: 32000 },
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
  const configure = "Configure native Nace";
  const remove = catalog ? cleanup : "Remove Nace classifier provider";
  const setupState = id + "-provider-state";
  add(configure, "POST", ["api", "providers"], { provider: "nace", network_config: {
    base_url: "{{wiring_fixture_url}}", allow_private_network: true, max_retries: 0,
  } }, [...mutationTest(configure, [200, 201], remove),
    "if ([200, 201].includes(pm.response.code)) {",
    `  pm.collectionVariables.set('${setupState}', 'ready');`,
    "} else if (pm.response.code === 500) {",
    "  var code;",
    "  try { code = pm.response.json()?.error?.code; } catch {}",
    `  if (code === 'saved_not_applied') pm.collectionVariables.set('${setupState}', 'cleanup');`,
    "}"], null, [`pm.collectionVariables.unset('${setupState}');`]);
  const keyBody = {
    name: "nace-wiring-{{run_id}}", value: catalog ? "nace-catalog-{{run_id}}" : "nace-fixture",
    ...(catalog ? { id: keyID, aliases: {
      [keyAlias]: { model_id: nativeAlias },
      [pricedAlias]: { model_id: nativeAlias, model_name: nativeAlias },
    } } : {}),
    models: ["*"], enabled: true, weight: 1,
  };
  create("Add wildcard discovery key", [...provider, "keys"], keyBody);

  function checkCatalog(label, present, onFailure) {
    for (const details of [false, true]) {
      const name = label + (details ? " in model details" : " in the model list");
      const path = details ? ["api", "models", "details"] : ["api", "models"];
      const lines = [
        "pm.expect(pm.response.code, pm.response.text()).to.equal(200);",
        "var rows = pm.response.json().models;",
        `for (const id of ${JSON.stringify(updatedNames)}.map(m => pm.variables.replaceIn(m))) {`,
        "  const row = rows.find(r => r.provider === 'nace' && r.name === id);",
      ];
      if (present) {
        lines.push("  pm.expect(row, id).to.exist;");
        if (details) lines.push("  pm.expect(row.input_cost_per_token).to.equal(0.000007);",
          "  pm.expect(row.max_input_tokens).to.equal(32000);");
      } else {
        lines.push("  pm.expect(row, id).to.be.undefined;");
      }
      add(name, "GET", path, null, pollTest(name, [...lines, "}"], onFailure),
        [{ key: "provider", value: "nace" }, { key: "limit", value: "100" }], pollPrerequest(0));
    }
  }
  function checkDecision(name, alias, served, onFailure, refusal) {
    const assertions = served ? [
      "pm.expect(pm.response.code, pm.response.text()).to.equal(200);",
      "var result = pm.response.json();",
      `pm.expect(result.model).to.equal(pm.variables.replaceIn('${served}'));`,
      "pm.expect(result.answers[0].name).to.equal('greeting');",
      "pm.expect(result.answers[0].probability).to.equal(0.9);",
    ] : [
      "pm.expect(pm.response.code, pm.response.text()).to.equal(400);",
      "var body = pm.response.json();",
      `pm.expect(body.error.message).to.equal(pm.variables.replaceIn(${JSON.stringify(refusal?.message)}));`,
      `pm.expect(body.error.type).to.equal(${JSON.stringify(refusal?.type)});`,
      `pm.expect(body.type).to.equal(${JSON.stringify(refusal?.type)});`,
      `pm.expect(body.extra_fields.error_type).to.equal(${JSON.stringify(refusal?.category)});`,
      "pm.expect(body.extra_fields.provider).to.equal('nace');",
      "pm.expect(body.extra_fields.routing_info).not.to.have.property('key_id');",
    ];
    add(name, "POST", ["v1", "decisions"], { model: "nace/" + alias, input: "hello",
      questions: [{ name: "greeting", type: "predicate", instructions: "Is this a greeting?" }] },
      singleTest(name, assertions, onFailure));
  }
  if (catalog) {
    const query = [{ key: "provider", value: "nace" }];
    const managementQuery = [...query, { key: "limit", value: "100" }];
    const name = "Discover Drex Max v2 in the decision picker";
    add(name, "GET", ["api", "models"], null,
      pollTest(name, catalogReadyAssertLines("'nace'", ["drex-max-v2", canonical, nativeAlias, keyAlias]), cleanup),
      [...managementQuery, { key: "decisions", value: "true" }], pollPrerequest(0));
    // Run-scoped targets allow this scenario to supply conflicting catalog rows
    // without touching the operator's pricing for actual Drex models.
    for (const { name: label, model, price, limit } of pricingRows) {
      const save = "Seed " + label + " Nace datasheet row";
      add(save, "PUT", overrides, { provider: "nace", model, mode: label === "alternate" ? "chat" : "decisions", is_custom: true,
        pricing_patch: { input_cost_per_token: price, max_input_tokens: limit,
          ...(label === "canonical" ? { input_cost_per_token: 0.000001, input_cost_per_token_decisions: price } : {}) } }, [
        ...mutationTest(save, [200], cleanup),
        `if (pm.response.code === 200) pm.collectionVariables.set('nace_${label}_row', pm.response.json().override.id);`,
      ]);
    }
    const secondaryID = "nace-secondary-{{run_id}}";
    const secondaryPath = [...provider, "keys", secondaryID];
    const secondary = { ...keyBody, id: secondaryID, name: secondaryID, models: [alternateWire],
      aliases: { [nativeAlias]: { model_id: alternateWire, model_name: alternateCanonical } } };
    create("Add a key with a pricing alias outside its allowlist", [...provider, "keys"], secondary);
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
      `var priced = rows.find(r => r.id === pm.variables.replaceIn('nace/${pricedAlias}'));`,
      "pm.expect(Number(priced.pricing.prompt)).to.equal(0.000009);",
      "pm.expect(priced.max_input_tokens).to.equal(4096);",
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
      `var priced = rows.find(r => r.name === pm.variables.replaceIn('${pricedAlias}'));`,
      "pm.expect(priced.input_cost_per_token).to.equal(0.000009);",
      "pm.expect(priced.max_input_tokens).to.equal(4096);",
    ], cleanup), [...managementQuery, { key: "keys", value: "missing-{{run_id}}" }]);
    checkDecision("Send a decision through the configured alias", keyAlias, canonical, cleanup);
    function checkSharedNativeAlias(label) {
      for (const [path, data, field, price, filters] of [
        [["v1", "models"], "data", "id", "Number(row.pricing.prompt)", query],
        [["api", "models"], "models", "name", null, managementQuery],
        [["api", "models", "details"], "models", "name", "row.input_cost_per_token", managementQuery],
      ]) {
        const name = label + " on /" + path.join("/");
        const match = (field === "id" ? "nace/" : "") + nativeAlias;
        const assertions = [
          "pm.expect(pm.response.code, pm.response.text()).to.equal(200);",
          `var row = pm.response.json().${data}.find(r => r.${field} === pm.variables.replaceIn('${match}'));`,
          "pm.expect(row).to.exist;",
        ];
        if (price) assertions.push(`pm.expect(${price}).to.equal(0.000004);`,
          "pm.expect(row.max_input_tokens).to.equal(64000);");
        add(name, "GET", path, null, pollTest(name, assertions, cleanup), filters, pollPrerequest(0));
      }
    }
    const keyPath = [...provider, "keys", keyID];
    for (const [label, explicit] of [["direct canonical alias", {}], ["unlisted contract", { model_name: "missing-contract-{{run_id}}" }]]) {
      const name = "Configure a second wildcard key with a " + label;
      add(name, "PUT", secondaryPath, { ...secondary, models: ["*"],
        aliases: { [nativeAlias]: { model_id: canonical, ...explicit } } }, mutationTest(name, [200], cleanup));
      // Keep the serving target the same, but give the primary key a real
      // contract. The aggregate would now show that contract if it lost the
      // secondary key's contribution.
      const mark = "Price only the primary key while testing the " + label;
      add(mark, "PUT", keyPath, { ...keyBody, aliases: { ...keyBody.aliases,
        [nativeAlias]: { model_id: canonical, model_name: alternateCanonical },
      } }, mutationTest(mark, [200], cleanup));
      const scoped = "Read the " + label + " through the secondary key alone";
      add(scoped, "GET", ["api", "models", "details"], null, pollTest(scoped, [
        "pm.expect(pm.response.code, pm.response.text()).to.equal(200);",
        `var row = pm.response.json().models.find(r => r.name === pm.variables.replaceIn('${nativeAlias}'));`,
        `pm.expect(row.accessible_by_keys).to.deep.equal([pm.variables.replaceIn('${secondaryID}')]);`,
        "pm.expect(row.input_cost_per_token).to.equal(0.000004);",
        "pm.expect(row.max_input_tokens).to.equal(64000);",
      ], cleanup), [...managementQuery, {key: "keys", value: secondaryID}], pollPrerequest(0));
      const both = "Both keys contribute a price for the " + label;
      add(both, "GET", ["v1", "models"], null, singleTest(both, [
        "pm.expect(pm.response.code, pm.response.text()).to.equal(200);",
        `var row = pm.response.json().data.find(r => r.id === pm.variables.replaceIn('nace/${nativeAlias}'));`,
        `pm.expect(row.canonical_slug).to.equal(pm.variables.replaceIn('${canonical}'));`,
        "pm.expect(row.pricing).to.be.undefined;",
      ], cleanup), query);
      const reset = "Restore the primary price after testing the " + label;
      add(reset, "PUT", keyPath, keyBody, mutationTest(reset, [200], cleanup));
      checkSharedNativeAlias("Both keys resolve the " + label + " to the canonical price");
    }
    const allow = "Allow the secondary key to serve its own priced alias";
    add(allow, "PUT", secondaryPath, { ...secondary, models: [nativeAlias] }, mutationTest(allow, [200], cleanup));
    for (const [id, price, limit] of [[keyID, 0.000004, 64000], [secondaryID, 0.000007, 32000]]) {
      const name = "Read the native alias pricing for " + id;
      add(name, "GET", ["api", "models", "details"], null, pollTest(name, [
        "pm.expect(pm.response.code, pm.response.text()).to.equal(200);",
        `var row = pm.response.json().models.find(r => r.name === pm.variables.replaceIn('${nativeAlias}'));`,
        "pm.expect(row).to.exist;",
        `pm.expect(row.input_cost_per_token).to.equal(${price});`,
        `pm.expect(row.max_input_tokens).to.equal(${limit});`,
      ], cleanup), [...managementQuery, { key: "keys", value: id }], pollPrerequest(0));
    }
    const aggregate = "Conflicting public aliases do not pick either key's target";
    add(aggregate, "GET", ["v1", "models"], null, singleTest(aggregate, [
      "pm.expect(pm.response.code, pm.response.text()).to.equal(200);",
      `var row = pm.response.json().data.find(r => r.id === pm.variables.replaceIn('nace/${nativeAlias}'));`,
      "pm.expect(row).to.exist;",
      "pm.expect(row.alias).to.be.undefined;",
      "pm.expect(row.canonical_slug).to.be.undefined;",
      "pm.expect(row.pricing).to.be.undefined;",
      "pm.expect(row.max_input_tokens).to.be.undefined;",
    ], cleanup), query);
    const combined = "Combined model details omit a price when the listing keys disagree";
    add(combined, "GET", ["api", "models", "details"], null, singleTest(combined, [
      "pm.expect(pm.response.code, pm.response.text()).to.equal(200);",
      `var row = pm.response.json().models.find(r => r.name === pm.variables.replaceIn('${nativeAlias}'));`,
      "pm.expect(row).to.exist;",
      "pm.expect(row.input_cost_per_token).to.be.undefined;",
      "pm.expect(row.max_input_tokens).to.be.undefined;",
    ], cleanup), managementQuery);
    const dropSecondary = "Remove the secondary Nace key";
    add(dropSecondary, "DELETE", secondaryPath, null, mutationTest(dropSecondary, [200], cleanup));
    checkSharedNativeAlias("Removing the conflicting key restores the primary alias");
    checkDecision("The restored native alias serves its canonical model", nativeAlias, canonical, cleanup);
    const updatedKey = { ...keyBody, aliases: {
      [keyAlias]: { model_id: alternateWire }, [updatedNames[1]]: { model_id: alternateWire },
      "regex:^pattern-(.+)$": { model_id: "alternate-$1" },
    } };
    const update = "Point the Nace key aliases at the alternate model";
    add(update, "PUT", keyPath, updatedKey, mutationTest(update, [200], cleanup));
    checkCatalog("Updated Nace aliases appear", true, cleanup);
    checkDecision("An updated exact alias serves the new target", keyAlias, alternateCanonical, cleanup);
    checkDecision("A mixed-case alias serves the new target", "My-DreX-{{run_id}}", alternateCanonical, cleanup);
    checkDecision("A regex alias expands to the native wire ID", "pattern-{{run_id}}", alternateCanonical, cleanup);
    const disable = "Disable the Nace discovery key";
    add(disable, "PUT", keyPath, { ...updatedKey, enabled: false }, mutationTest(disable, [200], cleanup));
    checkCatalog("Disabled Nace aliases disappear", false, cleanup);
    checkDecision("A disabled Nace key cannot serve decisions", keyAlias, null, cleanup, {
      message: "no keys found that support model: " + keyAlias,
      type: "no_key_supports_model", category: "caller_model_not_available",
    });
    const enable = "Re-enable the Nace key before provider removal";
    add(enable, "PUT", keyPath, updatedKey, mutationTest(enable, [200], cleanup));
    checkCatalog("Re-enabled Nace aliases return", true, cleanup);
    checkDecision("A re-enabled Nace key serves decisions again", keyAlias, alternateCanonical, cleanup);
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
  add(remove, "DELETE", provider, null, cleanupTest(remove));
  if (catalog) {
    const removeRows = "Remove canonical Nace datasheet row";
    checkCatalog("Deleted provider aliases disappear", false, removeRows);
    checkDecision("A deleted Nace provider cannot serve decisions", keyAlias, null, removeRows, {
      message: "failed to get config for provider nace: not found",
    });
    for (const { name: label } of pricingRows) {
      const remove = "Remove " + label + " Nace datasheet row";
      const variable = "nace_" + label + "_row";
      add(remove, "DELETE", [...overrides, "{{" + variable + "}}"], null, cleanupTest(remove), null,
        [`if (!pm.collectionVariables.get('${variable}')) pm.execution.skipRequest();`]);
    }
  }
  return { name: id, description: "Native Nace discovery and decisions against the local scripted upstream.",
    event: events([...folderPrerequest(["wiring_fixture_url"]),
      `var state = pm.collectionVariables.get('${setupState}');`,
      `var savedCleanup = state === 'cleanup' && pm.info.requestName === '${remove}';`,
      `if (pm.info.requestName !== '${configure}' && state !== 'ready' && !savedCleanup) pm.execution.skipRequest();`], null), item: rows };
}
