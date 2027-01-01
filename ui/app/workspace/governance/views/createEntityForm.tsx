import { type ContentLoggingChoice, contentLoggingValue } from "@/components/contentLoggingSelect.utils";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { useEntityTypes } from "@/hooks/useEntityTypes";
import { getErrorMessage } from "@/lib/store";
import { isSavedNotApplied } from "@/lib/store/apis/baseApi";
import { useCreateEntityMutation } from "@/lib/store/apis/entitiesApi";
import type { EntityRecord } from "@/lib/types/entities";
import { cn } from "@/lib/utils";
import { entityTestIdPrefix } from "@/lib/utils/entityRbac";
import { useCallback, useState } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import { EntityContentLoggingField } from "./entityContentLoggingField";

interface Props {
	entityType: string;
	typeName: string;
	onCancel: () => void;
	/** The record was saved; it is absent when the answer did not carry it. */
	onCreated: (record?: EntityRecord) => void;
	bodyClassName?: string;
	footerClassName?: string;
}

/** The fields and buttons that create a record of any type: its name, and its content-logging choice when the type holds people. */
export function CreateEntityForm({ entityType, typeName, onCancel, onCreated, bodyClassName, footerClassName }: Props) {
	const { t } = useTranslation("governance");
	const prefix = entityTestIdPrefix(entityType);
	const [name, setName] = useState("");
	const [nameError, setNameError] = useState<string | null>(null);
	const [contentLogging, setContentLogging] = useState<ContentLoggingChoice>("inherit");
	const { typeOf } = useEntityTypes();
	const holdsPeople = typeOf(entityType)?.attachment === "users";
	const [createEntity, { isLoading: isSubmitting }] = useCreateEntityMutation();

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
			onCreated(result?.entity);
		} catch (err) {
			// The record exists, so an open form would create it a second time.
			if (isSavedNotApplied(err)) {
				toast.warning(getErrorMessage(err));
				onCreated();
				return;
			}
			// A name already taken is shown on the field; anything else is a toast.
			if ((err as { status?: unknown })?.status === 409) {
				setNameError(getErrorMessage(err));
				return;
			}
			toast.error(getErrorMessage(err));
		}
	}, [canSubmit, createEntity, entityType, name, holdsPeople, contentLogging, onCreated, t]);

	return (
		<>
			<div className={cn("min-h-0 flex-1 space-y-6 overflow-y-auto", bodyClassName)}>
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
			<div className={cn("flex flex-row justify-end gap-2 border-t", footerClassName)}>
				<Button data-testid={`${prefix}-create-cancel-btn`} variant="outline" onClick={onCancel} disabled={isSubmitting}>
					{t("cancel", { ns: "common" })}
				</Button>
				<Button data-testid={`${prefix}-create-submit-btn`} onClick={handleCreate} disabled={!canSubmit} isLoading={isSubmitting}>
					{t("entities.add", { name: typeName })}
				</Button>
			</div>
		</>
	);
}