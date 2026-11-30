import { createFileRoute } from "@tanstack/react-router";
import RiskPeoplePage from "./page";

export const Route = createFileRoute("/workspace/risk/people")({
	component: RiskPeoplePage,
});