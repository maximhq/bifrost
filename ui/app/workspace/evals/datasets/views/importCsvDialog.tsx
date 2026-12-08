import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { useToast } from "@/hooks/use-toast";
import { getErrorMessage, useImportEvalDatasetCSVMutation, usePreviewEvalDatasetImportMutation } from "@/lib/store";
import type { Dataset, DatasetImportPreview } from "@/lib/types/evalDatasets";
import { cn } from "@/lib/utils";
import { FileSpreadsheet, Loader2, Upload } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import {
	defaultImportTargets,
	importFieldCount,
	importMapping,
	type ImportTarget,
	newColumnType,
	positionalImportTargets,
	unescapeCsvHeader,
} from "./datasetUtils";

// The preview reads only the start of the file, so a large file is not sent twice.
const PREVIEW_BYTES = 64 * 1024;
const NO_SPLIT = "__none__";
const NEW_COLUMN = "__new__";
const SKIP = "__skip__";

interface ImportCsvDialogProps {
	open: boolean;
	onOpenChange: (open: boolean) => void;
	dataset: Dataset;
	// Called after an import that added rows, so the grid can read them.
	onImported?: () => void;
}

// ImportCsvDialog picks a CSV, shows its first rows, lets the user say where each
// field goes, and imports it. The import is all or nothing.
export function ImportCsvDialog({ open, onOpenChange, dataset, onImported }: ImportCsvDialogProps) {
	const { t } = useTranslation("config");
	const { t: tCommon } = useTranslation("common");
	const { toast } = useToast();
	const [previewImport, { isLoading: previewing }] = usePreviewEvalDatasetImportMutation();
	const [importCsv, { isLoading: importing }] = useImportEvalDatasetCSVMutation();

	const [file, setFile] = useState<File | null>(null);
	const [preview, setPreview] = useState<DatasetImportPreview | null>(null);
	const [targets, setTargets] = useState<ImportTarget[]>([]);
	const [hasHeader, setHasHeader] = useState(true);
	const [splitId, setSplitId] = useState(NO_SPLIT);
	const [failure, setFailure] = useState("");
	const [dragging, setDragging] = useState(false);

	// Counts file picks, so only the latest pick's preview can set the mapping.
	const pickToken = useRef(0);
	// Counts closings, so a request that outlives its dialog opening writes nothing into the next.
	const openToken = useRef(0);

	useEffect(() => {
		if (open) return;
		pickToken.current += 1;
		openToken.current += 1;
		setFile(null);
		setPreview(null);
		setTargets([]);
		setHasHeader(true);
		setSplitId(NO_SPLIT);
		setFailure("");
		setDragging(false);
	}, [open]);

	const pick = async (picked: File | null) => {
		const token = ++pickToken.current;
		setFile(picked);
		setPreview(null);
		setTargets([]);
		setFailure("");
		if (!picked) return;
		try {
			const head = await picked.slice(0, PREVIEW_BYTES).text();
			const result = await previewImport({ id: dataset.id, csv: head }).unwrap();
			if (token !== pickToken.current) return;
			setPreview(result);
			setTargets(
				hasHeader
					? defaultImportTargets(
							result.header,
							result.mapping,
							dataset.columns.map((column) => column.type),
						)
					: positionalImportTargets(
							importFieldCount(false, result.header, result.rows, dataset.columns.length),
							dataset.columns.map((column) => column.id),
						),
			);
		} catch (error) {
			if (token !== pickToken.current) return;
			setPreview(null);
			setFailure(getErrorMessage(error));
		}
	};

	// The type a new column made from this field would get, given what is already taken.
	const newTypeFor = (index: number, current: ImportTarget[]) =>
		newColumnType(unescapeCsvHeader(preview?.header[index] ?? ""), [
			...dataset.columns.map((column) => column.type),
			...current.flatMap((target, at) => (at !== index && target.kind === "new" ? [target.type] : [])),
		]);

	const setTarget = (index: number, value: string) =>
		setTargets((current) =>
			current.map((target, at) => {
				if (at !== index) return target;
				if (value === SKIP) return { kind: "skip" };
				if (value === NEW_COLUMN) {
					const type = newTypeFor(index, current);
					return type ? { kind: "new", name: unescapeCsvHeader(preview?.header[index] ?? ""), type } : { kind: "skip" };
				}
				return { kind: "column", columnId: value };
			}),
		);

	const mapping = importMapping(targets);
	const fieldCount = preview ? importFieldCount(hasHeader, preview.header, preview.rows, dataset.columns.length) : 0;
	// Without a header row the first row is data, and fields can only be mapped by position.
	const fieldLabel = (index: number) =>
		hasHeader ? (preview?.header[index] ?? "") : t("evals.datasets.import.fieldNumber", { number: index + 1 });
	const sampleRow = hasHeader ? preview?.rows[0] : preview?.header;

	const submit = async () => {
		if (!file || !mapping || !preview) return;
		const opening = openToken.current;
		setFailure("");
		try {
			const result = await importCsv({
				id: dataset.id,
				file,
				hasHeader,
				mapping,
				splitId: splitId === NO_SPLIT ? undefined : splitId,
			}).unwrap();
			toast({ title: t("evals.datasets.import.done", { count: result.rows_added }) });
			onImported?.();
			// The import is done either way; the dialog is only closed if it is still the opening that sent it.
			if (opening === openToken.current) onOpenChange(false);
		} catch (error) {
			// The reason names the line that failed, so it stays on screen.
			if (opening === openToken.current) setFailure(getErrorMessage(error));
			// The dialog was closed or reopened while the import ran, so its inline error is gone.
			else toast({ title: t("evals.datasets.import.title"), description: getErrorMessage(error), variant: "destructive" });
		}
	};

	return (
		<Dialog open={open} onOpenChange={onOpenChange}>
			{/*
			 * The title and the buttons stay put; only the middle scrolls. The dialog widens when
			 * the preview is ready, not before, and is as tall as what it holds. transition-none
			 * keeps that one change from being animated.
			 */}
			<DialogContent
				className={cn(
					"flex max-h-[85vh] flex-col overflow-hidden transition-none",
					preview && "sm:w-[50vw] sm:max-w-[calc(100%-2rem)] sm:min-w-[40rem]",
				)}
				data-testid="dataset-import-dialog"
			>
				<DialogHeader className="shrink-0 pb-0">
					<DialogTitle>{t("evals.datasets.import.title")}</DialogTitle>
					<DialogDescription>{t("evals.datasets.import.description")}</DialogDescription>
				</DialogHeader>
				<div className="flex min-h-0 min-w-0 flex-col gap-4 overflow-y-auto">
					<label
						className={cn(
							"hover:bg-muted/50 has-[:focus-visible]:border-foreground flex shrink-0 cursor-pointer items-center justify-center rounded-sm border border-dashed text-center transition-colors",
							preview ? "gap-3 px-4 py-3" : "flex-col gap-2 px-6 py-10",
							dragging && "bg-muted border-foreground",
						)}
						onDragOver={(event) => {
							event.preventDefault();
							setDragging(true);
						}}
						onDragLeave={(event) => {
							// Moving between the zone's own children is not leaving it.
							if (!event.currentTarget.contains(event.relatedTarget as Node | null)) setDragging(false);
						}}
						onDrop={(event) => {
							event.preventDefault();
							setDragging(false);
							const dropped = event.dataTransfer.files[0];
							if (dropped) void pick(dropped);
						}}
						data-testid="dataset-import-dropzone"
					>
						<input
							type="file"
							accept=".csv,text/csv"
							className="sr-only"
							aria-label={t("evals.datasets.import.file")}
							onChange={(event) => {
								const picked = event.target.files?.[0] ?? null;
								// Cleared so that picking the same file again, after fixing it, is seen.
								event.target.value = "";
								if (picked) void pick(picked);
							}}
							data-testid="dataset-import-file-input"
						/>
						{preview && file ? (
							<>
								{previewing ? (
									<Loader2 className="text-muted-foreground h-5 w-5 shrink-0 animate-spin" aria-label={tCommon("loading")} />
								) : (
									<FileSpreadsheet className="text-muted-foreground h-5 w-5 shrink-0" />
								)}
								<span className="min-w-0 grow truncate text-left text-sm font-medium">{file.name}</span>
								<span className="text-muted-foreground shrink-0 text-xs">{t("evals.datasets.import.changeFile")}</span>
							</>
						) : (
							<>
								{previewing ? (
									<Loader2 className="text-muted-foreground h-6 w-6 animate-spin" aria-label={tCommon("loading")} />
								) : (
									<Upload className="text-muted-foreground h-6 w-6" />
								)}
								<span className="max-w-full truncate text-sm">{previewing ? file?.name : t("evals.datasets.import.dropHint")}</span>
							</>
						)}
					</label>

					{preview && (
						<>
							<div className="flex flex-wrap items-center gap-6">
								<div className="flex items-center gap-2">
									<Checkbox
										id="import-header"
										checked={hasHeader}
										onCheckedChange={(checked) => {
											setHasHeader(checked === true);
											// With a header, fields are matched by name; without one only by position, and a
											// new column cannot be made since it takes its name from the header.
											setTargets(
												checked === true
													? defaultImportTargets(
															preview.header,
															preview.mapping,
															dataset.columns.map((column) => column.type),
														)
													: positionalImportTargets(
															importFieldCount(false, preview.header, preview.rows, dataset.columns.length),
															dataset.columns.map((column) => column.id),
														),
											);
										}}
										data-testid="dataset-import-header-checkbox"
									/>
									<Label htmlFor="import-header">{t("evals.datasets.import.hasHeader")}</Label>
								</div>
								{dataset.splits.length > 0 && (
									<div className="flex items-center gap-2">
										<Label htmlFor="import-split">{t("evals.datasets.import.split")}</Label>
										<Select value={splitId} onValueChange={setSplitId}>
											<SelectTrigger id="import-split" className="w-44" data-testid="dataset-import-split-select">
												<SelectValue />
											</SelectTrigger>
											<SelectContent>
												<SelectItem value={NO_SPLIT}>{t("evals.datasets.splits.none")}</SelectItem>
												{dataset.splits.map((split) => (
													<SelectItem key={split.id} value={split.id}>
														{split.name}
													</SelectItem>
												))}
											</SelectContent>
										</Select>
									</div>
								)}
							</div>

							<div className="shrink-0 overflow-x-auto rounded-sm border">
								<Table className="table-fixed">
									<TableHeader>
										<TableRow>
											<TableHead className="w-1/4">{t("evals.datasets.import.csvColumn")}</TableHead>
											<TableHead>{t("evals.datasets.import.sample")}</TableHead>
											<TableHead className="w-[45%]">{t("evals.datasets.import.goesTo")}</TableHead>
										</TableRow>
									</TableHeader>
									<TableBody>
										{Array.from({ length: fieldCount }, (_, index) => {
											const target = targets[index] ?? { kind: "skip" };
											const value = target.kind === "column" ? target.columnId : target.kind === "new" ? NEW_COLUMN : SKIP;
											const usedElsewhere = (columnId: string) =>
												targets.some((other, at) => at !== index && other.kind === "column" && other.columnId === columnId);
											return (
												<TableRow key={index}>
													<TableCell className="truncate" title={fieldLabel(index)}>
														{fieldLabel(index)}
													</TableCell>
													<TableCell className="text-muted-foreground truncate" title={sampleRow?.[index] ?? undefined}>
														{sampleRow?.[index] ?? ""}
													</TableCell>
													<TableCell>
														<Select value={value} onValueChange={(next) => setTarget(index, next)}>
															<SelectTrigger
																className="w-full min-w-0"
																aria-label={t("evals.datasets.import.targetFor", { field: fieldLabel(index) })}
																data-testid={`dataset-import-target-${index}`}
															>
																<SelectValue />
															</SelectTrigger>
															<SelectContent>
																{dataset.columns.map((column) => (
																	<SelectItem key={column.id} value={column.id} disabled={usedElsewhere(column.id)}>
																		{column.name} ({t(`evals.datasets.columnTypes.${column.type}`)})
																	</SelectItem>
																))}
																{hasHeader && newTypeFor(index, targets) && (
																	<SelectItem value={NEW_COLUMN}>
																		{t("evals.datasets.import.newColumn", { name: unescapeCsvHeader(preview.header[index] ?? "") })} (
																		{t(`evals.datasets.columnTypes.${newTypeFor(index, targets) ?? "variable"}`)})
																	</SelectItem>
																)}
																<SelectItem value={SKIP}>{t("evals.datasets.import.skip")}</SelectItem>
															</SelectContent>
														</Select>
													</TableCell>
												</TableRow>
											);
										})}
									</TableBody>
								</Table>
							</div>
						</>
					)}

					{failure && (
						<Alert variant="destructive" data-testid="dataset-import-error">
							<AlertDescription>{failure}</AlertDescription>
						</Alert>
					)}
					<p className="text-muted-foreground text-xs">{t("evals.datasets.import.note")}</p>
				</div>
				<DialogFooter className="shrink-0">
					<Button variant="outline" onClick={() => onOpenChange(false)} data-testid="dataset-import-cancel-btn">
						{tCommon("cancel")}
					</Button>
					<Button
						onClick={() => void submit()}
						disabled={!file || !preview || !mapping || previewing || importing}
						data-testid="dataset-import-submit-btn"
					>
						{importing ? t("evals.datasets.import.importing") : t("evals.datasets.import.submit")}
					</Button>
				</DialogFooter>
			</DialogContent>
		</Dialog>
	);
}