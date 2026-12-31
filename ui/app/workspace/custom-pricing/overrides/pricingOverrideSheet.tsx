import { VirtualKeySelector } from "@/components/entitySelectors/virtualKeySelector";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib/contexts/rbacContext";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { CodeEditor } from "@/components/ui/codeEditor";
import { ComboboxSelect } from "@/components/ui/combobox";
import { Form, FormControl, FormField, FormItem, FormLabel, FormMessage } from "@/components/ui/form";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { ProviderSelector } from "@/components/ui/providerSelector";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Sheet, SheetContent, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { getProviderLabel, getRequestTypeLabel } from "@/lib/constants/logs";
import { getErrorMessage, useCreatePricingOverrideMutation, useGetProvidersQuery, useUpdatePricingOverrideMutation } from "@/lib/store";
import { useGetAllKeysQuery } from "@/lib/store/apis/providersApi";
import { getUserPicker } from "@/lib/registries/userPicker";
import { ModelProvider, RequestType } from "@/lib/types/config";
import { CreatePricingOverrideRequest, PricingOverride, PricingOverrideMatchType, PricingOverrideScopeKind } from "@/lib/types/governance";
import { cn } from "@/lib/utils";
import { ChevronDown, Save, X } from "lucide-react";
import { Dispatch, SetStateAction, useCallback, useEffect, useMemo, useRef, useState } from "react";
import type { ParseKeys } from "i18next";
import { useForm } from "react-hook-form";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import i18n from "@/lib/i18n";
import { PricingFieldSelector } from "./pricingFieldSelector";
// Side-effect import: registers the enterprise user picker (no-op in OSS builds).
import "@enterprise/lib/registrations/userPicker";

// Field metadata lives in ./pricingFields; re-exported here so existing
// importers of this module keep working unchanged.
export {
	fieldLabelKeyByKey,
	getRequestTypeGroup,
	patchKeys,
	PRICING_FIELDS,
	REQUEST_TYPE_GROUPS,
	REQUEST_TYPE_OPTIONS,
} from "./pricingFields";
export { buildPatchFromForm, defaultFormState } from "./pricingFields";
export type { FieldErrors, FormState, PricingFieldKey, ScopeRoot } from "./pricingFields";
import {
	buildPatchFromForm,
	defaultFormState,
	fieldLabelKeyByKey,
	isUnsafePatchKey,
	patchKeys,
	PRESERVED_PATCH_KEYS,
	PRICING_FIELDS,
	REQUEST_TYPE_GROUPS,
	REQUEST_TYPE_OPTIONS,
	pricingFieldError,
} from "./pricingFields";
import type { FieldErrors, FormState, PricingFieldKey, ScopeRoot } from "./pricingFields";

// The name column is varchar(255) on Postgres, which counts characters.
const MAX_NAME_LENGTH = 255;

export function patternError(matchType: PricingOverrideMatchType, pattern: string): string | undefined {
	const trimmed = pattern.trim();
	if (!trimmed) return i18n.t("customPricing.patternRequired", { ns: "models" });
	if (matchType === "exact") {
		if (trimmed.includes("*")) return i18n.t("customPricing.exactNoStar", { ns: "models" });
	} else if (matchType === "wildcard") {
		const starCount = (trimmed.match(/\*/g) || []).length;
		if (starCount === 0) return i18n.t("customPricing.wildcardMustEndStar", { ns: "models" });
		if (starCount > 1) return i18n.t("customPricing.wildcardOneStar", { ns: "models" });
		if (!trimmed.endsWith("*")) return i18n.t("customPricing.wildcardPrefixOnly", { ns: "models" });
	}
	return undefined;
}

function toFormState(override: PricingOverride): FormState {
	const values: Partial<Record<PricingFieldKey, string>> = {};
	let parsedPatch: Record<string, unknown> = {};
	try {
		if (override.pricing_patch) parsedPatch = JSON.parse(override.pricing_patch);
	} catch {
		// malformed patch — leave values empty
	}
	// Existing overrides are read leniently: an unrecognized key the API stored
	// is carried through rather than dropped on save. Unsafe keys are the one
	// exception, since assigning them here would mutate the prototype instead
	// of storing anything.
	const preservedPatch: Record<string, unknown> = {};
	for (const [key, val] of Object.entries(parsedPatch)) {
		if (isUnsafePatchKey(key)) continue;
		if (patchKeys.includes(key as PricingFieldKey) && typeof val === "number") {
			values[key as PricingFieldKey] = String(val);
		} else {
			preservedPatch[key] = val;
		}
	}
	const scopeKind = resolveScopeKind(override);

	const scopeRoot: ScopeRoot =
		scopeKind === "virtual_key" || scopeKind === "virtual_key_provider" || scopeKind === "virtual_key_provider_key"
			? "virtual_key"
			: scopeKind === "user" || scopeKind === "user_provider" || scopeKind === "user_provider_key"
				? "user"
				: "global";

	return {
		name: override.name ?? "",
		scopeRoot,
		userID: override.user_id ?? "",
		virtualKeyID: override.virtual_key_id ?? "",
		providerID: override.provider_id ?? "",
		providerKeyID: override.provider_key_id ?? "",
		matchType: override.match_type,
		pattern: override.pattern,
		requestTypes: override.request_types ?? [],
		pricingValues: values,
		preservedPatch,
	};
}

function resolveScopeKind(override: PricingOverride): PricingOverrideScopeKind {
	if (
		override.scope_kind === "global" ||
		override.scope_kind === "provider" ||
		override.scope_kind === "provider_key" ||
		override.scope_kind === "virtual_key" ||
		override.scope_kind === "virtual_key_provider" ||
		override.scope_kind === "virtual_key_provider_key" ||
		override.scope_kind === "user" ||
		override.scope_kind === "user_provider" ||
		override.scope_kind === "user_provider_key"
	) {
		return override.scope_kind;
	}
	if (override.virtual_key_id) {
		if (override.provider_key_id) return "virtual_key_provider_key";
		if (override.provider_id) return "virtual_key_provider";
		return "virtual_key";
	}
	if (override.user_id) {
		if (override.provider_key_id) return "user_provider_key";
		if (override.provider_id) return "user_provider";
		return "user";
	}
	if (override.provider_key_id) return "provider_key";
	if (override.provider_id) return "provider";
	return "global";
}

function deriveScopeKind(form: FormState): PricingOverrideScopeKind {
	if (form.scopeRoot === "virtual_key") {
		if (form.providerKeyID) return "virtual_key_provider_key";
		if (form.providerID) return "virtual_key_provider";
		return "virtual_key";
	}
	if (form.scopeRoot === "user") {
		if (form.providerKeyID) return "user_provider_key";
		if (form.providerID) return "user_provider";
		return "user";
	}
	if (form.providerKeyID) return "provider_key";
	if (form.providerID) return "provider";
	return "global";
}

export function patchSummary(override: PricingOverride): string {
	let parsed: Record<string, unknown> = {};
	try {
		if (override.pricing_patch) parsed = JSON.parse(override.pricing_patch);
	} catch {
		// ignore
	}
	const keys = Object.keys(parsed) as PricingFieldKey[];
	if (keys.length === 0) return "None";
	const labels = keys.map((key) => (fieldLabelKeyByKey[key] ? i18n.t(fieldLabelKeyByKey[key], { ns: "models" }) : key));
	if (labels.length <= 2) return labels.join(", ");
	return `${labels.slice(0, 2).join(", ")} +${labels.length - 2} more`;
}

export function renderFields(
	fields: ReadonlyArray<{ key: PricingFieldKey; labelKey: ParseKeys<"models"> }>,
	form: FormState,
	setForm: Dispatch<SetStateAction<FormState>>,
	errors: FieldErrors,
	onFieldChange?: () => void,
) {
	return (
		<div className="grid grid-cols-1 gap-4 md:grid-cols-2">
			{fields.map((field) => (
				<div key={field.key} className="space-y-2 pb-1">
					<Label>{i18n.t(field.labelKey, { ns: "models" })}</Label>
					<Input
						data-testid={`pricing-override-field-input-${field.key}`}
						type="text"
						inputMode="decimal"
						className={cn(form.pricingValues[field.key]?.trim() && "ring-primary/40 ring-1")}
						value={form.pricingValues[field.key] ?? ""}
						onChange={(e) => {
							onFieldChange?.();
							setForm((prev) => ({
								...prev,
								pricingValues: { ...prev.pricingValues, [field.key]: e.target.value },
							}));
						}}
					/>
					{errors[field.key] && <p className="text-destructive text-xs">{errors[field.key]}</p>}
				</div>
			))}
		</div>
	);
}

// An override with no provider applies across all of them; the form spells that absence as
// a sentinel so the control has something to show. Module level for a stable identity.
const ALL_PROVIDERS_VALUE = "__none__";

interface PricingOverrideDrawerProps {
	open: boolean;
	onOpenChange: (open: boolean) => void;
	editingOverride?: PricingOverride | null;
	// Prefills the create form from an existing override. Saving always creates a new one.
	duplicateSource?: PricingOverride | null;
	scopeLock?: {
		scopeKind: PricingOverrideScopeKind;
		userID?: string;
		virtualKeyID?: string;
		providerID?: string;
		providerKeyID?: string;
		label?: string;
	};
	onSaved?: () => void;
}

function isCompleteScopeLock(scopeLock?: PricingOverrideDrawerProps["scopeLock"]): boolean {
	if (!scopeLock) return false;
	switch (scopeLock.scopeKind) {
		case "global":
			return true;
		case "provider":
			return Boolean(scopeLock.providerID);
		case "provider_key":
			return Boolean(scopeLock.providerKeyID);
		case "virtual_key":
			return Boolean(scopeLock.virtualKeyID);
		case "virtual_key_provider":
			return Boolean(scopeLock.virtualKeyID && scopeLock.providerID);
		case "virtual_key_provider_key":
			return Boolean(scopeLock.virtualKeyID && scopeLock.providerID && scopeLock.providerKeyID);
		case "user":
			return Boolean(scopeLock.userID);
		case "user_provider":
			return Boolean(scopeLock.userID && scopeLock.providerID);
		case "user_provider_key":
			return Boolean(scopeLock.userID && scopeLock.providerID && scopeLock.providerKeyID);
		default:
			return false;
	}
}

export default function PricingOverrideSheet({
	open,
	onOpenChange,
	editingOverride,
	duplicateSource,
	scopeLock,
	onSaved,
}: PricingOverrideDrawerProps) {
	const { t } = useTranslation("models");
	const { t: tc } = useTranslation("common");
	const { t: tObs } = useTranslation("observability");
	const allProvidersOption = useMemo(() => ({ value: ALL_PROVIDERS_VALUE, label: t("customPricing.allProvidersLower") }), [t]);
	const { data: providersData, isLoading: isProvidersLoading, error: providersError } = useGetProvidersQuery();
	const { data: allKeysData = [] } = useGetAllKeysQuery();
	const [createOverride, { isLoading: isCreating }] = useCreatePricingOverrideMutation();
	const [updateOverride, { isLoading: isPatching }] = useUpdatePricingOverrideMutation();
	// Reached by a deep link or a stale page too, so the save checks the permission
	// it needs rather than trusting whoever opened the sheet.
	const canSave = useRbac(RbacResource.Settings, editingOverride ? RbacOperation.Update : RbacOperation.Create);

	const methods = useForm<FormState>({ defaultValues: defaultFormState });
	const { control, handleSubmit, setValue, watch, reset, getValues, setError, clearErrors } = methods;

	const [jsonPatch, setJSONPatch] = useState("");
	const [jsonError, setJSONError] = useState<string>();
	const jsonEditingRef = useRef(false);
	const prevOpenRef = useRef(false);
	const [requestTypePopoverOpen, setRequestTypePopoverOpen] = useState(false);

	const isSaving = isCreating || isPatching;

	const scopeRoot = watch("scopeRoot");
	const providerID = watch("providerID");
	const providerKeyID = watch("providerKeyID");
	const virtualKeyID = watch("virtualKeyID");
	const userID = watch("userID");
	const matchType = watch("matchType");
	const requestTypes = watch("requestTypes");
	const pricingValues = watch("pricingValues");
	const preservedPatch = watch("preservedPatch");

	// The override the form is filled from. Only editingOverride decides whether a
	// save updates or creates.
	const sourceOverride = editingOverride ?? duplicateSource;

	// A duplicate keeps the scope of its source, so the list's filter must not lock it.
	const shouldLockScope = useMemo(() => !sourceOverride && isCompleteScopeLock(scopeLock), [sourceOverride, scopeLock]);

	// Registered by the downstream build at module load; undefined in builds
	// without a user directory, which hides the "User" scope root.
	const UserPicker = getUserPicker();

	const providerKeyOptions = useMemo(
		() =>
			allKeysData.map((key) => ({
				id: key.key_id,
				providerName: key.provider,
				label: key.name || key.key_id,
			})),
		[allKeysData],
	);
	const providerScopedKeyOptions = useMemo(
		() => providerKeyOptions.filter((key) => key.providerName === providerID),
		[providerKeyOptions, providerID],
	);

	// Hydrate the form only when the sheet transitions from closed → open.
	// This prevents providerKeyOptions refetches from resetting unsaved edits.
	useEffect(() => {
		const wasOpen = prevOpenRef.current;
		prevOpenRef.current = open;
		if (!open || wasOpen) return;

		jsonEditingRef.current = false;
		setJSONError(undefined);
		if (sourceOverride) {
			const state = toFormState(sourceOverride);
			// An unnamed source stays unnamed, so the required check asks for a name.
			if (!editingOverride && state.name) {
				const suffixLength = Array.from(tc("copyOfName", { name: "" })).length;
				const base = Array.from(state.name)
					.slice(0, MAX_NAME_LENGTH - suffixLength)
					.join("");
				state.name = tc("copyOfName", { name: base });
			}
			// For provider_key scopes, provider_id is not stored in the DB (it's implicit from
			// the key). Derive it from providerKeyOptions so the provider selector renders and
			// the filtered key list shows the pre-selected key correctly.
			if (!state.providerID && state.providerKeyID) {
				const match = providerKeyOptions.find((k) => k.id === state.providerKeyID);
				if (match) state.providerID = match.providerName;
			}
			reset(state);
			return;
		}
		if (shouldLockScope && scopeLock) {
			reset({
				...defaultFormState,
				userID: scopeLock.userID ?? "",
				virtualKeyID: scopeLock.virtualKeyID ?? "",
				providerID: scopeLock.providerID ?? "",
				providerKeyID: scopeLock.providerKeyID ?? "",
				scopeRoot:
					scopeLock.scopeKind === "virtual_key" ||
					scopeLock.scopeKind === "virtual_key_provider" ||
					scopeLock.scopeKind === "virtual_key_provider_key"
						? "virtual_key"
						: scopeLock.scopeKind === "user" || scopeLock.scopeKind === "user_provider" || scopeLock.scopeKind === "user_provider_key"
							? "user"
							: "global",
			});
			return;
		}
		reset(defaultFormState);
	}, [open, editingOverride, sourceOverride, scopeLock, shouldLockScope, providerKeyOptions, reset, tc]);

	// When providerKeyOptions loads after the sheet is already open on an existing override,
	// backfill the derived providerID without resetting the rest of the form.
	useEffect(() => {
		if (!open || !sourceOverride) return;
		const currentProviderID = getValues("providerID");
		const currentProviderKeyID = getValues("providerKeyID");
		if (currentProviderID || !currentProviderKeyID) return;
		const match = providerKeyOptions.find((k) => k.id === currentProviderKeyID);
		if (!match) return;
		setValue("providerID", match.providerName);
	}, [providerKeyOptions, open, sourceOverride, getValues, setValue]);

	const resolvedScopeKind = useMemo(() => {
		if (shouldLockScope && scopeLock?.scopeKind) return scopeLock.scopeKind;
		return deriveScopeKind({ scopeRoot, providerID, providerKeyID } as FormState);
	}, [scopeLock, shouldLockScope, scopeRoot, providerID, providerKeyID]);

	const resolvedVirtualKeyID = useMemo(() => {
		if (shouldLockScope) return scopeLock?.virtualKeyID;
		return scopeRoot === "virtual_key" ? virtualKeyID || undefined : undefined;
	}, [scopeLock, shouldLockScope, scopeRoot, virtualKeyID]);

	const resolvedUserID = useMemo(() => {
		if (shouldLockScope) return scopeLock?.userID;
		return scopeRoot === "user" ? userID.trim() || undefined : undefined;
	}, [scopeLock, shouldLockScope, scopeRoot, userID]);

	const resolvedProviderID = useMemo(() => {
		if (shouldLockScope) return scopeLock?.providerID;
		return providerID || undefined;
	}, [scopeLock, shouldLockScope, providerID]);

	const resolvedProviderKeyID = useMemo(() => {
		if (shouldLockScope) return scopeLock?.providerKeyID;
		return providerKeyID || undefined;
	}, [scopeLock, shouldLockScope, providerKeyID]);

	const pricingFieldErrors = useMemo<FieldErrors>(() => {
		const errs: FieldErrors = {};
		for (const key of patchKeys) {
			const err = pricingFieldError(key, pricingValues[key]);
			if (err) errs[key] = err;
		}
		return errs;
	}, [pricingValues]);

	useEffect(() => {
		if (!jsonEditingRef.current) {
			const { patch } = buildPatchFromForm(getValues());
			const json = Object.keys(patch).length > 0 ? JSON.stringify(patch, null, 2) : "";
			setJSONPatch(json);
			setJSONError(undefined);
		}
	}, [pricingValues, preservedPatch, getValues]);

	const handleJSONChange = useCallback(
		(value: string) => {
			jsonEditingRef.current = true;
			setJSONPatch(value);
			const trimmed = value.trim();
			if (!trimmed) {
				setJSONError(undefined);
				setValue("preservedPatch", {});
				setValue("pricingValues", {});
				return;
			}
			try {
				const parsed = JSON.parse(trimmed);
				if (parsed == null || typeof parsed !== "object" || Array.isArray(parsed)) {
					setJSONError(t("customPricing.patchMustBeObject"));
					return;
				}
				const newPricingValues: Partial<Record<PricingFieldKey, string>> = {};
				const newPreserved: Record<string, unknown> = {};
				for (const [key, val] of Object.entries(parsed)) {
					if (isUnsafePatchKey(key)) {
						setJSONError(t("customPricing.unsupportedField", { key }));
						return;
					}
					// Keys the form cannot render as a number (today only the
					// peak_hours schedule object) ride through untouched so an
					// override authored via the API stays editable here. Anything
					// else unrecognized is a typo and is rejected: the pricing
					// engine ignores unknown keys, so accepting one would save a
					// setting that silently never takes effect.
					if (!patchKeys.includes(key as PricingFieldKey)) {
						if (!PRESERVED_PATCH_KEYS.includes(key)) {
							setJSONError(t("customPricing.unknownField", { key }));
							return;
						}
						newPreserved[key] = val;
						continue;
					}
					if (typeof val !== "number" || Number.isNaN(val)) {
						setJSONError(t("customPricing.fieldMustBeNumber", { key }));
						return;
					}
					const err = pricingFieldError(key as PricingFieldKey, String(val));
					if (err) {
						setJSONError(t("customPricing.fieldError", { key, error: err }));
						return;
					}
					newPricingValues[key as PricingFieldKey] = String(val);
				}
				setJSONError(undefined);
				setValue("preservedPatch", newPreserved);
				setValue("pricingValues", newPricingValues);
			} catch {
				setJSONError(t("customPricing.invalidJson"));
			}
		},
		[setValue, t],
	);

	const handleFieldChange = useCallback(() => {
		jsonEditingRef.current = false;
	}, []);

	const handleCloseDrawer = () => {
		onOpenChange(false);
		setRequestTypePopoverOpen(false);
	};

	const onSubmit = async (data: FormState) => {
		let hasErrors = false;

		if (
			!shouldLockScope &&
			(resolvedScopeKind === "virtual_key" ||
				resolvedScopeKind === "virtual_key_provider" ||
				resolvedScopeKind === "virtual_key_provider_key") &&
			!resolvedVirtualKeyID
		) {
			setError("virtualKeyID", { message: t("customPricing.virtualKeyRequired") });
			hasErrors = true;
		}

		if (
			!shouldLockScope &&
			(resolvedScopeKind === "user" || resolvedScopeKind === "user_provider" || resolvedScopeKind === "user_provider_key") &&
			!resolvedUserID
		) {
			setError("userID", { message: t("customPricing.userIdRequired") });
			hasErrors = true;
		}

		const pError = patternError(data.matchType, data.pattern);
		if (pError) {
			setError("pattern", { message: pError });
			hasErrors = true;
		}

		if (data.requestTypes.length === 0) {
			setError("requestTypes", { message: t("customPricing.requestTypesRequired") });
			hasErrors = true;
		}

		if (Object.keys(pricingFieldErrors).length > 0) {
			setError("pricingValues", { message: t("customPricing.fixPricingErrors") });
			hasErrors = true;
		} else {
			const { patch } = buildPatchFromForm(data);
			if (Object.keys(patch).length === 0) {
				setError("pricingValues", { message: t("customPricing.atLeastOneField") });
				hasErrors = true;
			}
		}

		if (hasErrors || jsonError) return;

		const { patch } = buildPatchFromForm(data);
		let scopedUserID: string | undefined;
		let scopedVirtualKeyID: string | undefined;
		let scopedProviderID: string | undefined;
		let scopedProviderKeyID: string | undefined;

		switch (resolvedScopeKind) {
			case "global":
				break;
			case "provider":
				scopedProviderID = resolvedProviderID;
				break;
			case "provider_key":
				scopedProviderKeyID = resolvedProviderKeyID;
				break;
			case "virtual_key":
				scopedVirtualKeyID = resolvedVirtualKeyID;
				break;
			case "virtual_key_provider":
				scopedVirtualKeyID = resolvedVirtualKeyID;
				scopedProviderID = resolvedProviderID;
				break;
			case "virtual_key_provider_key":
				scopedVirtualKeyID = resolvedVirtualKeyID;
				scopedProviderID = resolvedProviderID;
				scopedProviderKeyID = resolvedProviderKeyID;
				break;
			case "user":
				scopedUserID = resolvedUserID;
				break;
			case "user_provider":
				scopedUserID = resolvedUserID;
				scopedProviderID = resolvedProviderID;
				break;
			case "user_provider_key":
				scopedUserID = resolvedUserID;
				scopedProviderID = resolvedProviderID;
				scopedProviderKeyID = resolvedProviderKeyID;
				break;
		}

		const requestPayload: CreatePricingOverrideRequest = {
			name: data.name.trim(),
			scope_kind: resolvedScopeKind,
			user_id: scopedUserID,
			virtual_key_id: scopedVirtualKeyID,
			provider_id: scopedProviderID,
			provider_key_id: scopedProviderKeyID,
			match_type: data.matchType,
			pattern: data.pattern.trim(),
			request_types: data.requestTypes,
			patch,
		};

		try {
			if (editingOverride) {
				await updateOverride({ id: editingOverride.id, data: requestPayload }).unwrap();
				toast.success(t("customPricing.updatedSuccess"));
			} else {
				await createOverride(requestPayload).unwrap();
				toast.success(t("customPricing.createdSuccess"));
			}
			handleCloseDrawer();
			onSaved?.();
		} catch (error) {
			toast.error(t("customPricing.failedSave"), { description: getErrorMessage(error) });
		}
	};

	return (
		<Sheet open={open} onOpenChange={(o) => (o ? onOpenChange(true) : handleCloseDrawer())}>
			<SheetContent
				resizeKey="pricing-override"
				side="right"
				className="dark:bg-card flex w-full flex-col overflow-x-hidden bg-white p-0 pt-4 sm:max-w-2xl"
			>
				<SheetHeader className="flex flex-col items-start py-4" headerClassName="mb-0 sticky -top-4 bg-card z-10 px-4 md:px-8">
					<SheetTitle className="">{editingOverride ? t("customPricing.editTitle") : t("customPricing.createTitle")}</SheetTitle>
				</SheetHeader>

				<Form {...methods}>
					<form onSubmit={handleSubmit(onSubmit)} className="flex min-h-0 flex-1 flex-col">
						<div className="flex-1 space-y-6 px-4 pb-4 md:px-8">
							<div className="space-y-4">
								<FormField
									control={control}
									name="name"
									rules={{ required: t("customPricing.nameRequired") }}
									render={({ field }) => (
										<FormItem>
											<FormLabel>
												{t("customPricing.nameStar")} <span className="text-red-500">*</span>
											</FormLabel>
											<FormControl>
												<Input data-testid="pricing-override-name-input" placeholder={t("customPricing.namePlaceholder")} {...field} />
											</FormControl>
											<FormMessage />
										</FormItem>
									)}
								/>

								{shouldLockScope && scopeLock ? (
									<div className="space-y-2">
										<Label htmlFor="pricing-override-scope-lock-input">{t("customPricing.scope")}</Label>
										<Input
											id="pricing-override-scope-lock-input"
											data-testid="pricing-override-scope-lock-input"
											value={scopeLock.label ?? scopeLock.scopeKind}
											readOnly
										/>
									</div>
								) : (
									<>
										<FormField
											control={control}
											name="scopeRoot"
											render={({ field }) => (
												<FormItem>
													<FormLabel>{t("customPricing.scopeRoot")}</FormLabel>
													<Select
														value={field.value}
														onValueChange={(value: ScopeRoot) => {
															field.onChange(value);
															setValue("virtualKeyID", "");
															setValue("userID", "");
															clearErrors("virtualKeyID");
															clearErrors("userID");
														}}
													>
														<FormControl>
															<SelectTrigger data-testid="pricing-override-scope-root-select" className="w-full">
																<SelectValue />
															</SelectTrigger>
														</FormControl>
														<SelectContent>
															<SelectItem value="global">{t("customPricing.global")}</SelectItem>
															<SelectItem value="virtual_key">{t("customPricing.virtualKeyLower")}</SelectItem>
															{(UserPicker || scopeRoot === "user") && <SelectItem value="user">{t("customPricing.user")}</SelectItem>}
														</SelectContent>
													</Select>
												</FormItem>
											)}
										/>

										{scopeRoot === "user" && (
											<FormField
												control={control}
												name="userID"
												render={({ field }) => (
													<FormItem>
														<FormLabel>
															{t("customPricing.user")} <span className="text-red-500">*</span>
														</FormLabel>
														<FormControl>
															{UserPicker ? (
																<UserPicker
																	value={field.value}
																	onChange={(value) => {
																		field.onChange(value);
																		clearErrors("userID");
																	}}
																	fallbackOption={
																		sourceOverride?.user_id ? { value: sourceOverride.user_id, label: sourceOverride.user_id } : null
																	}
																/>
															) : (
																// No user directory in this build: keep a plain input so
																// existing user-scoped overrides remain editable.
																<Input
																	data-testid="pricing-override-user-id-input"
																	placeholder={t("customPricing.governanceUserId")}
																	{...field}
																	onChange={(e) => {
																		field.onChange(e);
																		clearErrors("userID");
																	}}
																/>
															)}
														</FormControl>
														<FormMessage />
													</FormItem>
												)}
											/>
										)}

										{scopeRoot === "virtual_key" && (
											<FormField
												control={control}
												name="virtualKeyID"
												render={({ field }) => (
													<FormItem>
														<FormLabel>
															{t("customPricing.virtualKeyLower")} <span className="text-red-500">*</span>
														</FormLabel>
														<FormControl>
															<VirtualKeySelector
																value={field.value}
																onChange={(value) => {
																	field.onChange(value);
																	setValue("providerID", "");
																	setValue("providerKeyID", "");
																	clearErrors("virtualKeyID");
																}}
																fallbackOption={
																	sourceOverride?.virtual_key_id
																		? { value: sourceOverride.virtual_key_id, label: sourceOverride.virtual_key_id }
																		: null
																}
																placeholder={t("customPricing.selectVirtualKey")}
															/>
														</FormControl>
														<FormMessage />
													</FormItem>
												)}
											/>
										)}

										<div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
											<FormField
												control={control}
												name="providerID"
												render={({ field }) => (
													<FormItem>
														<FormLabel>{t("customPricing.provider")}</FormLabel>
														<FormControl>
															<ProviderSelector
																data-testid="pricing-override-provider-select"
																allOption={allProvidersOption}
																value={field.value || ALL_PROVIDERS_VALUE}
																onChange={(value: string) => {
																	field.onChange(value === ALL_PROVIDERS_VALUE ? "" : value);
																	setValue("providerKeyID", "");
																}}
																disabled={isProvidersLoading || !!providersError}
															/>
														</FormControl>
														{providersError ? (
															<p className="text-destructive mt-1 text-xs">
																{t("customPricing.failedLoadProviders", { message: getErrorMessage(providersError) })}
															</p>
														) : null}
													</FormItem>
												)}
											/>

											{providerID ? (
												<FormField
													control={control}
													name="providerKeyID"
													render={({ field }) => (
														<FormItem>
															<FormLabel>{t("customPricing.providerKey")}</FormLabel>
															<FormControl>
																<ComboboxSelect
																	data-testid="pricing-override-provider-key-select"
																	options={providerScopedKeyOptions.map((option) => ({ label: option.label, value: option.id }))}
																	value={field.value || null}
																	onValueChange={(value) => field.onChange(value ?? "")}
																	placeholder={t("customPricing.allProviderKeys")}
																	noPortal
																	className="h-9"
																/>
															</FormControl>
														</FormItem>
													)}
												/>
											) : (
												<div />
											)}
										</div>
									</>
								)}
							</div>

							<div className="space-y-2">
								<div className="grid grid-cols-[1fr_2fr] gap-2">
									<FormField
										control={control}
										name="matchType"
										render={({ field }) => (
											<FormItem>
												<FormLabel>{t("customPricing.matchType")}</FormLabel>
												<Select
													value={field.value}
													onValueChange={(value: PricingOverrideMatchType) => {
														field.onChange(value);
														clearErrors("pattern");
													}}
												>
													<FormControl>
														<SelectTrigger data-testid="pricing-override-match-type-select" className="w-full">
															<SelectValue placeholder={t("customPricing.selectMatchType")} />
														</SelectTrigger>
													</FormControl>
													<SelectContent>
														<SelectItem value="exact">{t("modelCatalog.exact")}</SelectItem>
														<SelectItem value="wildcard">{t("customPricing.wildcard")}</SelectItem>
													</SelectContent>
												</Select>
											</FormItem>
										)}
									/>
									<FormField
										control={control}
										name="pattern"
										render={({ field }) => (
											<FormItem>
												<FormLabel>
													{t("customPricing.pattern")} <span className="text-red-500">*</span>
												</FormLabel>
												<FormControl>
													<Input
														data-testid="pricing-override-pattern-input"
														placeholder={
															matchType === "exact"
																? t("customPricing.patternExactPlaceholder")
																: t("customPricing.patternWildcardPlaceholder")
														}
														{...field}
														onChange={(e) => {
															field.onChange(e);
															clearErrors("pattern");
														}}
													/>
												</FormControl>
												<FormMessage />
											</FormItem>
										)}
									/>
								</div>
							</div>

							<FormField
								control={control}
								name="requestTypes"
								render={({ field }) => (
									<FormItem>
										<FormLabel>
											{t("customPricing.requestTypes")} <span className="text-red-500">*</span>
										</FormLabel>
										<Popover open={requestTypePopoverOpen} onOpenChange={setRequestTypePopoverOpen} modal={false}>
											<PopoverTrigger asChild>
												<FormControl>
													<Button
														data-testid="pricing-override-request-types-btn"
														type="button"
														variant="outline"
														className="h-10 w-full justify-between"
													>
														<span className="truncate text-left">
															{field.value.length > 0 ? (
																field.value.map((rt) => getRequestTypeLabel(rt, tObs)).join(", ")
															) : (
																<span className="text-muted-foreground">{t("customPricing.selectRequestTypes")}</span>
															)}
														</span>
														<ChevronDown className="h-4 w-4 shrink-0" />
													</Button>
												</FormControl>
											</PopoverTrigger>
											<PopoverContent align="start" className="w-[320px] p-2">
												<div className="max-h-72 space-y-1 overflow-y-auto" onWheel={(e) => e.stopPropagation()}>
													{REQUEST_TYPE_GROUPS.map((group) => (
														<div key={group.labelKey}>
															<div className="text-muted-foreground px-2 py-1 text-xs font-medium">{t(group.labelKey)}</div>
															{group.types.map((requestType) => {
																const checked = field.value.includes(requestType as RequestType);
																return (
																	<label
																		key={requestType}
																		className="hover:bg-muted flex cursor-pointer items-center gap-2 rounded-sm px-2 py-1.5 text-sm"
																	>
																		<Checkbox
																			data-testid={`pricing-override-request-type-checkbox-${requestType}`}
																			checked={checked}
																			onCheckedChange={() => {
																				const current = field.value;
																				const next = current.includes(requestType as RequestType)
																					? current.filter((item) => item !== requestType)
																					: [...current, requestType as RequestType];
																				field.onChange(next);
																				if (next.length > 0) clearErrors("requestTypes");
																			}}
																		/>
																		<span>{getRequestTypeLabel(requestType, tObs)}</span>
																	</label>
																);
															})}
														</div>
													))}
												</div>
												<div className="mt-2 flex justify-end">
													<Button
														data-testid="pricing-override-request-types-clear-btn"
														type="button"
														size="sm"
														variant="ghost"
														onClick={() => field.onChange([])}
													>
														{t("customPricing.clear")}
													</Button>
												</div>
											</PopoverContent>
										</Popover>
										<FormMessage />
									</FormItem>
								)}
							/>

							<FormField
								control={control}
								name="pricingValues"
								render={({ field }) => (
									<FormItem>
										<FormLabel>
											{t("customPricing.pricingFields")} <span className="text-red-500">*</span>{" "}
											<span className="text-muted-foreground text-xs font-normal">{t("customPricing.usdPerUnit")}</span>
										</FormLabel>
										<PricingFieldSelector
											key={open ? (sourceOverride?.id ?? "new") : "closed"}
											values={field.value}
											errors={pricingFieldErrors}
											selectedRequestTypes={requestTypes}
											onChange={(key, value) => {
												handleFieldChange();
												field.onChange({ ...field.value, [key]: value });
												clearErrors("pricingValues");
											}}
											onFieldInteraction={handleFieldChange}
										/>
										<FormMessage />
									</FormItem>
								)}
							/>

							<div className="space-y-2">
								<Label className="text-muted-foreground text-xs">JSON</Label>
								<div className={cn("bg-muted/50 overflow-hidden rounded-md border", jsonError && "border-destructive")}>
									<CodeEditor
										lang="json"
										code={jsonPatch}
										onChange={handleJSONChange}
										minHeight={40}
										maxHeight={200}
										autoResize
										shouldAdjustInitialHeight
										options={{ lineNumbers: "off", scrollBeyondLastLine: false }}
									/>
								</div>
								{jsonError && <p className="text-destructive text-xs">{jsonError}</p>}
							</div>
						</div>

						<div className="bg-card sticky bottom-0 flex justify-end gap-3 border-t px-4 py-4 md:px-7">
							<Button
								data-testid="pricing-override-cancel-btn"
								type="button"
								variant="outline"
								onClick={handleCloseDrawer}
								disabled={isSaving}
							>
								<X className="h-4 w-4" />
								{tc("cancel")}
							</Button>
							<Button
								data-testid="pricing-override-save-btn"
								type="submit"
								disabled={isSaving || !canSave}
								title={canSave ? undefined : t("customPricing.noChangePermission")}
							>
								<Save className="h-4 w-4" />
								{editingOverride ? t("customPricing.updateOverride") : t("customPricing.saveOverride")}
							</Button>
						</div>
					</form>
				</Form>
			</SheetContent>
		</Sheet>
	);
}