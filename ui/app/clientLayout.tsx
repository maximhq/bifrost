import FullPageLoader from "@/components/fullPageLoader";
import NotAvailableBanner from "@/components/notAvailableBanner";
import ProgressProvider from "@/components/progressBar";
import WarpDock from "@/components/warp/warpDock";
import Sidebar from "@/components/sidebar";
import { ThemeProvider } from "@/components/themeProvider";
import Topbar from "@/components/topbar";
import TrialExpiryBanner from "@/components/trialExpiryBanner";
import { Button } from "@/components/ui/button";
import { CommandPaletteProvider } from "@/components/commandPalette/commandPaletteProvider";
import { SidebarProvider } from "@/components/ui/sidebar";
import { useNotificationSync } from "@/hooks/useNotificationSync";
import { useStoreSync } from "@/hooks/useStoreSync";
import { WarpProvider } from "@/lib/contexts/warpContext";
import { TopbarProvider } from "@/lib/contexts/topbarContext";
import { WebSocketProvider } from "@/hooks/useWebSocket";
import i18n from "@/lib/i18n";
import { getErrorMessage } from "@/lib/store/apis/baseApi";
import { useGetCoreConfigQuery } from "@/lib/store/apis/configApi";
import { useIsAuthEnabledQuery } from "@/lib/store/apis/sessionApi";
import { ReduxProvider } from "@/lib/store/provider";
import { BifrostConfig } from "@/lib/types/config";
import { canRenderWithStores } from "@/lib/utils/logsStoreRoutes";
import { RbacProvider, useRbacContext } from "@enterprise/lib/contexts/rbacContext";
import { useLocation, useMatches } from "@tanstack/react-router";
import { RefreshCw, WifiOff } from "lucide-react";
import { NuqsAdapter } from "nuqs/adapters/tanstack-router";
import { OptionalChunk } from "@/components/ui/lazyMount";
import { lazy, Suspense, useEffect } from "react";
import { CookiesProvider } from "react-cookie";
import { I18nextProvider, useTranslation } from "react-i18next";
import { toast, Toaster } from "sonner";

const OnboardingWidget = lazy(() => import("@/components/onboardingWidget"));

// Lazy import — only loaded in development, completely excluded from prod bundle
const DevProfilerLazy = lazy(() =>
	import("@/components/devProfiler").then((mod) => ({
		default: mod.DevProfiler,
	})),
);
const DevProfiler = () => (
	<Suspense fallback={null}>
		<DevProfilerLazy />
	</Suspense>
);

function StoreSyncInitializer() {
	useStoreSync();
	useNotificationSync();
	return null;
}

function AppContent({ children }: { children: React.ReactNode }) {
	// Routes can declare `staticData: { tempTokenScoped: true }` to advertise that
	// they're reachable via a server-emitted, temp-token-bearing URL by visitors
	// without a dashboard session. The actual layout choice is made per-visitor:
	// an authenticated admin still sees the full dashboard chrome, while a
	// signed-out visitor gets a stripped MinimalShell.
	// The auth-via-temp-token half lives in <TempTokenScope>.
	const matches = useMatches();
	const tempTokenScoped = matches.some((m) => (m.staticData as { tempTokenScoped?: boolean } | undefined)?.tempTokenScoped === true);
	// publicShell: route declares it's a static, auth-free page that should
	// always render MinimalShell — no chrome, no auth probe, no API calls.
	// Used by the post-OAuth "authentication successful" landing, which has
	// neither a fragment nor a cookie to drive the tempTokenScoped per-visitor
	// logic.
	const publicShell = matches.some((m) => (m.staticData as { publicShell?: boolean } | undefined)?.publicShell === true);
	// Probe dashboard auth state on opted-in routes. is-auth-enabled is whitelisted
	// (no 401 risk) and returns whether the current cookie is a valid session.
	const { data: authState, isLoading: authLoading } = useIsAuthEnabledQuery(undefined, { skip: !tempTokenScoped });

	// Not gated on a `#t=` fragment: it's gone after a /login round-trip, and
	// dashboard chrome for a signed-out visitor fires protected fetches that 401.
	const useMinimalShell = tempTokenScoped && !!authState?.is_auth_enabled && !authState?.has_valid_token;

	const {
		data: bifrostConfig,
		error,
		isLoading,
		isFetching,
		refetch,
	} = useGetCoreConfigQuery(
		{},
		{
			skip: publicShell || useMinimalShell || (tempTokenScoped && authLoading),
		},
	);

	// Permissions are restored from sessionStorage (async) and refreshed from the
	// API. Until that first resolve, useRbac() returns false for everything, which
	// would briefly collapse the sidebar to a single tab and flash NoPermissionView
	// on the active route. Gate the full dashboard chrome on it; the cached read is
	// a single frame so this is imperceptible. Minimal/public shells don't use RBAC
	// and are handled by the early returns below.
	const { isLoading: rbacLoading } = useRbacContext();

	useEffect(() => {
		if (error) {
			toast.error(getErrorMessage(error));
		}
	}, [error]);

	if (publicShell) {
		return <MinimalShell>{children}</MinimalShell>;
	}
	if (tempTokenScoped && authLoading) {
		return <FullPageLoader />;
	}
	if (useMinimalShell) {
		return <MinimalShell>{children}</MinimalShell>;
	}

	if (rbacLoading) {
		return <FullPageLoader />;
	}

	return (
		<WebSocketProvider>
			<CookiesProvider>
				<StoreSyncInitializer />
				<TopbarProvider>
					<WarpProvider>
						<SidebarProvider>
							<CommandPaletteProvider>
								<Sidebar />
								{/* Content column: a fixed-height flex stack so the topbar takes its
							    52px and the content card absorbs the remainder. The topbar has no
							    background of its own, so it reads as the same surface as the
							    sidebar (both show the page body background). */}
								<div className="flex h-dvh w-full min-w-0 flex-col">
									<Topbar />
									{/* Warp docks beside the content, never beside the topbar. The topbar
								    keeps its full width when the dock opens, so its title, its
								    description portal and its menu anchors are not remeasured - and
								    the page keeps a fixed frame while only the region below it
								    splits. */}
									<WarpDock>
										{/* No w-full: in a column flex container the cross axis is width, and
							    an explicit 100% would sit *outside* the right margin, pushing it
							    off-screen. Default align-items:stretch already fills the column
							    minus margins. No top margin either: the card butts against the
							    60px topbar so its top edge lands on the same line as the sidebar's
							    search input, and --app-content-viewport compensates so full-height
							    pages still measure to the card's inner height. */}
										<div className="dark:bg-card custom-scrollbar content-container mx-0 min-h-0 min-w-0 flex-1 overflow-auto border border-gray-200 bg-white md:mr-3 md:mb-3 md:rounded-md dark:border-zinc-800">
											<TrialExpiryBanner />
											{/* The page scrolls inside main, so the side padding lives here rather than on the
										    card: padding outside the scroller would inset the scrollbar from the card's edge. */}
											<main className="custom-scrollbar content-container-inner relative mx-auto flex h-full min-h-0 flex-col overflow-y-hidden md:px-14 md:py-4">
												{isLoading ? (
													<FullPageLoader />
												) : (
													<FullPage config={bifrostConfig} hasError={!!error} isRetrying={isFetching} onRetry={refetch}>
														{children}
													</FullPage>
												)}
											</main>
											{bifrostConfig?.is_db_connected &&
												!bifrostConfig.disable_onboarding &&
												bifrostConfig.metadata?.onboarding_dismissed !== true && (
													<OptionalChunk>
														<OnboardingWidget />
													</OptionalChunk>
												)}
										</div>
									</WarpDock>
								</div>
							</CommandPaletteProvider>
						</SidebarProvider>
					</WarpProvider>
				</TopbarProvider>
			</CookiesProvider>
		</WebSocketProvider>
	);
}

// MinimalShell renders a centered container without sidebar, websocket,
// store-sync, or any dashboard-config fetches. Used for routes that opt
// in via `staticData.tempTokenScoped` — typically public, scoped pages
// like the MCP per-user OAuth auth page.
function MinimalShell({ children }: { children: React.ReactNode }) {
	return (
		<div className="dark:bg-card custom-scrollbar content-container h-dvh w-full overflow-auto border border-gray-200 bg-white md:my-[0.5rem] md:h-[calc(100dvh-1rem)] md:rounded-md dark:border-zinc-800">
			<main className="custom-scrollbar content-container-inner relative mx-auto flex h-full min-h-0 flex-col overflow-y-hidden px-8 py-4 md:px-14">
				{children}
			</main>
		</div>
	);
}

function FullPage({
	config,
	hasError,
	isRetrying,
	onRetry,
	children,
}: {
	config: BifrostConfig | undefined;
	hasError: boolean;
	isRetrying: boolean;
	onRetry: () => void;
	children: React.ReactNode;
}) {
	const pathname = useLocation({ select: (l) => l.pathname });
	if (config && canRenderWithStores(pathname, { isDbConnected: config.is_db_connected, isLogsConnected: config.is_logs_connected })) {
		return children;
	}
	if (hasError) {
		return <ConfigUnreachable isRetrying={isRetrying} onRetry={onRetry} />;
	}
	return <NotAvailableBanner />;
}

function ConfigUnreachable({ isRetrying, onRetry }: { isRetrying: boolean; onRetry: () => void }) {
	const { t } = useTranslation("shell");
	return (
		<div className="h-base flex items-center justify-center p-4 sm:p-6" data-testid="config-unreachable">
			<section className="bg-card w-full max-w-lg rounded-sm border p-6 sm:p-8" aria-labelledby="config-unreachable-title">
				<div className="bg-muted text-muted-foreground flex size-11 items-center justify-center rounded-sm">
					<WifiOff className="size-5" aria-hidden="true" />
				</div>
				<h1 id="config-unreachable-title" className="text-foreground mt-5 text-xl font-semibold tracking-tight">
					{t("error.unreachableTitle")}
				</h1>
				<p className="text-muted-foreground mt-2 max-w-md text-sm leading-6">{t("error.unreachableDescription")}</p>
				<div className="mt-6 flex items-center gap-3 border-t pt-5">
					<Button size="sm" isLoading={isRetrying} disabled={isRetrying} data-testid="config-retry-btn" onClick={onRetry}>
						{!isRetrying && <RefreshCw aria-hidden="true" />}
						{isRetrying ? t("error.retrying") : t("error.retry")}
					</Button>
					<p className="text-muted-foreground text-xs">{t("error.dataUnaffected")}</p>
				</div>
			</section>
		</div>
	);
}

export function ClientLayout({ children }: { children: React.ReactNode }) {
	return (
		<ProgressProvider>
			<I18nextProvider i18n={i18n}>
				<ThemeProvider attribute="class" defaultTheme="system" enableSystem>
					<Toaster closeButton />
					<ReduxProvider>
						<NuqsAdapter>
							<RbacProvider>
								<AppContent>{children}</AppContent>
								{process.env.NODE_ENV === "development" && !process.env.BIFROST_DISABLE_PROFILER && <DevProfiler />}
							</RbacProvider>
						</NuqsAdapter>
					</ReduxProvider>
				</ThemeProvider>
			</I18nextProvider>
		</ProgressProvider>
	);
}