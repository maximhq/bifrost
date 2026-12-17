// The most rows an evals list endpoint serves in one page.
export const EVAL_LIST_PAGE_LIMIT = 200;

/**
 * Whether another page is left to read after one that returned `pageLength` rows,
 * with `loaded` rows read so far and `total` rows the server holds. An empty page
 * ends the walk, so a total that is ahead of the rows cannot loop forever.
 */
export function hasMorePages(loaded: number, total: number, pageLength: number): boolean {
	return pageLength > 0 && loaded < total;
}
/**
 * Adds the rows of `page` that were not read before to `all`. A list ordered newest first shifts
 * when a row is created between two requests, so the next page can repeat the last row of the
 * previous one. `read` carries the IDs across pages; pagination keeps its own count of raw rows,
 * so dropping a repeat never stalls the walk.
 */
export function appendNewRows<T extends { id: string }>(all: T[], read: Set<string>, page: T[]): void {
	for (const row of page) {
		if (read.has(row.id)) continue;
		read.add(row.id);
		all.push(row);
	}
}

/**
 * Reads every page of a list. `readPage` gets the offset of the next page: the number of rows read
 * so far, repeats included. The first error ends the walk and is returned alone, with no partial rows.
 */
export async function readAllPages<T extends { id: string }, E>(
	readPage: (offset: number) => Promise<{ error: E } | { rows: T[]; total: number }>,
): Promise<{ error: E } | { data: T[] }> {
	const all: T[] = [];
	const read = new Set<string>();
	let offset = 0;
	for (;;) {
		const result = await readPage(offset);
		if ("error" in result) return { error: result.error };
		appendNewRows(all, read, result.rows);
		offset += result.rows.length;
		if (!hasMorePages(offset, result.total, result.rows.length)) return { data: all };
	}
}