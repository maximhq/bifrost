import { Button } from "@/components/ui/button";
import { LazyMount, usePrefetchWhenIdle } from "@/components/ui/lazyMount";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { loadWithNamespaces } from "@/lib/i18n";
import { ModelProvider } from "@/lib/types/config";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { SettingsIcon, Trash } from "lucide-react";
import { lazy, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import ModelProviderKeysTableView from "./modelProviderKeysTableView";

const loadProviderConfigSheet = () =>
	loadWithNamespaces(
		() => import("../dialogs/providerConfigSheet"),
		["config/caching", "governance/sheet", "models/modelLimits", "models/providers", "models/virtualKeys"],
	);
const ProviderConfigSheet = lazy(loadProviderConfigSheet);

interface Props {
	provider: ModelProvider;
	onRequestDelete?: () => void;
	onDeletePrefetch?: () => void;
}

export default function ModelProviderConfig({ provider, onRequestDelete, onDeletePrefetch }: Props) {
	usePrefetchWhenIdle(loadProviderConfigSheet);
	const { t } = useTranslation("models");
	const [showConfigSheet, setShowConfigSheet] = useState(false);
	const hasDeleteProviderAccess = useRbac(RbacResource.ModelProvider, RbacOperation.Delete);
	const hasUpdateProviderAccess = useRbac(RbacResource.ModelProvider, RbacOperation.Update);

	const showApiKeys = useMemo(() => {
		if (provider.custom_provider_config) {
			return !(provider.custom_provider_config?.is_key_less ?? false);
		}
		return true;
	}, [provider.name, provider.custom_provider_config?.is_key_less]);

	const editConfigButton = (
		<div className="flex min-w-0 flex-wrap items-center gap-2">
			{onRequestDelete && hasDeleteProviderAccess && (
				<Button
					variant="outline"
					onClick={onRequestDelete}
					onMouseEnter={onDeletePrefetch}
					onFocus={onDeletePrefetch}
					className="text-destructive hover:bg-destructive/10 hover:text-destructive size-9 px-0"
					aria-label={t("providers.deleteProviderAria")}
					data-testid="provider-delete-btn"
				>
					<Trash className="h-4 w-4" />
				</Button>
			)}
			<Tooltip>
				<TooltipTrigger asChild>
					<Button
						variant="outline"
						className="size-9 px-0 @3xl/card-header:h-9 @3xl/card-header:w-auto @3xl/card-header:px-4"
						onClick={() => setShowConfigSheet(true)}
						onMouseEnter={() => void loadProviderConfigSheet()}
						onFocus={() => void loadProviderConfigSheet()}
						aria-label={hasUpdateProviderAccess ? t("providers.editConfigAria") : t("providers.viewConfigAria")}
					>
						<SettingsIcon className="h-4 w-4" />
						<span className="hidden @3xl/card-header:inline">
							{hasUpdateProviderAccess ? t("providers.editConfig") : t("providers.viewConfig")}
						</span>
					</Button>
				</TooltipTrigger>
				<TooltipContent>{hasUpdateProviderAccess ? t("providers.editConfig") : t("providers.viewConfig")}</TooltipContent>
			</Tooltip>
		</div>
	);

	return (
		<div className="flex w-full flex-col gap-2">
			<LazyMount open={showConfigSheet}>
				<ProviderConfigSheet show={showConfigSheet} onCancel={() => setShowConfigSheet(false)} provider={provider} />
			</LazyMount>
			<ModelProviderKeysTableView provider={provider} headerActions={editConfigButton} isKeyless={!showApiKeys} />
		</div>
	);
}