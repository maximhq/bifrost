import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { SecretVarInput } from "@/components/ui/secretVarInput";
import {
	Select,
	SelectContent,
	SelectGroup,
	SelectItem,
	SelectLabel,
	SelectSeparator,
	SelectTrigger,
	SelectValue,
} from "@/components/ui/select";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { IS_ENTERPRISE } from "@/lib/constants/config";
import type { ObjectStorageTagCatalogEntry, ObjectStorageTags, ObjectStorageTagSpec, ObjectStorageTagTable } from "@/lib/types/config";
import { cn } from "@/lib/utils";
import { Plus, RotateCcw, Trash2 } from "lucide-react";
import { useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import {
	MAX_OBJECT_TAGS,
	OBJECT_STORAGE_TAG_TABLES,
	rowIdsAfterRemove,
	rowIdsForTable,
	tablesWithErrors,
	tagRowErrors,
	withTable,
} from "./objectStorageTags.utils";

const STATIC_SOURCE = "__static__";

interface ObjectStorageTagsSectionProps {
	value: ObjectStorageTags | undefined;
	catalog: Record<ObjectStorageTagTable, ObjectStorageTagCatalogEntry> | undefined;
	onChange: (next: ObjectStorageTags) => void;
	connected: boolean;
	disabled?: boolean;
}

export function ObjectStorageTagsSection({ value, catalog, onChange, connected, disabled }: ObjectStorageTagsSectionProps) {
	const { t } = useTranslation("config");
	const [table, setTable] = useState<ObjectStorageTagTable>("logs");
	if (!catalog) return null;
	const readOnly = disabled || !connected;
	const invalidTables = tablesWithErrors(value);

	return (
		<div className="space-y-4 rounded-sm border p-4" data-testid="object-storage-tags-section">
			<div className="space-y-0.5">
				<p className="text-sm font-medium">{t("logging.objectTags.title")}</p>
				<p className="text-muted-foreground text-sm">
					{t("logging.objectTags.help")}
					{!connected && <span className="text-destructive font-medium"> {t("logging.requiresObjectStorage")}</span>}
				</p>
			</div>
			<Tabs value={table} onValueChange={(next) => setTable(next as ObjectStorageTagTable)}>
				<TabsList>
					{OBJECT_STORAGE_TAG_TABLES.map((name) => (
						<TabsTrigger key={name} value={name} data-testid={`object-tags-tab-${name}`}>
							{t(`logging.objectTags.tables.${name}`)}
							{invalidTables.includes(name) ? (
								<span
									className="bg-destructive ml-1.5 size-1.5 rounded-full"
									aria-label={t("logging.objectTags.tableHasErrors")}
									data-testid={`object-tags-tab-${name}-error`}
								/>
							) : (
								value?.[name] !== undefined && (
									<span className="bg-primary ml-1.5 size-1.5 rounded-full" aria-label={t("logging.objectTags.custom")} />
								)
							)}
						</TabsTrigger>
					))}
				</TabsList>
				{OBJECT_STORAGE_TAG_TABLES.map((name) => (
					<TabsContent key={name} value={name} className="mt-4">
						<TagTableEditor
							table={name}
							entry={catalog[name]}
							rows={value?.[name]}
							onChange={(rows) => onChange(withTable(value, name, rows))}
							readOnly={readOnly}
						/>
					</TabsContent>
				))}
			</Tabs>
		</div>
	);
}

function TagTableEditor({
	table,
	entry,
	rows: configured,
	onChange,
	readOnly,
}: {
	table: ObjectStorageTagTable;
	entry: ObjectStorageTagCatalogEntry;
	rows: ObjectStorageTagSpec[] | undefined;
	onChange: (rows: ObjectStorageTagSpec[] | undefined) => void;
	readOnly: boolean;
}) {
	const { t } = useTranslation("config");
	const isCustom = configured !== undefined;
	const rows = configured ?? entry.defaults;
	const errors = tagRowErrors(rows);
	const atLimit = rows.length >= MAX_OBJECT_TAGS;
	// UI-only row ids keep each input bound to its own tag when an earlier row is removed.
	const nextId = useRef(0);
	const makeId = () => `row-${nextId.current++}`;
	const rowIds = useRef<string[]>([]);
	const customRef = useRef(isCustom);
	rowIds.current = rowIdsForTable(rowIds.current, customRef.current, isCustom, rows.length, makeId);
	customRef.current = isCustom;
	const testId = (part: string, index?: number) => `object-tags-${table}-${part}${index === undefined ? "" : `-${index}`}`;

	const update = (index: number, patch: Partial<ObjectStorageTagSpec>) => {
		onChange(rows.map((row, i) => (i === index ? { ...row, ...patch } : row)));
	};
	const setSource = (index: number, source: string) => {
		const row = rows[index];
		if (source === STATIC_SOURCE) {
			update(index, { field: undefined, value: row.value ?? { value: "", type: "plain_text" } });
			return;
		}
		// A row still keyed after its old field follows the new field's name.
		const key = !row.key || row.key === row.field ? source : row.key;
		update(index, { key, field: source, value: undefined });
	};
	const addRow = () => {
		rowIds.current = [...rowIds.current, makeId()];
		onChange([...rows, { key: "", value: { value: "", type: "plain_text" } }]);
	};
	const removeRow = (index: number) => {
		rowIds.current = rowIdsAfterRemove(rowIds.current, index);
		onChange(rows.filter((_, i) => i !== index));
	};

	// Enterprise-only fields are hidden in OSS unless a row already uses one.
	const used = new Set(rows.map((r) => r.field).filter(Boolean));
	const fields = entry.fields.filter((f) => IS_ENTERPRISE || !f.enterprise || used.has(f.name));

	return (
		<div className="space-y-3">
			<div className="flex items-center justify-between gap-2">
				<div className="flex items-center gap-2">
					{isCustom ? (
						<Badge variant="secondary">{t("logging.objectTags.custom")}</Badge>
					) : (
						<span className="text-muted-foreground text-sm">{t("logging.objectTags.usingDefaults")}</span>
					)}
				</div>
				<div className="flex items-center gap-2">
					<span
						className={cn("text-muted-foreground text-sm tabular-nums", rows.length > MAX_OBJECT_TAGS && "text-destructive")}
						data-testid={testId("count")}
					>
						{t("logging.objectTags.count", { count: rows.length, max: MAX_OBJECT_TAGS })}
					</span>
					{isCustom && (
						<Button variant="ghost" size="sm" onClick={() => onChange(undefined)} disabled={readOnly} data-testid={testId("reset")}>
							<RotateCcw className="size-4" />
							{t("logging.objectTags.reset")}
						</Button>
					)}
				</div>
			</div>

			<div className="rounded-sm border">
				<Table className="table-fixed">
					<TableHeader>
						<TableRow className="bg-muted/40 hover:bg-muted/40">
							<TableHead className="text-muted-foreground h-9 w-[32%] px-3 text-xs font-medium">{t("logging.objectTags.key")}</TableHead>
							<TableHead className="text-muted-foreground h-9 px-3 text-xs font-medium">{t("logging.objectTags.value")}</TableHead>
							<TableHead className="h-9 w-11 p-0">
								<span className="sr-only">{t("logging.objectTags.remove")}</span>
							</TableHead>
						</TableRow>
					</TableHeader>
					<TableBody>
						{rows.length === 0 && (
							<TableRow>
								<TableCell colSpan={3} className="text-muted-foreground px-4 py-6 text-center text-sm">
									{t("logging.objectTags.empty")}
								</TableCell>
							</TableRow>
						)}
						{rows.map((row, index) => {
							const error = errors[index];
							const keyError = error?.startsWith("key");
							const valueError = error?.startsWith("value");
							return (
								<TableRow key={rowIds.current[index]} className="align-top hover:bg-transparent">
									<TableCell className="px-2 py-1.5 align-top">
										<Input
											value={row.key}
											onChange={(e) => update(index, { key: e.target.value })}
											placeholder={t("logging.objectTags.keyPlaceholder")}
											className={cn("placeholder:text-muted-foreground/60 h-9 placeholder:italic", keyError && "border-destructive")}
											aria-invalid={keyError || undefined}
											aria-describedby={error && keyError ? testId("error", index) : undefined}
											disabled={readOnly}
											data-testid={testId("key", index)}
										/>
										{error && keyError && <TagError id={testId("error", index)} message={t(`logging.objectTags.errors.${error}`)} />}
									</TableCell>
									<TableCell className="px-2 py-1.5 align-top">
										<div className="flex flex-col gap-2 sm:flex-row sm:items-start">
											<Select value={row.field || STATIC_SOURCE} onValueChange={(source) => setSource(index, source)} disabled={readOnly}>
												<SelectTrigger
													className="h-9 w-full sm:w-44 sm:shrink-0"
													aria-label={t("logging.objectTags.source")}
													data-testid={testId("source", index)}
												>
													<SelectValue />
												</SelectTrigger>
												<SelectContent>
													<SelectItem value={STATIC_SOURCE}>{t("logging.objectTags.staticValue")}</SelectItem>
													<SelectSeparator />
													<SelectGroup>
														<SelectLabel className="text-muted-foreground text-xs">{t("logging.objectTags.fromLog")}</SelectLabel>
														{fields.map((f) => (
															<SelectItem key={f.name} value={f.name}>
																{f.name}
															</SelectItem>
														))}
													</SelectGroup>
												</SelectContent>
											</Select>
											{row.field ? (
												<p className="text-muted-foreground/60 hidden h-9 min-w-0 flex-1 items-center truncate px-1 text-sm italic sm:flex">
													{t("logging.objectTags.fromLog")}
												</p>
											) : (
												<div className="min-w-0 flex-1">
													<SecretVarInput
														value={row.value}
														onChange={(v) => update(index, { value: v })}
														placeholder={t("logging.objectTags.valuePlaceholder")}
														className={cn(valueError && "border-destructive")}
														inputClassName="placeholder:text-muted-foreground/60 placeholder:italic"
														aria-invalid={valueError || undefined}
														aria-describedby={error && valueError ? testId("error", index) : undefined}
														hideValueWhenEnv
														disabled={readOnly}
														data-testid={testId("value", index)}
													/>
												</div>
											)}
										</div>
										{error && valueError && <TagError id={testId("error", index)} message={t(`logging.objectTags.errors.${error}`)} />}
									</TableCell>
									<TableCell className="px-1 py-1.5 align-top">
										<Button
											variant="ghost"
											size="icon"
											className="text-muted-foreground hover:text-destructive size-9"
											onClick={() => removeRow(index)}
											disabled={readOnly}
											aria-label={t("logging.objectTags.remove")}
											data-testid={testId("remove", index)}
										>
											<Trash2 className="size-4" />
										</Button>
									</TableCell>
								</TableRow>
							);
						})}
					</TableBody>
				</Table>
			</div>

			{atLimit ? (
				<p className="text-muted-foreground text-sm" data-testid={testId("limit")}>
					{t("logging.objectTags.limitReached", { max: MAX_OBJECT_TAGS })}
				</p>
			) : (
				<Button variant="outline" size="sm" onClick={addRow} disabled={readOnly} data-testid={testId("add")}>
					<Plus className="size-4" />
					{t("logging.objectTags.add")}
				</Button>
			)}
		</div>
	);
}
// TagError is the message an invalid row's inputs name in aria-describedby, so a screen reader announces it with the field.
function TagError({ id, message }: { id: string; message: string }) {
	return (
		<p id={id} className="text-destructive px-1 pt-1.5 text-xs" data-testid={id}>
			{message}
		</p>
	);
}