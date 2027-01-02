/**
 * Routing helpers shared by the model router views: fallback wire format,
 * CEL display and per-target TTFT deadlines.
 */

import type { RoutingFallbackFormData, RoutingFallbackWire, RoutingTarget } from "@/lib/types/routing";

/**
 * Normalizes a wire fallback into the provider and model the sheet's two selects need. Unpinned
 * fallbacks arrive as the bare "provider/model" string.
 */
export function normalizeFallback(fallback: RoutingFallbackWire): RoutingFallbackFormData {
	if (typeof fallback !== "string") {
		return {
			provider: fallback.provider ?? "",
			model: fallback.model ?? "",
			key_id: fallback.key_id ?? "",
			...(fallback.skip_fallback_on_caller_fault ? { skip_fallback_on_caller_fault: true } : {}),
		};
	}
	const separator = fallback.indexOf("/");
	if (separator === -1) {
		return { provider: fallback, model: "", key_id: "" };
	}
	return { provider: fallback.slice(0, separator), model: fallback.slice(separator + 1), key_id: "" };
}

/**
 * Renders a fallback back onto the wire, as the bare string unless object-only fields (a pinned
 * key or skip_fallback_on_caller_fault) are set. Sending the object form for a plain fallback
 * would change the saved configuration's hash on every save. The trailing slash is required when
 * the model is empty: a bare "anthropic" parses to an empty provider.
 */
export function denormalizeFallback(fallback: Partial<RoutingFallbackFormData>): RoutingFallbackWire {
	const provider = (fallback.provider ?? "").trim();
	const model = (fallback.model ?? "").trim();
	const keyId = (fallback.key_id ?? "").trim();
	const skipCallerFault = Boolean(fallback.skip_fallback_on_caller_fault);
	if (keyId || skipCallerFault) {
		return {
			provider,
			...(model ? { model } : {}),
			...(keyId ? { key_id: keyId } : {}),
			...(skipCallerFault ? { skip_fallback_on_caller_fault: true } : {}),
		};
	}
	return `${provider}/${model}`;
}

/**
 * Truncates CEL expression for table display
 * @param expression - The CEL expression
 * @param maxLength - Maximum length (default 60)
 * @returns Truncated expression with ellipsis if needed
 */
export function truncateCELExpression(expression: string, maxLength: number = 60): string {
	if (!expression) return "";
	if (expression.length <= maxLength) return expression;
	return expression.substring(0, maxLength) + "...";
}

/** Upper bound for a target's TTFT deadline, mirroring the API's validation. */
export const MAX_TTFT_TIMEOUT_MS = 300000;

/**
 * Parses the TTFT deadline input. Empty means "off" (undefined); anything else must be a
 * whole number of milliseconds in 1..MAX_TTFT_TIMEOUT_MS, or null is returned.
 */
export function parseTTFTTimeoutInput(raw: string): number | undefined | null {
	const trimmed = (raw ?? "").trim();
	if (trimmed === "") {
		return undefined;
	}
	if (!/^\d+$/.test(trimmed)) {
		return null;
	}
	const ms = Number(trimmed);
	return ms >= 1 && ms <= MAX_TTFT_TIMEOUT_MS ? ms : null;
}

/**
 * The API stores the TTFT deadline per target while the form edits a single value. Returns
 * the shared deadline, or mixed=true when targets disagree (set vs unset counts as a disagreement).
 */
export function summarizeTargetsTTFT(targets: RoutingTarget[] | undefined): { ms: number | undefined; mixed: boolean } {
	const values = (targets ?? []).map((t) => t.ttft_timeout_ms || undefined);
	const first = values[0];
	const mixed = values.some((v) => v !== first);
	return { ms: mixed ? undefined : first, mixed };
}

/**
 * Deadline to send for one target. While the input still equals what was loaded, a target keeps
 * its own stored deadline (so mixed values survive an unrelated save) and a target added since
 * inherits the shared one. Once the user edits the input, the new value applies to every target,
 * including an empty one: `edited` separates "cleared on purpose" from "never touched".
 */
export function resolveTargetTTFTMs(input: string, loadedInput: string, targetMs?: number | null, edited = false): number {
	if (!edited && input === loadedInput) {
		return targetMs || Number(loadedInput) || 0;
	}
	return parseTTFTTimeoutInput(input) ?? 0;
}