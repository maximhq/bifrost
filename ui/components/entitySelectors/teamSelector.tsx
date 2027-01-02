// Team picker: the record selector for the built-in team type, with the props the model limit scope picker
// expects.

import {
	type BoundEntityRecordSelectorProps,
	EntityRecordSelector,
	type EntityRecordSelectorProps,
} from "@/components/entitySelectors/entityRecordSelector";
import { ENTITY_TYPE_TEAM } from "@/lib/types/entities";

export type TeamSelectorProps = BoundEntityRecordSelectorProps;

export function TeamSelector(props: TeamSelectorProps) {
	return <EntityRecordSelector {...(props as EntityRecordSelectorProps)} entityType={ENTITY_TYPE_TEAM} />;
}