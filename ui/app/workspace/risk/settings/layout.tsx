import { createFileRoute } from "@tanstack/react-router";
import RiskSettingsPage from "./page";

export const Route = createFileRoute("/workspace/risk/settings")({
	component: RiskSettingsPage,
});