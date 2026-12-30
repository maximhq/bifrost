import { createFileRoute } from "@tanstack/react-router";
import RoutingTreePage from "./page";

export const Route = createFileRoute("/workspace/model-routers/tree")({
	component: RoutingTreePage,
});