import { automaticCalls } from "../../utils/mcpTools";
import { AutomaticToolCalls } from "./automaticToolCalls";
import { Textarea } from "@/components/ui/textarea";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { getLocale } from "@/lib/i18n";
import { Message, MessageRole, type ResponsesOutputItem, SerializedMessage } from "@/lib/message";
import { ChartNoAxesColumnIcon, PencilIcon, XIcon } from "lucide-react";
import { lazy, Suspense, useEffect, useMemo, useRef, useState, type ComponentProps } from "react";
import { useTranslation } from "react-i18next";
import { getReasoningParts } from "../../utils/reasoning";
import { ReasoningView } from "./reasoningView";
import { citationPlugin, webCitations } from "../../utils/webSearch";
import { CitationSources, WebSearchCalls } from "./webSearchView";
import { RequestInspector } from "../requestInspector";
import IncompleteNotice from "./incompleteNotice";
import MessageRoleSwitcher from "./messageRoleSwitcher";
import { usePromptContext } from "../../context";
import { outputType, prettyJson } from "../../utils/structuredOutput";
import { SchemaMismatchNotice } from "./schemaMismatchNotice";
import { CodeEditor } from "@/components/ui/codeEditor";

const LazyMarkdown = lazy(() => import("@/components/ui/markdown").then((m) => ({ default: m.Markdown })));
const Markdown = (props: ComponentProps<typeof LazyMarkdown>) => (
	<Suspense fallback={null}>
		<LazyMarkdown {...props} />
	</Suspense>
);

/**
 * Renders the assistant message UI including role switcher, usage tooltip, edit/delete controls, and editable or view-only content.
 *
 * The component allows inline editing of plain text or JSON content (JSON edits are buffered and committed on blur), toggling role, and removing the message. Clicking outside the component exits edit mode.
 *
 * @param message - The message model to display and edit; updates are emitted via `onChange` as the message's serialized form.
 * @param disabled - When true, disables editing, role changes, and delete action.
 * @param isStreaming - When true, shows streaming state (loading indicator) and prevents entering edit mode.
 * @param onChange - Called when the message is modified; receives the message's serialized representation.
 * @param onRemove - Optional callback invoked when the delete action is triggered.
 * @returns The rendered assistant message element.
 */
export function AssistantMessageView({
	message,
	disabled,
	isStreaming,
	streamingItems,
	onChange,
	onRemove,
}: {
	message: Message;
	disabled?: boolean;
	isStreaming?: boolean;
	streamingItems?: ResponsesOutputItem[] | null;
	onChange: (serialized: SerializedMessage) => void;
	onRemove?: () => void;
}) {
	const { t } = useTranslation("config");
	const [editMode, setEditMode] = useState(false);
	const containerRef = useRef<HTMLDivElement>(null);
	const content = message.content;
	const { markers, sources } = useMemo(() => webCitations(message.responses?.items ?? []), [message.responses]);
	const citations = useMemo(() => (markers.length ? citationPlugin(markers) : undefined), [markers]);
	const calls = automaticCalls(message.responses?.items ?? []);
	const isEmpty = !content;
	const usage = message.usage;
	const items = streamingItems ?? message.responses?.items;
	const reasoning = useMemo(() => getReasoningParts(items), [items]);
	const jsonBufferRef = useRef<string | null>(null);
	const { modelParams } = usePromptContext();
	const format = outputType(modelParams);
	const formattedJson = useMemo(() => (!isEmpty && !isStreaming ? prettyJson(content) : undefined), [content, isEmpty, isStreaming]);

	const flushJsonBuffer = () => {
		if (jsonBufferRef.current !== null) {
			const clone = message.clone();
			clone.content = jsonBufferRef.current;
			onChange(clone.serialized);
			jsonBufferRef.current = null;
		}
	};

	useEffect(() => {
		const handleClick = (e: MouseEvent) => {
			if (!containerRef.current?.contains(e.target as Node)) {
				setEditMode(false);
			}
		};
		document.addEventListener("mousedown", handleClick);
		return () => document.removeEventListener("mousedown", handleClick);
	}, []);

	const handleRoleChange = (role: string) => {
		const clone = message.clone();
		clone.role = role as MessageRole;
		onChange(clone.serialized);
	};

	return (
		<div
			className="group hover:border-border focus-within:border-border rounded-sm border border-transparent px-3 py-2 transition-colors"
			ref={containerRef}
		>
			<div className="mb-1 flex items-center">
				<MessageRoleSwitcher role={message.role ?? ""} disabled={disabled} onRoleChange={handleRoleChange} />
				<div className="ml-auto flex h-5 items-center gap-0.5">
					{usage && (
						<Tooltip>
							<TooltipTrigger className="hover:bg-muted focus:bg-muted rounded-sm p-1 focus:opacity-100">
								<ChartNoAxesColumnIcon className="text-muted-foreground hover:text-foreground size-3 shrink-0 cursor-pointer opacity-0 transition-opacity group-focus-within:opacity-100 group-hover:opacity-100" />
							</TooltipTrigger>
							<TooltipContent side="bottom">
								<div className="flex flex-col gap-0.5 text-xs tabular-nums">
									<span>
										<span className="inline-block w-12">{t("promptRepo.inputColon")}</span> {usage.prompt_tokens} {t("promptRepo.tokens")}
									</span>
									<span>
										<span className="inline-block w-12">{t("promptRepo.outputColon")}</span> {usage.completion_tokens}{" "}
										{t("promptRepo.tokens")}
									</span>
									<span>
										<span className="inline-block w-12">{t("promptRepo.totalColon")}</span> {usage.total_tokens} {t("promptRepo.tokens")}
									</span>
									{usage.reasoning_tokens != null && (
										<span>
											{t("promptRepo.reasoningColon")} {usage.reasoning_tokens.toLocaleString(getLocale())} {t("promptRepo.tokens")}
										</span>
									)}
									{typeof usage.cost === "number" && (
										<span>
											{t("promptRepo.costColon")}{" "}
											{usage.cost.toLocaleString(getLocale(), { style: "currency", currency: "USD", maximumFractionDigits: 10 })}
										</span>
									)}
								</div>
							</TooltipContent>
						</Tooltip>
					)}
					<RequestInspector messageId={message.id} />
					{!disabled && !isStreaming && (
						<button
							type="button"
							aria-label={t("promptRepo.editMessageAria")}
							data-testid="assistant-msg-edit"
							onClick={() => setEditMode(true)}
							className="hover:bg-muted focus:bg-muted rounded-sm p-1 opacity-0 transition-opacity group-focus-within:opacity-100 group-hover:opacity-100 focus:opacity-100"
						>
							<PencilIcon className="text-muted-foreground hover:text-foreground size-3 shrink-0 cursor-pointer" />
						</button>
					)}
					{!disabled && onRemove && (
						<button
							type="button"
							aria-label={t("promptRepo.deleteMessageAria")}
							data-testid="assistant-msg-delete"
							onClick={onRemove}
							className="hover:bg-muted focus:bg-muted rounded-sm p-1 opacity-0 transition-opacity group-focus-within:opacity-100 group-hover:opacity-100 focus:opacity-100"
						>
							<XIcon className="text-muted-foreground hover:text-foreground size-3 shrink-0 cursor-pointer" />
						</button>
					)}
				</div>
			</div>

			<ReasoningView {...reasoning} isStreaming={isStreaming} />
			<AutomaticToolCalls calls={calls} />
			<div>
				<WebSearchCalls responses={message.responses} />
				{isStreaming && isEmpty ? (
					<div className="flex items-center gap-1 py-1">
						<span className="bg-muted-foreground h-1.5 w-1.5 animate-bounce rounded-full opacity-60" style={{ animationDelay: "0ms" }} />
						<span className="bg-muted-foreground h-1.5 w-1.5 animate-bounce rounded-full opacity-60" style={{ animationDelay: "150ms" }} />
						<span className="bg-muted-foreground h-1.5 w-1.5 animate-bounce rounded-full opacity-60" style={{ animationDelay: "300ms" }} />
					</div>
				) : editMode ? (
					<Textarea
						autoFocus
						value={content}
						className="text-muted-foreground min-h-[20px] resize-none rounded-none border-0 bg-transparent p-0 text-sm shadow-none focus-visible:ring-0 focus-visible:ring-offset-0 dark:bg-transparent"
						disabled={disabled}
						onChange={(e) => {
							const clone = message.clone();
							clone.content = e.target.value;
							onChange(clone.serialized);
						}}
						onFocus={(e) => {
							const target = e.target;
							requestAnimationFrame(() => {
								target.selectionStart = target.value.length;
								target.selectionEnd = target.value.length;
							});
						}}
						onBlur={() => {
							if (content.trim().length > 0) setEditMode(false);
						}}
					/>
				) : isEmpty ? (
					!message.incompleteReason &&
					!reasoning.text &&
					!reasoning.encryptedOnly &&
					!calls.length && <div className="text-muted-foreground min-h-[20px] text-sm italic">{t("promptRepo.enterAssistantMessage")}</div>
				) : formattedJson !== undefined ? (
					<CodeEditor
						wrap
						code={formattedJson}
						lang="json"
						readonly={disabled}
						autoResize
						maxHeight={400}
						onChange={(value) => {
							jsonBufferRef.current = value ?? "";
						}}
						onBlur={flushJsonBuffer}
						options={{
							showIndentLines: false,
							disableHover: true,
						}}
					/>
				) : (
					<div
						role="presentation"
						className={!disabled && !isStreaming ? "cursor-text" : undefined}
						onClick={(e) => {
							if (disabled || isStreaming || editMode) return;
							if ((e.target as HTMLElement).closest("button, a, [role='button']")) return;
							setEditMode(true);
						}}
					>
						{!isStreaming && format === "json_schema" && <SchemaMismatchNotice />}
						<Markdown rehypePlugin={citations} content={content} isStreaming={isStreaming} className="text-muted-foreground" />
					</div>
				)}
			</div>
			{!editMode && <CitationSources sources={sources} />}
			<IncompleteNotice reason={message.incompleteReason} />
		</div>
	);
}