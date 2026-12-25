import i18n from "@/lib/i18n";
import { extractAssetUrl, isSkewError, reportSkew } from "@/lib/utils/versionSkew";
import type { ErrorComponentProps } from "@tanstack/react-router";
import { useEffect } from "react";
import { I18nextProvider, useTranslation } from "react-i18next";
import { SkewScreen } from "./__updating";

const RELOAD_BTN_CLASS =
	"inline-flex h-8 shrink-0 cursor-pointer items-center justify-center gap-1.5 rounded-sm bg-primary px-3 text-sm font-medium whitespace-nowrap text-primary-foreground outline-none transition-all duration-100 hover:bg-primary/90 focus-visible:ring-1 focus-visible:ring-primary/50 focus-visible:ring-offset-1 active:scale-[0.99] disabled:pointer-events-none disabled:opacity-50";

function ErrorBody({ error }: Partial<ErrorComponentProps>) {
	const { t } = useTranslation("shell");
	const skew = isSkewError(error);

	// Notifying skew subscribers is a store write, so keep it out of render.
	useEffect(() => {
		if (skew) reportSkew("hard", extractAssetUrl(error));
	}, [skew, error]);

	if (skew) {
		return <SkewScreen />;
	}

	return (
		<main className="h-base flex items-center justify-center p-6">
			<div className="mx-auto w-full max-w-md text-center">
				<p className="text-foreground text-7xl font-bold tracking-tight">500</p>
				<h1 className="text-foreground mt-4 text-2xl font-semibold">{t("error.title")}</h1>
				<p className="text-muted-foreground mt-2 text-sm">{t("error.description")}</p>
				<div className="mt-6 flex items-center justify-center gap-3">
					<button type="button" className={RELOAD_BTN_CLASS} data-testid="error-reload-btn" onClick={() => window.location.reload()}>
						{t("error.reload")}
					</button>
				</div>
			</div>
		</main>
	);
}

export function ErrorComponent({ error }: Partial<ErrorComponentProps>) {
	return (
		<I18nextProvider i18n={i18n}>
			<ErrorBody error={error} />
		</I18nextProvider>
	);
}