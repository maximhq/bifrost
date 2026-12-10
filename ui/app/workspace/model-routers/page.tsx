import { useActionParam } from "@/hooks/useActionParam";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { parseAsString, useQueryStates } from "nuqs";
import { useState } from "react";
import RouterDetailView from "./views/routerDetailView";
import { RoutersTable } from "./views/routersTable";
import RouterWizard from "./views/routerWizard";

// ModelRoutersPage is the Routers section: the list of model routers, a
// router's own page when the URL names one, and the full-page wizard that
// creates one.
export default function ModelRoutersPage() {
	const canCreate = useRbac(RbacResource.Routers, RbacOperation.Create);
	const [urlState, setUrlState] = useQueryStates(
		{
			router: parseAsString,
			// The router page's own tab, cleared when leaving it.
			tab: parseAsString,
		},
		{ history: "push" },
	);
	const [creating, setCreating] = useState(false);
	useActionParam("create", () => setCreating(true), { isOpen: creating, enabled: canCreate });

	if (creating) {
		return (
			<RouterWizard
				onCancel={() => setCreating(false)}
				onCreated={(id) => {
					setCreating(false);
					void setUrlState({ router: id, tab: null });
				}}
			/>
		);
	}

	// The list and a router's page sit in the full-height container the
	// routing rules and projects pages use, so their spacing and the gap left
	// below them match.
	return (
		<div className="no-padding-parent mx-auto flex h-[calc(var(--app-content-viewport)_-_var(--app-bottom-padding))] min-h-0 w-full flex-col overflow-hidden p-4">
			{urlState.router ? (
				<RouterDetailView key={urlState.router} routerId={urlState.router} onBack={() => void setUrlState({ router: null, tab: null })} />
			) : (
				<RoutersTable onOpenRouter={(id) => void setUrlState({ router: id, tab: null })} onCreate={() => setCreating(true)} />
			)}
		</div>
	);
}