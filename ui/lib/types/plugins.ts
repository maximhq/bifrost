// Plugins types that match the Go backend structures

export const SEMANTIC_CACHE_PLUGIN = "semantic_cache";
export const MAXIM_PLUGIN = "maxim";

export type PluginType = "llm" | "mcp" | "http" | "a2a" | "relay" | "observability" | "mcp_connection";

// What a custom plugin is written in: a Go plugin built as a .so, or a Starlark script.
export type CustomPluginType = "go" | "starlark";

// Per-hook-call limits for a Starlark plugin; an omitted or 0 field uses code mode's default.
export interface StarlarkPluginLimits {
	max_steps?: number;
	max_memory_bytes?: number;
	max_value_bytes?: number;
	max_nesting_depth?: number;
}

export interface PluginStatus {
	name: string;
	status: string;
	logs: string[];
	types: PluginType[];
}

export interface Plugin {
	name: string;
	actualName?: string;
	enabled: boolean;
	config: any;
	isCustom: boolean;
	path?: string;
	type?: CustomPluginType;
	source?: string;
	sha256?: string;
	starlark_limits?: StarlarkPluginLimits;
	status?: PluginStatus;
	placement?: string;
	order?: number;
}

export interface PluginsResponse {
	plugins: Plugin[];
	count: number;
}

// Where a custom plugin's code comes from. A Starlark plugin sets either source or path.
export interface PluginSourceFields {
	type?: CustomPluginType;
	source?: string;
	sha256?: string;
	starlark_limits?: StarlarkPluginLimits;
}

export interface CreatePluginRequest extends PluginSourceFields {
	name: string;
	path?: string;
	enabled: boolean;
	config: any;
	placement?: string;
	order?: number;
}

export interface UpdatePluginRequest extends PluginSourceFields {
	enabled: boolean;
	path?: string;
	config?: any;
	placement?: string;
	order?: number;
}