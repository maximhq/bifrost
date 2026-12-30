/**
 * Routing Tree Page
 * Full-canvas read-only decision tree of the model routers.
 */

import { RoutingTreeView } from "./views/routingTreeView";

export const metadata = {
	title: "Routing Tree | Bifrost", // i18n-ignore: unused page metadata, not rendered in the SPA
	description: "Read-only decision tree visualization of model routers", // i18n-ignore: unused page metadata, not rendered in the SPA
};

export default function RoutingTreePage() {
	return (
		<div className="no-padding-parent no-border-parent h-[calc(var(--app-content-viewport)_)] w-full">
			<RoutingTreeView />
		</div>
	);
}