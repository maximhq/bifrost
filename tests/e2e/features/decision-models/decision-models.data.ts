// Fixtures for the decision-model picker specs. Payloads are object literals in
// the field order the gateway uses, never marshaled through a map.

// NIMBLE_OMLX_PROVIDER is a custom provider on the oMLX base: its name matches
// the Nimble checkpoint family, so a name-based default would resolve to
// STALE_NIMBLE_DEFAULT even though oMLX serves whatever its own listing says.
export const NIMBLE_OMLX_PROVIDER = "nimble-mac";

// STALE_NIMBLE_DEFAULT is the model a name-based fallback would seed for a
// provider named like this one.
export const STALE_NIMBLE_DEFAULT = "nimble-latest";

// NIMBLE_OMLX_CATALOG_MODELS is what such a server actually lists.
export const NIMBLE_OMLX_CATALOG_MODELS = ["bespokelabs/Bespoke-Nimble-9B", "bespokelabs/Bespoke-Nimble-3B"];

export function createOmlxCustomProvider(): object {
  return {
    name: NIMBLE_OMLX_PROVIDER,
    provider_status: "active",
    keys: [],
    custom_provider_config: { base_provider_type: "omlx", is_key_less: true },
  };
}

// createDecisionAnalyzerConfig answers the analyzer GET with the decision
// classifier already saved on another provider, so the specs exercise switching
// onto the custom provider — the path that seeds the default model.
export function createDecisionAnalyzerConfig(): object {
  return {
    classifier: "decision",
    keywords: {
      simple_keywords: ["simple"],
      medium_keywords: ["medium"],
      complex_keywords: ["complex"],
    },
    decision: {
      provider: "typesafe",
      model: "jev-1.13",
      previous_message_count: 2,
      timeout: "3000ms",
      min_confidence: 0.7,
    },
  };
}

export function createModelsListing(names: string[]): object {
  const models = names.map((name) => ({ name, provider: NIMBLE_OMLX_PROVIDER }));
  return { models, total: models.length };
}
