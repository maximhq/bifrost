import { AccordionItem, AccordionTrigger, AccordionContent } from "@/components/ui/accordion";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { ModelSelector } from "@/components/ui/modelSelector";
import { ProviderSelector } from "@/components/ui/providerSelector";
import { Switch } from "@/components/ui/switch";
import { useGetPluginsQuery } from "@/lib/store";
import type { ModelProvider } from "@/lib/types/config";
import { SEMANTIC_CACHE_PLUGIN } from "@/lib/types/plugins";
import { cn } from "@/lib/utils";
import { ArrowDown, ArrowUp, Plus, Trash2 } from "lucide-react";
import { useEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { usePromptContext } from "../context";
import { customRequestHeaders, emptyCache, gatewayRequest } from "../utils/gatewayControls";

export function GatewayControls({ open, filter }: { open: boolean; filter: (provider: ModelProvider) => boolean }) {
	const { t } = useTranslation("config");
	const { t: g } = useTranslation("config", { keyPrefix: "promptRepo.gatewayControls" });
	const { requiredHeaders, setCustomHeaders, setRequestExtra } = usePromptContext();
	const { data: plugins } = useGetPluginsQuery();
	const enabled = plugins === undefined || plugins.some((plugin) => plugin.name === SEMANTIC_CACHE_PLUGIN && plugin.enabled);
	const nextId = useRef(0);
	const [fallbacks, setFallbacks] = useState<{ id: number; provider: string; model: string }[]>([]);
	const [rows, setRows] = useState<{ id: number; name: string; value: string }[]>([]);
	const [cache, setCache] = useState(emptyCache);
	const { extra, count, invalidTTL, invalidThreshold } = useMemo(
		() => gatewayRequest(fallbacks, cache, enabled, requiredHeaders),
		[fallbacks, cache, enabled, requiredHeaders],
	);
	const { headers, errors } = useMemo(() => customRequestHeaders(rows, requiredHeaders), [rows, requiredHeaders]);
	useEffect(() => {
		setRequestExtra("gatewayControls", extra);
	}, [extra, setRequestExtra]);
	useEffect(() => () => setRequestExtra("gatewayControls", undefined), [setRequestExtra]);
	useEffect(() => {
		if (!Object.keys(headers).length) return;
		setCustomHeaders((prev) => ({ ...prev, ...headers }));
		return () =>
			setCustomHeaders((prev) => {
				const next = { ...prev };
				for (const name of Object.keys(headers)) delete next[name];
				return next;
			});
	}, [headers, setCustomHeaders]);

	function move(index: number, delta: number) {
		const next = [...fallbacks];
		const [row] = next.splice(index, 1);
		next.splice(index + delta, 0, row);
		setFallbacks(next);
	}
	return (
		<AccordionItem value="gateway" className={cn("flex min-h-0 flex-col border-b-0", open ? "flex-1" : "shrink-0 overflow-hidden")}>
			<AccordionTrigger className="text-muted-foreground shrink-0 pt-2 pr-1 pb-3 text-xs font-medium uppercase hover:no-underline">
				<span className="flex-1 text-left font-semibold">{g("title")}</span>
				<Badge variant="secondary">{count + Object.keys(headers).length}</Badge>
			</AccordionTrigger>
			<AccordionContent
				containerClassName="data-[state=open]:flex data-[state=open]:min-h-0 data-[state=open]:flex-1 data-[state=open]:flex-col"
				className="min-h-0 flex-1 space-y-5 overflow-y-auto px-1 pb-3 text-xs"
			>
				<section className="space-y-2">
					<div className="flex items-center justify-between">
						<h4 className="font-medium">{g("fallbacks")}</h4>
						<Button
							variant="ghost"
							size="sm"
							onClick={() => setFallbacks([...fallbacks, { id: nextId.current++, provider: "", model: "" }])}
						>
							<Plus />
							{t("promptRepo.add")}
						</Button>
					</div>
					{fallbacks.map((row, i) => (
						<div className="space-y-2 rounded-md border p-2" key={row.id}>
							<div className="flex items-center">
								<span className="mr-auto">{i + 1}</span>
								<Button size="icon" variant="ghost" aria-label={g("up")} disabled={!i} onClick={() => move(i, -1)}>
									<ArrowUp />
								</Button>
								<Button size="icon" variant="ghost" aria-label={g("down")} disabled={i === fallbacks.length - 1} onClick={() => move(i, 1)}>
									<ArrowDown />
								</Button>
								<Button
									size="icon"
									variant="ghost"
									aria-label={g("remove")}
									onClick={() => setFallbacks(fallbacks.filter((r) => r !== row))}
								>
									<Trash2 />
								</Button>
							</div>
							<ProviderSelector
								filter={filter}
								value={row.provider}
								placeholder={t("caching.selectProvider")}
								onChange={(provider: string) => setFallbacks(fallbacks.map((r) => (r === row ? { ...r, provider, model: "" } : r)))}
							/>
							<ModelSelector
								unfiltered
								allowCustomModel
								disabled={!row.provider}
								provider={row.provider}
								value={row.model}
								placeholder={t("promptRepo.selectModel")}
								onChange={(model) => setFallbacks(fallbacks.map((r) => (r === row ? { ...r, model } : r)))}
							/>
						</div>
					))}
				</section>
				<fieldset disabled={!enabled} className="space-y-2 disabled:opacity-70">
					<legend className="font-medium">{t("caching.cacheSettings")}</legend>
					<p className="text-muted-foreground">{g(enabled ? "hint" : "off")}</p>
					<label className="grid gap-1">
						{g("key")}
						<Input value={cache.key} onChange={(e) => setCache({ ...cache, key: e.target.value })} />
					</label>
					<label className="grid gap-1">
						{g("ttl")}
						<Input aria-invalid={invalidTTL} value={cache.ttl} onChange={(e) => setCache({ ...cache, ttl: e.target.value })} />
					</label>
					{invalidTTL && <p className="text-destructive">{g("invalidTTL")}</p>}
					<label className="grid gap-1">
						{g("type")}
						<select
							className="bg-background h-9 rounded-md border px-2"
							value={cache.type}
							onChange={(e) => setCache({ ...cache, type: e.target.value as typeof cache.type })}
						>
							<option value="">{t("promptRepo.autoDefault")}</option>
							<option value="direct">{g("direct")}</option>
							<option value="semantic">{g("semantic")}</option>
						</select>
					</label>
					{cache.type === "semantic" && (
						<label className="grid gap-1">
							{t("caching.similarityThreshold")}
							<Input
								aria-invalid={invalidThreshold}
								value={cache.threshold}
								onChange={(e) => setCache({ ...cache, threshold: e.target.value })}
							/>
						</label>
					)}
					{invalidThreshold && <p className="text-destructive">{t("caching.validation.threshold")}</p>}
					<label className="flex items-center justify-between">
						{g("noStore")}
						<Switch disabled={!enabled} checked={cache.noStore} onCheckedChange={(noStore) => setCache({ ...cache, noStore })} />
					</label>
				</fieldset>
				<section className="space-y-2">
					<div className="flex items-center justify-between">
						<h4 className="font-medium">{g("headers")}</h4>
						<Button variant="ghost" size="sm" onClick={() => setRows([...rows, { id: nextId.current++, name: "", value: "" }])}>
							<Plus />
							{t("promptRepo.add")}
						</Button>
					</div>
					{rows.map((row, index) => {
						const error = errors[index];
						return (
							<div key={row.id}>
								<div className="flex items-center gap-1">
									<Input
										className="min-w-0"
										aria-label={g("name")}
										placeholder={g("name")}
										value={row.name}
										onChange={(e) => setRows(rows.map((r) => (r === row ? { ...r, name: e.target.value } : r)))}
									/>
									<Input
										className="min-w-0"
										aria-label={t("promptRepo.value")}
										placeholder={t("promptRepo.value")}
										value={row.value}
										onChange={(e) => setRows(rows.map((r) => (r === row ? { ...r, value: e.target.value } : r)))}
									/>
									<Button variant="ghost" size="icon" aria-label={g("remove")} onClick={() => setRows(rows.filter((r) => r !== row))}>
										<Trash2 />
									</Button>
								</div>
								{error && <p className="text-destructive">{g(error)}</p>}
							</div>
						);
					})}
				</section>
			</AccordionContent>
		</AccordionItem>
	);
}