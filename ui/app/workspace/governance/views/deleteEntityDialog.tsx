import {
	AlertDialog,
	AlertDialogAction,
	AlertDialogCancel,
	AlertDialogContent,
	AlertDialogDescription,
	AlertDialogFooter,
	AlertDialogHeader,
	AlertDialogTitle,
} from "@/components/ui/alertDialog";
import { getErrorMessage } from "@/lib/store";
import { isSavedNotApplied } from "@/lib/store/apis/baseApi";
import { useDeleteEntityMutation } from "@/lib/store/apis/entitiesApi";
import type { EntityRecord } from "@/lib/types/entities";
import { entityTestIdPrefix } from "@/lib/utils/entityRbac";
import { toastWriteError } from "@/lib/utils/writeError";
import { useCallback } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";

interface Props {
	entityType: string;
	typeName: string;
	/** The record to delete; the dialog is open while it is set. */
	record: Pick<EntityRecord, "id" | "name"> | null;
	onOpenChange: (open: boolean) => void;
	onDeleted?: () => void;
}

/** Asks before deleting a record of any type, then deletes it. */
export function DeleteEntityDialog({ entityType, typeName, record, onOpenChange, onDeleted }: Props) {
	const { t } = useTranslation("governance");
	const prefix = entityTestIdPrefix(entityType);
	const [deleteEntity, { isLoading: isDeleting }] = useDeleteEntityMutation();

	const handleDelete = useCallback(async () => {
		if (isDeleting || !record) return;
		const done = () => {
			onOpenChange(false);
			onDeleted?.();
		};
		try {
			await deleteEntity({ entityType, entityId: record.id }).unwrap();
			toast.success(t("entities.deleted", { name: record.name }));
			done();
		} catch (err) {
			toastWriteError(err, t("entities.deleteFailed", { message: getErrorMessage(err) }));
			if (isSavedNotApplied(err)) done();
		}
	}, [isDeleting, record, deleteEntity, entityType, onOpenChange, onDeleted, t]);

	return (
		<AlertDialog open={!!record} onOpenChange={onOpenChange}>
			<AlertDialogContent data-testid={`${prefix}-delete-dialog`}>
				<AlertDialogHeader>
					<AlertDialogTitle>{t("entities.deleteTitle", { name: typeName })}</AlertDialogTitle>
					<AlertDialogDescription>{record && t("entities.deleteDescription", { name: record.name })}</AlertDialogDescription>
				</AlertDialogHeader>
				<AlertDialogFooter>
					<AlertDialogCancel data-testid={`${prefix}-delete-cancel-btn`}>{t("cancel", { ns: "common" })}</AlertDialogCancel>
					<AlertDialogAction
						data-testid={`${prefix}-delete-confirm-btn`}
						onClick={handleDelete}
						disabled={isDeleting}
						className="bg-destructive hover:bg-destructive/90"
					>
						{isDeleting ? t("entities.deleting") : t("entities.deleteTitle", { name: typeName })}
					</AlertDialogAction>
				</AlertDialogFooter>
			</AlertDialogContent>
		</AlertDialog>
	);
}