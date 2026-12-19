import { CopyInlineButton, statusCodeBadgeClass } from "@/app/workspace/logs/views/logHeroStat";
import { Accordion, AccordionContent, AccordionItem, AccordionTrigger } from "@/components/ui/accordion";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle, SheetTrigger } from "@/components/ui/sheet";
import { getLocale } from "@/lib/i18n";
import { cn } from "@/lib/utils";
import { Link } from "@tanstack/react-router";
import { ExternalLinkIcon, InfoIcon } from "lucide-react";
import { memo } from "react";
import { useTranslation } from "react-i18next";
import { usePromptContext } from "../context";
import { runSummary, type RunDetails } from "../utils/runDetails";

function parseBody(value: unknown): unknown {
	if (typeof value !== "string") return value;
	try {
		return JSON.parse(value);
	} catch {
		return value;
	}
}

// Accordion content only mounts when opened, so large payloads stay unformatted until needed.
function Payload({ value, id }: { value: unknown; id: string }) {
	const parsed = Array.isArray(value) ? value.map(parseBody) : parseBody(value);
	const text = typeof parsed === "string" ? parsed : JSON.stringify(parsed, null, 2);
	return (
		<div className="bg-muted/50 relative rounded-sm">
			<div className="absolute top-1 right-1">
				<CopyInlineButton text={text} testId={`inspector-copy-${id}`} />
			</div>
			<pre className="max-h-96 overflow-auto p-3 pr-9 text-xs wrap-anywhere whitespace-pre-wrap">{text}</pre>
		</div>
	);
}

function PayloadSection({ id, label, value }: { id: string; label: string; value: unknown }) {
	if (value == null) return null;
	return (
		<AccordionItem value={id}>
			<AccordionTrigger data-testid={`inspector-${id}`}>{label}</AccordionTrigger>
			<AccordionContent>
				<Payload value={value} id={id} />
			</AccordionContent>
		</AccordionItem>
	);
}

function Stat({ label, value }: { label: string; value?: string | number }) {
	if (value == null || value === "") return null;
	return (
		<div className="min-w-0 space-y-1">
			<dt className="text-muted-foreground text-xs">{label}</dt>
			<dd className="text-sm font-medium wrap-anywhere tabular-nums">{value.toLocaleString(getLocale())}</dd>
		</div>
	);
}

function duration(ms?: number) {
	return ms == null ? undefined : ms.toLocaleString(getLocale(), { style: "unit", unit: "millisecond", maximumFractionDigits: 1 });
}

const InspectorContent = memo(function InspectorContent({ details }: { details: RunDetails }) {
	const { t } = useTranslation("config");
	const { t: logs } = useTranslation("observability");
	const { t: common } = useTranslation("common");
	const { request, httpStatus, status, logId, extra_fields: extra } = details;
	const { used, fallback, usage } = runSummary(details);
	const cache = extra?.cache_debug;
	const { raw_request, raw_response, ...metadata } = extra ?? {};
	const yesNo = (value?: boolean) => (value == null ? undefined : value ? common("yes") : common("no"));
	return (
		<>
			<SheetHeader className="flex-wrap gap-3" headerClassName="mb-2">
				<SheetTitle>{t("promptRepo.inspector.title")}</SheetTitle>
				{logId && (
					<Link
						to="/workspace/logs"
						search={{ selected_log: logId }}
						target="_blank"
						rel="noopener noreferrer"
						data-testid="inspector-open-logs"
						className="text-muted-foreground hover:text-foreground ml-auto inline-flex items-center gap-1 text-xs hover:underline"
					>
						{t("promptRepo.inspector.openLogs")}
						<ExternalLinkIcon className="size-3" />
					</Link>
				)}
			</SheetHeader>
			<SheetDescription className="mb-5 flex flex-wrap items-center gap-2 text-xs">
				{httpStatus != null && (
					<span className={cn("rounded-sm border px-1.5 py-0.5 font-medium", statusCodeBadgeClass(httpStatus))}>{httpStatus}</span>
				)}
				<code className="wrap-anywhere">POST {request.url}</code>
			</SheetDescription>
			<dl className="grid grid-cols-2 gap-4 rounded-sm border p-4">
				<Stat label={t("promptRepo.inspector.requested")} value={request.model} />
				<Stat label={t("promptRepo.inspector.used")} value={used} />
				<Stat label={logs("filters.status")} value={status} />
				<Stat label={t("promptRepo.inspector.fallback")} value={yesNo(fallback)} />
				<Stat label={t("promptRepo.inspector.key")} value={extra?.routing_info?.key} />
				<Stat label={t("promptRepo.inspector.cacheHit")} value={[yesNo(cache?.cache_hit), cache?.hit_type].filter(Boolean).join(" · ")} />
				<Stat label={t("promptRepo.inspector.droppedTools")} value={extra?.dropped_unsupported_tools?.join(", ")} />
			</dl>
			<dl className="grid grid-cols-2 gap-4 border-b py-5 sm:grid-cols-3">
				<Stat label={t("promptRepo.inspector.browser")} value={duration(details.browserMs)} />
				<Stat label={t("promptRepo.inspector.gateway")} value={duration(extra?.latency)} />
				<Stat label={logs("logs.detail.upstreamLatency")} value={duration(extra?.upstream_latency)} />
				<Stat label={logs("logs.detail.inputTokens")} value={usage?.prompt_tokens} />
				<Stat label={logs("logs.detail.outputTokens")} value={usage?.completion_tokens} />
				<Stat label={logs("logs.stats.totalTokens")} value={usage?.total_tokens} />
				<Stat label={logs("logs.detail.reasoningTokens")} value={usage?.reasoning_tokens} />
				<Stat
					label={logs("labels.cost")}
					value={usage?.cost?.toLocaleString(getLocale(), { style: "currency", currency: "USD", maximumFractionDigits: 10 })}
				/>
			</dl>
			<Accordion type="multiple" defaultValue={["error"]}>
				<PayloadSection id="error" label={t("promptRepo.inspector.error")} value={details.errorResponse} />
				<PayloadSection id="headers" label={t("relays.preview.requestHeaders")} value={request.headers} />
				<PayloadSection id="body" label={t("promptRepo.inspector.body")} value={request.body} />
				<PayloadSection
					id="metadata"
					label={logs("mcpLogs.detail.metadata")}
					value={{ status, model: details.model, usage: details.usage, extra_fields: metadata }}
				/>
				<PayloadSection id="raw-request" label={t("promptRepo.inspector.rawRequest")} value={raw_request} />
				<PayloadSection id="raw-response" label={t("promptRepo.inspector.rawResponse")} value={raw_response} />
			</Accordion>
		</>
	);
});

export function RequestInspector({ messageId }: { messageId: string }) {
	const { t } = useTranslation("config");
	const { runDetails } = usePromptContext();
	const details = runDetails.get(messageId);
	if (!details) return null;
	return (
		<Sheet>
			<SheetTrigger
				aria-label={t("promptRepo.inspector.title")}
				title={t("promptRepo.inspector.title")}
				data-testid="prompt-inspector-open"
				className="text-muted-foreground hover:bg-muted hover:text-foreground focus:bg-muted rounded-sm p-1 opacity-0 transition-opacity group-focus-within:opacity-100 group-hover:opacity-100 focus:opacity-100 data-[state=open]:opacity-100"
			>
				<InfoIcon className="size-3.5" />
			</SheetTrigger>
			<SheetContent data-testid="prompt-inspector" className="block w-[calc(100%-1rem)] overflow-y-auto p-5">
				<InspectorContent details={details} />
			</SheetContent>
		</Sheet>
	);
}