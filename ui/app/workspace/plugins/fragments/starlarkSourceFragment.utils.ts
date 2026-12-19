import { CODE_MODE_LIMIT_FIELDS, validateCodeModeLimits } from "@/app/workspace/config/views/codeModeLimits.utils";
import type { CustomPluginType, Plugin, PluginSourceFields, StarlarkPluginLimits } from "@/lib/types/plugins";

// Mirrors framework/plugins MaxStarlarkSourceBytes: the largest script the gateway loads.
export const MAX_STARLARK_SOURCE_BYTES = 256 * 1024;

export type StarlarkSourceMode = "inline" | "path";

// Starlark plugins take the subset of code mode's limits that apply to one hook call, with the same defaults.
const STARLARK_LIMIT_KEYS = ["max_steps", "max_memory_bytes", "max_value_bytes", "max_nesting_depth"] as const;
export const STARLARK_LIMIT_FIELDS = CODE_MODE_LIMIT_FIELDS.filter((field) =>
	(STARLARK_LIMIT_KEYS as readonly string[]).includes(field.key),
);

// i18n-ignore: Starlark source shown in the code editor, not UI text
export const STARLARK_STARTER_SCRIPT = `# Runs before every LLM request. Edit req in place and return nothing to keep the edits,
# or return bifrost.short_circuit(...) to answer without calling the provider.
# Fields differ by request type (embeddings have no temperature), so optional ones are read with getattr.
def pre_llm_hook(ctx, req):
    params = getattr(req, "params", None)
    temperature = getattr(params, "temperature", None)
    if temperature != None and temperature > 1.0:
        params.temperature = 1.0
`;

// createLatestGuard numbers async requests so only the most recent one applies its result: an
// earlier request that finishes later is ignored.
export function createLatestGuard() {
	let latest = 0;
	return {
		next: () => ++latest,
		isLatest: (id: number) => id === latest,
	};
}

// createUploadTracker follows the one file read whose result may still land in the editor, and
// reports through onPendingChange whether one is pending. A newer upload, an edit typed while the
// read runs, a form reset, or leaving the plugin cancels it, so a read that finishes afterwards
// writes nothing.
export function createUploadTracker(onPendingChange: (pending: boolean) => void) {
	const guard = createLatestGuard();
	let pending: number | null = null;
	return {
		start(): number {
			const id = guard.next();
			pending = id;
			onPendingChange(true);
			return id;
		},
		// finish ends the read with this id and reports whether its result may be applied.
		finish(id: number): boolean {
			if (!guard.isLatest(id) || pending !== id) return false;
			pending = null;
			onPendingChange(false);
			return true;
		},
		cancel(): void {
			if (pending === null) return;
			guard.next();
			pending = null;
			onPendingChange(false);
		},
		// syncFormPending drops the pending read once the form no longer reports one, which is what
		// a form reset does. The form already says nothing is pending, so onPendingChange is not called.
		syncFormPending(formPending: boolean | undefined): void {
			if (pending === null || formPending) return;
			guard.next();
			pending = null;
		},
	};
}

export function sourceByteLength(source: string): number {
	return new TextEncoder().encode(source).length;
}

export function isHTTPURL(value: string): boolean {
	return value.startsWith("http://") || value.startsWith("https://");
}

// A Starlark path is an absolute .star file or an http(s) URL (which must pass the plugin URL allowlist).
export function isValidStarlarkPath(path: string): boolean {
	const trimmed = path.trim();
	if (isHTTPURL(trimmed)) return true;
	return trimmed.startsWith("/") && trimmed.endsWith(".star");
}

// A Go plugin path is an absolute file path or an http(s) URL.
export function isValidGoPluginPath(path: string): boolean {
	const trimmed = path.trim();
	return trimmed.startsWith("/") || isHTTPURL(trimmed);
}

export function isValidSHA256(value: string): boolean {
	return /^[0-9a-fA-F]{64}$/.test(value.trim());
}

export function validateStarlarkLimits(limits: StarlarkPluginLimits | undefined): string | null {
	return validateCodeModeLimits(limits);
}

// Missing, undefined and 0 all mean "use the default", so they compare equal.
export function starlarkLimitsEqual(a: StarlarkPluginLimits | undefined, b: StarlarkPluginLimits | undefined): boolean {
	return STARLARK_LIMIT_KEYS.every((key) => (a?.[key] ?? 0) === (b?.[key] ?? 0));
}

// Drops limits that are 0 (the default); returns undefined when every limit is the default.
export function compactStarlarkLimits(limits: StarlarkPluginLimits | undefined): StarlarkPluginLimits | undefined {
	if (!limits) return undefined;
	const out: StarlarkPluginLimits = {};
	for (const key of STARLARK_LIMIT_KEYS) {
		const value = limits[key];
		if (value) out[key] = value;
	}
	return Object.keys(out).length > 0 ? out : undefined;
}

export function pluginKind(plugin: Pick<Plugin, "type" | "source">): CustomPluginType {
	if (plugin.type) return plugin.type;
	return plugin.source !== undefined && plugin.source !== null ? "starlark" : "go";
}

export interface PluginSourceValues {
	type: CustomPluginType;
	sourceMode: StarlarkSourceMode;
	path: string;
	source: string;
	sha256: string;
	starlarkLimits?: StarlarkPluginLimits;
	sourceUploading?: boolean;
}

// The create request's code fields: a Go plugin sends its path; a Starlark plugin sends its type,
// either its script or its path (with the sha256 pin when set), and any limits that differ from the default.
export function buildCreateSourceFields(values: PluginSourceValues): PluginSourceFields & { path?: string } {
	if (values.type === "go") return { path: values.path.trim() };
	const limits = compactStarlarkLimits(values.starlarkLimits);
	const fields: PluginSourceFields & { path?: string } = { type: "starlark" };
	if (values.sourceMode === "inline") {
		fields.source = values.source;
	} else {
		fields.path = values.path.trim();
		if (values.sha256.trim()) fields.sha256 = values.sha256.trim().toLowerCase();
	}
	if (limits) fields.starlark_limits = limits;
	return fields;
}

export type SourceValidationError =
	| "pathRequired"
	| "pathInvalid"
	| "starlarkPathInvalid"
	| "sourceRequired"
	| "sourceTooLarge"
	| "sha256Invalid"
	| "uploadPending";

// Returns the first problem with where the plugin's code comes from, keyed by the form field it belongs to.
export function validatePluginSource(
	values: PluginSourceValues,
): { field: "path" | "source" | "sha256"; error: SourceValidationError } | null {
	if (values.type === "starlark" && values.sourceUploading) return { field: "source", error: "uploadPending" };
	if (values.type === "go") {
		if (!values.path.trim()) return { field: "path", error: "pathRequired" };
		if (!isValidGoPluginPath(values.path)) return { field: "path", error: "pathInvalid" };
		return null;
	}
	if (values.sourceMode === "inline") {
		if (!values.source.trim()) return { field: "source", error: "sourceRequired" };
		if (sourceByteLength(values.source) > MAX_STARLARK_SOURCE_BYTES) return { field: "source", error: "sourceTooLarge" };
		return null;
	}
	if (!values.path.trim()) return { field: "path", error: "pathRequired" };
	if (!isValidStarlarkPath(values.path)) return { field: "path", error: "starlarkPathInvalid" };
	if (values.sha256.trim() && !isValidSHA256(values.sha256)) return { field: "sha256", error: "sha256Invalid" };
	return null;
}

// Reads a .star file picked in the browser into text, refusing anything over the gateway's size cap.
export async function readStarlarkFile(file: File): Promise<{ text: string } | { error: "sourceTooLarge" | "notStarFile" }> {
	if (!file.name.endsWith(".star")) return { error: "notStarFile" };
	if (file.size > MAX_STARLARK_SOURCE_BYTES) return { error: "sourceTooLarge" };
	return { text: await file.text() };
}

// The gateway answers 400 "Invalid plugin: ..." when it cannot accept the plugin's code (a script that
// does not compile, a hook with the wrong parameters), as opposed to its configuration or name.
export function isScriptRejection(error: unknown, message: string): boolean {
	const status = typeof error === "object" && error !== null && "status" in error ? (error as { status: unknown }).status : undefined;
	return status === 400 && message.startsWith("Invalid plugin: ");
}

export type DirtySourceFields = Partial<Record<"sourceMode" | "path" | "source" | "sha256" | "starlarkLimits", unknown>>;

// The update request's code fields for a stored Starlark plugin, holding only what was edited: the
// gateway keeps the stored script or path, sha256 pin and limits for anything the request leaves out.
// An emptied sha256 clears the pin, and limits set back to the defaults send {}, which clears them.
export function buildStarlarkUpdateFields(values: PluginSourceValues, dirty: DirtySourceFields): PluginSourceFields & { path?: string } {
	const fields: PluginSourceFields & { path?: string } = {};
	if (dirty.sourceMode || dirty.source || dirty.path || dirty.sha256) {
		fields.type = "starlark";
		if (values.sourceMode === "inline") {
			fields.source = values.source;
		} else {
			fields.path = values.path.trim();
			fields.sha256 = values.sha256.trim().toLowerCase();
		}
	}
	if (dirty.starlarkLimits) {
		fields.type = "starlark";
		fields.starlark_limits = compactStarlarkLimits(values.starlarkLimits) ?? {};
	}
	return fields;
}