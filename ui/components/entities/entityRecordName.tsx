import { useGetEntityQuery } from "@/lib/store/apis/entitiesApi";

/**
 * The display name of one record, or its raw id until it loads. A record the caller cannot read
 * (403/404) keeps showing the id, since logs can name records outside the caller's scope.
 */
export function useEntityRecordName(entityType: string, id: string): string {
	const { data } = useGetEntityQuery({ entityType, entityId: id }, { skip: !entityType || !id });
	return data?.entity?.name || id;
}

/** Renders a record's name; a component so a list of ids can resolve each with its own hook. */
export function EntityRecordName({ entityType, id }: { entityType: string; id: string }) {
	return <>{useEntityRecordName(entityType, id)}</>;
}