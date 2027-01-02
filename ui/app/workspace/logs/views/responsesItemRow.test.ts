import { describe, expect, it } from "vitest";

import { extractReasoningParts } from "./responsesItemRow";

describe("extractReasoningParts", () => {
	it("shows a labelled Claude signature as a signature, not encrypted content", () => {
		const parts = extractReasoningParts({
			type: "reasoning",
			summary: [{ type: "summary_text", text: "plan" }],
			encrypted_content: "bifrost:rt1:signature:anthropic-claude-v1::EqQBsig",
		} as any);
		expect(parts.signatures).toEqual(["EqQBsig"]);
		expect(parts.encrypted).toBeUndefined();
		expect(parts.summaries).toEqual(["plan"]);
	});

	it("lists a signature once when a content block repeats it", () => {
		const parts = extractReasoningParts({
			type: "reasoning",
			summary: [],
			content: [{ type: "reasoning_text", text: "plan", signature: "EqQBsig" }],
			encrypted_content: "bifrost:rt1:signature:anthropic-claude-v1::EqQBsig",
		} as any);
		expect(parts.signatures).toEqual(["EqQBsig"]);
		expect(parts.encrypted).toBeUndefined();
	});

	it("keeps redacted thinking and other providers' tokens as encrypted content", () => {
		const redacted = "bifrost:rt1:redacted:anthropic-claude-v1::EmwKredacted";
		expect(extractReasoningParts({ type: "reasoning", summary: [], encrypted_content: redacted } as any).encrypted).toBe(redacted);
		expect(extractReasoningParts({ type: "reasoning", summary: [], encrypted_content: "gAAAAAB" } as any).encrypted).toBe("gAAAAAB");
	});
});