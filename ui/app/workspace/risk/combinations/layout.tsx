import { createFileRoute } from "@tanstack/react-router";
import RiskCombinationsPage from "./page";

export const Route = createFileRoute("/workspace/risk/combinations")({
	component: RiskCombinationsPage,
});