import { LanguageMenuSub } from "@/components/language-switcher";
import NotificationCenter from "@/components/notificationCenter";
import { ThemeToggle } from "@/components/themeToggle";
import WarpLauncher from "@/components/warp/warpLauncher";
import { deriveTitleFromPathname, getRouteTitleI18nKey } from "@/components/topbar.utils";
import {
	DropdownMenu,
	DropdownMenuContent,
	DropdownMenuGroup,
	DropdownMenuItem,
	DropdownMenuLabel,
	DropdownMenuSeparator,
	DropdownMenuTrigger,
} from "@/components/ui/dropdownMenu";
import { SidebarTrigger } from "@/components/ui/sidebar";
import { IS_ENTERPRISE } from "@/lib/constants/config";
import { useDescriptionSlotRef, useMobileFilterSlotRef, useTopbarTitle } from "@/lib/contexts/topbarContext";
import type { TopbarTitleValue } from "@/lib/contexts/topbarContext.utils";
import { useBranding } from "@/lib/hooks/useBranding";
import { useGetCoreConfigQuery, useGetVersionQuery } from "@/lib/store/apis/configApi";
import { useLogoutMutation } from "@/lib/store/apis/sessionApi";
import { useAppDispatch } from "@/lib/store/hooks";
import { baseApi } from "@/lib/store/apis/baseApi";
import { cn } from "@/lib/utils";
import ViewAsBanner from "@enterprise/components/view-as/viewAsBanner";
import ViewAsDialog, { useCanViewAs } from "@enterprise/components/view-as/viewAsDialog";
import { getViewAsUserId, stopViewAs } from "@enterprise/lib/store/utils/viewAs";
import type { UserInfo } from "@enterprise/lib/store/utils/tokenManager";
import { getUserInfo } from "@enterprise/lib/store/utils/tokenManager";
import { BooksIcon, DiscordLogoIcon, GithubLogoIcon } from "@phosphor-icons/react";
import { useLocation, useNavigate } from "@tanstack/react-router";
import { BugIcon, ChevronDown, Eye, EyeOff, LogOut, Menu, User } from "lucide-react";
import { useTheme } from "next-themes";
import { Fragment, useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";

/**
 * Resolves the topbar title. A page can name itself via useSetTopbarTitle();
 * otherwise we prefer a shell.json titles.* key, then fall back to the last
 * non-empty path segment, e.g. "/workspace/mcp-registry" -> "MCP Registry".
 */
function usePageTitle() {
	const { t } = useTranslation("shell");
	const pathname = useLocation({ select: (location) => location.pathname });
	const override = useTopbarTitle();
	const i18nKey = useMemo(() => getRouteTitleI18nKey(pathname), [pathname]);
	const derived = useMemo(() => deriveTitleFromPathname(pathname), [pathname]);
	if (override) return override;
	if (i18nKey) return t(i18nKey);
	if (!pathname.split("?")[0].split("/").filter(Boolean).length) {
		return t("titles.dashboard");
	}
	return derived;
}

/**
 * Renders the topbar heading — either a plain title or a breadcrumb trail.
 *
 * The trail keeps the same `text-base font-semibold` scale as a plain title, so
 * a nested page doesn't read as visually demoted; only the ancestor crumbs are
 * muted, leaving the current page as the emphasised one.
 */
function TopbarHeading({ title }: { title: TopbarTitleValue }) {
	const navigate = useNavigate();

	if (!Array.isArray(title)) {
		return <h1 className="hidden truncate text-base font-semibold md:block">{title}</h1>;
	}

	return (
		<h1 className="hidden min-w-0 items-center gap-1.5 text-base font-semibold md:flex" data-testid="topbar-breadcrumbs">
			{title.map((crumb, index) => {
				const isLast = index === title.length - 1;
				return (
					<Fragment key={`${crumb.label}-${index}`}>
						{index > 0 && <span className="text-muted-foreground/50 shrink-0 font-normal">/</span>}
						{(crumb.to || crumb.onSelect) && !isLast ? (
							<button
								type="button"
								onClick={() => (crumb.onSelect ? crumb.onSelect() : navigate({ to: crumb.to! }))}
								className="text-muted-foreground hover:text-foreground shrink-0 cursor-pointer transition-colors"
								data-testid={`topbar-breadcrumb-${index}`}
							>
								{crumb.label}
							</button>
						) : (
							// The current page is never a link, even if a `to`/`onSelect` was supplied.
							<span className={cn("truncate", !isLast && "text-muted-foreground")}>{crumb.label}</span>
						)}
					</Fragment>
				);
			})}
		</h1>
	);
}

/**
 * Topbar renders the strip above the inset content card. It deliberately
 * carries no background of its own so it reads as the same surface as the
 * sidebar — both simply show the page body background, since <Sidebar> is
 * rendered with `bg-transparent border-none`.
 *
 * It is 52px tall (h-13) with pt-1, putting its centred row at y=28 — the same
 * axis as the sidebar logo, which SidebarHeader's `mt-1 + p-2` around an h-8 row
 * centres at 28. 52px is also where the sidebar's search input starts, so the
 * content card below lines up with it. Keep this in sync with
 * --app-topbar-height in globals.css — every full-height page measures itself
 * against that variable.
 */
export default function Topbar() {
	const { t } = useTranslation("shell");
	const title = usePageTitle();
	const setDescriptionSlot = useDescriptionSlotRef();
	const setMobileFilterSlot = useMobileFilterSlotRef();
	const navigate = useNavigate();
	const [logout] = useLogoutMutation();
	const dispatch = useAppDispatch();
	const { data: coreConfig } = useGetCoreConfigQuery({});
	// Shares the sidebar's RTK Query cache entry, so this costs no extra request.
	const { data: version } = useGetVersionQuery();
	const { resolvedTheme } = useTheme();
	const { logoSrc, logoAlt } = useBranding(resolvedTheme === "dark");

	// Enterprise SCIM/OAuth stashes the profile in localStorage. Read it after
	// mount so SSR/first paint doesn't diverge from the hydrated tree.
	const [userInfo, setUserInfo] = useState<UserInfo | null>(null);
	useEffect(() => {
		if (IS_ENTERPRISE) {
			setUserInfo(getUserInfo());
		}
	}, []);

	const canViewAs = useCanViewAs();
	const [viewAsOpen, setViewAsOpen] = useState(false);
	// Every request in a view-as tab is read-only, so signing out there would be refused; offer leaving the view instead.
	const isViewingAs = !!getViewAsUserId();

	const isAuthEnabled = coreConfig?.auth_config?.is_enabled || false;
	const showUserPill = IS_ENTERPRISE && !!userInfo;
	const canLogout = showUserPill || isAuthEnabled;

	const displayName = userInfo?.name || userInfo?.email || userInfo?.preferred_username || t("topbar.userFallback");
	// Only show the email as a second line when it isn't already the headline.
	const secondaryLine = userInfo?.email && userInfo.email !== displayName ? userInfo.email : undefined;

	const externalLinks = useMemo(
		() => [
			{
				title: t("topbar.discord"),
				url: "https://discord.gg/exN5KAydbU",
				icon: DiscordLogoIcon,
			},
			{
				title: t("topbar.github"),
				url: "https://github.com/maximhq/bifrost",
				icon: GithubLogoIcon,
			},
			{
				title: t("topbar.reportBug"),
				url: "https://github.com/maximhq/bifrost/issues/new?title=[Bug Report]&labels=bug&type=bug&projects=maximhq/1",
				icon: BugIcon,
				strokeWidth: 1.5,
			},
			{
				title: t("topbar.docs"),
				url: "https://docs.getbifrost.ai",
				icon: BooksIcon,
				strokeWidth: 1,
			},
		],
		[t],
	);

	const handleLogout = async () => {
		try {
			await logout().unwrap();
		} catch {
			// Fall through: a failed server-side logout still means the user
			// intended to end the session locally.
		}
		// Navigate first so the dashboard's polled queries unmount, then drop
		// the cache. Resetting while they are mounted refetches all of them.
		await navigate({ to: "/login" });
		dispatch(baseApi.util.resetApiState());
	};

	return (
		<header className="relative flex h-13 w-full shrink-0 items-center gap-2 px-3 pt-1 md:pr-3 md:pl-0" data-testid="topbar-container-root">
			<div className="flex min-w-0 flex-1 items-center gap-2">
				<SidebarTrigger className="shrink-0 md:hidden" />
				<img className="h-[22px] w-auto max-w-[120px] object-contain md:hidden" src={logoSrc} alt={logoAlt} width={70} height={70} />
				{/* text-base font-semibold, which is the size this heading has actually
				    rendered at: Tailwind has no --text-md token, so the text-md it used
				    to carry emitted no font-size rule and it simply inherited 0.95rem. */}
				<TopbarHeading title={title} />
				{/* Anchor for <PageTitle>'s description popover. Pages portal into
				    this node, so the topbar never has to know their content. */}
				<span ref={setDescriptionSlot} className="hidden shrink-0 items-center gap-2 md:flex" />
			</div>

			<ViewAsBanner />

			{/* Theme stays a first-class topbar control rather than a menu entry —
			    it's a display preference, not an account action. */}
			<span ref={setMobileFilterSlot} className="flex shrink-0 items-center md:hidden" />
			<NotificationCenter />
			<ThemeToggle />
			<WarpLauncher />

			<DropdownMenu>
				<DropdownMenuTrigger asChild>
					{showUserPill ? (
						<button
							type="button"
							data-testid="topbar-user-pill"
							aria-label={t("topbar.accountMenu")}
							className="text-muted-foreground hover:bg-accent hover:text-accent-foreground data-[state=open]:bg-card data-[state=open]:text-accent-foreground md:border-border md:bg-card md:text-foreground flex size-8 shrink-0 cursor-pointer items-center justify-center rounded-md transition-colors data-[state=open]:border md:h-8 md:w-auto md:max-w-[220px] md:min-w-0 md:gap-1.5 md:rounded-full md:border md:py-0 md:pr-2 md:pl-1"
						>
							<span className="bg-muted text-muted-foreground hidden size-6 shrink-0 items-center justify-center rounded-full md:flex">
								<User className="size-3.5" strokeWidth={2} />
							</span>
							<User className="size-4 md:hidden" strokeWidth={2} />
							{/* min-w-0 + truncate is what keeps a 200-character display
							    name from stretching the pill and pushing the page title
							    out of the topbar. */}
							<span className="hidden min-w-0 truncate text-sm font-medium md:block">{displayName}</span>
							<ChevronDown className="text-muted-foreground hidden size-3.5 shrink-0 md:block" strokeWidth={2} />
						</button>
					) : (
						<button
							type="button"
							data-testid="topbar-menu-btn"
							aria-label={t("topbar.openMenu")}
							className="text-muted-foreground hover:bg-accent hover:text-accent-foreground data-[state=open]:bg-card data-[state=open]:text-accent-foreground flex size-8 shrink-0 cursor-pointer items-center justify-center rounded-md transition-colors data-[state=open]:border"
						>
							<Menu className="size-4" strokeWidth={2} />
						</button>
					)}
				</DropdownMenuTrigger>

				<DropdownMenuContent align="end" sideOffset={2} className="w-60">
					{showUserPill && (
						<>
							<DropdownMenuLabel className="flex min-w-0 flex-col gap-0.5 py-2">
								<span className="truncate text-sm font-medium">{displayName}</span>
								{secondaryLine && <span className="text-muted-foreground truncate text-xs font-normal">{secondaryLine}</span>}
							</DropdownMenuLabel>
							<DropdownMenuSeparator />
						</>
					)}

					<DropdownMenuGroup>
						{externalLinks.map((item) => (
							<DropdownMenuItem key={item.title} asChild>
								<a href={item.url} target="_blank" rel="noopener noreferrer" className="cursor-pointer">
									<item.icon className="size-4" size={16} weight="regular" strokeWidth={item.strokeWidth} />
									<span className="truncate">{item.title}</span>
								</a>
							</DropdownMenuItem>
						))}
					</DropdownMenuGroup>

					{/* Client Settings is gated by Settings View; this keeps language
					    reachable for every signed-in user. */}
					<DropdownMenuSeparator />
					<LanguageMenuSub />

					{canViewAs && (
						<>
							<DropdownMenuSeparator />
							<DropdownMenuItem onSelect={() => setViewAsOpen(true)} data-testid="topbar-view-as-btn" className="cursor-pointer">
								<Eye className="size-4" strokeWidth={2} />
								<span>{t("topbar.viewAsUser")}</span>
							</DropdownMenuItem>
						</>
					)}

					{isViewingAs ? (
						<>
							<DropdownMenuSeparator />
							<DropdownMenuItem onClick={stopViewAs} data-testid="topbar-close-view-as-btn" className="cursor-pointer">
								<EyeOff className="size-4" strokeWidth={2} />
								<span>{t("topbar.closeView")}</span>
							</DropdownMenuItem>
						</>
					) : (
						canLogout && (
							<>
								<DropdownMenuSeparator />
								<DropdownMenuItem onClick={handleLogout} data-testid="topbar-logout-btn" className="cursor-pointer">
									<LogOut className="size-4" strokeWidth={2} />
									<span>{t("topbar.signOut")}</span>
								</DropdownMenuItem>
							</>
						)
					)}

					{/* Informational tail row: a Label, not an Item, so it never takes
					    keyboard focus, highlights, or closes the menu on click. */}
					{version && (
						<>
							<DropdownMenuSeparator />
							<DropdownMenuLabel className="text-muted-foreground flex items-center justify-between gap-2 py-1.5 text-xs font-normal">
								<span>{t("topbar.version")}</span>
								<span className="truncate font-mono">{version}</span>
							</DropdownMenuLabel>
						</>
					)}
				</DropdownMenuContent>
			</DropdownMenu>
			<ViewAsDialog open={viewAsOpen} onOpenChange={setViewAsOpen} />
		</header>
	);
}