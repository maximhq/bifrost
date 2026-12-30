import { createFileRoute } from "@tanstack/react-router";
import ClusterMemoryPage from "./page";

export const Route = createFileRoute("/workspace/cluster/memory")({
	component: ClusterMemoryPage,
});