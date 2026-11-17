import { EntityRecordName } from "@/components/entities/entityRecordName";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { entityTypeName, useEntityTypes } from "@/hooks/useEntityTypes";
import { groupEntityRefs } from "@/lib/utils/entityRefs";
import { Link } from "@tanstack/react-router";
import { useMemo } from "react";
import LogEntryDetailsView from "./logEntryDetailsView";

// The log sheets already show these from their own team/customer/business unit fields.
const SHOWN_ELSEWHERE = ["team", "customer", "business_unit"];

/**
 * One detail row per entity type a log is attributed to, listing its records by name. Names
 * resolve through the entity API; a record the caller cannot read stays as its raw id.
 */
export function LogEntityRows({ entityIds, hideTypes = SHOWN_ELSEWHERE }: { entityIds?: string[] | null; hideTypes?: string[] }) {
	const { typeOf } = useEntityTypes({ skip: !entityIds?.length });
	const groups = useMemo(() => [...groupEntityRefs(entityIds)].filter(([type]) => !hideTypes.includes(type)), [entityIds, hideTypes]);

	return groups.map(([entityType, ids]) => (
		<LogEntryDetailsView
			key={entityType}
			className="w-full"
			label={entityTypeName(typeOf(entityType), entityType, ids.length > 1)}
			value={
				<span className="inline-flex flex-wrap gap-x-1" data-testid={`log-entity-row-${entityType}`}>
					{ids.map((id, i) => (
						<Tooltip key={id}>
							<TooltipTrigger asChild>
								<Link
									to="/workspace/governance/entities/$slug"
									params={{ slug: entityType }}
									search={{ record: id }}
									className="text-sm text-blue-600 underline-offset-2 hover:underline dark:text-blue-400"
								>
									<EntityRecordName entityType={entityType} id={id} />
									{i < ids.length - 1 ? "," : ""}
								</Link>
							</TooltipTrigger>
							<TooltipContent sideOffset={6}>{id}</TooltipContent>
						</Tooltip>
					))}
				</span>
			}
		/>
	));
}