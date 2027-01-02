import { createFileRoute } from "@tanstack/react-router";
import GovernanceEntitiesPage from "./page";

export const Route = createFileRoute("/workspace/governance/entities/$slug")({
	component: GovernanceEntitiesPage,
});