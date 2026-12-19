import { getLocale } from "@/lib/i18n";
import type { SavedResponses } from "@/lib/message";
import { summarizeResponsesToolCall } from "@/lib/utils/responsesItems";
import { Globe } from "lucide-react";
import { lazy, Suspense } from "react";
import { useTranslation } from "react-i18next";
import { citationPlugin, webCitations, droppedWebSearch, searchSources, type WebSource } from "../../utils/webSearch";

function SourceList({ sources }: { sources: WebSource[] }) {
	return (
		<ol className="text-muted-foreground list-decimal space-y-1 pl-5 text-xs">
			{sources.map(({ url, title, domain }, index) => (
				<li key={`${url ?? title}-${index}`} className="break-words">
					{url ? (
						<a
							href={url}
							target="_blank"
							rel="noopener noreferrer"
							data-testid="prompt-web-source"
							className="hover:text-foreground underline underline-offset-2"
						>
							{title}
						</a>
					) : (
						title
					)}
					{domain && !title.startsWith(domain) && <span className="ml-2">{domain}</span>}
				</li>
			))}
		</ol>
	);
}

export function CitationSources({ sources }: { sources: WebSource[] }) {
	const { t } = useTranslation("config");
	if (!sources.length) return null;
	return (
		<div className="mt-3 space-y-1">
			<h4 className="text-xs font-medium">{t("promptRepo.webSearch.sources")}</h4>
			<SourceList sources={sources} />
		</div>
	);
}

export function WebSearchCalls({ responses }: { responses?: SavedResponses }) {
	const { t } = useTranslation("config");
	if (!responses) return null;
	return (
		<>
			{droppedWebSearch.has(responses.items) && (
				<p className="text-muted-foreground mb-2 text-xs">{t("promptRepo.webSearch.unsupported")}</p>
			)}
			{responses.items
				.filter((item) => item.type === "web_search_call")
				.map((item, index) => {
					const sources = searchSources(item);
					const summary = (
						<span className="inline-flex max-w-full items-center gap-2 align-middle">
							<Globe className="size-3 shrink-0" />
							<span className="truncate">{summarizeResponsesToolCall(item) ?? t("promptRepo.webSearch.label")}</span>
							<span className="shrink-0">{item.status}</span>
							<span className="shrink-0">
								{t("promptRepo.webSearch.sources")} ({sources.length.toLocaleString(getLocale())})
							</span>
						</span>
					);
					const key = item.id ?? index;
					return sources.length ? (
						<details key={key} className="text-muted-foreground mb-2 text-xs">
							<summary data-testid="prompt-web-call" className="mb-1 cursor-pointer">
								{summary}
							</summary>
							<SourceList sources={sources} />
						</details>
					) : (
						<div key={key} className="text-muted-foreground mb-2 text-xs">
							{summary}
						</div>
					);
				})}
		</>
	);
}

const Markdown = lazy(() => import("@/components/ui/markdown").then((m) => ({ default: m.Markdown })));

export function ToolSearchAnswer({ responses, content }: { responses?: SavedResponses; content: string }) {
	if (!responses || !content) return null;
	const { markers, sources } = webCitations(responses.items);
	if (!markers.length && !responses.items.some((item) => item.type === "web_search_call")) return null;
	return (
		<div className="mb-2">
			<Suspense fallback={null}>
				<Markdown content={content} className="text-muted-foreground" rehypePlugin={markers.length ? citationPlugin(markers) : undefined} />
			</Suspense>
			<CitationSources sources={sources} />
		</div>
	);
}