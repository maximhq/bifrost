// Entity types carry one name; labels that need a plural add an "s" when the name does not end in one.

/** The plural form of a type name, for display only. */
export function pluralizeTypeName(name: string): string {
	const trimmed = name.trim();
	return !trimmed || /s$/i.test(trimmed) ? trimmed : `${trimmed}s`;
}

/** The plural label of an entity type, or of `fallback` when the type is not known. */
export function typePlural(type: { name?: string } | null | undefined, fallback = ""): string {
	return pluralizeTypeName(type?.name || fallback);
}