import { Badge } from "@/components/ui/badge";
import { useProviderIconKey } from "@/hooks/useProviderIconKey";
import { RenderProviderIcon } from "@/lib/constants/icons";
import { getProviderLabel } from "@/lib/constants/logs";
import { Position } from "@xyflow/react";
import { Link2 } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { RULE_W, SCOPE_CONFIG, type ScopeKey, type TreeRoute } from "../constants";
import { RFEdgeHandle } from "./rfEdgeHandle";

export function RFRuleNode({ data }: { data: any }) {
	const { t } = useTranslation("models");
	const rule = data.rule as TreeRoute;
	const scopeColor = data.scopeColor as string;
	const cfg = SCOPE_CONFIG[rule.scope as ScopeKey];
	const multi = rule.targets.length > 1;
	const [hovered, setHovered] = useState(false);
	const iconOf = useProviderIconKey();

	return (
		<div
			className="relative"
			style={{ width: RULE_W }}
			tabIndex={0}
			role="button"
			aria-haspopup="true"
			aria-expanded={hovered}
			onMouseEnter={() => setHovered(true)}
			onMouseLeave={() => setHovered(false)}
			onFocus={() => setHovered(true)}
			onBlur={() => setHovered(false)}
			onClick={() => setHovered((v) => !v)}
			onKeyDown={(e) => {
				if (e.key === "Enter" || e.key === " ") {
					e.preventDefault();
					setHovered((v) => !v);
				}
			}}
		>
			<RFEdgeHandle type="target" position={Position.Left} accentColor={scopeColor} />
			{rule.chain && <RFEdgeHandle type="source" id="chain-out" position={Position.Right} accentColor={scopeColor} />}
			<div
				className="dark:bg-card relative z-10 cursor-grab rounded-lg border-2 bg-white shadow-sm active:cursor-grabbing"
				style={{ borderColor: scopeColor, borderStyle: rule.chain ? "dashed" : "solid" }}
				data-testid={`routing-tree-rule-node-${rule.id}`}
			>
				{/* scope header */}
				<div className={`flex items-center gap-1.5 rounded-t-[6px] px-3 py-1.5 ${cfg?.headerClass ?? "bg-gray-100 dark:bg-gray-800/30"}`}>
					<span className="h-1.5 w-1.5 flex-shrink-0 rounded-full" style={{ backgroundColor: scopeColor }} />
					<span className="text-[10px] font-semibold" style={{ color: scopeColor }}>
						{cfg ? t(cfg.labelKey) : rule.scope}
					</span>
					<div className="ml-auto flex items-center gap-1">
						{rule.chain && <Link2 className="h-3 w-3" style={{ color: scopeColor }} />}
						{!rule.enabled && (
							<Badge variant="secondary" className="px-1 py-0 text-[9px]">
								{t("routing.off")}
							</Badge>
						)}
					</div>
				</div>

				{/* rule name */}
				<div className="px-3 py-2">
					<p className="text-foreground truncate text-xs font-semibold">{rule.name}</p>
					{rule.priority > 0 && (
						<p className="text-muted-foreground mt-0.5 text-[10px]">{t("routing.treePriority", { value: rule.priority })}</p>
					)}
				</div>

				{/* targets footer */}
				<div
					className="flex items-center gap-1.5 rounded-b-[6px] border-t px-3 py-1.5"
					style={{ borderColor: `${scopeColor}40`, backgroundColor: `${scopeColor}08` }}
				>
					<div className="flex items-center gap-1">
						{rule.targets.slice(0, 4).map((target, i) => {
							const iconKey = iconOf(target.provider);
							return iconKey ? (
								<RenderProviderIcon key={i} provider={iconKey} size={12} />
							) : (
								<span key={i} className="bg-muted-foreground/30 h-2 w-2 rounded-full" />
							);
						})}
						{rule.targets.length > 4 && <span className="text-muted-foreground text-[9px]">+{rule.targets.length - 4}</span>}
					</div>
					<span className="text-muted-foreground ml-auto text-[10px]">{t("routing.treeTargetCount", { count: rule.targets.length })}</span>
				</div>

				{/* hover popover */}
				{hovered && (
					<div
						className="nodrag nowheel dark:bg-card absolute top-0 left-full z-50 ml-3 min-w-[190px] rounded-lg border-2 bg-white py-1.5 shadow-xl"
						style={{ borderColor: scopeColor }}
					>
						{rule.scope !== "global" && rule.scope_id && (
							<div className="mb-1 border-b px-3 pb-1.5">
								<p className="text-muted-foreground text-[10px]">
									<span className="font-semibold" style={{ color: scopeColor }}>
										{cfg ? t(cfg.labelKey) : rule.scope}:{" "}
									</span>
									<span className="text-foreground font-medium">{rule.scope_id}</span>
								</p>
							</div>
						)}
						{rule.chain && (
							<div className="mb-1 flex items-start gap-2 border-b px-3 pb-1.5">
								<Link2 className="mt-0.5 h-3 w-3 shrink-0" style={{ color: scopeColor }} />
								<p className="text-muted-foreground text-[10px] leading-snug">{t("routing.treeChainRuleHelp")}</p>
							</div>
						)}
						<p className="mb-1 px-3 text-[10px] font-semibold tracking-wide uppercase" style={{ color: scopeColor }}>
							{rule.chain ? t("routing.treeResolvedTarget") : t("routing.targets")}
						</p>
						{rule.targets.map((target, i) => {
							const isPassthrough = !target.provider && !target.model;
							const iconKey = iconOf(target.provider);
							return (
								<div key={i} className="hover:bg-muted flex items-center gap-2 px-3 py-1.5">
									{iconKey ? (
										<RenderProviderIcon provider={iconKey} size={13} />
									) : (
										<span className="bg-muted-foreground/30 h-3 w-3 flex-shrink-0 rounded-full" />
									)}
									<div className="min-w-0 flex-1">
										<p className="text-foreground truncate text-xs font-medium">
											{isPassthrough ? t("routing.passthrough") : target.provider ? getProviderLabel(target.provider) : target.model}
										</p>
										{target.model && target.provider && (
											<p className="text-muted-foreground truncate font-mono text-[10px]">{target.model}</p>
										)}
										{isPassthrough && <p className="text-muted-foreground/60 text-[10px] italic">{t("routing.passthroughOriginal")}</p>}
									</div>
									{target.tier && (
										<Badge
											variant="outline"
											className="shrink-0 px-1 py-0 text-[9px]"
											data-testid={`routing-tree-target-tier-${target.tier}`}
										>
											{target.tier}
										</Badge>
									)}
									{multi && (
										<span className="ml-1 shrink-0 text-[11px] font-semibold" style={{ color: scopeColor }}>
											{Math.round(target.weight * 100)}%
										</span>
									)}
								</div>
							);
						})}
					</div>
				)}
			</div>
		</div>
	);
}