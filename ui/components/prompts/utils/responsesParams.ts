import type { ModelParams } from "@/lib/types/prompts";

/** Keep the datasheet's chat keys in saved versions. Translate only at the request boundary. */
export function toResponsesParams(params: ModelParams): Record<string, unknown> {
	const {
		api_key_id: _key,
		n: _n,
		max_tokens,
		max_completion_tokens,
		response_format,
		verbosity,
		reasoning_effort,
		logprobs,
		web_search,
		...body
	} = params;

	// Unknown top-level keys are provider-specific ExtraParams in the gateway.
	body.store = false;
	const maxTokens = max_completion_tokens ?? max_tokens;
	if (maxTokens != null) body.max_output_tokens = maxTokens;
	const schemaName = response_format?.json_schema?.name;
	const hasFormat =
		response_format && (response_format.type !== "json_schema" || (typeof schemaName === "string" && schemaName.trim().length > 0));
	if (hasFormat || verbosity != null) {
		body.text = { ...body.text };
		if (hasFormat) {
			body.text.format =
				response_format.type === "json_schema" ? { ...response_format.json_schema, type: "json_schema" } : { type: response_format.type };
		}
		if (verbosity != null) body.text.verbosity = verbosity;
	}
	if (reasoning_effort != null) body.reasoning = { ...body.reasoning, effort: reasoning_effort };
	if (logprobs === true) body.include = [...new Set([...(body.include ?? []), "message.output_text.logprobs"])];
	if (web_search === true) {
		const size = body.web_search_options?.search_context_size;
		delete body.web_search_options;
		const options = ["low", "medium", "high"].includes(size) ? { search_context_size: size } : {};
		const tools = [...(body.tools ?? [])];
		const index = tools.findIndex((tool) => tool.type === "web_search");
		if (index < 0) tools.push({ type: "web_search", ...options });
		else tools[index] = { ...tools[index], ...options };
		body.tools = tools;
		body.include = [...new Set([...(body.include ?? []), "web_search_call.action.sources"])];
	}
	return body;
}