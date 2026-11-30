import { createFileRoute } from "@tanstack/react-router";
import RiskDevicesPage from "./page";

export const Route = createFileRoute("/workspace/risk/devices")({
	component: RiskDevicesPage,
});