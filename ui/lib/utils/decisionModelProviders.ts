import type { ProviderIconType } from "@/lib/constants/icons";
import {
	AZURE_DECISION_MODEL,
	CLOUDFLARE_DECISION_MODEL,
	DATABRICKS_DECISION_MODEL,
	DEFAULT_DECISION_MODEL,
	FIREWORKS_DECISION_MODEL,
	GEMINI_DECISION_MODEL,
	OPENAI_DECISION_MODEL,
	OPENROUTER_DECISION_MODEL,
	PERPLEXITY_DECISION_MODEL,
	SELF_HOSTED_DECISION_MODELS,
	SUBQ_DECISION_MODEL,
} from "@/lib/types/modelRouters";
import type { ModelResponse } from "@/lib/store/apis/providersApi";
import type { ModelProvider } from "@/lib/types/config";

// Decision-model provider detection, shared by every surface that picks a
// decision model (a model router's classifier, Prompt Guardrails' decision judge) and
// the Providers page that lists decision providers.
//
// Laya, Nimble, and Clef are decision models. Operators reach Laya and Nimble by adding a CUSTOM
// provider on the Typesafe base format, because neither is a first-class provider. Clef is served
// by the first-class cloudflare provider, but setups that predate it reach it the same custom way,
// so it is still recognised here. Custom providers have no logo of their own: the name is whatever
// the operator typed, and the base format would give all three Typesafe's mark. These helpers recognise which of the
// three model families a custom provider serves, so surfaces that list decision providers can show
// that family's logo instead.
//
// The icon helper is NOT a general custom-provider icon mechanism. It exists only so decision-model
// providers are told apart, and it only knows these three families; do not reach for it to give
// other custom providers a logo.

// CLEF_URL_MODEL matches a decisions override that runs a Clef model on Cloudflare
// Workers AI, capturing the model the URL serves.
const CLEF_URL_MODEL = /\/ai\/run\/@cf\/cloudflare\/(clef(?:-flash)?)\/?$/;

// clefModelFromProvider reads the Clef model a provider serves from its decisions
// URL. Cloudflare binds the model to the URL and rejects any other in the body,
// so the URL is the one source of truth for it.
export function clefModelFromProvider(provider: ModelProvider | undefined): string | undefined {
	const url = provider?.custom_provider_config?.request_path_overrides?.decisions;
	return url?.match(CLEF_URL_MODEL)?.[1];
}

export type SelfHostedModelGroup = (typeof SELF_HOSTED_DECISION_MODELS)[number];

// namedSelfHostedGroup finds the model a self-hosted provider is named after
// ("Laya", "nimble-gpu"), when its name points at exactly one.
export function namedSelfHostedGroup(providerName: string): SelfHostedModelGroup | undefined {
	const name = providerName.toLowerCase();
	const named = SELF_HOSTED_DECISION_MODELS.filter((group) => name.includes(group.label.toLowerCase()));
	return named.length === 1 ? named[0] : undefined;
}

// decisionProviderIconKey picks the logo for a decision-model provider by the model family it
// serves: Clef from its Cloudflare URL, Laya or Nimble from the name the provider carries. See the
// file header for why this exists and where it applies. Only a custom provider on the Typesafe base
// qualifies, since that is the only way these models are added: a name is a guess, and an
// OpenAI-based provider called "nimble-gpu" must keep OpenAI's mark. Undefined means "not
// recognisably one of these three", so the caller keeps its standard icon.
export function decisionProviderIconKey(provider: ModelProvider): ProviderIconType | undefined {
	if (provider.custom_provider_config?.base_provider_type !== "typesafe") return undefined;
	if (clefModelFromProvider(provider) !== undefined) return "clef";
	const family = namedSelfHostedGroup(provider.name)?.label.toLowerCase();
	return family === "laya" || family === "nimble" || family === "clef" ? family : undefined;
}

// DecisionModelListing is the gateway's decisions model listing grouped by
// provider: each provider's decision models, in the order the gateway lists them.
export type DecisionModelListing = ReadonlyMap<string, readonly string[]>;

// groupDecisionModels groups a decisions model listing (GET /api/models with
// decisions=true) by provider.
export function groupDecisionModels(models: readonly ModelResponse[] | undefined): DecisionModelListing {
	const listing = new Map<string, string[]>();
	for (const model of models ?? []) {
		const names = listing.get(model.provider);
		if (names) names.push(model.name);
		else listing.set(model.provider, [model.name]);
	}
	return listing;
}

// servesDecisionsOnEveryModel reports a provider that answers decisions for
// whatever model it is given: Typesafe and a custom provider on its base (Laya,
// Nimble, Clef), which serve decision models only and may list none, and vLLM
// and SGLang, which answer decisions for every model they load.
export function servesDecisionsOnEveryModel(provider: ModelProvider): boolean {
	return (
		provider.name === "typesafe" ||
		provider.name === "vllm" ||
		provider.name === "sgl" ||
		provider.custom_provider_config?.base_provider_type === "typesafe"
	);
}

// isDecisionProvider reports a provider that answers /v1/decisions natively: one
// that serves decisions on every model (servesDecisionsOnEveryModel), or one the
// gateway lists at least one decision model for, by the same rule it applies at
// request time (the datasheet's decision models, Gemini Decision models on Gemini
// and Vertex, gpt-6-luna on OpenAI, and so on). Other providers would only
// emulate decisions through chat, so decision-model pickers never offer them. A
// custom provider whose allowed_requests turns decisions off is left out too, since
// the gateway rejects its decision calls; no allowed_requests block at all allows them.
export function isDecisionProvider(provider: ModelProvider, listing: DecisionModelListing): boolean {
	const allowedRequests = provider.custom_provider_config?.allowed_requests;
	if (allowedRequests && allowedRequests.decisions !== true) return false;
	return servesDecisionsOnEveryModel(provider) || (listing.get(provider.name)?.length ?? 0) > 0;
}

// selfHostedModelGroups is the checkpoint list offered for a self-hosted provider
// that cannot list its models: the checkpoints of the model it is named after,
// otherwise every group.
export function selfHostedModelGroups(providerName: string): SelfHostedModelGroup[] {
	const named = namedSelfHostedGroup(providerName);
	return named ? [named] : [...SELF_HOSTED_DECISION_MODELS];
}

// defaultDecisionModel is the model a newly selected provider starts on: Jev's
// latest alias (named per provider), Clef Flash on Cloudflare, Rune on Fireworks,
// Snap on Subq, Azure's and Databricks' decision models, OpenAI's and Gemini's decision
// models, the Clef model a custom provider's Cloudflare URL serves, or the first
// checkpoint of the model a self-hosted provider is named after (Laya starts on
// english). Any other provider starts on the first decision model the gateway
// lists for it (listed), such as Vertex's Gemini Decision model, or on none when
// it lists none, since only the operator knows which model it runs.
export function defaultDecisionModel(provider: ModelProvider | undefined, listed: readonly string[] = []): string {
	if (provider?.name === "typesafe") return DEFAULT_DECISION_MODEL;
	if (provider?.name === "subq") return SUBQ_DECISION_MODEL;
	if (provider?.name === "openrouter") return OPENROUTER_DECISION_MODEL;
	if (provider?.name === "cloudflare") return CLOUDFLARE_DECISION_MODEL;
	if (provider?.name === "perplexity") return PERPLEXITY_DECISION_MODEL;
	if (provider?.name === "fireworks") return FIREWORKS_DECISION_MODEL;
	if (provider?.name === "azure") return AZURE_DECISION_MODEL;
	if (provider?.name === "databricks") return DATABRICKS_DECISION_MODEL;
	if (provider?.name === "openai") return OPENAI_DECISION_MODEL;
	if (provider?.name === "gemini") return GEMINI_DECISION_MODEL;
	if (provider?.custom_provider_config?.base_provider_type === "typesafe") {
		return clefModelFromProvider(provider) ?? namedSelfHostedGroup(provider.name)?.models[0] ?? "";
	}
	return listed[0] ?? "";
}

// listsDecisionModels reports a provider whose picker uses the gateway's decisions
// model listing, which keeps only the models that serve decisions natively: every
// configured provider but Typesafe and a custom provider on its base, whose
// pickers offer Jev releases and a self-hosted model's checkpoints instead.
export function listsDecisionModels(provider: ModelProvider | undefined): boolean {
	return provider !== undefined && provider.name !== "typesafe" && provider.custom_provider_config?.base_provider_type !== "typesafe";
}