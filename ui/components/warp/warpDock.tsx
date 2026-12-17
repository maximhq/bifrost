import { Sheet, SheetContent, SheetDescription, SheetTitle } from "@/components/ui/sheet";
import { useIsNarrowerThan } from "@/hooks/use-mobile";
import { useWarp } from "@/lib/contexts/warpContext";
import { ensureNamespaces } from "@/lib/i18n";
import { GripVerticalIcon, Loader2 } from "lucide-react";
import { lazy, Suspense, useCallback, useRef, useState } from "react";
import { useTranslation } from "react-i18next";

// Lazy: the dock is on every page, and the panel pulls in the markdown renderer. Loading it on
// first open keeps that out of the app bundle; once loaded, answers render without a fallback.
const WarpPanel = lazy(() => Promise.all([import("@/components/warp/warpPanel"), ensureNamespaces(["config"])]).then(([mod]) => mod));

// Shown while the panel chunk downloads; without it the first open is a blank card.
function WarpPanelFallback() {
	const { t } = useTranslation("shell");
	return (
		<div className="flex h-full w-full items-center justify-center" role="status" data-testid="warp-panel-loading">
			<Loader2 className="text-muted-foreground size-5 animate-spin" aria-hidden="true" />
			<span className="sr-only">{t("warp.panel.loading")}</span>
		</div>
	);
}

// Docks Warp beside the content column so the page narrows instead of being covered.
// 240px sidebar + 400px dock + a readable content column; below this Warp opens as a sheet.
const WARP_DOCK_MIN_WIDTH = 1024;
const WARP_PANEL_DEFAULT_WIDTH = 400;
const WARP_PANEL_MIN_WIDTH = 320;
const WARP_CONTENT_MIN_WIDTH = 360;
const WARP_KEYBOARD_STEP = 24;

function clampPanelWidth(width: number, containerWidth: number): number {
	const maxWidth =
		containerWidth > 0
			? Math.max(WARP_PANEL_MIN_WIDTH, Math.min(Math.floor(containerWidth * 0.5), containerWidth - WARP_CONTENT_MIN_WIDTH))
			: WARP_PANEL_DEFAULT_WIDTH;
	return Math.round(Math.min(maxWidth, Math.max(WARP_PANEL_MIN_WIDTH, width)));
}

export default function WarpDock({ children }: { children: React.ReactNode }) {
	const { t } = useTranslation("shell");
	const warp = useWarp();
	const isMobile = useIsNarrowerThan(WARP_DOCK_MIN_WIDTH);
	const isOpen = !!warp?.isOpen;
	const containerRef = useRef<HTMLDivElement>(null);
	const [panelWidth, setPanelWidth] = useState(WARP_PANEL_DEFAULT_WIDTH);
	const [dragging, setDragging] = useState(false);

	const getContainerWidth = useCallback(() => containerRef.current?.getBoundingClientRect().width ?? 0, []);

	const handlePointerDown = (event: React.PointerEvent<HTMLDivElement>) => {
		if (event.button !== 0) return;
		event.preventDefault();
		event.currentTarget.setPointerCapture(event.pointerId);
		setDragging(true);
	};

	const handlePointerMove = (event: React.PointerEvent<HTMLDivElement>) => {
		if (!dragging) return;
		const rect = containerRef.current?.getBoundingClientRect();
		if (!rect) return;
		setPanelWidth(clampPanelWidth(rect.right - event.clientX, rect.width));
	};

	const handlePointerEnd = (event: React.PointerEvent<HTMLDivElement>) => {
		if (!dragging) return;
		if (event.currentTarget.hasPointerCapture(event.pointerId)) {
			event.currentTarget.releasePointerCapture(event.pointerId);
		}
		setDragging(false);
	};

	const handleKeyDown = (event: React.KeyboardEvent<HTMLDivElement>) => {
		if (event.key === "Home") {
			event.preventDefault();
			setPanelWidth(WARP_PANEL_DEFAULT_WIDTH);
			return;
		}
		if (event.key === "ArrowLeft" || event.key === "ArrowRight") {
			event.preventDefault();
			const delta = event.key === "ArrowLeft" ? WARP_KEYBOARD_STEP : -WARP_KEYBOARD_STEP;
			setPanelWidth((prev) => clampPanelWidth(prev + delta, getContainerWidth()));
		}
	};

	// The wrapper is unconditional so toggling Warp never remounts the page; only the handle and
	// the Warp panel come and go.
	return (
		<div ref={containerRef} className="flex min-h-0 w-full min-w-0 flex-1" data-testid="warp-dock">
			<div className="flex min-h-0 min-w-0 flex-1 flex-col">{children}</div>

			{isOpen && !isMobile && (
				<>
					<div
						role="separator"
						aria-orientation="vertical"
						aria-label={t("warp.dock.resize")}
						aria-valuemin={WARP_PANEL_MIN_WIDTH}
						aria-valuenow={panelWidth}
						tabIndex={0}
						data-dragging={dragging || undefined}
						data-testid="warp-dock-resize-handle"
						onPointerDown={handlePointerDown}
						onPointerMove={handlePointerMove}
						onPointerUp={handlePointerEnd}
						onPointerCancel={handlePointerEnd}
						onDoubleClick={() => setPanelWidth(WARP_PANEL_DEFAULT_WIDTH)}
						onKeyDown={handleKeyDown}
						className="group/resizable-handle relative flex w-px shrink-0 cursor-col-resize touch-none items-center justify-center bg-transparent outline-none after:absolute after:inset-y-0 after:left-1/2 after:w-2 after:-translate-x-1/2 md:-translate-x-1.5"
					>
						<div className="bg-border z-10 flex h-5 w-3 items-center justify-center rounded-sm border opacity-0 transition-opacity group-hover/resizable-handle:opacity-100 group-focus-visible/resizable-handle:opacity-100 group-data-[dragging=true]/resizable-handle:opacity-100">
							<GripVerticalIcon className="size-2.5" />
						</div>
					</div>
					<div
						className="min-h-0 shrink-0 md:pb-3"
						style={{
							width: `${panelWidth}px`,
							minWidth: `${WARP_PANEL_MIN_WIDTH}px`,
							maxWidth: `min(50%, calc(100% - ${WARP_CONTENT_MIN_WIDTH}px))`,
						}}
					>
						<div
							className="dark:bg-card bg-card h-full min-h-0 overflow-hidden border border-gray-200 md:mr-2 md:rounded-md dark:border-zinc-800"
							data-testid="warp-dock-panel"
						>
							<Suspense fallback={<WarpPanelFallback />}>
								<WarpPanel />
							</Suspense>
						</div>
					</div>
				</>
			)}

			{isOpen && isMobile && (
				<Sheet open onOpenChange={(open) => !open && warp?.close()}>
					{/* Override SheetContent's sm:w-3/4 so the sheet stays full width. */}
					<SheetContent
						side="right"
						resizable={false}
						className="w-[calc(100%_-_16px)] p-0 sm:w-full sm:max-w-none"
						data-testid="warp-dock-sheet"
					>
						{/* Radix names the dialog from SheetTitle, not the panel's own heading. */}
						<SheetTitle className="sr-only">{t("nav.warp")}</SheetTitle>
						<SheetDescription className="sr-only">{t("warp.dock.description")}</SheetDescription>
						<Suspense fallback={<WarpPanelFallback />}>
							<WarpPanel />
						</Suspense>
					</SheetContent>
				</Sheet>
			)}
		</div>
	);
}