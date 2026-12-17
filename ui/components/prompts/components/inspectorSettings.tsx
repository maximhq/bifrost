import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { useGetCoreConfigQuery } from "@/lib/store/apis/configApi";
import { useEffect } from "react";
import { useTranslation } from "react-i18next";
import { usePromptContext } from "../context";

const captureRaw = { headers: { "x-bf-send-back-raw-request": "true", "x-bf-send-back-raw-response": "true" } };

export function InspectorSettings() {
	const { t } = useTranslation("config");
	const { requestExtras, setRequestExtra } = usePromptContext();
	const { data: coreConfig, isSuccess } = useGetCoreConfigQuery({});
	// The gateway ignores the raw capture headers unless per-request raw overrides are allowed.
	const allowed = coreConfig?.client_config?.allow_per_request_raw_override ?? false;
	const enabled = !!requestExtras.inspector;
	useEffect(() => {
		if (isSuccess && !allowed && enabled) setRequestExtra("inspector", undefined);
	}, [isSuccess, allowed, enabled, setRequestExtra]);
	return (
		<div className="space-y-1">
			<div className="flex items-center justify-between gap-3">
				<Label htmlFor="prompt-inspector-capture" className="text-xs">
					{t("promptRepo.inspector.capture")}
				</Label>
				<Switch
					id="prompt-inspector-capture"
					data-testid="prompt-inspector-capture"
					disabled={!allowed}
					checked={allowed && enabled}
					onCheckedChange={(on) => setRequestExtra("inspector", on ? captureRaw : undefined)}
				/>
			</div>
			{isSuccess && !allowed && (
				<p data-testid="prompt-inspector-capture-disabled" className="text-muted-foreground text-xs">
					{t("promptRepo.inspector.captureDisabled", { setting: t("logging.allowRawOverride") })}
				</p>
			)}
		</div>
	);
}