import { ChevronRight, Wrench } from "lucide-react";
import { useTranslation } from "react-i18next";
import type { automaticCalls } from "../../utils/mcpTools";

function formatted(value: unknown) {
	if (typeof value === "string") {
		try {
			return JSON.stringify(JSON.parse(value), null, 2);
		} catch {
			return value;
		}
	}
	return JSON.stringify(value, null, 2);
}

export function AutomaticToolCalls({ calls }: { calls: ReturnType<typeof automaticCalls> }) {
	const { t } = useTranslation("config");
	return calls.map((call) => (
		<details key={call.id} className="group/call bg-card mb-2 overflow-hidden rounded-lg border text-xs">
			<summary data-testid={"automatic-tool-" + call.id} className="bg-muted/40 flex cursor-pointer items-center gap-2 px-3 py-2">
				<Wrench className="text-muted-foreground size-3.5 shrink-0" />
				<span className="truncate font-mono" title={call.name}>
					{call.name}
				</span>
				<span className="text-muted-foreground ml-auto shrink-0">{t("promptRepo.mcpTools.ran")}</span>
				<ChevronRight className="size-3.5 shrink-0 group-open/call:rotate-90" />
			</summary>
			<div className="space-y-2 p-3">
				<span>{t("promptRepo.arguments")}</span>
				<pre className="max-h-64 overflow-auto break-all whitespace-pre-wrap">{formatted(call.args)}</pre>
				<span>{t("promptRepo.outputColon")}</span>
				<pre className="max-h-64 overflow-auto break-all whitespace-pre-wrap">{formatted(call.output)}</pre>
			</div>
		</details>
	));
}