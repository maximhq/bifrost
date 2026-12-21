import FullPageLoader from "@/components/fullPageLoader";
import { ProviderNames } from "@/lib/constants/logs";
import {
	useGetAllKeysQuery,
	useGetModelsQuery,
	useGetProvidersQuery,
	useLazyGetLogsStatsQuery,
	useLazyGetModelRankingsQuery,
} from "@/lib/store";
import { KnownProvider, ModelProviderKey } from "@/lib/types/config";
import { LogStats } from "@/lib/types/logs";
import { useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { ModelCatalogEmptyState } from "./modelCatalogEmptyState";
import ModelCatalogTable, { ModelCatalogRow } from "./modelCatalogTable";

interface OverviewTabProps {
	hasAccess: boolean;
}

function buildAliasDisplayMap(keys: Pick<ModelProviderKey, "aliases">[]) {
	const displayByValue = new Map<string, string[]>();

	for (const key of keys) {
		for (const [aliasName, rawConfig] of Object.entries(key.aliases ?? {})) {
			const config = rawConfig as unknown;
			const modelValues =
				typeof config === "string"
					? [config]
					: typeof config === "object" && config !== null
						? [(config as { model_id?: string }).model_id, (config as { model_name?: string }).model_name].filter(
								(value): value is string => Boolean(value),
							)
						: [];

			for (const modelValue of modelValues) {
				const aliases = displayByValue.get(modelValue) ?? [];
				if (!aliases.includes(aliasName)) {
					displayByValue.set(modelValue, [...aliases, aliasName]);
				}
			}
		}
	}

	return displayByValue;
}

function getDisplayModels(models: string[], displayByValue: Map<string, string[]>) {
	return models.flatMap((model) => displayByValue.get(model) ?? [model]);
}

export default function OverviewTab({ hasAccess }: OverviewTabProps) {
	const { t } = useTranslation("models");
	const [providerFilter, setProviderFilter] = useState("");
	const [statsMap, setStatsMap] = useState<Map<string, LogStats>>(new Map());
	const [rawModelsByProvider, setRawModelsByProvider] = useState<Map<string, string[]>>(new Map());
	const [isLoadingRankings, setIsLoadingRankings] = useState(true);

	const {
		data: providers,
		isLoading: isLoadingProviders,
		error: providersError,
		refetch: refetchProviders,
	} = useGetProvidersQuery(undefined, { skip: !hasAccess });
	// Only the total count is shown in the overview summary, so request a single row.
	const { data: modelsData } = useGetModelsQuery({ unfiltered: true, limit: 1 }, { skip: !hasAccess });
	// Single batched fetch of every provider's keys (including aliases) instead of 1 request per provider.
	const { data: allKeys, isLoading: isLoadingKeys } = useGetAllKeysQuery(undefined, { skip: !hasAccess });

	const [triggerGlobalStats, { data: globalStats }] = useLazyGetLogsStatsQuery();
	const [triggerStats] = useLazyGetLogsStatsQuery();
	const [triggerModelRankings] = useLazyGetModelRankingsQuery();

	useEffect(() => {
		if (!hasAccess) return;
		const now = new Date().toISOString();
		const dayAgo = new Date(Date.now() - 24 * 60 * 60 * 1000).toISOString();
		triggerGlobalStats({ filters: { start_time: dayAgo, end_time: now } });
	}, [hasAccess, triggerGlobalStats]);

	useEffect(() => {
		if (!providers || providers.length === 0) return;
		let cancelled = false;
		const now = new Date().toISOString();
		const dayAgo = new Date(Date.now() - 24 * 60 * 60 * 1000).toISOString();

		Promise.all(
			providers.map((p) =>
				triggerStats({ filters: { providers: [p.name], start_time: dayAgo, end_time: now } })
					.unwrap()
					.then((stats) => [p.name, stats] as const)
					.catch(
						() =>
							[
								p.name,
								{
									total_requests: 0,
									success_rate: 0,
									user_facing_success_rate: 0,
									average_latency: 0,
									user_facing_total_requests: 0,
									total_tokens: 0,
									prompt_tokens: 0,
									completion_tokens: 0,
									total_cost: 0,
								},
							] as const,
					),
			),
		).then((results) => {
			if (!cancelled) setStatsMap(new Map(results));
		});
		return () => {
			cancelled = true;
		};
	}, [providers, triggerStats]);

	// Fetch all (provider, model) pairs used over the last 30 days in a single
	// batched rankings request instead of one model-histogram query per provider.
	useEffect(() => {
		if (!providers || providers.length === 0) return;
		let cancelled = false;
		setIsLoadingRankings(true);
		const now = new Date().toISOString();
		const monthAgo = new Date(Date.now() - 30 * 24 * 60 * 60 * 1000).toISOString();

		triggerModelRankings({ filters: { start_time: monthAgo, end_time: now }, all: true })
			.unwrap()
			.then((data) => {
				if (cancelled) return;
				const byProvider = new Map<string, string[]>();
				for (const entry of data.rankings ?? []) {
					if (!entry.provider || !entry.model) continue;
					const list = byProvider.get(entry.provider);
					if (list) {
						if (!list.includes(entry.model)) list.push(entry.model);
					} else {
						byProvider.set(entry.provider, [entry.model]);
					}
				}
				setRawModelsByProvider(byProvider);
				setIsLoadingRankings(false);
			})
			.catch(() => {
				if (!cancelled) {
					setRawModelsByProvider(new Map());
					setIsLoadingRankings(false);
				}
			});
		return () => {
			cancelled = true;
		};
	}, [providers, triggerModelRankings]);

	const modelsUsedMap = useMemo(() => {
		const keysByProvider = new Map<string, Pick<ModelProviderKey, "aliases">[]>();
		for (const key of allKeys ?? []) {
			const list = keysByProvider.get(key.provider);
			if (list) {
				list.push(key);
			} else {
				keysByProvider.set(key.provider, [key]);
			}
		}
		const result = new Map<string, string[]>();
		for (const p of providers ?? []) {
			const models = rawModelsByProvider.get(p.name) ?? [];
			const keys = keysByProvider.get(p.name) ?? [];
			result.set(p.name, getDisplayModels(models, buildAliasDisplayMap(keys)));
		}
		return result;
	}, [providers, rawModelsByProvider, allKeys]);

	const isLoadingModels = isLoadingRankings || isLoadingKeys;

	const rows: ModelCatalogRow[] = useMemo(() => {
		if (!providers) return [];
		return providers.map((p) => {
			const isCustom = !ProviderNames.includes(p.name as KnownProvider);
			const modelsUsed = modelsUsedMap.get(p.name) ?? [];
			const providerStats = statsMap.get(p.name);
			const totalTraffic24h = providerStats?.total_requests ?? 0;
			const totalCost24h = providerStats?.total_cost ?? 0;
			return {
				providerName: p.name,
				isCustom,
				baseProviderType: p.custom_provider_config?.base_provider_type,
				modelsUsed,
				totalTraffic24h,
				totalCost24h,
			};
		});
	}, [providers, statsMap, modelsUsedMap]);

	// Clear the provider filter if the selected provider is no longer in the
	// list (e.g. deleted in another tab / via gossip) — otherwise the table
	// silently shows zero rows with no way back except clicking the dropdown.
	useEffect(() => {
		if (!providerFilter || !providers) return;
		if (!providers.some((p) => p.name === providerFilter)) {
			setProviderFilter("");
		}
	}, [providers, providerFilter]);

	const filteredRows = useMemo(() => {
		if (!providerFilter) return rows;
		return rows.filter((r) => r.providerName === providerFilter);
	}, [rows, providerFilter]);

	if (isLoadingProviders) {
		return <FullPageLoader />;
	}

	if (providersError) {
		return (
			<div className="flex h-full flex-col items-center justify-center gap-4 text-center">
				<p className="text-muted-foreground text-sm">{t("modelCatalog.failedLoadProviders")}</p>
				<button type="button" data-testid="model-catalog-retry-btn" onClick={refetchProviders} className="text-sm underline">
					{t("modelCatalog.retry")}
				</button>
			</div>
		);
	}

	if (!providers || providers.length === 0) {
		return <ModelCatalogEmptyState />;
	}

	return (
		<ModelCatalogTable
			rows={filteredRows}
			providerFilter={providerFilter}
			onProviderFilterChange={setProviderFilter}
			totalProviders={(providers ?? []).length}
			totalModels={modelsData?.total ?? 0}
			totalRequests24h={globalStats?.total_requests ?? 0}
			totalCost24h={globalStats?.total_cost ?? 0}
			isLoadingModels={isLoadingModels}
		/>
	);
}