import type { SemanticStatusInfo } from "@/lib/types/modelRouters";
import { describe, expect, it } from "vitest";
import { semanticWarmupFailureMessage, semanticWarmupImpactMessage } from "./classifierStatusBadge.utils";

const failedStatus = (overrides: Partial<SemanticStatusInfo> = {}): SemanticStatusInfo => ({
	state: "failed",
	loaded: 0,
	total: 150,
	...overrides,
});

describe("semantic warmup status copy", () => {
	it("maps safe failure reasons to actionable guidance", () => {
		expect(semanticWarmupFailureMessage(failedStatus({ failure_reason: "authentication" }))).toContain("Update its API key");
		expect(semanticWarmupFailureMessage(failedStatus({ failure_reason: "rate_limited" }))).toContain("Wait for capacity");
		expect(semanticWarmupFailureMessage(failedStatus({ failure_reason: "vector_store_unavailable" }))).toContain("vector store");
	});

	it("does not show the old check-server-logs message during a rolling upgrade", () => {
		const message = semanticWarmupFailureMessage(failedStatus({ error: "semantic warmup failed; check server logs" }));
		expect(message).toContain("Review the embedding provider");
		expect(message).not.toContain("server logs");
	});

	it("distinguishes a failed replacement from having no serving classifier", () => {
		expect(semanticWarmupImpactMessage(failedStatus({ serving_previous: true }), "none")).toContain("previous classifier is still routing");
		expect(semanticWarmupImpactMessage(failedStatus({ serving_previous: false }), "none")).toContain(
			"can't classify requests until the classifier is ready",
		);
	});

	it("does not claim the router can't classify while a fallback is tried, nor that it always names a tier", () => {
		const llm = semanticWarmupImpactMessage(failedStatus({ serving_previous: false }), "llm");
		expect(llm).toContain("the LLM classifier fallback");
		expect(llm).toContain("only when it returns a tier");
		expect(llm).not.toContain("can't classify");
		expect(semanticWarmupImpactMessage(failedStatus({ serving_previous: false }), "decision")).toContain("the decision model fallback");
		expect(semanticWarmupImpactMessage(failedStatus({ serving_previous: true }), "llm")).toContain("previous classifier is still routing");
	});
});