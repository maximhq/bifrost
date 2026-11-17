import { EntityTypeIcon } from "@/components/entities/entityTypeIcon";
import { Button } from "@/components/ui/button";
import { DisabledReason } from "@/components/ui/disabledReason";
import type { EntityType } from "@/lib/types/entities";
import { entityTestIdPrefix } from "@/lib/utils/entityRbac";
import { useTranslation } from "react-i18next";
import { typePlural } from "@/lib/utils/entityTypeName";

interface Props {
	type: EntityType | undefined;
	entityType: string;
	canCreate: boolean;
	onAddClick: () => void;
}

/** The empty state every entity type shares, worded from the type's own names. */
export function EntitiesEmptyState({ type, entityType, canCreate, onAddClick }: Props) {
	const { t } = useTranslation("governance");
	const name = type?.name ?? entityType;
	const plural = typePlural(type, name);
	const prefix = entityTestIdPrefix(entityType);
	return (
		<div
			className="flex min-h-[70vh] w-full flex-col items-center justify-center gap-4 py-16 text-center"
			data-testid={`${prefix}-empty-state`}
		>
			<div className="text-muted-foreground">
				<EntityTypeIcon icon={type?.icon} slug={entityType} className="h-[5.5rem] w-[5.5rem] stroke-1" />
			</div>
			<div className="flex flex-col gap-1">
				<h1 className="text-muted-foreground text-xl font-medium">{t("entities.emptyTitle", { plural: plural.toLowerCase() })}</h1>
				<div className="text-muted-foreground mx-auto mt-2 w-full max-w-[600px] text-sm font-normal">
					{t("entities.emptyDescription", { name: name.toLowerCase(), plural: plural.toLowerCase() })}
				</div>
				<div className="mx-auto mt-6">
					<DisabledReason reason={canCreate ? undefined : t("entities.noCreatePermission", { plural: plural.toLowerCase() })}>
						<Button onClick={onAddClick} disabled={!canCreate} data-testid={`${prefix}-create-btn`}>
							{t("entities.add", { name })}
						</Button>
					</DisabledReason>
				</div>
			</div>
		</div>
	);
}