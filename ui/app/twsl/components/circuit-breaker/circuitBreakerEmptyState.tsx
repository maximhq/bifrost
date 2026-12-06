import { Button } from "@/components/ui/button";
import { ArrowUpRight, CircuitBoard } from "lucide-react";
import { useTranslation } from "react-i18next";

const DOCS_URL = "https://docs.getbifrost.ai/enterprise/circuit-breaker";

interface CircuitBreakerEmptyStateProps {
	onAddClick: () => void;
	canCreate: boolean;
}

export function CircuitBreakerEmptyState({ onAddClick, canCreate }: CircuitBreakerEmptyStateProps) {
	const { t } = useTranslation("twsl");

	return (
		<div
			className="flex min-h-[80vh] w-full flex-col items-center justify-center gap-4 py-16 text-center"
			data-testid="circuit-breaker-empty-state"
		>
			<div className="text-muted-foreground">
				<CircuitBoard className="h-[5.5rem] w-[5.5rem]" strokeWidth={1} />
			</div>
			<div className="flex flex-col gap-1">
				<h1 className="text-muted-foreground text-xl font-medium">{t("circuitBreaker.emptyTitle")}</h1>
				<div className="text-muted-foreground mx-auto mt-2 w-full max-w-[600px] text-sm font-normal">
					{t("circuitBreaker.emptyDescription")}
				</div>
				<div className="mx-auto mt-6 flex flex-row flex-wrap items-center justify-center gap-2">
					<Button variant="outline" onClick={() => window.open(`${DOCS_URL}?utm_source=bfd`, "_blank", "noopener,noreferrer")}>
						{t("circuitBreaker.readMore")} <ArrowUpRight className="text-muted-foreground h-3 w-3" />
					</Button>
					<Button onClick={onAddClick} disabled={!canCreate} data-testid="create-circuit-breaker-btn">
						{t("circuitBreaker.addPolicy")}
					</Button>
				</div>
			</div>
		</div>
	);
}