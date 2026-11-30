import { createFileRoute } from "@tanstack/react-router";
import RiskAppsPage from "./page";

export const Route = createFileRoute("/workspace/risk/apps")({
	component: RiskAppsPage,
});