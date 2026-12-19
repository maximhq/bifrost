/**
 * permittedContentSearch returns the content search a logs query may send. The server refuses
 * content_search to a caller who may not read log content, since matching rows by their text
 * reveals it, so a search carried in from the URL is dropped for such a caller.
 */
export function permittedContentSearch(contentSearch: string | undefined, canSearchContent: boolean): string {
	return canSearchContent ? (contentSearch ?? "") : "";
}