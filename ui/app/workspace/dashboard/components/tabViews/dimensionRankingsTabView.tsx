import { Button } from "@/components/ui/button";
import { useTranslation } from "react-i18next";
import { useGetDimensionRankingsQuery, useLazyGetDimensionRankingsQuery } from "@/lib/store";
import type { DimensionRankingsResponse, LogFilters, RankingDimension } from "@/lib/types/logs";
import { forwardRef, useCallback, useEffect, useImperativeHandle, useMemo, useRef, useState } from "react";
import type { DashboardData } from "../../utils/exportUtils";
import { DASHBOARD_RANKINGS_LIMIT } from "../../utils/rankings";
import { DimensionRankingsTab } from "../dimensionRankingsTab";

/** Where the User Rankings tab reads its users from: governance users or the x-bf-dim-user label. */
export type UserRankingSource = "user" | "metadata_user";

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
	/** The user's explicit source choice for the user dimension; undefined picks governance unless it has no resolved users. */
	userSource?: UserRankingSource;
	onUserSourceChange?: (source: UserRankingSource) => void;
	/** Disables the source buttons while an export reads this view's snapshot. */
	sourceLocked?: boolean;
}

export const DimensionRankingsTabView = forwardRef<DimensionRankingsTabViewHandle, DimensionRankingsTabViewProps>(
	function DimensionRankingsTabView(
		{
			filters,
			active,
			dimension,
			dimensionLabel,
			testIdPrefix,
			dataKey,
			pdfMode,
			userSource: chosenSource,
			onUserSourceChange,
			sourceLocked,
		},
		ref,
	) {
		const { t } = useTranslation("observability");
		const userSource = dimension === "user" ? chosenSource : undefined;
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
		// The source the view shows, or undefined while the automatic choice still waits for governance users.
		const activeSource: RankingDimension | undefined = useMetadata
			? "metadata_user"
			: (userSource ?? primary.currentData)
				? dimension
				: undefined;

		const [triggerDimensionRankings] = useLazyGetDimensionRankingsQuery();
		const [exportData, setExportData] = useState<DimensionRankingsResponse | null>(null);

		// A snapshot belongs to the filters and source it was fetched with - drop it when those change,
		// and ignore any load still in flight for the previous ones.
		const snapshotGeneration = useRef(0);
		useEffect(() => {
			snapshotGeneration.current += 1;
			setExportData(null);
		}, [exportArg, userSource]);

		const loadData = useCallback(async () => {
			const generation = snapshotGeneration.current;
			try {
				// Export the source the view shows; only a view that has not chosen yet decides from the export itself.
				let snapshot = await triggerDimensionRankings({ ...exportArg, dimension: activeSource ?? dimension }, true).unwrap();
				if (!activeSource && needsMetadataUsers(snapshot)) {
					snapshot = await triggerDimensionRankings({ ...exportArg, dimension: "metadata_user" }, true).unwrap();
				}
				if (generation === snapshotGeneration.current) setExportData(snapshot);
			} catch {
				// Fall back to the capped view rather than failing the whole export.
				if (generation === snapshotGeneration.current) setExportData(null);
			}
		}, [exportArg, triggerDimensionRankings, dimension, activeSource]);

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
									disabled={sourceLocked}
									onClick={() => onUserSourceChange?.(source)}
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