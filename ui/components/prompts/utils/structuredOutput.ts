import type { ModelParams } from "@/lib/types/prompts";

export type OutputType = "text" | "json_object" | "json_schema";

export function outputType(params: ModelParams): OutputType {
	const type = params.response_format?.type;
	return type === "json_object" || type === "json_schema" ? type : "text";
}

export function schemaDraft(params: ModelParams) {
	const saved = params.response_format?.json_schema;
	return {
		name: typeof saved?.name === "string" ? saved.name : "",
		description: typeof saved?.description === "string" ? saved.description : "",
		strict: saved?.strict === true,
		schema: JSON.stringify(saved?.schema === undefined ? {} : saved.schema, null, 2),
	};
}

export function validateSchema(draft: ReturnType<typeof schemaDraft>) {
	const invalidName = !/^[a-zA-Z0-9_-]{1,64}$/.test(draft.name);
	try {
		const schema: unknown = JSON.parse(draft.schema);
		if (schema && typeof schema === "object" && !Array.isArray(schema)) return { invalidName, schema };
		return { invalidName, error: "invalidRoot" as const };
	} catch {
		return { invalidName, error: "invalidJson" as const };
	}
}

export function withOutputFormat(
	params: ModelParams,
	type: OutputType,
	draft = {
		name: "response",
		description: "",
		strict: true,
		schema: '{"type":"object","properties":{},"additionalProperties":false}',
	},
): ModelParams {
	if (type === "text") {
		const { response_format: _format, ...rest } = params;
		return rest;
	}
	if (type === "json_object") return { ...params, response_format: { type } };
	const { invalidName, schema } = validateSchema(draft);
	if (invalidName || !schema) return params;
	const { name, description, strict } = draft;
	return { ...params, response_format: { type, json_schema: { name, ...(description.trim() ? { description } : {}), schema, strict } } };
}

export function prettyJson(content: string): string | undefined {
	try {
		return JSON.stringify(JSON.parse(content), null, 2);
	} catch {
		return undefined;
	}
}