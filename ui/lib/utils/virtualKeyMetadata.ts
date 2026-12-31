// Virtual key metadata rules, mirrored from the server (framework/configstore/tables/virtualkeymetadata.go)
// so the sheet can flag a bad entry before the save round-trip. The server stays the authority.

import {
	MAX_METADATA_ENTRIES,
	MAX_METADATA_KEY_LENGTH,
	MAX_METADATA_VALUE_LENGTH,
	metadataKeyError,
	validateMetadata,
} from "@/lib/utils/metadataTags";

// The shape rules (limits, key pattern, value length) are the provider and model label rules in
// metadataTags.ts, which mirror framework/configstore/tables/metadata.go; this file adds only the
// keys a virtual key's metadata may not use.
export const MAX_VIRTUAL_KEY_METADATA_ENTRIES = MAX_METADATA_ENTRIES;
export const MAX_VIRTUAL_KEY_METADATA_KEY_LENGTH = MAX_METADATA_KEY_LENGTH;
export const MAX_VIRTUAL_KEY_METADATA_VALUE_LENGTH = MAX_METADATA_VALUE_LENGTH;

// Log metadata keys the system writes itself; a virtual key's metadata is merged into the same map.
const RESERVED_METADATA_KEYS = new Set(["isAsyncRequest"]);
const RESERVED_METADATA_KEY_PREFIX = "bifrost_alb_";

/** Returns why a metadata key is not accepted, or undefined when it is. */
export function virtualKeyMetadataKeyError(key: string): string | undefined {
	const shapeError = metadataKeyError(key);
	if (shapeError) return shapeError;
	if (RESERVED_METADATA_KEYS.has(key) || key.startsWith(RESERVED_METADATA_KEY_PREFIX)) {
		return `Invalid key "${key}": reserved for system metadata`;
	}
	return undefined;
}

/** Reports whether key is accepted as a metadata filter key (metadata_<key>), the server's filter rule. */
export function isValidVirtualKeyMetadataFilterKey(key: string): boolean {
	return metadataKeyError(key) === undefined;
}

/** Returns the first problem with a metadata map, or undefined when the server would accept it. */
export function validateVirtualKeyMetadata(metadata: Record<string, string> | undefined): string | undefined {
	const shapeError = validateMetadata(metadata);
	if (shapeError) return shapeError;
	for (const key of Object.keys(metadata ?? {})) {
		const keyError = virtualKeyMetadataKeyError(key);
		if (keyError) return keyError;
	}
	return undefined;
}

/**
 * The metadata part of an update request: the edited map when it differs from the one the form
 * opened with, otherwise nothing. The server replaces metadata as a whole and leaves it alone when
 * omitted, so a save that did not touch metadata must not resend the form's copy, which may be
 * older than what is stored now. Compared by content rather than react-hook-form's dirtyFields,
 * which tracks a record per entry and can stay set after an edit is undone.
 */
export function virtualKeyMetadataUpdate(
	initial: Record<string, string | undefined> | undefined,
	current: Record<string, string> | undefined,
): { metadata?: Record<string, string> } {
	const before = initial ?? {};
	const after = current ?? {};
	const keys = Object.keys(after);
	const unchanged =
		keys.length === Object.keys(before).length &&
		keys.every((key) => Object.prototype.hasOwnProperty.call(before, key) && before[key] === after[key]);
	return unchanged ? {} : { metadata: after };
}

/** Builds the metadata_<key>=<value> query params the virtual key list endpoint filters on. */
export function virtualKeyMetadataQueryParams(metadata: Record<string, string> | undefined): Record<string, string> {
	const params: Record<string, string> = {};
	for (const [key, value] of Object.entries(metadata ?? {})) {
		if (key !== "") params[`metadata_${key}`] = value;
	}
	return params;
}

/** The logs page's metadata_filters search param for one metadata entry. */
export function virtualKeyMetadataLogsFilter(key: string, value: string): string {
	return JSON.stringify({ [key]: value });
}