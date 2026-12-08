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