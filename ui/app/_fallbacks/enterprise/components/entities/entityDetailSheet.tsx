import EntitySheet from "@/app/workspace/governance/views/entitySheet";
import { useEntityTypes } from "@/hooks/useEntityTypes";
import { useGetEntityQuery } from "@/lib/store/apis/entitiesApi";

export interface EntityDetailSheetProps {
	entityType: string;
	entityId: string | null;
	open: boolean;
	onOpenChange: (open: boolean) => void;
	onNavigate?: (direction: "prev" | "next") => void;
	hasPrev?: boolean;
	hasNext?: boolean;
	activityRange?: unknown;
	initialTab?: string;
	onSelectMember?: (member: never) => void;
	onOpenRecord?: (entityType: string, entityId: string) => void;
}

// OSS builds have no members, activity or access profiles, so a record's detail is its name and
// the limits it funds itself with.
export function EntityDetailSheet({ entityType, entityId, open, onOpenChange }: EntityDetailSheetProps) {
	const { typeOf } = useEntityTypes();
	const { currentData } = useGetEntityQuery({ entityType, entityId: entityId ?? "" }, { skip: !entityId || !open });
	const record = currentData?.entity;
	if (!record || record.id !== entityId) return null;
	return (
		<EntitySheet
			open={open}
			onOpenChange={onOpenChange}
			entityType={entityType}
			typeName={typeOf(entityType)?.name ?? entityType}
			record={record}
		/>
	);
}