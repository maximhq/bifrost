import { createFileRoute } from "@tanstack/react-router";
import AgentConnectionsPage from "./page";

export const Route = createFileRoute("/workspace/agent-gateway/connections")({
	component: AgentConnectionsPage,
});