import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { DottedSeparator } from "@/components/ui/separator";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { TagInput } from "@/components/ui/tagInput";
import { Textarea } from "@/components/ui/textarea";
import { RenderProviderIcon } from "@/lib/constants/icons";
import { getRequestTypeLabel, ProviderLabels, ProviderName } from "@/lib/constants/logs";
import {
	getErrorMessage,
	ModelDetails,
	ModelPricingOverrideSummary,
	useGetCoreConfigQuery,
	useSetModelTagsMutation,
	useUpsertModelCatalogEntriesMutation,
} from "@/lib/store";
import { KnownProvider } from "@/lib/types/config";
import { PeakHoursSchedule, PricingOverrideScopeKind } from "@/lib/types/governance";
import { normalizeTags } from "@/lib/utils/metadataTags";
import { formatCharacterPriceFull, formatTokenPriceFull } from "@/lib/utils/numbers";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { Link } from "@tanstack/react-router";
import { ExternalLink, Plus, Trash2 } from "lucide-react";
import { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import i18n from "@/lib/i18n";
import { fieldLabelKeyByKey, PricingFieldKey, pricingFieldUnit } from "../../custom-pricing/overrides/pricingFields";
import OverriddenPrice from "./overriddenPrice";

const DEFAULT_PRICING_SOURCE_URL = "https://getbifrost.ai/datasheet";

// Scopes whose overrides can't be resolved from the model catalog alone — they
// only apply to requests carrying the matching virtual key, user, or provider
// key, so they are listed here but never change the displayed price.
type ScopeCaveatKind = Exclude<PricingOverrideScopeKind, "global" | "provider">;

const SCOPE_CAVEAT_KINDS = new Set<PricingOverrideScopeKind>([
	"provider_key",
	"virtual_key",
	"virtual_key_provider",
	"virtual_key_provider_key",
	"user",
	"user_provider",
	"user_provider_key",
]);

function isScopeCaveatKind(kind: PricingOverrideScopeKind): kind is ScopeCaveatKind {
	return SCOPE_CAVEAT_KINDS.has(kind);
}

interface AttributeSheetProps {
	model: ModelDetails;
	/** Overrides referenced by `model.pricing_override_ids`, keyed by ID. */
	overrides?: Record<string, ModelPricingOverrideSummary>;
	onClose: () => void;
}

// Local row type for the extra-attributes editor. We keep these outside any
// schema because empty rows are valid during editing — we filter them at
// submit time. The id is a render-stable identifier (not persisted) so React
// keeps DOM nodes pinned to the right row across add/remove.
interface AttributeRow {
	id: string;
	key: string;
	value: string;
}

let rowIdCounter = 0;
function newRowId(): string {
	if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
		return crypto.randomUUID();
	}
	rowIdCounter += 1;
	return `row-${rowIdCounter}`;
}

function rowsFromAttributes(attrs?: Record<string, string>): AttributeRow[] {
	if (!attrs) return [];
	return Object.entries(attrs)
		.filter(([k]) => k !== "description")
		.map(([key, value]) => ({ id: newRowId(), key, value }));
}

function isLinkableSource(url: string) {
	return url.startsWith("http://") || url.startsWith("https://");
}

function getPricingSourceUrl(configuredUrl: string | undefined, modelName: string) {
	if (configuredUrl) return configuredUrl;
	const url = new URL(DEFAULT_PRICING_SOURCE_URL);
	url.searchParams.set("model", modelName);
	return url.toString();
}

// formatPeakHours renders a peak-hours schedule as a compact one-liner, e.g.
// "Mon-Fri 01:00-04:00, 06:00-10:00 UTC".
// The patch arrives as parsed API JSON, so the TypeScript type is a claim
// rather than a guarantee. A non-array `windows`, or a null entry inside it,
// would throw here and take the whole sheet's render down with it, so every
// level is checked before it is walked.
function formatPeakHours(value: PeakHoursSchedule): string {
	const windows = Array.isArray(value.windows) ? value.windows : [];
	if (windows.length === 0) return "—";
	const tz = typeof value.timezone === "string" && value.timezone ? value.timezone : "UTC";
	const rendered = windows
		.map((w) => {
			if (!w || typeof w !== "object") return null;
			const days = (Array.isArray(w.days) ? w.days : [])
				.filter((d) => typeof d === "number" && d >= 0 && d <= 6)
				.map((d) => i18n.t(`modelCatalog.weekday.${d as 0 | 1 | 2 | 3 | 4 | 5 | 6}`, { ns: "models" }))
				.join(",");
			const start = typeof w.start === "string" ? w.start : "?";
			const end = typeof w.end === "string" ? w.end : "?";
			return days ? `${days} ${start}-${end}` : `${start}-${end}`;
		})
		.filter((w): w is string => w !== null);
	if (rendered.length === 0) return "—";
	return `${rendered.join("; ")} ${tz}`;
}

// formatPatchValue renders a patch value in its field's own unit: the way the
// pricing table does for token-priced fields, as a bare multiplier for the geo
// and off-peak multipliers, and as a plain dollar amount for everything else
// (per-image, per-second, per-page, …). Non-numeric patch fields — currently
// only the peak_hours schedule object — get their own rendering; falling
// through to the dollar branch would print "$[object Object]".
function formatPatchValue(key: string, value: unknown): string {
	if (key === "peak_hours" && typeof value === "object" && value !== null) {
		return formatPeakHours(value as PeakHoursSchedule);
	}
	if (typeof value !== "number") return String(value);
	switch (pricingFieldUnit(key)) {
		case "token":
			return formatTokenPriceFull(value);
		case "character":
			return formatCharacterPriceFull(value);
		case "multiplier":
			return `${value}×`;
		default:
			return `$${value}`;
	}
}

export default function AttributeSheet({ model, overrides, onClose }: AttributeSheetProps) {
	const { t } = useTranslation("models");
	const { t: tc } = useTranslation("common");
	const { t: tObs } = useTranslation("observability");
	const [isOpen, setIsOpen] = useState(true);
	const hasUpdateAccess = useRbac(RbacResource.ModelProvider, RbacOperation.Update);
	const hasDatasheetAccess = useRbac(RbacResource.Datasheet, RbacOperation.View);
	const { data: bifrostConfig } = useGetCoreConfigQuery({ fromDB: true });

	const [upsertEntries, { isLoading: isSavingAttributes }] = useUpsertModelCatalogEntriesMutation();
	const [setModelTags, { isLoading: isSavingTags }] = useSetModelTagsMutation();
	const isLoading = isSavingAttributes || isSavingTags;

	// Tags live in their own store (not on the pricing row), so any model can carry them.
	// The saved tags are the baseline for tagsDirty. They move forward once a save writes them,
	// so a retry after a failed attributes write does not send the same tags again.
	const [initialTags, setInitialTags] = useState<string[]>(() => model.tags ?? []);
	const [tags, setTags] = useState<string[]>(initialTags);
	const tagsCheck = normalizeTags(tags);
	const tagsDirty = JSON.stringify(tagsCheck.error ? tags : tagsCheck.tags) !== JSON.stringify(initialTags);

	const initialDescription = model.additional_attributes?.description ?? "";
	const [description, setDescription] = useState(initialDescription);

	// Overrides arrive as IDs into a response-level index; skip any that went
	// missing (e.g. deleted in another tab before this list refreshed).
	const matchingOverrides = useMemo(
		() => (model.pricing_override_ids ?? []).map((id) => overrides?.[id]).filter((o): o is ModelPricingOverrideSummary => !!o),
		[model.pricing_override_ids, overrides],
	);
	const appliedOverrideName = model.applied_override_id ? overrides?.[model.applied_override_id]?.name : undefined;

	const initialRows = useMemo(() => rowsFromAttributes(model.additional_attributes), [model.additional_attributes]);
	const stripIds = (rows: AttributeRow[]) => rows.map(({ key, value }) => ({ key, value }));
	const [initialRowsKey] = useState(() => JSON.stringify(stripIds(initialRows)));
	const [extraRows, setExtraRows] = useState<AttributeRow[]>(initialRows);

	const rowsDirty = JSON.stringify(stripIds(extraRows)) !== initialRowsKey;
	const attributesDirty = description !== initialDescription || rowsDirty;
	const isDirty = attributesDirty || tagsDirty;
	const pricingSourceUrl = getPricingSourceUrl(bifrostConfig?.framework_config?.pricing_url, model.name);
	const canOpenPricingSource = isLinkableSource(pricingSourceUrl);

	const handleClose = () => {
		setIsOpen(false);
		setTimeout(() => onClose(), 150);
	};

	const handleAddRow = () => setExtraRows((prev) => [...prev, { id: newRowId(), key: "", value: "" }]);
	const handleRowChange = (id: string, field: "key" | "value", val: string) =>
		setExtraRows((prev) => prev.map((row) => (row.id === id ? { ...row, [field]: val } : row)));
	const handleRemoveRow = (id: string) => setExtraRows((prev) => prev.filter((row) => row.id !== id));

	const handleSubmit = async () => {
		if (!hasUpdateAccess) {
			toast.error(t("modelCatalog.noPermission"));
			return;
		}

		if (tagsCheck.error) {
			toast.error(tagsCheck.error);
			return;
		}

		// Validate that extra rows have non-empty keys when they have any value.
		// Empty rows are fine — we drop them.
		const cleaned = extraRows.map((r) => ({ key: r.key.trim(), value: r.value })).filter((r) => r.key !== "" || r.value !== "");
		const missingKey = cleaned.find((r) => r.key === "");
		if (missingKey) {
			toast.error(t("modelCatalog.rowsNeedKey"));
			return;
		}
		const dupKey = cleaned.find((r, i) => cleaned.findIndex((other) => other.key === r.key) !== i);
		if (dupKey) {
			toast.error(t("modelCatalog.duplicateKey", { key: dupKey.key }));
			return;
		}
		// "description" is the special-cased field above — disallow it as an extra row.
		const reservedClash = cleaned.find((r) => r.key === "description");
		if (reservedClash) {
			toast.error(t("modelCatalog.descriptionReserved"));
			return;
		}

		const attributes: Record<string, string> = {};
		const desc = description.trim();
		if (desc !== "") attributes.description = desc;
		for (const r of cleaned) attributes[r.key] = r.value;

		// The two stores are written one after the other, so the tags can be saved while the
		// attributes write fails. Track that so the error says the tags were kept instead of
		// reporting the whole save as failed.
		let tagsSaved = false;
		try {
			// Each store is written only when it changed: attributes need an existing pricing row,
			// so a tags-only edit must not touch them (it would fail for models outside the datasheet).
			if (tagsDirty) {
				await setModelTags([{ provider: model.provider, model: model.name, tags: tagsCheck.tags }]).unwrap();
				tagsSaved = true;
				setInitialTags(tagsCheck.tags);
			}
			if (attributesDirty) {
				await upsertEntries([
					{
						model: model.name,
						provider: model.provider,
						additional_attributes: Object.keys(attributes).length > 0 ? attributes : undefined,
					},
				]).unwrap();
			}
			toast.success("Changes saved");
			handleClose();
		} catch (err) {
			if (tagsSaved) {
				toast.error(`Tags saved, but the attributes were not: ${getErrorMessage(err)}`);
				return;
			}
			toast.error(getErrorMessage(err));
		}
	};

	return (
		<Sheet open={isOpen} onOpenChange={(open) => !open && handleClose()}>
			<SheetContent
				resizeKey="model-catalog-attribute"
				className="flex w-full flex-col overflow-x-hidden pt-4"
				onInteractOutside={(e) => {
					if (isDirty) e.preventDefault();
				}}
				onEscapeKeyDown={(e) => {
					if (isDirty) e.preventDefault();
				}}
				data-testid="model-catalog-attribute-sheet"
			>
				<SheetHeader className="flex flex-col items-start p-0 py-4" headerClassName="mb-0 sticky -top-4 bg-card z-10 px-4 md:px-8">
					<SheetTitle>Edit Model Attributes</SheetTitle>
					<SheetDescription>
						Update the tags, description and other attributes for this model. Description and attributes are stored on the pricing row and
						preserved across the pricing sync; tags are stored separately and work for any model.
					</SheetDescription>
				</SheetHeader>

				<div className="flex h-full flex-col gap-6">
					<div className="grow space-y-4 px-4 md:px-8">
						{/* Read-only provider / model header */}
						<div className="grid grid-cols-1 gap-4 md:grid-cols-2">
							<div>
								<Label className="text-sm font-medium">{t("modelCatalog.provider")}</Label>
								<div className="bg-muted/30 mt-2 flex items-center gap-2 rounded-sm border px-3 py-2 text-sm">
									<RenderProviderIcon provider={model.provider as KnownProvider} size="sm" className="h-4 w-4" />
									<span>{ProviderLabels[model.provider as ProviderName] || model.provider}</span>
								</div>
							</div>
							<div>
								<Label className="text-sm font-medium">{t("modelCatalog.model")}</Label>
								<div className="bg-muted/30 mt-2 rounded-sm border px-3 py-2 font-mono text-sm">{model.name}</div>
							</div>
						</div>

						<DottedSeparator />

						{/* Pricing */}
						<div className="space-y-3">
							<div className="flex items-center justify-between gap-3">
								<Label className="text-sm font-medium">{t("modelCatalog.pricing")}</Label>
								{hasDatasheetAccess && (
									<Link
										to="/workspace/datasheet-editor"
										search={{ search: model.name, provider: model.provider }}
										className="text-muted-foreground hover:text-foreground ml-auto inline-flex items-center gap-1 text-xs"
										data-testid="model-catalog-edit-datasheet-link"
									>
										{t("modelCatalog.editInDatasheet")}
										<ExternalLink className="h-3 w-3" />
									</Link>
								)}
								{canOpenPricingSource ? (
									<a
										href={pricingSourceUrl}
										target="_blank"
										rel="noreferrer"
										className="text-muted-foreground hover:text-foreground inline-flex items-center gap-1 text-xs"
										data-testid="model-catalog-pricing-source-link"
									>
										{t("modelCatalog.source")}
										<ExternalLink className="h-3 w-3" />
									</a>
								) : (
									<span className="text-muted-foreground max-w-[260px] truncate text-right font-mono text-xs" title={pricingSourceUrl}>
										{pricingSourceUrl}
									</span>
								)}
							</div>
							<div className="grid grid-cols-1 gap-4 md:grid-cols-2">
								<div className="bg-muted/30 rounded-sm border px-3 py-2">
									<p className="text-muted-foreground text-xs">{t("modelCatalog.input")}</p>
									<p className="mt-1 font-mono text-sm" data-testid="model-catalog-input-cost">
										<OverriddenPrice
											variant="full"
											base={model.input_cost_per_token}
											override={model.overridden_pricing?.input_cost_per_token}
											overrideName={appliedOverrideName}
										/>
									</p>
								</div>
								<div className="bg-muted/30 rounded-sm border px-3 py-2">
									<p className="text-muted-foreground text-xs">{t("modelCatalog.output")}</p>
									<p className="mt-1 font-mono text-sm" data-testid="model-catalog-output-cost">
										<OverriddenPrice
											variant="full"
											base={model.output_cost_per_token}
											override={model.overridden_pricing?.output_cost_per_token}
											overrideName={appliedOverrideName}
										/>
									</p>
								</div>
								<div className="bg-muted/30 rounded-sm border px-3 py-2">
									<p className="text-muted-foreground text-xs">{t("modelCatalog.cacheWrite")}</p>
									<p className="mt-1 font-mono text-sm" data-testid="model-catalog-cache-write-cost">
										<OverriddenPrice
											variant="full"
											base={model.cache_creation_input_token_cost}
											override={model.overridden_pricing?.cache_creation_input_token_cost}
											overrideName={appliedOverrideName}
										/>
									</p>
								</div>
								<div className="bg-muted/30 rounded-sm border px-3 py-2">
									<p className="text-muted-foreground text-xs">{t("modelCatalog.cacheRead")}</p>
									<p className="mt-1 font-mono text-sm" data-testid="model-catalog-cache-read-cost">
										<OverriddenPrice
											variant="full"
											base={model.cache_read_input_token_cost}
											override={model.overridden_pricing?.cache_read_input_token_cost}
											overrideName={appliedOverrideName}
										/>
									</p>
								</div>
							</div>
						</div>

						{matchingOverrides.length > 0 && (
							<>
								<DottedSeparator />

								{/* Pricing overrides */}
								<div className="space-y-3" data-testid="model-catalog-pricing-overrides">
									<div className="flex items-center justify-between gap-3">
										<Label className="text-sm font-medium">{t("modelCatalog.pricingOverrides")}</Label>
										<Link
											to="/workspace/custom-pricing/overrides"
											className="text-muted-foreground hover:text-foreground inline-flex items-center gap-1 text-xs"
										>
											{t("modelCatalog.manage")}
											<ExternalLink className="h-3 w-3" />
										</Link>
									</div>
									{matchingOverrides.map((override) => {
										const caveat = isScopeCaveatKind(override.scope_kind)
											? t(`modelCatalog.scopeCaveat.${override.scope_kind}`)
											: undefined;
										const patchEntries = Object.entries(override.patch).filter(([, value]) => value !== undefined && value !== null);
										return (
											<div
												key={override.id}
												className="bg-muted/30 space-y-2 rounded-sm border px-3 py-2"
												data-testid={`model-catalog-pricing-override-${override.id}`}
											>
												<div className="flex flex-wrap items-center gap-2">
													<span className="text-sm font-medium">{override.name || override.id}</span>
													<Badge variant="secondary">{override.scope_kind}</Badge>
													{override.id === model.applied_override_id && <Badge variant="outline">{t("modelCatalog.applied")}</Badge>}
												</div>
												<p className="text-muted-foreground font-mono text-xs">
													{override.match_type === "wildcard" ? t("modelCatalog.matches") : t("modelCatalog.exact")} {override.pattern}
												</p>
												{caveat && <p className="text-muted-foreground text-xs">{caveat}</p>}
												{override.request_types && override.request_types.length > 0 && (
													<div className="flex flex-wrap gap-1">
														{override.request_types.map((rt) => (
															<Badge key={rt} variant="outline" className="text-[10px]">
																{getRequestTypeLabel(rt, tObs)}
															</Badge>
														))}
													</div>
												)}
												{patchEntries.length > 0 && (
													<div className="space-y-1">
														{patchEntries.map(([key, value]) => (
															<div key={key} className="flex items-baseline justify-between gap-3 text-xs">
																<span className="text-muted-foreground">
																	{fieldLabelKeyByKey[key as PricingFieldKey] ? t(fieldLabelKeyByKey[key as PricingFieldKey]) : key}
																</span>
																<span className="font-mono">{formatPatchValue(key, value)}</span>
															</div>
														))}
													</div>
												)}
											</div>
										);
									})}
								</div>
							</>
						)}

						<DottedSeparator />

						{/* Tags */}
						<div>
							<Label htmlFor="model-catalog-tags-input" className="text-sm font-medium">
								Tags
							</Label>
							<TagInput
								id="model-catalog-tags-input"
								className="mt-2"
								value={tags}
								onValueChange={setTags}
								placeholder="e.g., prod, approved-for-pii"
								data-testid="model-catalog-tags-input"
							/>
							{tagsCheck.error ? (
								<p className="text-destructive mt-1 text-xs" data-testid="model-catalog-tags-error">
									{tagsCheck.error}
								</p>
							) : (
								<p className="text-muted-foreground mt-1 text-xs">
									Labels for routing, ownership and compliance, returned on /v1/models and filterable with tags=. Letters, digits,
									&quot;.&quot;, &quot;_&quot; and &quot;-&quot; (up to 64 characters).
								</p>
							)}
						</div>

						<DottedSeparator />

						{/* Description */}
						<div>
							<Label className="text-sm font-medium">{t("modelCatalog.description")}</Label>
							<Textarea
								className="mt-2"
								value={description}
								onChange={(e) => setDescription(e.target.value)}
								rows={4}
								placeholder={t("modelCatalog.descriptionPlaceholder")}
								data-testid="model-catalog-description-textarea"
							/>
						</div>

						<DottedSeparator />

						{/* Other attributes */}
						<div className="space-y-3">
							<div className="flex items-center justify-between">
								<Label className="text-sm font-medium">{t("modelCatalog.otherAttributes")}</Label>
								<Button type="button" variant="outline" size="sm" onClick={handleAddRow} data-testid="model-catalog-add-attribute-row">
									<Plus className="mr-1 h-3 w-3" />
									{t("modelCatalog.add")}
								</Button>
							</div>
							{extraRows.length === 0 ? (
								<p className="text-muted-foreground text-xs">{t("modelCatalog.noExtraAttributes")}</p>
							) : (
								<div className="space-y-2">
									{extraRows.map((row, i) => (
										<div key={row.id} className="flex items-start gap-2">
											<Input
												value={row.key}
												onChange={(e) => handleRowChange(row.id, "key", e.target.value)}
												placeholder={t("modelCatalog.attributeKeyPlaceholder")}
												className="flex-1"
												data-testid={`model-catalog-attribute-key-${i}`}
											/>
											<Input
												value={row.value}
												onChange={(e) => handleRowChange(row.id, "value", e.target.value)}
												placeholder={t("modelCatalog.attributeValuePlaceholder")}
												className="flex-1"
												data-testid={`model-catalog-attribute-value-${i}`}
											/>
											<Button
												type="button"
												variant="ghost"
												size="icon"
												onClick={() => handleRemoveRow(row.id)}
												data-testid={`model-catalog-attribute-remove-${i}`}
											>
												<Trash2 className="h-4 w-4" />
											</Button>
										</div>
									))}
								</div>
							)}
						</div>
					</div>

					<div className="bg-card sticky bottom-0 shrink-0 border-t px-4 py-4 md:px-8">
						<div className="flex items-center justify-end gap-3">
							{!hasUpdateAccess && <p className="text-destructive text-sm">{t("modelCatalog.noPermission")}</p>}
							<Button type="button" variant="outline" onClick={handleClose} data-testid="model-catalog-attribute-cancel">
								{tc("cancel")}
							</Button>
							<Button
								type="button"
								onClick={handleSubmit}
								disabled={isLoading || !isDirty || !hasUpdateAccess || !!tagsCheck.error}
								data-testid="model-catalog-attribute-submit"
							>
								{isLoading ? t("modelCatalog.saving") : t("modelCatalog.saveChanges")}
							</Button>
						</div>
					</div>
				</div>
			</SheetContent>
		</Sheet>
	);
}