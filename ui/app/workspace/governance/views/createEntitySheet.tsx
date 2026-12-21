import { type ContentLoggingChoice, contentLoggingValue } from "@/components/contentLoggingSelect.utils";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Sheet, SheetContent, SheetDescription, SheetFooter, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { useEntityTypes } from "@/hooks/useEntityTypes";
import { getErrorMessage } from "@/lib/store";
import { isSavedNotApplied } from "@/lib/store/apis/baseApi";
import { useCreateEntityMutation } from "@/lib/store/apis/entitiesApi";
import type { EntityRecord } from "@/lib/types/entities";
import { entityTestIdPrefix } from "@/lib/utils/entityRbac";
import { useCallback, useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import { EntityContentLoggingField } from "./entityContentLoggingField";

interface Props {
	entityType: string;
	typeName: string;
	open: boolean;
	onOpenChange: (open: boolean) => void;
	onCreated?: (record: EntityRecord) => void;
}

/** Creates a record of any type by name, with its content-logging choice when the type holds people; limits are set afterwards from the record's Usage. */
export function CreateEntitySheet({ entityType, typeName, open, onOpenChange, onCreated }: Props) {
	const { t } = useTranslation("governance");
	const prefix = entityTestIdPrefix(entityType);
	const [name, setName] = useState("");
	const [nameError, setNameError] = useState<string | null>(null);
	const [contentLogging, setContentLogging] = useState<ContentLoggingChoice>("inherit");
	const { typeOf } = useEntityTypes();
	const holdsPeople = typeOf(entityType)?.attachment === "users";
	const [createEntity, { isLoading: isSubmitting }] = useCreateEntityMutation();

	useEffect(() => {
		if (open) {
			setName("");
			setNameError(null);
			setContentLogging("inherit");
		}
	}, [open]);

	const canSubmit = !!name.trim() && !isSubmitting;

	const handleCreate = useCallback(async () => {
		if (!canSubmit) return;
		try {
			const result = await createEntity({
				entityType,
				name: name.trim(),
				disable_content_logging: holdsPeople ? (contentLoggingValue(contentLogging) ?? undefined) : undefined,
			}).unwrap();
			toast.success(t("entities.created", { name: name.trim() }));
			onOpenChange(false);
			if (result?.entity) onCreated?.(result.entity);
		} catch (err) {
			// The record exists, so an open form would create it a second time.
			if (isSavedNotApplied(err)) {
				toast.warning(getErrorMessage(err));
				onOpenChange(false);
				return;
			}
			// A name already taken is shown on the field; anything else is a toast.
			if ((err as { status?: unknown })?.status === 409) {
				setNameError(getErrorMessage(err));
				return;
			}
			toast.error(getErrorMessage(err));
		}
	}, [canSubmit, createEntity, entityType, name, holdsPeople, contentLogging, onOpenChange, onCreated, t]);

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
				<div className="flex-1 space-y-6 overflow-y-auto px-4 py-4 md:px-6">
					<div className="space-y-2">
						<Label htmlFor={`${prefix}-name`}>{t("entities.nameLabel")}</Label>
						<Input
							id={`${prefix}-name`}
							data-testid={`${prefix}-name-input`}
							placeholder={t("entities.namePlaceholder", { name: typeName })}
							value={name}
							autoFocus
							onChange={(e) => {
								setName(e.target.value);
								setNameError(null);
							}}
							onKeyDown={(e) => e.key === "Enter" && !e.nativeEvent.isComposing && handleCreate()}
						/>
						{nameError && <p className="text-destructive text-sm">{nameError}</p>}
					</div>
					{holdsPeople && (
						<EntityContentLoggingField
							entityType={entityType}
							typeName={typeName}
							value={contentLogging}
							onValueChange={setContentLogging}
							disabled={isSubmitting}
						/>
					)}
				</div>
				<SheetFooter className="flex-row justify-end gap-2 border-t px-4 py-4 md:px-6">
					<Button data-testid={`${prefix}-create-cancel-btn`} variant="outline" onClick={() => onOpenChange(false)} disabled={isSubmitting}>
						{t("cancel", { ns: "common" })}
					</Button>
					<Button data-testid={`${prefix}-create-submit-btn`} onClick={handleCreate} disabled={!canSubmit} isLoading={isSubmitting}>
						{t("entities.add", { name: typeName })}
					</Button>
				</SheetFooter>
			</SheetContent>
		</Sheet>
	);
}