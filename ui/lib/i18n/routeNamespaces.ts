import { NAMESPACES, type CatalogSpec } from "./resources";

// Maps route prefixes to the lazy catalog sections their screens render. Most specific prefix wins.
// `common` and `shell` are always loaded at boot; workspace routes also include `governance/notifications`
// because Topbar mounts NotificationCenter, and most share NoPermissionView (`governance/noPermission`).
// Sections used only inside lazily imported sheets/dialogs are loaded alongside those chunks.
// Some rules list more than the open-source page shows, because the enterprise component in the same place needs it.
const ROUTE_NAMESPACE_RULES: ReadonlyArray<readonly [string, readonly CatalogSpec[]]> = [
	// Public / auth routes
	["/login", ["login"]],
	["/oauth", ["login"]],

	// More specific workspace sub-routes first
	["/workspace/config/mcp-gateway", ["config/mcpSettings", "config/saveChanges", "governance/notifications", "mcp/registry"]],
	["/workspace/config/security", ["config/security", "config/mcpSettings", "config/saveChanges", "governance/notifications"]],
	["/workspace/config/warp", ["config/warp", "governance/notifications", "governance/noPermission"]],
	["/workspace/governance/virtual-keys", ["governance/notifications", "governance/virtualKeys", "models/providers", "models/virtualKeys"]],
	[
		"/workspace/governance/customers",
		[
			"governance/notifications",
			"governance/customers",
			"governance/webhooks",
			"mcp/registry",
			"models",
			"observability/connectors",
			"observability/relayLogs",
		],
	],
	[
		"/workspace/governance/teams",
		[
			"governance/notifications",
			"governance/teams",
			"governance/webhooks",
			"mcp/registry",
			"models",
			"observability/connectors",
			"observability/relayLogs",
		],
	],
	["/workspace/logs/connectors", ["governance/notifications", "governance/connectorsUnlock", "observability/connectors"]],
	[
		"/workspace/providers/model-limits",
		["governance/notifications", "governance/sheet", "models/modelLimits", "models/routing", "models/virtualKeys"],
	],
	[
		"/workspace/custom-pricing/overrides",
		["governance/notifications", "models/customPricing", "models/modelCatalog", "models/virtualKeys"],
	],
	["/workspace/model-routers/tree", ["governance/notifications", "models/routing"]],
	[
		"/workspace/mcp-registry/library",
		["governance/notifications", "governance/noPermission", "mcp/common", "mcp/library", "mcp/registry", "observability/filters"],
	],
	["/workspace/webhooks/deliveries", ["governance/notifications", "governance/webhooks", "observability/filters", "observability/logs"]],

	// Observability / logs / agent / webhook routes
	["/workspace/dashboard", ["governance/notifications", "governance/noPermission", "observability/dashboard", "observability/logs"]],
	["/workspace/logs", ["governance/notifications", "governance/noPermission", "observability/dashboard", "observability/logs"]],
	["/workspace/observability", ["governance/notifications", "governance/noPermission", "observability/connectors"]],
	[
		"/workspace/relay-logs",
		[
			"governance/notifications",
			"governance/noPermission",
			"observability/agentGateway",
			"observability/dashboard",
			"observability/logs",
			"observability/relayLogs",
		],
	],
	[
		"/workspace/agent-logs",
		[
			"config/enterprise",
			"governance/notifications",
			"governance/noPermission",
			"observability/agentLogs",
			"observability/dashboard",
			"observability/logs",
		],
	],
	[
		"/workspace/mcp-logs",
		[
			"config/enterprise",
			"governance/notifications",
			"governance/noPermission",
			"observability/agentLogs",
			"observability/dashboard",
			"observability/logs",
		],
	],
	[
		"/workspace/agent-gateway",
		[
			"governance/notifications",
			"governance/noPermission",
			"mcp/registry",
			"models/virtualKeys",
			"observability/agentGateway",
			"observability/dashboard",
			"observability/logs",
		],
	],
	["/workspace/webhooks", ["governance/notifications", "governance/noPermission", "governance/webhooks"]],

	// Models / providers / routing / pricing routes
	["/workspace/providers", ["governance/notifications", "governance/noPermission", "models/providers"]],
	["/workspace/model-catalog", ["governance/notifications", "governance/noPermission", "models/modelCatalog", "models/customPricing"]],
	[
		"/workspace/model-limits",
		["governance/notifications", "governance/sheet", "models/modelLimits", "models/routing", "models/virtualKeys"],
	],
	[
		"/workspace/model-routers",
		[
			"governance/notifications",
			"governance/noPermission",
			"models/modelCatalog",
			"models/providers",
			"models/routing",
			"models/virtualKeys",
			"observability/celBuilder",
			"observability/logs",
		],
	],
	["/workspace/datasheet-editor", ["governance/notifications", "governance/noPermission", "models/datasheet", "models/customPricing"]],
	["/workspace/custom-pricing", ["config/modelSettings", "governance/notifications", "governance/noPermission"]],
	["/workspace/circuit-breaker", ["governance/notifications", "governance/noPermission", "models/routing"]],

	// MCP routes
	[
		"/workspace/mcp-registry",
		["governance/notifications", "governance/noPermission", "mcp/common", "mcp/registry", "observability/filters"],
	],
	["/workspace/mcp-sessions", ["governance/notifications", "mcp/common", "mcp/registry", "mcp/sessions", "observability/filters"]],
	["/workspace/mcp-auth-config", ["governance/notifications", "mcp/authConfig"]],
	[
		"/workspace/mcp-settings",
		["config/mcpSettings", "config/saveChanges", "governance/notifications", "governance/noPermission", "mcp/registry"],
	],
	[
		"/workspace/virtual-mcps",
		["governance/notifications", "governance/mcpConfigs", "mcp/common", "mcp/library", "mcp/registry", "models/virtualKeys"],
	],
	["/workspace/oauth-grants", ["governance/notifications", "mcp/common", "mcp/oauthGrants", "observability/filters"]],

	// Config / relays / prompts / skills / cluster / enterprise config routes
	["/workspace/config", ["config/saveChanges", "governance/notifications", "governance/noPermission"]],
	["/workspace/docs", ["config/docs", "governance/notifications"]],
	["/workspace/relays", ["config/proxy", "config/relays", "governance/notifications", "governance/noPermission", "mcp/openapi"]],
	[
		"/workspace/prompt-repo",
		["config/promptRepo", "governance/notifications", "governance/promptDeployments", "models/routing", "observability/connectors"],
	],
	["/workspace/skills-repo", ["config/skillsRepo", "config/enterprise", "governance/notifications", "governance/noPermission"]],
	[
		"/workspace/adaptive-routing",
		["config/enterprise", "governance/notifications", "governance/noPermission", "observability/connectors", "observability/logs"],
	],
	[
		"/workspace/cluster",
		["config/enterprise", "governance/notifications", "governance/noPermission", "observability/connectors", "observability/logs"],
	],
	[
		"/workspace/edge-control",
		[
			"config/enterprise",
			"governance/notifications",
			"governance/noPermission",
			"mcp/registry",
			"models",
			"observability/connectors",
			"observability/relayLogs",
		],
	],
	["/workspace/scim", ["config/enterprise", "governance/notifications", "governance/noPermission", "mcp/common"]],

	// Virtual keys (top-level redirect to /workspace/governance/virtual-keys)
	["/workspace/virtual-keys", ["governance/notifications", "governance/noPermission"]],

	// The dev profiler renders untranslated text.
	["/pprof", []],
];

function matchesPrefix(pathname: string, prefix: string): boolean {
	return pathname === prefix || pathname.startsWith(`${prefix}/`);
}

export function routeNamespaces(pathname: string): readonly CatalogSpec[] {
	const normalized = pathname.length > 1 && pathname.endsWith("/") ? pathname.slice(0, -1) : pathname;
	// Bare /workspace only redirects to its landing page, which loads its own namespaces.
	if (normalized === "/workspace") return [];
	for (const [prefix, specs] of ROUTE_NAMESPACE_RULES) {
		if (matchesPrefix(normalized, prefix)) return specs;
	}
	// A route no rule lists (including the enterprise pages) waits for every namespace, as every
	// route did before catalogs loaded per route, so it never renders a key for a missing catalog.
	return NAMESPACES;
}