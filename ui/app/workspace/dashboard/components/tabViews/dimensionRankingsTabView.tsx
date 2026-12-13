import { Button } from "@/components/ui/button";
import { useTranslation } from "react-i18next";
import { useGetDimensionRankingsQuery, useLazyGetDimensionRankingsQuery } from "@/lib/store";
import type { DimensionRankingsResponse, LogFilters, RankingDimension } from "@/lib/types/logs";
import { forwardRef, useCallback, useEffect, useImperativeHandle, useMemo, useState } from "react";
import type { DashboardData } from "../../utils/exportUtils";
import { DASHBOARD_RANKINGS_LIMIT } from "../../utils/rankings";
import { DimensionRankingsTab } from "../dimensionRankingsTab";

function needsMetadataUsers(data: DimensionRankingsResponse) {
	return data.dimension === "user" && !data.rankings.some(({ id }) => id && id !== "unassigned" && id !== "other");
}

export interface DimensionRankingsTabViewHandle {
	getData: () => Partial<DashboardData>;
	loadData: () => Promise<void>;
}

interface DimensionRankingsTabViewProps {
	filters: LogFilters;
	active: boolean;
	dimension: RankingDimension;
	dimensionLabel: string;
	testIdPrefix: string;
	dataKey: keyof DashboardData;
	/** While a PDF export is rendering, show the uncapped export snapshot instead of the capped view. */
	pdfMode?: boolean;
}

export const DimensionRankingsTabView = forwardRef<DimensionRankingsTabViewHandle, DimensionRankingsTabViewProps>(
	function DimensionRankingsTabView({ filters, active, dimension, dimensionLabel, testIdPrefix, dataKey, pdfMode }, ref) {
		const { t } = useTranslation("observability");
		const [userSource, setUserSource] = useState<"user" | "metadata_user">();
		const fetchArg = useMemo(() => ({ filters, dimension, limit: DASHBOARD_RANKINGS_LIMIT }), [filters, dimension]);
		// Exports are never truncated: they ask for every ranked entity.
		const exportArg = useMemo(() => ({ filters, dimension, all: true }), [filters, dimension]);
		const primary = useGetDimensionRankingsQuery(fetchArg, {
			skip: !active || userSource === "metadata_user",
		});
		const useMetadata =
			userSource === "metadata_user" ||
			(userSource === undefined && dimension === "user" && primary.currentData && needsMetadataUsers(primary.currentData));
		const metadata = useGetDimensionRankingsQuery({ ...fetchArg, dimension: "metadata_user" }, { skip: !active || !useMetadata });

		const { currentData: data, isFetching } = useMetadata ? metadata : primary;

		const [triggerDimensionRankings] = useLazyGetDimensionRankingsQuery();
		const [exportData, setExportData] = useState<DimensionRankingsResponse | null>(null);

		// A snapshot belongs to the filters it was fetched with - drop it when those change.
		useEffect(() => setExportData(null), [exportArg, userSource]);

		const loadData = useCallback(async () => {
			try {
				let snapshot = await triggerDimensionRankings({ ...exportArg, dimension: userSource ?? dimension }, true).unwrap();
				if (!userSource && needsMetadataUsers(snapshot)) {
					snapshot = await triggerDimensionRankings({ ...exportArg, dimension: "metadata_user" }, true).unwrap();
				}
				setExportData(snapshot);
			} catch {
				// Fall back to the capped view rather than failing the whole export.
				setExportData(null);
			}
		}, [exportArg, triggerDimensionRankings, dimension, userSource]);

		useImperativeHandle(
			ref,
			() => ({
				getData: () => ({ [dataKey]: exportData ?? data ?? null }),
				loadData,
			}),
			[data, exportData, dataKey, loadData],
		);

		return (
			<>
				{dimension === "user" && (
					<div className="mb-3 flex flex-wrap gap-2">
						{(["user", "metadata_user"] as const).map((source) => {
							const selected = source === (pdfMode && exportData ? exportData.dimension : useMetadata ? "metadata_user" : "user");
							return (
								<Button
									key={source}
									size="sm"
									variant={selected ? "default" : "outline"}
									aria-pressed={selected}
									onClick={() => setUserSource(source)}
									data-testid={`${testIdPrefix}-${source}`}
								>
									{source === "user" ? t("dashboard.governanceUser") : t("dashboard.metadataUser")}
								</Button>
							);
						})}
					</div>
				)}
				<DimensionRankingsTab
					data={(pdfMode ? (exportData ?? data) : data) ?? null}
					loading={isFetching && !data}
					dimensionLabel={dimensionLabel}
					testIdPrefix={testIdPrefix}
					attributed
				/>
			</>
		);
	},
);