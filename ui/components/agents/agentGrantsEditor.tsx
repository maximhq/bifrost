import { AgentSelector } from "@/components/entitySelectors/agentSelector";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import { useAgentNames } from "@/hooks/useAgentNames";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { Info, Trash2 } from "lucide-react";
import type { ReactNode } from "react";
import { Trans, useTranslation } from "react-i18next";
import { withBasePath } from "@/lib/utils/basePath";

interface AgentGrantsEditorProps {
	/** Granted agents by ID. */
	value: string[];
	onChange: (agentIds: string[]) => void;
	label?: string;
	/** Overridable so a holder other than a virtual key (a project, say) can say what the grant means. */
	tooltip?: ReactNode;
}

/**
 * Grants a virtual key access to registered A2A agents.
 *
 * Mirrors the MCP editors that sit beside it: a picker on top, removable rows
 * beneath. Agents that already allow every key by default are labelled as such
 * so an explicit grant is never added where it would be redundant. Each row
 * shows the agent's current name and gateway path, or its ID when the agents
 * list does not hold it.
 */
export function AgentGrantsEditor({ value, onChange, label, tooltip }: AgentGrantsEditorProps) {
	const { t } = useTranslation("common");
	// The agents list needs Agent Gateway view access; without it each row names the agent by its ID.
	const canViewAgents = useRbac(RbacResource.AgentGateway, RbacOperation.View);
	const names = useAgentNames({ skip: !canViewAgents });
	const add = (option: { value: string }) => {
		if (value.includes(option.value)) return;
		onChange([...value, option.value]);
	};

	const remove = (id: string) => onChange(value.filter((v) => v !== id));

	return (
		<div className="mt-6 space-y-2">
			<div className="flex items-center gap-2">
				<Label className="text-sm font-medium">{label ?? t("agentGrants.label")}</Label>
				<TooltipProvider>
					<Tooltip>
						<TooltipTrigger asChild>
							<span>
								<Info className="text-muted-foreground h-3 w-3" />
							</span>
						</TooltipTrigger>
						<TooltipContent>
							{tooltip ?? (
								<p>
									<Trans
										t={t}
										i18nKey="agentGrants.tooltip"
										values={{ path: withBasePath("/agents/a2a/<name>") }}
										components={{ path0: <span className="font-medium" /> }}
									/>
								</p>
							)}
						</TooltipContent>
					</Tooltip>
				</TooltipProvider>
			</div>

			<AgentSelector mode="add" fullWidth placeholder={t("agentGrants.selectPlaceholder")} onSelect={add} excludeIds={value} />

			{value.length > 0 && (
				<div className="divide-y overflow-hidden rounded-md border">
					{value.map((id) => {
						const name = names.get(id);
						const label = name ?? id;
						return (
							<div key={id} className="flex items-center justify-between gap-2 px-3 py-2">
								<div className="flex min-w-0 flex-col">
									<span className="truncate text-sm font-medium">{label}</span>
									{name && <span className="text-muted-foreground truncate text-xs">{withBasePath(`/agents/a2a/${name}`)}</span>}
								</div>
								<Button
									type="button"
									variant="ghost"
									size="sm"
									aria-label={t("agentGrants.removeAria", { name: label })}
									onClick={() => remove(id)}
								>
									<Trash2 className="h-4 w-4" />
								</Button>
							</div>
						);
					})}
				</div>
			)}
		</div>
	);
}