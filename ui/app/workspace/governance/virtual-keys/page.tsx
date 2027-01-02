import VirtualKeysTable from "@/app/workspace/virtual-keys/views/virtualKeysTable";
import FullPageLoader from "@/components/fullPageLoader";
import { LoadErrorView } from "@/components/loadErrorView";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { useDebouncedValue } from "@/hooks/useDebounce";
import { parseAsSafeString } from "@/lib/queryParamsParser";
import { getErrorMessage, useGetVirtualKeysQuery } from "@/lib/store";
import { showLoadError } from "@/lib/utils/loadError";
import { VirtualKeySortBy } from "@/lib/types/governance";
import { isValidVirtualKeyMetadataFilterKey } from "@/lib/utils/virtualKeyMetadata";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { parseAsInteger, parseAsString, useQueryStates } from "nuqs";
import { useEffect, useRef } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import { pollWhileVisible } from "@/lib/store/polling";

const POLLING_INTERVAL = 5000;
const PAGE_SIZE = 25;

export default function GovernanceVirtualKeysPage() {
	const { t } = useTranslation("governance");
	const { t: tCommon } = useTranslation("common");
	const hasVirtualKeysAccess = useRbac(RbacResource.VirtualKeys, RbacOperation.View);
	const shownErrorsRef = useRef(new Set<string>());

	const [urlState, setUrlState] = useQueryStates(
		{
			search: parseAsSafeString.withDefault(""),
			owner_type: parseAsString.withDefault(""),
			owner_id: parseAsString.withDefault(""),
			// Links from before keys had one owner name the team or customer on its own.
			team_id: parseAsString.withDefault(""),
			customer_id: parseAsString.withDefault(""),
			user_id: parseAsString.withDefault(""),
			metadata_key: parseAsString.withDefault(""),
			metadata_value: parseAsString.withDefault(""),
			offset: parseAsInteger.withDefault(0),
			sort_by: parseAsString.withDefault(""),
			order: parseAsString.withDefault(""),
			selected_vk: parseAsString.withDefault(""),
		},
		{ history: "push" },
	);

	const ownerTypeFilter = urlState.owner_type || (urlState.team_id ? "team" : urlState.customer_id ? "customer" : "");
	const ownerIdFilter = urlState.owner_type ? urlState.owner_id : urlState.team_id || urlState.customer_id;

	const debouncedSearch = useDebouncedValue(urlState.search, 300);

	// A metadata key from the URL (a shared or hand-edited link) is checked with the server's rule
	// before it is sent: an invalid one would make every list and export request fail with 400.
	// It is dropped instead, and a banner offers to clear it.
	const metadataKeyInvalid = urlState.metadata_key !== "" && !isValidVirtualKeyMetadataFilterKey(urlState.metadata_key);
	const activeMetadataKey = metadataKeyInvalid ? "" : urlState.metadata_key;

	const {
		data: virtualKeysData,
		error: vkError,
		isLoading: vkLoading,
		refetch: refetchVirtualKeys,
	} = useGetVirtualKeysQuery(
		{
			limit: PAGE_SIZE,
			offset: urlState.offset,
			search: debouncedSearch || undefined,
			// The owner filter applies once a record of the chosen type is picked.
			...(ownerTypeFilter && ownerIdFilter ? { owner_type: ownerTypeFilter, owner_id: ownerIdFilter } : {}),
			user_id: urlState.user_id || undefined,
			metadata: activeMetadataKey ? { [activeMetadataKey]: urlState.metadata_value } : undefined,
			sort_by: (urlState.sort_by as VirtualKeySortBy) || undefined,
			order: (urlState.order as "asc" | "desc") || undefined,
		},
		{
			skip: !hasVirtualKeysAccess,
			...pollWhileVisible(POLLING_INTERVAL),
		},
	);

	const vkTotal = virtualKeysData?.total_count ?? 0;

	// Snap offset back when total shrinks past current page (e.g. delete last item on last page)
	useEffect(() => {
		if (!virtualKeysData || urlState.offset < vkTotal) return;
		setUrlState({
			offset: vkTotal === 0 ? 0 : Math.floor((vkTotal - 1) / PAGE_SIZE) * PAGE_SIZE,
		});
	}, [vkTotal, urlState.offset]);

	const isLoading = vkLoading;

	useEffect(() => {
		if (!vkError) {
			shownErrorsRef.current.clear();
			return;
		}
		const errorKey = `${!!vkError}`;
		if (shownErrorsRef.current.has(errorKey)) return;
		shownErrorsRef.current.add(errorKey);
		toast.error(t("virtualKeys.loadFailed", { message: getErrorMessage(vkError) }));
	}, [vkError]);

	if (isLoading) {
		return <FullPageLoader />;
	}

	if (showLoadError(vkError, virtualKeysData)) {
		return (
			<LoadErrorView
				entity={tCommon("entities.virtualKeys")}
				error={vkError}
				onRetry={() => void refetchVirtualKeys()}
				testId="virtual-keys-load-error"
			/>
		);
	}

	const handleSearchChange = (value: string) => {
		setUrlState({ search: value || null, offset: 0 });
	};

	const handleOwnerFilterChange = (ownerType: string, ownerId: string) => {
		setUrlState({ owner_type: ownerType || null, owner_id: ownerId || null, team_id: null, customer_id: null, offset: 0 });
	};

	const handleUserFilterChange = (value: string) => {
		setUrlState({ user_id: value || null, offset: 0 });
	};

	const handleMetadataFilterChange = (key: string, value: string) => {
		setUrlState({ metadata_key: key || null, metadata_value: key ? value : null, offset: 0 });
	};

	const handleOffsetChange = (newOffset: number) => {
		setUrlState({ offset: newOffset });
	};

	const handleSortChange = (newSortBy: string, newOrder: string) => {
		setUrlState({
			sort_by: newSortBy || null,
			order: newOrder || null,
			offset: 0,
		});
	};

	const handleSelectedVkChange = (id: string, options?: { offset?: number }) => {
		const update: Record<string, string | number | null> = {
			selected_vk: id || null,
		};
		if (options?.offset !== undefined) {
			update.offset = options.offset;
		}
		setUrlState(update);
	};

	return (
		<div className="no-padding-parent mx-auto flex h-[calc(var(--app-content-viewport)_-_var(--app-bottom-padding))] min-h-0 w-full flex-col overflow-hidden p-4">
			{metadataKeyInvalid && (
				<Alert variant="warning" className="mb-3" data-testid="vk-metadata-filter-invalid-alert">
					<AlertDescription className="flex items-center justify-between gap-3">
						<span>{t("virtualKeys.metadataFilterInvalid")}</span>
						<Button
							size="sm"
							variant="outline"
							data-testid="vk-metadata-filter-invalid-clear-btn"
							onClick={() => handleMetadataFilterChange("", "")}
						>
							{t("virtualKeys.clearFilter")}
						</Button>
					</AlertDescription>
				</Alert>
			)}
			<VirtualKeysTable
				virtualKeys={virtualKeysData?.virtual_keys || []}
				totalCount={virtualKeysData?.total_count || 0}
				search={urlState.search}
				debouncedSearch={debouncedSearch}
				onSearchChange={handleSearchChange}
				ownerTypeFilter={ownerTypeFilter}
				ownerIdFilter={ownerIdFilter}
				onOwnerFilterChange={handleOwnerFilterChange}
				userFilter={urlState.user_id}
				onUserFilterChange={handleUserFilterChange}
				metadataFilterKey={activeMetadataKey}
				metadataFilterValue={urlState.metadata_value}
				onMetadataFilterChange={handleMetadataFilterChange}
				offset={urlState.offset}
				limit={PAGE_SIZE}
				onOffsetChange={handleOffsetChange}
				sortBy={urlState.sort_by}
				order={urlState.order}
				onSortChange={handleSortChange}
				selectedVkId={urlState.selected_vk}
				onSelectedVkChange={handleSelectedVkChange}
			/>
		</div>
	);
}