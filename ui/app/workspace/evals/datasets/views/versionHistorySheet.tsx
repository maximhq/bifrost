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
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { useToast } from "@/hooks/use-toast";
import { getLocale } from "@/lib/i18n";
import { dateFnsLocale } from "@/lib/i18n/dateLocale";
import {
	getErrorMessage,
	useDeleteEvalDatasetVersionMutation,
	useGetEvalDatasetDiffQuery,
	useGetEvalDatasetVersionsQuery,
	useRestoreEvalDatasetVersionMutation,
	useUpdateEvalDatasetVersionMutation,
} from "@/lib/store";
import type { Dataset, DatasetChangeKind, DatasetVersion } from "@/lib/types/evalDatasets";
import { cn } from "@/lib/utils";
import { format, formatDistanceToNow } from "date-fns";
import { useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { changedFields, versionLabel } from "./datasetUtils";

const changeText: Record<DatasetChangeKind, string> = {
	added: "text-green-700 dark:text-green-400",
	removed: "text-red-700 dark:text-red-400",
	changed: "text-blue-700 dark:text-blue-400",
};

// DiffValue is one side of a changed field. A long value scrolls in place.
function DiffValue({ value, tone }: { value?: string; tone: string }) {
	if (!value) return <span className="text-muted-foreground">-</span>;
	return <span className={cn("max-h-40 overflow-y-auto rounded-sm px-2 py-0.5 break-words whitespace-pre-wrap", tone)}>{value}</span>;
}

interface VersionHistorySheetProps {
	open: boolean;
	onOpenChange: (open: boolean) => void;
	dataset: Dataset;
	canEdit: boolean;
	canDelete: boolean;
	// Called after a restore, which replaces the draft's rows.
	onRestored?: () => void;
	// Opens a saved version's rows in the grid, read-only.
	onViewVersion: (number: number) => void;
}

// VersionHistorySheet lists a dataset's saved versions and, for the one selected,
// shows what changed against an earlier version. From here a version can be renamed,
// opened, restored or deleted.
export function VersionHistorySheet({
	open,
	onOpenChange,
	dataset,
	canEdit,
	canDelete,
	onViewVersion,
	onRestored,
}: VersionHistorySheetProps) {
	const { t } = useTranslation("config");
	const { t: tCommon } = useTranslation("common");
	const { toast } = useToast();
	const { data } = useGetEvalDatasetVersionsQuery(dataset.id, { skip: !open });
	const versions = useMemo(() => data?.versions ?? [], [data]);
	const [restoreVersion, { isLoading: restoring }] = useRestoreEvalDatasetVersionMutation();
	const [deleteVersion] = useDeleteEvalDatasetVersionMutation();
	const [updateVersion] = useUpdateEvalDatasetVersionMutation();

	const draft = dataset.head_version + 1;
	const hasDraft = dataset.draft_changes > 0;
	// The selected entry is a version number; the draft is head_version + 1.
	const [selected, setSelected] = useState<number | null>(null);
	const [against, setAgainst] = useState<number | null>(null);
	const [name, setName] = useState("");
	const [confirm, setConfirm] = useState<{ kind: "restore" | "delete"; version: DatasetVersion } | null>(null);

	useEffect(() => {
		if (!open) return;
		setSelected((current) => current ?? (hasDraft ? draft : (versions[0]?.number ?? null)));
	}, [open, hasDraft, draft, versions]);

	const selectedVersion = versions.find((version) => version.number === selected);
	useEffect(() => {
		setAgainst(null);
		setName(selectedVersion?.name ?? "");
	}, [selected, selectedVersion?.name]);

	const earlier = versions.filter((version) => selected !== null && version.number < selected);
	const diffArgs =
		selected === null
			? null
			: { id: dataset.id, number: selected === draft ? ("draft" as const) : selected, against: against ?? undefined };
	const { data: diff, isFetching: diffLoading } = useGetEvalDatasetDiffQuery(diffArgs ?? { id: dataset.id, number: "draft" }, {
		skip: !open || diffArgs === null,
	});

	const columnNames = useMemo(() => {
		const names = new Map<string, string>();
		for (const column of dataset.columns) names.set(column.id, column.name);
		for (const version of versions) for (const column of version.columns) if (!names.has(column.id)) names.set(column.id, column.name);
		return names;
	}, [dataset.columns, versions]);

	const run = async (action: () => Promise<unknown>, done: string) => {
		try {
			await action();
			toast({ title: done });
		} catch (error) {
			toast({ title: tCommon("error"), description: getErrorMessage(error), variant: "destructive" });
		}
	};

	const confirmAction = async () => {
		if (!confirm) return;
		const { kind, version } = confirm;
		setConfirm(null);
		if (kind === "restore") {
			await run(
				() => restoreVersion({ id: dataset.id, number: version.number }).unwrap(),
				t("evals.datasets.versions.restored", { number: version.number }),
			);
			onRestored?.();
			setSelected(null);
		} else {
			await run(
				() => deleteVersion({ id: dataset.id, number: version.number }).unwrap(),
				t("evals.datasets.versions.deleted", { number: version.number }),
			);
			setSelected(null);
		}
	};

	return (
		<Sheet open={open} onOpenChange={onOpenChange}>
			<SheetContent className="flex w-full flex-col gap-0 p-0 pt-4 sm:w-[80vw] sm:max-w-[80vw]" data-testid="dataset-history-sheet">
				<SheetHeader className="flex-col items-start gap-0.5" headerClassName="mb-0 border-b px-4 pb-3 md:px-8">
					<SheetTitle>{t("evals.datasets.versions.historyTitle")}</SheetTitle>
					<SheetDescription>
						{dataset.max_versions
							? t("evals.datasets.versions.keeping", { count: dataset.max_versions })
							: t("evals.datasets.versions.keepingAll")}
					</SheetDescription>
				</SheetHeader>
				<div className="flex min-h-0 grow">
					<div className="w-72 shrink-0 overflow-y-auto border-r" role="listbox" aria-label={t("evals.datasets.versions.historyTitle")}>
						{hasDraft && (
							<button
								type="button"
								role="option"
								aria-selected={selected === draft}
								onClick={() => setSelected(draft)}
								className={cn("flex w-full cursor-pointer flex-col gap-1 border-b px-4 py-3 text-left", selected === draft && "bg-muted")}
								data-testid="dataset-history-draft"
							>
								<span className="flex items-center justify-between gap-2 text-sm font-medium">
									{t("evals.datasets.versions.draft")}
									<Badge variant="secondary">{t("evals.datasets.versions.unsaved", { count: dataset.draft_changes })}</Badge>
								</span>
								<span className="text-muted-foreground text-xs">{t("evals.datasets.versions.draftHint")}</span>
							</button>
						)}
						{versions.length === 0 && !hasDraft && (
							<p className="text-muted-foreground p-4 text-sm">{t("evals.datasets.versions.empty")}</p>
						)}
						{versions.map((version) => (
							<button
								key={version.number}
								type="button"
								role="option"
								aria-selected={selected === version.number}
								onClick={() => setSelected(version.number)}
								className={cn(
									"flex w-full cursor-pointer flex-col gap-1 border-b px-4 py-3 text-left",
									selected === version.number && "bg-muted",
								)}
								data-testid={`dataset-history-version-${version.number}`}
							>
								<span className="flex items-center justify-between gap-2">
									<span className="truncate text-sm font-medium">{versionLabel(version)}</span>
									{version.number === dataset.head_version && (
										<Badge variant="outline" className="shrink-0 font-normal">
											{t("evals.datasets.versions.current")}
										</Badge>
									)}
								</span>
								<span className="text-muted-foreground truncate text-xs">
									{[
										formatDistanceToNow(new Date(version.created_at), { addSuffix: true, locale: dateFnsLocale(getLocale()) }),
										version.created_by,
									]
										.filter(Boolean)
										.join(" · ")}
								</span>
								<span className="flex items-center gap-2 text-xs">
									<span className="text-muted-foreground">{t("evals.datasets.versions.rows", { count: version.row_count })}</span>
									{(
										[
											["added", "+", version.rows_added],
											["changed", "~", version.rows_changed],
											["removed", "−", version.rows_removed],
										] as const
									)
										.filter(([, , count]) => count > 0)
										.map(([kind, sign, count]) => (
											<span key={kind} className={changeText[kind]} title={t(`evals.datasets.versions.${kind}`, { count })}>
												{sign}
												{count.toLocaleString(getLocale())}
											</span>
										))}
								</span>
							</button>
						))}
					</div>

					<div className="flex min-w-0 grow flex-col">
						{selectedVersion && (
							<div className="flex flex-col gap-1.5 border-b px-4 py-3">
								<div className="flex flex-wrap items-center justify-between gap-2">
									<div className="flex items-center gap-2">
										<Input
											className="h-8 w-72"
											value={name}
											disabled={!canEdit}
											placeholder={t("evals.datasets.versions.namePlaceholder")}
											aria-label={t("evals.datasets.versions.nameLabel", { number: selectedVersion.number })}
											onChange={(event) => setName(event.target.value)}
											data-testid="dataset-version-name-input"
										/>
										{canEdit && name !== (selectedVersion.name ?? "") && (
											<Button
												variant="outline"
												size="sm"
												onClick={() =>
													void run(
														() =>
															updateVersion({
																id: dataset.id,
																number: selectedVersion.number,
																name,
																description: selectedVersion.description,
															}).unwrap(),
														t("evals.datasets.versions.renamed"),
													)
												}
												data-testid="dataset-version-rename-btn"
											>
												{tCommon("save")}
											</Button>
										)}
									</div>
									<div className="flex flex-wrap gap-2">
										<Button
											variant="outline"
											size="sm"
											onClick={() => onViewVersion(selectedVersion.number)}
											data-testid="dataset-version-open-btn"
										>
											{t("evals.datasets.versions.openRows")}
										</Button>
										{canEdit && (
											<Button
												variant="outline"
												size="sm"
												disabled={restoring || (selectedVersion.number === dataset.head_version && !hasDraft)}
												onClick={() => setConfirm({ kind: "restore", version: selectedVersion })}
												data-testid="dataset-version-restore-btn"
											>
												{t("evals.datasets.versions.restore")}
											</Button>
										)}
										{canDelete && selectedVersion.number !== dataset.head_version && (
											<Button
												variant="outline"
												size="sm"
												className="text-destructive hover:text-destructive"
												onClick={() => setConfirm({ kind: "delete", version: selectedVersion })}
												data-testid="dataset-version-delete-btn"
											>
												{t("evals.datasets.versions.delete")}
											</Button>
										)}
									</div>
								</div>
								<span className="text-muted-foreground text-xs">
									{[
										`v${selectedVersion.number}`,
										format(new Date(selectedVersion.created_at), "PPp", { locale: dateFnsLocale(getLocale()) }),
										selectedVersion.created_by,
										selectedVersion.description,
									]
										.filter(Boolean)
										.join(" · ")}
								</span>
							</div>
						)}

						{selected !== null && (
							<>
								<div className="flex flex-wrap items-center justify-between gap-3 border-b px-4 py-2">
									<div className="flex items-center gap-2 text-sm">
										<span className="text-muted-foreground">{t("evals.datasets.versions.compareWith")}</span>
										<Select
											value={String(against ?? diff?.from ?? 0)}
											onValueChange={(value) => setAgainst(Number(value))}
											disabled={earlier.length === 0}
										>
											<SelectTrigger
												size="sm"
												className="w-56"
												aria-label={t("evals.datasets.versions.compareWith")}
												data-testid="dataset-diff-against-select"
											>
												<SelectValue />
											</SelectTrigger>
											<SelectContent>
												{earlier.map((version) => (
													<SelectItem key={version.number} value={String(version.number)}>
														{versionLabel(version)}
													</SelectItem>
												))}
												<SelectItem value="0">{t("evals.datasets.versions.emptyDataset")}</SelectItem>
											</SelectContent>
										</Select>
									</div>
									{diff && diff.columns.length > 0 && (
										<span className="text-muted-foreground text-xs">
											{diff.columns
												.map((change) =>
													t(`evals.datasets.versions.column_${change.change}`, { name: change.after?.name ?? change.before?.name ?? "" }),
												)
												.join(" ")}
										</span>
									)}
								</div>
								<div
									className={cn("flex min-h-0 grow flex-col gap-3 overflow-y-auto p-4", diffLoading && "opacity-60")}
									data-testid="dataset-diff-table"
								>
									{diff?.rows.length === 0 && (
										<p className="text-muted-foreground py-10 text-center text-sm">{t("evals.datasets.versions.noRowChanges")}</p>
									)}
									{diff?.rows.map((row) => (
										<div key={row.row_id} className="shrink-0 overflow-x-auto rounded-sm border">
											{/* The comparison keeps its width on a narrow screen and scrolls sideways instead of clipping the values. */}
											<div className="min-w-[32rem]">
												<div className="bg-muted/40 flex items-center gap-2 border-b px-3 py-1.5 text-sm">
													<span className="font-medium">{t("evals.datasets.versions.rowNumber", { number: row.seq })}</span>
													<span className={cn("text-xs", changeText[row.change])}>{t(`evals.datasets.versions.kinds.${row.change}`)}</span>
												</div>
												<div className="text-muted-foreground grid grid-cols-[10rem_1fr_1fr] gap-3 border-b px-3 py-1.5 text-xs">
													<span>{t("evals.datasets.versions.field")}</span>
													<span>{t("evals.datasets.versions.before")}</span>
													<span>{t("evals.datasets.versions.after")}</span>
												</div>
												{changedFields(row.before, row.after).map((field) => (
													<div
														key={field.columnId}
														className="grid grid-cols-[10rem_1fr_1fr] gap-3 border-b px-3 py-2 text-sm last:border-b-0"
													>
														<span className="text-muted-foreground truncate" title={columnNames.get(field.columnId) ?? field.columnId}>
															{columnNames.get(field.columnId) ?? field.columnId}
														</span>
														<DiffValue value={field.before} tone="bg-red-500/10" />
														<DiffValue value={field.after} tone="bg-green-500/10" />
													</div>
												))}
											</div>
										</div>
									))}
									{diff && diff.next_after > 0 && (
										<p className="text-muted-foreground text-xs">{t("evals.datasets.versions.moreChanges")}</p>
									)}
								</div>
							</>
						)}
					</div>
				</div>

				<AlertDialog open={confirm !== null} onOpenChange={(next) => !next && setConfirm(null)}>
					<AlertDialogContent>
						<AlertDialogHeader>
							<AlertDialogTitle>
								{confirm?.kind === "restore"
									? t("evals.datasets.versions.restoreTitle", { number: confirm.version.number })
									: t("evals.datasets.versions.deleteTitle", { number: confirm?.version.number ?? 0 })}
							</AlertDialogTitle>
							<AlertDialogDescription>
								{confirm?.kind === "restore"
									? t("evals.datasets.versions.restoreDescription")
									: t("evals.datasets.versions.deleteDescription")}
							</AlertDialogDescription>
						</AlertDialogHeader>
						<AlertDialogFooter>
							<AlertDialogCancel data-testid="dataset-version-confirm-cancel-btn">{tCommon("cancel")}</AlertDialogCancel>
							<AlertDialogAction onClick={() => void confirmAction()} data-testid="dataset-version-confirm-btn">
								{confirm?.kind === "restore" ? t("evals.datasets.versions.restore") : t("evals.datasets.versions.delete")}
							</AlertDialogAction>
						</AlertDialogFooter>
					</AlertDialogContent>
				</AlertDialog>
			</SheetContent>
		</Sheet>
	);
}