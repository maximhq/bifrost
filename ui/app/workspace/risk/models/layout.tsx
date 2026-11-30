import { createFileRoute } from "@tanstack/react-router";
import RiskModelsPage from "./page";

export const Route = createFileRoute("/workspace/risk/models")({
	component: RiskModelsPage,
});