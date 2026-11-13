/**
 * Returns the options a filter list shows: the available ones in their order, then any selected
 * value that is no longer available. A selection stays visible after the data behind the options
 * changes (another project, an empty response), so the user can see it and clear it.
 */
export function withSelectedOptions(available: readonly string[] | null | undefined, selected: readonly string[]): string[] {
	const options = [...(available ?? [])];
	for (const value of selected) {
		if (!options.includes(value)) options.push(value);
	}
	return options;
}