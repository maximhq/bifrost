import type { LogFilters } from "@/lib/types/logs";
import { metadataFilterValueCount } from "@/lib/utils/metadataFilters";

// Keys the page sets for every query (time range, zone, search) rather than ones the user picks in the sidebar.
const NON_SIDEBAR_KEYS = new Set([
	"start_time",
	"end_time",
	"period",
	"timezone",
	"content_search",
	"request_id",
	"metadata_filters",
	"polling",
]);

/** Number of sidebar filter values set, for the badge and the Reset button. */
export function countActiveLogFilters(filters: LogFilters): number {
	const count = Object.entries(filters).reduce((c, [key, value]) => {
		if (NON_SIDEBAR_KEYS.has(key)) return c;
		if (Array.isArray(value)) return c + value.length;
		return c + (value ? 1 : 0);
	}, 0);
	return count + metadataFilterValueCount(filters.metadata_filters);
}