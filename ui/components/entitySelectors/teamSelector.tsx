// Team picker: the generic record selector bound to the built-in team type. Single mode stays
// prop-compatible with the model limit scope picker contract ({ value, onChange, disabled, fallbackOption }).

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