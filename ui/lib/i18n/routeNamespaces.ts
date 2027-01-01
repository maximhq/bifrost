import { NAMESPACES, type I18nNamespace } from "./resources";

// Maps route prefixes to the lazy namespaces their screens render. Most specific prefix wins.
// `common` and `shell` are always loaded at boot; workspace routes also include `governance`
// because Topbar mounts NotificationCenter and pages share NoPermissionView/LoggingDisabledView.
const ROUTE_NAMESPACE_RULES: ReadonlyArray<readonly [string, readonly I18nNamespace[]]> = [
	// Public / auth routes
	["/login", ["login"]],
	["/oauth", ["login"]],

	// More specific workspace sub-routes first
	["/workspace/config/mcp-gateway", ["config", "governance", "mcp", "observability"]],
	["/workspace/governance/virtual-keys", ["governance", "mcp", "models", "observability"]],
	["/workspace/governance/customers", ["governance", "models", "observability"]],
	["/workspace/governance/teams", ["governance", "models", "observability"]],

	// Observability / logs / agent / webhook routes
	["/workspace/dashboard", ["governance", "models", "observability"]],
	["/workspace/logs", ["config", "governance", "models", "observability"]],
	["/workspace/observability", ["governance", "observability"]],
	["/workspace/relay-logs", ["governance", "models", "observability"]],
	["/workspace/agent-logs", ["config", "governance", "models", "observability"]],
	["/workspace/mcp-logs", ["config", "governance", "models", "observability"]],
	["/workspace/agent-gateway", ["governance", "mcp", "models", "observability"]],
	["/workspace/webhooks", ["governance", "models", "observability"]],

	// Models / providers / routing / pricing routes
	["/workspace/live", ["governance", "models", "live"]],
	["/workspace/providers", ["config", "governance", "models", "observability"]],
	["/workspace/model-catalog", ["governance", "models", "observability"]],
	["/workspace/model-limits", ["governance", "models", "observability"]],
	["/workspace/model-routers", ["governance", "models", "observability"]],
	["/workspace/datasheet-editor", ["governance", "models", "observability"]],
	["/workspace/custom-pricing", ["config", "governance", "models", "observability"]],
	["/workspace/circuit-breaker", ["governance", "models"]],

	// MCP routes
	["/workspace/mcp-registry", ["governance", "mcp", "models", "observability"]],
	["/workspace/mcp-sessions", ["governance", "mcp", "models", "observability"]],
	["/workspace/mcp-auth-config", ["governance", "mcp"]],
	["/workspace/mcp-settings", ["config", "governance", "mcp", "observability"]],
	["/workspace/virtual-mcps", ["governance", "mcp", "models", "observability"]],
	["/workspace/oauth-grants", ["governance", "mcp", "observability"]],

	// Config / relays / prompts / skills / cluster / enterprise config routes
	["/workspace/config", ["config", "governance", "models", "observability"]],
	["/workspace/docs", ["config", "governance"]],
	["/workspace/relays", ["config", "governance", "mcp", "observability"]],
	["/workspace/prompt-repo", ["config", "governance", "observability"]],
	["/workspace/skills-repo", ["config", "governance", "observability"]],
	["/workspace/adaptive-routing", ["config", "governance"]],
	["/workspace/cluster", ["config", "governance"]],
	["/workspace/edge-control", ["config", "governance"]],
	["/workspace/scim", ["config", "governance"]],

	// Virtual keys (top-level alias)
	["/workspace/virtual-keys", ["governance", "mcp", "models", "observability"]],

	// The dev profiler renders untranslated text.
	["/pprof", []],
];

function matchesPrefix(pathname: string, prefix: string): boolean {
	return pathname === prefix || pathname.startsWith(`${prefix}/`);
}

export function routeNamespaces(pathname: string): readonly I18nNamespace[] {
	const normalized = pathname.length > 1 && pathname.endsWith("/") ? pathname.slice(0, -1) : pathname;
	// Bare /workspace only redirects to its landing page, which loads its own namespaces.
	if (normalized === "/workspace") return [];
	for (const [prefix, namespaces] of ROUTE_NAMESPACE_RULES) {
		if (matchesPrefix(normalized, prefix)) return namespaces;
	}
	// A route no rule lists (including the enterprise pages) waits for every namespace, as every
	// route did before catalogs loaded per route, so it never renders a key for a missing catalog.
	return NAMESPACES;
}