import { ShieldAlert } from "lucide-react";
import { useTranslation } from "react-i18next";
import ContactUsView from "../views/contactUsView";

export default function RiskPlaceholderView({ testIdPrefix }: { testIdPrefix: string }) {
	const { t } = useTranslation("governance");

	return (
		<div className="h-full w-full">
			<ContactUsView
				className="mx-auto min-h-[80vh]"
				icon={<ShieldAlert className="h-[5.5rem] w-[5.5rem]" strokeWidth={1} />}
				title={t("risk.unlockTitle")}
				description={t("risk.unlockDescription")}
				readmeLink="https://docs.getbifrost.ai/enterprise"
				testIdPrefix={testIdPrefix}
			/>
		</div>
	);
}