import type { ResponsesOutputItem } from "@/lib/message";
import type { MCPClient } from "@/lib/types/mcp";

export function toolGroups(clients: MCPClient[]) {
	return clients
		.filter((c) => c.state === "healthy" || c.state === "degraded")
		.map(({ config, tools }) => {
			const allowed = new Set(config.tools_to_execute);
			return {
				name: config.name,
				tools: (tools ?? []).filter((tool) => allowed.has("*") || allowed.has(tool.name)).map((tool) => config.name + "-" + tool.name),
			};
		})
		.filter((group) => group.tools.length);
}

// The two gateway filters intersect. In a mixed selection, express whole clients as wildcards.
export function mcpHeaders(
	groups: ReturnType<typeof toolGroups>,
	selected: ReadonlySet<string> | null,
): Record<string, string> | undefined {
	if (selected === null) return;
	const clients: string[] = [];
	const tools: string[] = [];
	let partial = false;
	for (const group of groups) {
		const picked = group.tools.filter((tool) => selected.has(tool));
		if (picked.length === group.tools.length) {
			clients.push(group.name);
			tools.push(group.name + "-*");
		} else if (picked.length) {
			partial = true;
			tools.push(...picked);
		}
	}
	if (!partial && clients.length) return { "x-bf-mcp-include-clients": clients.join(",") };
	return { "x-bf-mcp-include-tools": tools.join(",") };
}

export function functionOutputs(items: ResponsesOutputItem[]) {
	const outputs = new Map<string, ResponsesOutputItem["output"]>();
	for (const item of items) {
		if (item.type === "function_call_output" && item.call_id) outputs.set(item.call_id, item.output);
	}
	return outputs;
}

export function automaticCalls(items: ResponsesOutputItem[], outputs = functionOutputs(items)) {
	return items.flatMap((item, index) => {
		if (!item.name) return [];
		const paired = item.type === "function_call" && item.call_id && outputs.has(item.call_id);
		const completed = item.type === "mcp_call" && (item.status === "completed" || (!item.status && item.output != null));
		if (!paired && !completed) return [];
		return [
			{
				id: item.id ?? item.call_id ?? String(index),
				name: item.name,
				args: item.arguments ?? "",
				output: paired && item.call_id ? outputs.get(item.call_id) : item.output,
			},
		];
	});
}