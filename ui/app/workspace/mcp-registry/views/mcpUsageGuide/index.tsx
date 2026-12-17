import { Button } from "@/components/ui/button";
import { LazyMount, usePrefetchWhenIdle } from "@/components/ui/lazyMount";
import { SquareTerminal } from "lucide-react";
import { parseAsBoolean, useQueryState } from "nuqs";
import { lazy, useCallback, useRef } from "react";
import { useTranslation } from "react-i18next";

const loadMCPUsageGuideSheetContent = () => import("./mcpUsageGuideSheet");
const MCPUsageGuideSheetContent = lazy(() => loadMCPUsageGuideSheetContent().then((mod) => ({ default: mod.MCPUsageGuideSheetContent })));

export function MCPUsageGuideSheet() {
	usePrefetchWhenIdle(loadMCPUsageGuideSheetContent);
	const { t } = useTranslation("mcp");
	const [open, setOpen] = useQueryState("install", parseAsBoolean.withDefault(false).withOptions({ history: "replace" }));
	const triggerRef = useRef<HTMLButtonElement>(null);
	// The button is not a Radix trigger, so the sheet has nothing to return focus to on close.
	const returnFocus = useCallback((event: Event) => {
		event.preventDefault();
		triggerRef.current?.focus();
	}, []);

	return (
		<>
			<Button
				ref={triggerRef}
				type="button"
				onClick={() => setOpen(true)}
				onMouseEnter={() => void loadMCPUsageGuideSheetContent()}
				onFocus={() => void loadMCPUsageGuideSheetContent()}
				data-testid="mcp-usage-guide-trigger"
				variant="outline"
				className="h-8"
			>
				<SquareTerminal />
				<span className="hidden sm:inline">{t("usageGuide.connectAgent")}</span>
			</Button>

			<LazyMount open={open}>
				<MCPUsageGuideSheetContent open={open} onOpenChange={setOpen} onCloseAutoFocus={returnFocus} />
			</LazyMount>
		</>
	);
}