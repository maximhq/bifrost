import { SheetNavigationButtons } from "@/components/sheetNavigationButtons";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { DottedSeparator } from "@/components/ui/separator";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { useSheetNavigation } from "@/hooks/useSheetNavigation";
import { baseRoutingFields } from "@/lib/config/celFieldsRouting";
import { getOperatorLabel } from "@/lib/config/celOperatorsRouting";
import { ProviderIconType, RenderProviderIcon } from "@/lib/constants/icons";
import { getProviderLabel } from "@/lib/constants/logs";
import { useGetEntityQuery } from "@/lib/store/apis/entitiesApi";
import { useGetVirtualKeyQuery } from "@/lib/store/apis/governanceApi";
import { RoutingFallbackWire, RoutingRule } from "@/lib/types/routingRules";
import { entityRbacResource } from "@/lib/utils/entityRbac";
import { isEntityTypeScope, useScopeLabel } from "@/lib/hooks/useRoutingScopes";
import { normalizeFallback, summarizeTargetsTTFT } from "@/lib/utils/routingRules";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { formatDistanceToNow } from "date-fns";
import { dateFnsLocale } from "@/lib/i18n/dateLocale";
import { Check, Copy, GitMerge, Key } from "lucide-react";
import { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { RuleGroupType, RuleType } from "react-querybuilder";
import { toast } from "sonner";

interface Props {
	rule: RoutingRule | null;
	open: boolean;
	onOpenChange: (open: boolean) => void;
	onNavigate?: (direction: "prev" | "next") => void;
	hasPrev?: boolean;
	hasNext?: boolean;
}

// ─── helpers ────────────────────────────────────────────────────────────────

function getFieldLabel(fieldName: string): string {
	const field = baseRoutingFields.find((f) => f.name === fieldName);
	return field?.label ?? fieldName;
}

function formatRuleValue(value: any): string {
	if (Array.isArray(value)) return value.join(", ");
	if (typeof value === "string") return value;
	return String(value ?? "");
}

// Resolves a rule's scope_id to a display name. Each scope fetches only the one
// entity it needs — the rule points at a single id, so pulling the full list to
// find one name is wasted payload. A caller without View on the scope's entity
// skips the lookup and gets no name.
function useScopeName(scope: string, scopeId?: string): string | undefined {
	const canReadEntity = useRbac(entityRbacResource(scope), RbacOperation.View);
	const hasVirtualKeysAccess = useRbac(RbacResource.VirtualKeys, RbacOperation.View);
	// Team, customer and other entity type scopes are records, read through the entity API.
	const isEntityScope = scope === "team" || scope === "customer" || isEntityTypeScope(scope);
	const { data: entityData } = useGetEntityQuery(
		{ entityType: scope, entityId: scopeId as string },
		{ skip: !isEntityScope || !scopeId || !canReadEntity },
	);
	const { data: vkData } = useGetVirtualKeyQuery(scopeId as string, {
		skip: scope !== "virtual_key" || !scopeId || !hasVirtualKeysAccess,
	});

	return useMemo(() => {
		if (!scopeId) return undefined;
		if (isEntityScope) return entityData?.entity?.name;
		if (scope === "virtual_key") return vkData?.virtual_key?.name;
		return undefined;
	}, [scope, scopeId, isEntityScope, entityData, vkData]);
}

// ─── copy button ─────────────────────────────────────────────────────────────

function CopyButton({ value, label, testId }: { value: string; label?: string; testId: string }) {
	const { t } = useTranslation("models");
	const [copied, setCopied] = useState(false);
	const copyLabel = label ?? t("routing.value");

	const handleCopy = async () => {
		try {
			await navigator.clipboard.writeText(value);
			setCopied(true);
			setTimeout(() => setCopied(false), 1500);
		} catch {
			toast.error(t("routing.failedCopy"));
		}
	};

	return (
		<Tooltip>
			<TooltipTrigger asChild>
				<Button
					type="button"
					variant="ghost"
					size="icon"
					className="h-6 w-6 shrink-0"
					onClick={handleCopy}
					aria-label={copied ? t("routing.valueCopied", { label: copyLabel }) : t("routing.copyValue", { label: copyLabel })}
					data-testid={testId}
				>
					{copied ? <Check className="h-3.5 w-3.5 text-green-500" /> : <Copy className="h-3.5 w-3.5" />}
				</Button>
			</TooltipTrigger>
			<TooltipContent>{copied ? t("routing.copied") : t("routing.copyValue", { label: copyLabel })}</TooltipContent>
		</Tooltip>
	);
}

// ─── condition rendering ─────────────────────────────────────────────────────

function ConditionRow({ rule }: { rule: RuleType }) {
	const { t } = useTranslation("models");
	const fieldLabel = getFieldLabel(rule.field);
	const opLabel = getOperatorLabel(rule.operator);
	const value = formatRuleValue(rule.value);
	const isExistence = rule.operator === "null" || rule.operator === "notNull";

	// Detect header/param fields for richer display
	const isHeader = rule.field.startsWith("headers[") || rule.field === "headers";
	const isParam = rule.field.startsWith("params[") || rule.field === "params";
	const keyMatch = rule.field.match(/\["([^"]+)"\]/);
	// Bare field (e.g. headers / params) may encode key:value in the value string
	const bareKeyValue =
		!keyMatch && (isHeader || isParam) && value
			? value.includes(":")
				? {
						key: value.slice(0, value.indexOf(":")),
						val: value.slice(value.indexOf(":") + 1),
					}
				: { key: value, val: "" }
			: null;
	const keyName = keyMatch?.[1] ?? bareKeyValue?.key;
	const displayValue = bareKeyValue !== null ? bareKeyValue.val : value;

	return (
		<div className="flex items-start gap-1.5 px-3 py-2 text-xs">
			<div className="flex min-w-0 flex-1 flex-wrap items-center gap-1.5">
				<Badge variant="outline" className="shrink-0 font-medium">
					{isHeader && keyName ? (
						<span className="flex items-center gap-1">
							<span className="text-muted-foreground font-normal">{t("routing.header")}</span>
							<span className="font-mono">{keyName}</span>
						</span>
					) : isParam && keyName ? (
						<span className="flex items-center gap-1">
							<span className="text-muted-foreground font-normal">{t("routing.param")}</span>
							<span className="font-mono">{keyName}</span>
						</span>
					) : (
						fieldLabel
					)}
				</Badge>
				<span className="text-muted-foreground shrink-0">{opLabel}</span>
				{!isExistence && displayValue && (
					<code className="bg-muted text-foreground rounded px-1.5 py-0.5 font-mono break-all">{displayValue}</code>
				)}
			</div>
		</div>
	);
}

function CombinatorPill({ combinator }: { combinator: string }) {
	return (
		<div className="flex items-center gap-1.5 px-3">
			<div className="bg-border h-px flex-1" />
			<span className="text-muted-foreground text-[10px] font-semibold uppercase">{combinator}</span>
			<div className="bg-border h-px flex-1" />
		</div>
	);
}

function ConditionGroup({ group, depth = 0 }: { group: RuleGroupType; depth?: number }) {
	const { t } = useTranslation("models");
	const rules = group.rules ?? [];
	if (rules.length === 0) return null;

	const content = rules.map((rule, i) => (
		<div key={i}>
			{i > 0 && <CombinatorPill combinator={group.combinator} />}
			{"combinator" in rule ? <ConditionGroup group={rule as RuleGroupType} depth={depth + 1} /> : <ConditionRow rule={rule as RuleType} />}
		</div>
	));

	if (depth === 0) return <div className="rounded-md border py-1">{content}</div>;

	return (
		<div className="border-foreground/25 relative mx-3 my-1 rounded border border-dashed py-1">
			<span className="bg-background text-muted-foreground absolute -top-2 right-2 rounded px-1 text-[10px] font-medium">
				{t("routing.group")}
			</span>
			{content}
		</div>
	);
}

// ─── target card ─────────────────────────────────────────────────────────────

function TargetCard({ target, total }: { target: RoutingRule["targets"][0]; index: number; total: number }) {
	const { t } = useTranslation("models");
	const providerLabel = target.provider ? getProviderLabel(target.provider) : t("routing.incomingProvider");
	const weightPercent = total > 0 ? Math.round(target.weight * 100) : 0;

	return (
		<div className="space-y-2 rounded-lg border p-3">
			<div className="flex items-center justify-between">
				<div className="flex items-center gap-2.5">
					{target.provider && <RenderProviderIcon provider={target.provider as ProviderIconType} size="sm" className="h-5 w-5 shrink-0" />}
					<div className="flex flex-col">
						<span className="text-sm font-medium">{providerLabel}</span>
						{target.model ? (
							<span className="text-muted-foreground font-mono text-xs">{target.model}</span>
						) : (
							<span className="text-muted-foreground text-xs">{t("routing.incomingModel")}</span>
						)}
					</div>
				</div>
				<Tooltip>
					<TooltipTrigger asChild>
						<div className="flex cursor-default items-center gap-1.5">
							<div className="bg-muted h-1.5 w-16 overflow-hidden rounded-full">
								<div className="bg-primary h-full rounded-full transition-all" style={{ width: `${weightPercent}%` }} />
							</div>
							<span className="text-muted-foreground w-8 text-right font-mono text-xs">{weightPercent}%</span>
						</div>
					</TooltipTrigger>
					<TooltipContent>{t("routing.weightRaw", { weight: target.weight })}</TooltipContent>
				</Tooltip>
			</div>
			{target.key_id && (
				<div className="bg-muted/50 flex items-center gap-1.5 rounded-md px-2 py-1">
					<Key className="text-muted-foreground h-3 w-3 shrink-0" />
					<span className="text-muted-foreground text-xs">{t("routing.pinnedKeyLabel")}</span>
					<code className="truncate font-mono text-xs">{target.key_id}</code>
					<CopyButton value={target.key_id} label={t("routing.copyKeyId")} testId="routing-rule-copy-key-id-btn" />
				</div>
			)}
		</div>
	);
}

// ─── fallback chain ───────────────────────────────────────────────────────────

function FallbackChain({ fallbacks }: { fallbacks: RoutingFallbackWire[] }) {
	const { t } = useTranslation("models");
	return (
		<div className="flex flex-wrap items-center gap-y-2">
			{fallbacks.map((fallback, i) => {
				const { provider, model, key_id } = normalizeFallback(fallback);
				const providerLabel = provider || t("routing.incomingProvider");

				return (
					<div key={i} className="flex items-center">
						{i > 0 && <span className="text-muted-foreground mx-1.5 text-xs">&rarr;</span>}
						<Badge variant="outline" className="gap-1.5 font-normal">
							{provider && <RenderProviderIcon provider={provider as ProviderIconType} size="sm" className="h-3.5 w-3.5 shrink-0" />}
							<span className="font-mono text-xs">{model ? `${providerLabel}/${model}` : providerLabel}</span>
							{key_id && (
								<span
									className="text-muted-foreground flex items-center gap-1 border-l pl-1.5"
									title={t("routing.pinnedKeyTitle", { id: key_id })}
								>
									<Key className="h-3 w-3 shrink-0" />
									<span className="max-w-24 truncate font-mono text-xs">{key_id}</span>
								</span>
							)}
						</Badge>
					</div>
				);
			})}
		</div>
	);
}

// ─── main sheet ──────────────────────────────────────────────────────────────

export function RoutingRuleInfoSheet({ rule, open, onOpenChange, onNavigate, hasPrev = false, hasNext = false }: Props) {
	const { t, i18n } = useTranslation("models");
	const formatTTFT = (targets: RoutingRule["targets"] | undefined) => {
		const { ms, mixed } = summarizeTargetsTTFT(targets);
		if (mixed) return t("routing.ttftMixed");
		return ms ? t("routing.ttftValue", { ms }) : t("routing.off");
	};
	const targets = rule?.targets ?? [];
	const fallbacks = rule?.fallbacks ?? [];
	const hasQuery = rule?.query && (rule.query.rules?.length ?? 0) > 0;
	// A rule can carry a CEL expression without a visual query (e.g. authored via the API).
	// Only claim "matches all requests" when neither is present; otherwise the CEL section speaks for itself.
	const hasCel = !!rule?.cel_expression?.trim();
	const scopeName = useScopeName(rule?.scope ?? "global", rule?.scope_id);
	const getScopeLabel = useScopeLabel();

	const { prev: prevKeys, next: nextKeys } = useSheetNavigation({
		enabled: open,
		hasPrev,
		hasNext,
		onNavigate: (direction) => onNavigate?.(direction),
	});

	return (
		<Sheet open={open} onOpenChange={onOpenChange}>
			<SheetContent
				resizeKey="routing-rule-info"
				className="flex w-full flex-col overflow-x-hidden p-4 sm:max-w-2xl md:p-8"
				data-testid="routing-rule-info"
			>
				{rule && (
					<>
						<SheetHeader className="flex flex-row items-start justify-between gap-1 p-0">
							<div className="flex flex-col items-start gap-1">
								<div className="flex w-full flex-wrap items-center gap-2">
									<SheetTitle className="text-base">{rule.name}</SheetTitle>
									<Badge variant={rule.enabled ? "default" : "secondary"}>
										{rule.enabled ? t("routing.enabled") : t("routing.disabled")}
									</Badge>
									{rule.chain_rule && (
										<Tooltip>
											<TooltipTrigger asChild>
												<Badge variant="outline" className="cursor-default gap-1">
													<GitMerge className="h-3 w-3" />
													{t("routing.chainRuleBadge")}
												</Badge>
											</TooltipTrigger>
											<TooltipContent className="max-w-64">{t("routing.chainRuleTooltip")}</TooltipContent>
										</Tooltip>
									)}
								</div>
								{rule.description && <SheetDescription className="mt-0.5 text-sm">{rule.description}</SheetDescription>}
							</div>
							<SheetNavigationButtons
								hasPrev={hasPrev}
								hasNext={hasNext}
								onNavigate={(dir) => onNavigate?.(dir)}
								prevKeys={prevKeys}
								nextKeys={nextKeys}
								entityLabel="rule"
							/>
						</SheetHeader>

						<div className="-mx-4 space-y-6 overflow-y-auto px-4 pb-8 md:-mx-8 md:px-8">
							{/* Overview */}
							<div className="space-y-3">
								<h3 className="text-sm font-semibold">{t("routing.overview")}</h3>
								<div className="grid gap-3">
									<div className="grid grid-cols-1 items-center gap-4 md:grid-cols-3">
										<span className="text-muted-foreground text-sm">{t("routing.scope")}</span>
										<div className="col-span-2 flex items-center gap-1.5">
											<Badge variant="secondary">{getScopeLabel(rule.scope)}</Badge>
											{scopeName && <span className="text-sm">{scopeName}</span>}
										</div>
									</div>
									<div className="grid grid-cols-1 items-center gap-4 md:grid-cols-3">
										<span className="text-muted-foreground text-sm">{t("routing.priority")}</span>
										<div className="col-span-2">
											<span className="bg-primary text-primary-foreground inline-block rounded px-2.5 py-0.5 text-xs font-medium">
												{rule.priority}
											</span>
										</div>
									</div>
								</div>
							</div>

							<DottedSeparator />

							{/* Conditions */}
							<div className="space-y-3">
								<h3 className="text-sm font-semibold">{t("routing.conditions")}</h3>
								{hasQuery ? (
									<ConditionGroup group={rule.query!} />
								) : hasCel ? (
									<p className="text-muted-foreground text-sm">{t("routing.definedAsCel")}</p>
								) : (
									<p className="text-muted-foreground text-sm">{t("routing.matchesAll")}</p>
								)}

								{/* CEL expression */}
								<div className="space-y-1.5">
									<div className="flex items-center justify-between">
										<span className="text-sm font-semibold">{t("routing.celExpression")}</span>
										<CopyButton value={rule.cel_expression} label={t("routing.copyExpression")} testId="routing-rule-copy-expression-btn" />
									</div>
									<code className="bg-muted/50 block w-full rounded-md border px-3 py-2 font-mono text-xs break-all">
										{rule.cel_expression || <span className="text-muted-foreground italic">true</span>}
									</code>
								</div>
							</div>

							<DottedSeparator />

							{/* Targets */}
							<div className="space-y-3">
								<h3 className="text-sm font-semibold">{t("routing.targetsCount", { count: targets.length })}</h3>
								{targets.length > 0 ? (
									<div className="space-y-2">
										{targets.map((target, i) => (
											<TargetCard key={i} target={target} index={i} total={targets.length} />
										))}
									</div>
								) : (
									<p className="text-muted-foreground text-sm">{t("routing.noTargets")}</p>
								)}
							</div>

							<DottedSeparator />

							{/* Fallback Chain */}
							<div className="space-y-3">
								<h3 className="text-sm font-semibold">{t("routing.fallbackChain")}</h3>
								{fallbacks.length > 0 ? (
									<FallbackChain fallbacks={fallbacks} />
								) : (
									<p className="text-muted-foreground text-sm">{t("routing.noFallbacks")}</p>
								)}
							</div>

							{/* TTFT cutoff */}
							<div className="grid grid-cols-1 items-center gap-4 md:grid-cols-3">
								<span className="text-muted-foreground text-sm">{t("routing.ttftCutoff")}</span>
								<span className="col-span-2 text-sm" data-testid="routing-rule-info-ttft-timeout">
									{formatTTFT(rule.targets)}
								</span>
							</div>

							<DottedSeparator />

							{/* Timestamps */}
							<div className="grid grid-cols-1 gap-4 md:grid-cols-2">
								<div>
									<p className="text-muted-foreground mb-1 text-xs font-medium tracking-wider uppercase">{t("routing.created")}</p>
									<span className="text-sm">
										{formatDistanceToNow(new Date(rule.created_at), {
											addSuffix: true,
											locale: dateFnsLocale(i18n.language),
										})}
									</span>
								</div>
								<div>
									<p className="text-muted-foreground mb-1 text-xs font-medium tracking-wider uppercase">{t("routing.lastUpdated")}</p>
									<span className="text-sm">
										{formatDistanceToNow(new Date(rule.updated_at), {
											addSuffix: true,
											locale: dateFnsLocale(i18n.language),
										})}
									</span>
								</div>
							</div>
						</div>
					</>
				)}
			</SheetContent>
		</Sheet>
	);
}