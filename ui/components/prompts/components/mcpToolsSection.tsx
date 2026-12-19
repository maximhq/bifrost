import { AccordionItem, AccordionTrigger, AccordionContent } from "@/components/ui/accordion";
import { Checkbox } from "@/components/ui/checkbox";
import { useGetMCPClientsQuery, useLazyGetMCPClientsQuery } from "@/lib/store/apis/mcpApi";
import type { MCPClient } from "@/lib/types/mcp";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { usePromptContext } from "../context";
import { mcpHeaders, toolGroups } from "../utils/mcpTools";

const limit = 100;

function useConnectedTools(enabled: boolean) {
	const { data } = useGetMCPClientsQuery({ limit, state: "healthy" }, { skip: !enabled });
	const [loadPage] = useLazyGetMCPClientsQuery();
	const [remaining, setRemaining] = useState<MCPClient[]>([]);
	useEffect(() => {
		if (!data || !enabled || data.total_count <= limit) return;
		let cancelled = false;
		async function load(total: number) {
			const clients: MCPClient[] = [];
			for (let offset = limit; offset < total; offset += limit) {
				const { data: page } = await loadPage({ limit, state: "healthy", offset });
				if (cancelled || !page) return;
				clients.push(...page.clients);
			}
			setRemaining(clients);
		}
		void load(data.total_count);
		return () => {
			cancelled = true;
		};
	}, [enabled, data, loadPage]);
	return useMemo(
		() => toolGroups(data && enabled ? (data.total_count > limit ? [...data.clients, ...remaining] : data.clients) : []),
		[data, enabled, remaining],
	);
}

export function McpToolsSection() {
	const { t } = useTranslation("config");
	const { setRequestExtra } = usePromptContext();
	const canView = useRbac(RbacResource.MCPGateway, RbacOperation.View);
	const groups = useConnectedTools(canView);
	const [selected, setSelected] = useState<Set<string> | null>(null);
	const all = groups.flatMap((group) => group.tools);
	const active = selected ?? new Set(all);
	useEffect(() => {
		const headers = canView ? mcpHeaders(groups, selected) : undefined;
		setRequestExtra("mcpTools", headers ? { headers } : undefined);
		return () => setRequestExtra("mcpTools", undefined);
	}, [groups, selected, canView, setRequestExtra]);

	if (!all.length) return null;
	function row(label: string, tools: string[], id: string) {
		const count = tools.filter((tool) => active.has(tool)).length;
		const checked = count === tools.length ? true : count === 0 ? false : "indeterminate";
		return (
			<label className="flex cursor-pointer items-center gap-2 py-1 text-xs">
				<Checkbox
					checked={checked}
					className="data-[state=indeterminate]:bg-primary/50"
					data-testid={"mcp-tools-" + id}
					onCheckedChange={(value) => {
						const next = new Set(active);
						for (const tool of tools) {
							if (value) next.add(tool);
							else next.delete(tool);
						}
						setSelected(all.every((tool) => next.has(tool)) ? null : next);
					}}
				/>
				<span className="truncate" title={label}>
					{label}
				</span>
			</label>
		);
	}
	return (
		<AccordionItem value="mcpTools" className="flex min-h-0 shrink-0 flex-col overflow-hidden border-b-0 data-[state=open]:flex-1">
			<AccordionTrigger data-testid="mcp-tools-trigger" className="text-muted-foreground py-3 text-xs font-medium hover:no-underline">
				<span className="flex-1 text-left font-semibold uppercase">{t("promptRepo.mcpTools.title")}</span>
				<span className="tabular-nums">
					{t("promptRepo.mcpTools.summary", { selected: all.filter((tool) => active.has(tool)).length, total: all.length })}
				</span>
			</AccordionTrigger>
			<AccordionContent
				containerClassName="data-[state=open]:flex data-[state=open]:min-h-0 data-[state=open]:flex-1 data-[state=open]:flex-col"
				className="min-h-0 flex-1 overflow-y-auto px-1"
			>
				{row(t("promptRepo.mcpTools.all"), all, "all")}
				{groups.map((group) => (
					<div key={group.name} className="ml-2 border-l pl-3">
						{row(group.name, group.tools, "client-" + group.name)}
						<div className="text-muted-foreground ml-2 border-l pl-3">
							{group.tools.map((tool) => (
								<div key={tool}>{row(tool.slice(group.name.length + 1), [tool], "tool-" + tool)}</div>
							))}
						</div>
					</div>
				))}
			</AccordionContent>
		</AccordionItem>
	);
}