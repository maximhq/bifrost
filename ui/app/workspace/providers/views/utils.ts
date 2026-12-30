import { DefaultNetworkConfig, DefaultPerformanceConfig } from "@/lib/constants/config";
import { ClientDisconnectMode, ClientDisconnectPolicy, ModelProvider, OpenAIConfig, UpdateProviderRequest } from "@/lib/types/config";

export const buildProviderUpdatePayload = (provider: ModelProvider, updates: Partial<UpdateProviderRequest>) => {
	const { name } = provider;

	return {
		name,
		network_config: updates.network_config ?? provider.network_config ?? DefaultNetworkConfig,
		concurrency_and_buffer_size: updates.concurrency_and_buffer_size ?? provider.concurrency_and_buffer_size ?? DefaultPerformanceConfig,
		proxy_config: updates.proxy_config ?? provider.proxy_config,
		send_back_raw_request: updates.send_back_raw_request ?? provider.send_back_raw_request,
		send_back_raw_response: updates.send_back_raw_response ?? provider.send_back_raw_response,
		store_raw_request_response: updates.store_raw_request_response ?? provider.store_raw_request_response,
		ignore_provider_cost: updates.ignore_provider_cost ?? provider.ignore_provider_cost,
		raw_request_response_mode: updates.raw_request_response_mode ?? provider.raw_request_response_mode,
		custom_provider_config: updates.custom_provider_config ?? provider.custom_provider_config,
		openai_config: updates.openai_config ?? provider.openai_config,
		safeguards_classifier: "safeguards_classifier" in updates ? updates.safeguards_classifier : provider.safeguards_classifier,
		prompt_cache: updates.prompt_cache ?? provider.prompt_cache,
		// Labels are only sent by the form that edits them; omitted leaves them unchanged.
		...(updates.metadata !== undefined ? { metadata: updates.metadata } : {}),
		...(updates.tags !== undefined ? { tags: updates.tags } : {}),
		// null is how the tools tab clears the list, so presence decides, not ??.
		injected_tools: "injected_tools" in updates ? updates.injected_tools : provider.injected_tools,
		// null resets passthrough to the provider default, so presence decides here too.
		passthrough: "passthrough" in updates ? updates.passthrough : provider.passthrough,
		// null resets to cancel, so presence decides.
		on_client_disconnect: "on_client_disconnect" in updates ? updates.on_client_disconnect : provider.on_client_disconnect,
	};
};

// toClientDisconnectPolicy returns null when both modes cancel, which is the server default.
export function toClientDisconnectPolicy(unary: ClientDisconnectMode, stream: ClientDisconnectMode): ClientDisconnectPolicy | null {
	if (unary === "cancel" && stream === "cancel") return null;
	return { unary, stream };
}

// exclude_chatgpt_passthrough_from_limits is only read on the openai provider.
export function supportsExcludeChatGPTPassthroughFromLimits(providerName: string): boolean {
	return providerName === "openai";
}

// buildOpenAIConfigPayload omits exclude_chatgpt_passthrough_from_limits when false or for non-openai providers.
export function buildOpenAIConfigPayload(
	providerName: string,
	data: { disable_store: boolean; exclude_chatgpt_passthrough_from_limits?: boolean },
): OpenAIConfig {
	if (supportsExcludeChatGPTPassthroughFromLimits(providerName) && data.exclude_chatgpt_passthrough_from_limits) {
		return {
			disable_store: data.disable_store,
			exclude_chatgpt_passthrough_from_limits: true,
		};
	}
	return {
		disable_store: data.disable_store,
	};
}