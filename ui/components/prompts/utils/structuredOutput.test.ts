import { describe, expect, it } from "vitest";
import { schemaDraft, outputType, prettyJson, validateSchema, withOutputFormat } from "./structuredOutput";
import { toResponsesParams } from "./responsesParams";

const schema = { name: "Result_1-a", description: "Answer", strict: false, schema: { type: "object" } };
const params = { temperature: 0, response_format: { type: "json_schema", json_schema: schema } };
const draft = schemaDraft(params);

describe("output format", () => {
	it("round trips the datasheet schema and keeps unrelated parameters", () => {
		expect(outputType(params)).toBe("json_schema");
		expect(withOutputFormat({ temperature: 0 }, "json_schema", draft)).toEqual(params);
		expect(withOutputFormat(params, "json_object")).toEqual({ temperature: 0, response_format: { type: "json_object" } });
		expect(withOutputFormat(params, "text")).toEqual({ temperature: 0 });
		expect(outputType({})).toBe("text");
		expect(outputType({ response_format: { type: "json_object" } })).toBe("json_object");
	});
	it("saves a valid default and omits blank descriptions", () => {
		const initial = withOutputFormat({}, "json_schema");
		expect(validateSchema(schemaDraft(initial))).toMatchObject({ invalidName: false, schema: { type: "object" } });
		expect(withOutputFormat(params, "json_schema", { ...draft, description: " " }).response_format.json_schema).not.toHaveProperty(
			"description",
		);
	});
	it.each(["", "a b", "a.b", "a".repeat(65)])("keeps the previous format for invalid name %s", (name) => {
		expect(withOutputFormat(params, "json_schema", { ...draft, name })).toBe(params);
	});
	it("accepts 64 characters", () => expect(validateSchema({ ...draft, name: "a".repeat(64) }).invalidName).toBe(false));
	it.each(["[]", "null", "false", "1", '"string"', "{"])("rejects invalid schema %s", (schema) => {
		expect(validateSchema({ ...draft, schema }).error).toBe(schema === "{" ? "invalidJson" : "invalidRoot");
		expect(withOutputFormat(params, "json_schema", { ...draft, schema })).toBe(params);
	});
	it("passes descriptions through and skips unnamed formats", () => {
		expect(toResponsesParams(params).text).toEqual({ format: { type: "json_schema", ...schema } });
		const response_format = { type: "json_schema", json_schema: { ...schema, name: "  " } };
		expect(toResponsesParams({ response_format })).toEqual({ store: false });
		expect(toResponsesParams({ response_format, verbosity: "low" }).text).toEqual({ verbosity: "low" });
		expect(toResponsesParams({ response_format: { type: "json_schema" } })).toEqual({ store: false });
	});
	it("formats complete JSON including scalar values", () => {
		expect(prettyJson(' {"ok":true} ')).toBe('{\n  "ok": true\n}');
		expect(prettyJson("null")).toBe("null");
		expect(prettyJson("false")).toBe("false");
		expect(prettyJson("partial {")).toBeUndefined();
	});
});