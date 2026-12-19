import { describe, expect, it } from "vitest";
import { getReasoningParts, readReasoning, showReasoningControls, updateReasoning } from "./reasoning";
import { toResponsesParams } from "./responsesParams";
import { reduceResponsesEvent } from "./responsesStream";

describe("playground reasoning", () => {
	it("renders nothing for old messages, normal answers or blank reasoning", () => {
		const empty = { text: "", encryptedOnly: false };
		expect(getReasoningParts()).toEqual(empty);
		expect(
			getReasoningParts([
				{ type: "message", content: [{ type: "output_text", text: "answer" }] },
				{ type: "reasoning", summary: [{ type: "summary_text", text: "  " }], encrypted_content: " " },
			]),
		).toEqual(empty);
	});

	it("includes summaries and reasoning text in item order without leaking other blocks or ciphertext", () => {
		expect(
			getReasoningParts([
				{
					type: "reasoning",
					summary: [
						{ type: "summary_text", text: "First" },
						{ type: "summary_text", text: "Second" },
					],
					content: [
						{ type: "output_text", text: "ignored" },
						{ type: "reasoning_text", text: "Detail" },
					],
					encrypted_content: "hidden",
				},
				{ type: "reasoning", content: [{ type: "reasoning_text", text: "Next" }] },
			]),
		).toEqual({ text: "First\n\nSecond\n\nDetail\n\nNext", encryptedOnly: false });
	});

	it("flags an encrypted-only item even when other items have text", () => {
		const encrypted = { type: "reasoning" as const, encrypted_content: "secret", summary: [] };
		expect(getReasoningParts([encrypted])).toEqual({ text: "", encryptedOnly: true });
		expect(getReasoningParts([encrypted, { type: "reasoning", content: [{ type: "reasoning_text", text: "Visible" }] }])).toEqual({
			text: "Visible",
			encryptedOnly: true,
		});
	});

	it("follows sparse, interleaved reasoning and answer deltas", () => {
		const first = reduceResponsesEvent(
			{},
			{ type: "response.reasoning_summary_text.delta", output_index: 1, summary_index: 1, delta: "A" },
		);
		expect(getReasoningParts(first.output).text).toBe("A");
		const second = reduceResponsesEvent(first, { type: "response.output_text.delta", output_index: 2, delta: "answer" });
		const third = reduceResponsesEvent(second, { type: "response.reasoning_text.delta", output_index: 1, delta: "C" });
		const last = reduceResponsesEvent(third, {
			type: "response.reasoning_summary_text.delta",
			output_index: 1,
			summary_index: 1,
			delta: "B",
		});
		expect(getReasoningParts(last.output).text).toBe("AB\n\nC");
	});
});

describe("reasoning controls", () => {
	it("only hides controls for explicitly unsupported models without saved settings", () => {
		expect(showReasoningControls({}, false)).toBe(false);
		expect(showReasoningControls({}, true)).toBe(true);
		expect(showReasoningControls({})).toBe(true);
		expect(showReasoningControls({ reasoning: { max_tokens: 512 } }, false)).toBe(true);
		expect(showReasoningControls({ reasoning_effort: "none" }, false)).toBe(true);
	});

	it("reads legacy effort with request precedence and migrates it only on edit", () => {
		const saved = { reasoning_effort: "high", reasoning: { effort: "low", max_tokens: 512 }, stream: true };
		const original = structuredClone(saved);
		expect(readReasoning(saved)).toEqual({ effort: "high" });
		const edited = updateReasoning(saved, "summary", "auto");
		expect(edited).toEqual({ reasoning: { effort: "high", max_tokens: 512, summary: "auto" }, stream: true });
		expect(toResponsesParams(edited).reasoning).toEqual({ effort: "high", max_tokens: 512, summary: "auto" });
		expect(saved).toEqual(original);
	});

	it("distinguishes none from default and removes empty reasoning objects", () => {
		const saved = { reasoning_effort: "minimal", temperature: 0 };
		const none = updateReasoning(saved, "effort", "none");
		expect(none).toEqual({ reasoning: { effort: "none" }, temperature: 0 });
		const both = updateReasoning(none, "summary", "concise");
		expect(readReasoning(both)).toEqual({ effort: "none", summary: "concise" });
		const summary = updateReasoning(both, "effort");
		expect(summary).toEqual({ reasoning: { summary: "concise" }, temperature: 0 });
		expect(updateReasoning(summary, "summary")).toStrictEqual({ temperature: 0 });
		expect(updateReasoning(saved, "effort")).toStrictEqual({ temperature: 0 });
	});

	it("preserves other reasoning fields when resetting controls", () => {
		const saved = { reasoning: { effort: "max", max_tokens: 100, other: false } };
		expect(updateReasoning(saved, "effort")).toEqual({ reasoning: { max_tokens: 100, other: false } });
	});
});