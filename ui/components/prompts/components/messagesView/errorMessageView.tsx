import { Message } from "@/lib/message";
import { AlertCircle, XIcon } from "lucide-react";
import { useTranslation } from "react-i18next";
import { RequestInspector } from "../requestInspector";

/**
 * Render a styled error message block with an optional delete control.
 *
 * @param message - The message object whose `content` is displayed inside the error block.
 * @param disabled - When true, the remove button is not rendered.
 * @param onRemove - Callback invoked when the delete button is clicked.
 * @returns The React element that displays the error message view.
 */
export default function ErrorMessageView({ message, disabled, onRemove }: { message: Message; disabled?: boolean; onRemove?: () => void }) {
	const { t } = useTranslation("config");
	const { t: tc } = useTranslation("common");
	return (
		<div className="group hover:border-destructive/30 focus-within:border-destructive/30 rounded-sm border border-transparent px-3 py-2 transition-colors">
			<div className="mb-1 flex h-5 items-center">
				<span className="text-destructive flex items-center gap-1 py-0.5 text-xs font-medium uppercase">
					<AlertCircle className="size-3" />
					{tc("error")}
				</span>
				<div className="ml-auto flex items-center">
					<RequestInspector messageId={message.id} />
					{!disabled && onRemove && (
						<button
							type="button"
							aria-label={t("promptRepo.deleteMessageAria")}
							data-testid="error-msg-delete"
							onClick={onRemove}
							className="hover:bg-muted focus:bg-muted rounded-sm p-1 opacity-0 transition-opacity group-focus-within:opacity-100 group-hover:opacity-100 focus:opacity-100"
						>
							<XIcon className="text-muted-foreground hover:text-foreground size-3 shrink-0 cursor-pointer" />
						</button>
					)}
				</div>
			</div>
			<div className="bg-destructive/10 rounded-sm px-2.5 py-1.5">
				<p className="text-muted-foreground text-sm whitespace-pre-wrap">{message.content}</p>
			</div>
		</div>
	);
}