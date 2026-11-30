import { createFileRoute } from "@tanstack/react-router";
import RiskOverviewPage from "./page";

export const Route = createFileRoute("/workspace/risk/overview")({
	component: RiskOverviewPage,
});