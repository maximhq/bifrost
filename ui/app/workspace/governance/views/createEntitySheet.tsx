import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import type { EntityRecord } from "@/lib/types/entities";
import { entityTestIdPrefix } from "@/lib/utils/entityRbac";
import { useTranslation } from "react-i18next";
import { CreateEntityForm } from "./createEntityForm";

interface Props {
	entityType: string;
	typeName: string;
	open: boolean;
	onOpenChange: (open: boolean) => void;
	onCreated?: (record: EntityRecord) => void;
}

/** Creates a record of any type; limits are set afterwards from the record's Usage. */
export function CreateEntitySheet({ entityType, typeName, open, onOpenChange, onCreated }: Props) {
	const { t } = useTranslation("governance");
	const prefix = entityTestIdPrefix(entityType);
	return (
		<Sheet open={open} onOpenChange={onOpenChange}>
			<SheetContent
				className="w-full max-w-[900px] sm:max-w-2xl"
				resizeKey={`${entityType}-create`}
				data-testid={`${prefix}-create-dialog`}
			>
				<SheetHeader className="flex flex-col items-start py-4" headerClassName="mb-0 px-4 md:px-6">
					<SheetTitle>{t("entities.add", { name: typeName })}</SheetTitle>
					<SheetDescription>{t("entities.createDescription", { name: typeName.toLowerCase() })}</SheetDescription>
				</SheetHeader>
				<CreateEntityForm
					entityType={entityType}
					typeName={typeName}
					onCancel={() => onOpenChange(false)}
					onCreated={(record) => {
						onOpenChange(false);
						if (record) onCreated?.(record);
					}}
					bodyClassName="px-4 py-4 md:px-6"
					footerClassName="px-4 py-4 md:px-6"
				/>
			</SheetContent>
		</Sheet>
	);
}