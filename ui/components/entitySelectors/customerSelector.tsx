// Customer picker: the generic record selector bound to the built-in customer type. Single mode
// stays prop-compatible with the model limit scope picker contract.

import {
	type BoundEntityRecordSelectorProps,
	EntityRecordSelector,
	type EntityRecordSelectorProps,
} from "@/components/entitySelectors/entityRecordSelector";
import { ENTITY_TYPE_CUSTOMER } from "@/lib/types/entities";

export type CustomerSelectorProps = BoundEntityRecordSelectorProps;

export function CustomerSelector(props: CustomerSelectorProps) {
	return <EntityRecordSelector {...(props as EntityRecordSelectorProps)} entityType={ENTITY_TYPE_CUSTOMER} />;
}