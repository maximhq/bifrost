import { Button } from "@/components/ui/button";
import { MultiSelect, type MultiSelectOption } from "@/components/ui/multiSelect";
import { SearchSelect } from "@/components/ui/searchSelect";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useDebouncedValue } from "@/hooks/useDebounce";
import { useIdentityProviderStatus } from "@/hooks/useIdentityProviderStatus";
import { IS_ENTERPRISE } from "@/lib/constants/config";
import { useGetCoreConfigQuery, useGetMCPClientsQuery, useGetVirtualKeysQuery } from "@/lib/store";
import { cn } from "@/lib/utils";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { Link } from "@tanstack/react-router";
import { Check, Fingerprint, Globe2, KeyRound, Server, ShieldCheck, SquareTerminal } from "lucide-react";
import { parseAsArrayOf, parseAsBoolean, parseAsString, parseAsStringLiteral, useQueryStates } from "nuqs";
import { useEffect, useMemo, useState } from "react";
import { Trans, useTranslation } from "react-i18next";
import { HARNESSES } from "./harnesses";
import { PlatformSelect } from "./platformSelect";
import type { AuthMethod, HarnessID, HarnessPlatform, ServerScope, VirtualKeyOption } from "./types";
import { buildMCPHeaders, isClientAllowedForVirtualKey, maskSecret } from "./utils";

// Literal value sets driving the URL-persisted enums.
const HARNESS_IDS = HARNESSES.map((h) => h.id);
const HARNESS_PLATFORMS: HarnessPlatform[] = ["macos", "windows", "linux"];
const SERVER_SCOPES: ServerScope[] = ["all", "selected"];
const AUTH_METHODS: AuthMethod[] = ["virtual_key", "oauth", "idp_token"];

const AUTH_METHOD_ICONS: Record<AuthMethod, typeof KeyRound> = {
	virtual_key: KeyRound,
	oauth: ShieldCheck,
	idp_token: Fingerprint,
};

export function MCPUsageGuideSheet() {
	const { t } = useTranslation("mcp");
	// ── URL-persisted settings (survive refresh) ─────────────────────────
	// All user-facing selections live in query params so the install wizard
	// can be reconstructed exactly after a reload or shared via the URL.
	const [urlState, setUrlState] = useQueryStates(
		{
			install: parseAsBoolean.withDefault(false),
			harness: parseAsStringLiteral(HARNESS_IDS).withDefault("claude-code"),
			platform: parseAsStringLiteral(HARNESS_PLATFORMS).withDefault("macos"),
			scope: parseAsStringLiteral(SERVER_SCOPES).withDefault("all"),
			auth: parseAsStringLiteral(AUTH_METHODS).withDefault("virtual_key"),
			vk: parseAsString,
			servers: parseAsArrayOf(parseAsString).withDefault([]),
		},
		// Use replace (default) so tab/scope clicks don't spam browser history.
		{ history: "replace" },
	);
	const open = urlState.install;
	const setOpen = (value: boolean) => setUrlState({ install: value });
	const harness = urlState.harness;
	const platform = urlState.platform;
	const serverScope = urlState.scope;

	// ── Local state ──────────────────────────────────────────────────────
	const [virtualKeySearch, setVirtualKeySearch] = useState("");
	const [selectedVirtualKey, setSelectedVirtualKey] = useState<VirtualKeyOption["virtualKey"] | undefined>();
	const [virtualKeySelectOpen, setVirtualKeySelectOpen] = useState(false);
	const debouncedVirtualKeySearch = useDebouncedValue(virtualKeySearch, 250);

	// ── Queries ──────────────────────────────────────────────────────────
	const { data: bifrostConfig, isError: configFailed } = useGetCoreConfigQuery({ fromDB: true }, { skip: !open });
	// The identity-provider path is enterprise-only and needs an enabled provider to
	// authenticate against. The SCIM query is stubbed to [] in OSS builds. Each lookup
	// is skipped without the View its endpoint needs, so a caller missing one sees no
	// identity provider / no keys to pick rather than a 403.
	const hasVirtualKeysAccess = useRbac(RbacResource.VirtualKeys, RbacOperation.View);
	const { idpConfigured, idpStatusPending, idpStatusFailed } = useIdentityProviderStatus({ skip: !open });

	// ── Authentication method ────────────────────────────────────────────
	// Which credentials /mcp accepts is a server setting, so only the methods the
	// gateway is actually configured for can produce a working config:
	//   headers → virtual key and (enterprise) identity-provider token
	//   both    → all three
	//   oauth   → OAuth only; header credentials are rejected outright
	const serverAuthMode = bifrostConfig?.client_config?.mcp_server_auth_mode ?? "headers";

	const availableAuthMethods = useMemo<AuthMethod[]>(() => {
		const methods: AuthMethod[] = [];
		if (serverAuthMode !== "oauth") methods.push("virtual_key");
		if (serverAuthMode !== "headers") methods.push("oauth");
		if (serverAuthMode !== "oauth" && IS_ENTERPRISE && idpConfigured) methods.push("idp_token");
		return methods;
	}, [idpConfigured, serverAuthMode]);

	// The identity-provider card stays visible without an enabled provider so the
	// method is discoverable, just disabled with the reason.
	const visibleAuthMethods = useMemo<AuthMethod[]>(() => {
		const methods: AuthMethod[] = ["virtual_key", "oauth"];
		if (IS_ENTERPRISE) methods.push("idp_token");
		return methods;
	}, []);

	const authMethod = availableAuthMethods.includes(urlState.auth) ? urlState.auth : (availableAuthMethods[0] ?? "virtual_key");
	const usesVirtualKey = authMethod === "virtual_key";

	const { data: virtualKeysData, isFetching: isFetchingVirtualKeys } = useGetVirtualKeysQuery(
		{ limit: 50, search: debouncedVirtualKeySearch || undefined },
		{ skip: !open || !usesVirtualKey || !hasVirtualKeysAccess },
	);
	const { data: mcpClientsData, isFetching: isFetchingMCPClients } = useGetMCPClientsQuery(
		{ limit: 50 },
		{ skip: !open || !usesVirtualKey || !selectedVirtualKey, refetchOnMountOrArgChange: true },
	);

	// ── Derived data ─────────────────────────────────────────────────────
	const activeVirtualKeys = useMemo(() => virtualKeysData?.virtual_keys?.filter((vk) => vk.is_active) ?? [], [virtualKeysData]);

	const virtualKeyOptions = useMemo<VirtualKeyOption[]>(
		() => activeVirtualKeys.map((vk) => ({ value: vk.id, label: vk.name, virtualKey: vk })),
		[activeVirtualKeys],
	);

	const allowedMCPClients = useMemo(() => {
		if (!selectedVirtualKey) return [];
		return (mcpClientsData?.clients ?? []).filter((client) => isClientAllowedForVirtualKey(client, selectedVirtualKey));
	}, [mcpClientsData, selectedVirtualKey]);

	const serverOptions = useMemo<MultiSelectOption[]>(
		() =>
			allowedMCPClients.map((client) => ({
				value: client.config.client_id,
				label: client.config.name,
			})),
		[allowedMCPClients],
	);

	const selectedServers = useMemo(
		() => allowedMCPClients.filter((client) => urlState.servers.includes(client.config.client_id)),
		[allowedMCPClients, urlState.servers],
	);

	const headers = useMemo(
		() =>
			buildMCPHeaders({
				authMethod,
				selectedServers: serverScope === "selected" ? selectedServers : undefined,
				virtualKey: selectedVirtualKey,
			}),
		[authMethod, selectedServers, serverScope, selectedVirtualKey],
	);

	const authMethodCopy: Record<AuthMethod, { label: string; description: string }> = {
		virtual_key: { label: t("usageGuide.virtualKey"), description: t("usageGuide.virtualKeyDesc") },
		oauth: { label: "OAuth", description: t("usageGuide.oauthDesc") }, // i18n-ignore: protocol name
		idp_token: { label: t("usageGuide.idp"), description: t("usageGuide.idpDesc") },
	};

	// No command until the config has answered (or failed, leaving the headers default), since its
	// auth mode decides which methods work.
	const configSettled = !!bifrostConfig || configFailed;
	const canGenerateCommand =
		configSettled && (usesVirtualKey ? !!selectedVirtualKey && (serverScope === "all" || selectedServers.length > 0) : true);
	const emptyMessage = selectedVirtualKey ? t("usageGuide.selectServersOrRoot") : t("usageGuide.selectVirtualKey");

	// ── Effects ──────────────────────────────────────────────────────────
	// Keep the URL honest when the stored method is not one the gateway accepts
	// (config changed, or a shared link from a differently configured instance).
	// Waits for both sources availability is derived from, so a link carrying a
	// still-valid method is not rewritten while the config is in flight. After the
	// provider lookup failed without an answer, only an idp_token the gateway's auth
	// mode would accept is kept, since the lookup could have made it valid; until it
	// answers, the sheet shows the fallback method and loads that method's data.
	useEffect(() => {
		if (!open || !bifrostConfig || idpStatusPending) return;
		if (idpStatusFailed && urlState.auth === "idp_token" && serverAuthMode !== "oauth") return;
		if (availableAuthMethods.length === 0 || availableAuthMethods.includes(urlState.auth)) return;
		setUrlState({ auth: availableAuthMethods[0] });
	}, [availableAuthMethods, bifrostConfig, idpStatusFailed, idpStatusPending, open, serverAuthMode, setUrlState, urlState.auth]);

	// Resolve the persisted virtual-key id into its full object, otherwise
	// fall back to auto-selecting the first active key. Auto-selection is kept
	// transient (not written to the URL) so it re-resolves on every open.
	useEffect(() => {
		if (!open) return;
		if (selectedVirtualKey) {
			const refreshed = activeVirtualKeys.find((vk) => vk.id === selectedVirtualKey.id);
			if (refreshed && refreshed !== selectedVirtualKey) setSelectedVirtualKey(refreshed);
			return;
		}
		if (urlState.vk) {
			const match = activeVirtualKeys.find((vk) => vk.id === urlState.vk);
			if (match) setSelectedVirtualKey(match);
			return;
		}
		if (!debouncedVirtualKeySearch && activeVirtualKeys[0]) {
			setSelectedVirtualKey(activeVirtualKeys[0]);
		}
	}, [activeVirtualKeys, debouncedVirtualKeySearch, open, selectedVirtualKey, urlState.vk]);

	// Prune persisted server ids that are no longer allowed for the key. Guarded
	// on loaded client data so we never wipe persisted ids before they resolve.
	useEffect(() => {
		if (!mcpClientsData) return;
		setUrlState((prev) => {
			const filtered = prev.servers.filter((id) => allowedMCPClients.some((client) => client.config.client_id === id));
			return filtered.length === prev.servers.length ? {} : { servers: filtered };
		});
	}, [mcpClientsData, allowedMCPClients, setUrlState]);

	// ── Resolve the active harness definition ────────────────────────────
	const activeHarness = HARNESSES.find((h) => h.id === harness) ?? HARNESSES[0];

	// ── Render ───────────────────────────────────────────────────────────
	return (
		<>
			<Button type="button" onClick={() => setOpen(true)} data-testid="mcp-usage-guide-trigger" variant="outline" className="h-8">
				<SquareTerminal />
				<span className="hidden sm:inline">{t("usageGuide.connectAgent")}</span>
			</Button>

			<Sheet open={open} onOpenChange={setOpen}>
				<SheetContent resizeKey="mcp-usage-guide" className="flex w-full flex-col overflow-y-auto p-0 pt-4 sm:max-w-2xl">
					<SheetHeader className="flex flex-col items-start px-0 py-4" headerClassName="mb-0 sticky px-4 md:px-8 -top-4 bg-card z-10">
						<div className="flex items-center gap-2">
							<div>
								<SheetTitle>{t("usageGuide.title")}</SheetTitle>
								<SheetDescription>{t("usageGuide.description")}</SheetDescription>
							</div>
						</div>
					</SheetHeader>

					<div className="flex flex-col gap-6 px-4 py-4 md:px-8">
						{/* ── Harness selector tabs ───────────────────────── */}
						<section className="flex flex-col gap-2 transition-[border-color,background-color] duration-150 ease-out">
							<div className="flex items-center gap-2 text-sm font-medium">
								<span>{t("usageGuide.harness")}</span>
							</div>
							<Tabs value={harness} onValueChange={(value) => setUrlState({ harness: value as HarnessID })}>
								{/* No overflow-x-auto: TabsList now collapses whatever does not fit
								    into its own trailing dropdown, so the strip never clips. */}
								<TabsList className="flex w-full flex-row justify-start rounded-sm">
									{HARNESSES.map((h) => (
										<TabsTrigger key={h.id} value={h.id} className="flex flex-none shrink-0 gap-2">
											<div className="flex items-center gap-2">
												{h.icon}
												{h.label}
											</div>
										</TabsTrigger>
									))}
								</TabsList>
							</Tabs>
						</section>

						{/* ── Authentication method ──────────────────────── */}
						<section className="flex flex-col gap-2 transition-[border-color,background-color] duration-150 ease-out">
							<div className="flex items-center gap-2 text-sm font-medium">
								<span>{t("usageGuide.authentication")}</span>
							</div>
							<div className={cn("grid gap-2", visibleAuthMethods.length > 2 ? "sm:grid-cols-3" : "sm:grid-cols-2")}>
								{visibleAuthMethods.map((method) => {
									const { label } = authMethodCopy[method];
									const Icon = AUTH_METHOD_ICONS[method];
									const disabled = !availableAuthMethods.includes(method);
									return (
										<button
											key={method}
											type="button"
											disabled={disabled}
											onClick={() => setUrlState({ auth: method })}
											className={cn(
												"flex h-9 items-center gap-2 rounded-sm border px-3 py-2 text-left text-sm transition-[background-color,border-color,transform] duration-150 ease-out hover:bg-accent active:scale-[0.99]",
												authMethod === method && "border-primary bg-primary/5",
												disabled && "pointer-events-none opacity-50",
											)}
											data-testid={`mcp-usage-guide-auth-${method}`}
										>
											<Icon className="text-muted-foreground size-4 shrink-0" />
											<span className="truncate font-medium">{label}</span>
											{authMethod === method && <Check className="ml-auto size-4 shrink-0 text-green-600" />}
										</button>
									);
								})}
							</div>
							<p className="text-muted-foreground text-xs">{authMethodCopy[authMethod].description}</p>
							{!availableAuthMethods.includes("oauth") && (
								<p className="text-muted-foreground text-xs">
									<Trans
										t={t}
										i18nKey="usageGuide.oauthOff"
										components={{
											both: <span className="font-medium" />,
											oauth: <span className="font-medium" />,
											settings: <Link to="/workspace/config/mcp-gateway" className="text-primary underline" />,
										}}
									/>
								</p>
							)}
							{IS_ENTERPRISE && !idpConfigured && <p className="text-muted-foreground text-xs">{t("usageGuide.idpNeedsProvider")}</p>}
						</section>

						{/* ── Virtual key picker ─────────────────────────── */}
						{usesVirtualKey && (
							<section className="flex flex-col gap-2 transition-[border-color,background-color] duration-150 ease-out">
								<div className="flex items-center gap-2 text-sm font-medium">
									<span>{t("usageGuide.virtualKey")}</span>
								</div>
								<SearchSelect<VirtualKeyOption>
									async
									open={virtualKeySelectOpen}
									onOpenChange={setVirtualKeySelectOpen}
									options={virtualKeyOptions}
									onSearchChange={setVirtualKeySearch}
									isSearching={isFetchingVirtualKeys}
									isLoading={isFetchingVirtualKeys && virtualKeyOptions.length === 0}
									onValueSelect={(option) => {
										setSelectedVirtualKey(option.virtualKey);
										// Switching keys clears server selection and resets the scope.
										setUrlState({ vk: option.virtualKey.id, servers: [], scope: "all" });
										setVirtualKeySelectOpen(false);
									}}
									label={
										<Button
											type="button"
											variant="outline"
											className="h-9 w-full justify-start bg-transparent"
											data-testid="mcp-usage-guide-vk-select"
										>
											<KeyRound className="text-muted-foreground size-4" />
											<span className="truncate">{selectedVirtualKey?.name ?? t("usageGuide.searchVirtualKeys")}</span>
											{selectedVirtualKey && (
												<span className="text-muted-foreground ml-auto hidden font-mono text-xs sm:inline">
													{maskSecret(selectedVirtualKey.value)}
												</span>
											)}
										</Button>
									}
									entryView={(option) => (
										<div className="flex min-w-0 flex-1 items-center gap-2">
											<div className="flex min-w-0 flex-col">
												<span className="truncate font-medium">{option.label}</span>
												<span className="text-muted-foreground text-xs">{maskSecret(option.virtualKey.value)}</span>
											</div>
											{selectedVirtualKey?.id === option.virtualKey.id && <Check className="ml-auto size-4 text-green-600" />}
										</div>
									)}
									searchPlaceholder={t("usageGuide.searchVirtualKeysPlaceholder")}
									emptyMessage={t("usageGuide.noActiveVirtualKeys")}
									align="start"
									className="w-full"
									contentClassName="w-[var(--radix-popover-trigger-width)]"
								/>
							</section>
						)}

						{/* ── Server scope selector ──────────────────────── */}
						{usesVirtualKey && selectedVirtualKey && (
							<section className="flex flex-col gap-2 transition-[opacity,transform] duration-200 ease-out motion-reduce:transition-none">
								<div className="flex items-center gap-2 text-sm font-medium">
									<span>{t("usageGuide.serverAccess")}</span>
								</div>
								<div className="grid gap-2 sm:grid-cols-2">
									<button
										type="button"
										onClick={() => setUrlState({ scope: "all", servers: [] })}
										className={cn(
											"flex items-center gap-2 rounded-sm border px-3 py-2 h-9 text-left text-sm transition-[background-color,border-color,transform] duration-150 ease-out hover:bg-accent active:scale-[0.99]",
											serverScope === "all" && "border-primary bg-primary/5",
										)}
										data-testid="mcp-usage-guide-server-scope-all"
									>
										<Globe2 className="text-muted-foreground size-4" />
										<span className="font-medium">{t("usageGuide.allServers")}</span>
										{serverScope === "all" && <Check className="ml-auto size-4 text-green-600" />}
									</button>
									<button
										type="button"
										onClick={() => setUrlState({ scope: "selected" })}
										className={cn(
											"flex items-center gap-2 rounded-sm border px-3 py-2 h-9 text-left text-sm transition-[background-color,border-color,transform] duration-150 ease-out hover:bg-accent active:scale-[0.99]",
											serverScope === "selected" && "border-primary bg-primary/5",
										)}
										data-testid="mcp-usage-guide-server-scope-selected"
									>
										<Server className="text-muted-foreground size-4" />
										<span className="font-medium">{t("usageGuide.selectedServers")}</span>
										{serverScope === "selected" && <Check className="ml-auto size-4 text-green-600" />}
									</button>
								</div>

								{serverScope === "selected" && (
									<div className="transition-[opacity,transform] duration-200 ease-out motion-reduce:transition-none">
										<MultiSelect
											options={serverOptions}
											defaultValue={urlState.servers}
											resetOnDefaultValueChange
											onValueChange={(ids) => setUrlState({ servers: ids })}
											placeholder={isFetchingMCPClients ? t("usageGuide.loadingAllowedServers") : t("usageGuide.selectAllowedServers")}
											emptyIndicator={t("usageGuide.noAllowedServers")}
											maxCount={3}
											className="border-input text-foreground hover:bg-accent hover:text-accent-foreground h-8 rounded-sm bg-transparent font-normal"
											popoverClassName="w-[var(--radix-popover-trigger-width)]"
											data-testid="mcp-usage-guide-server-select"
										/>
									</div>
								)}
							</section>
						)}

						{/* ── Platform selector ───────────────────────────── */}
						{canGenerateCommand && activeHarness.usesPlatform && (
							<section className="flex flex-col gap-2 transition-[opacity,transform] duration-200 ease-out motion-reduce:transition-none">
								<div className="flex items-center gap-2 text-sm font-medium">
									<span>{t("usageGuide.platform")}</span>
								</div>
								<PlatformSelect platform={platform} onPlatformChange={(value) => setUrlState({ platform: value })} />
							</section>
						)}

						{/* ── Active harness install panel ────────────────── */}
						<activeHarness.Install
							canGenerateCommand={canGenerateCommand}
							clientConfig={bifrostConfig?.client_config}
							emptyMessage={emptyMessage}
							headers={headers}
							platform={platform}
							selectedServers={usesVirtualKey ? selectedServers : []}
							serverScope={usesVirtualKey ? serverScope : "all"}
						/>
					</div>
				</SheetContent>
			</Sheet>
		</>
	);
}