import { useActionParam } from "@/hooks/useActionParam";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { parseAsBoolean, parseAsString, useQueryStates } from "nuqs";
import RouterDetailView from "./views/routerDetailView";
import { RoutersTable } from "./views/routersTable";
import RouterWizard from "./views/routerWizard";

// LEAVE_ROUTER_PAGE clears the router page's own state from the URL.
const LEAVE_ROUTER_PAGE = { tab: null, view: null, check: null } as const;

// ModelRoutersPage is the Routers section: the list of model routers, a
// router's own page when the URL names one, and the full-page wizard that
// creates one.
export default function ModelRoutersPage() {
	const canCreate = useRbac(RbacResource.Routers, RbacOperation.Create);
	const [urlState, setUrlState] = useQueryStates(
		{
			router: parseAsString,
			action: parseAsString,
			create: parseAsBoolean.withDefault(false),
			// The router page's own tab, suggestions view and impact check,
			// cleared when leaving it so the next router's page does not open
			// on them.
			tab: parseAsString,
			view: parseAsString,
			check: parseAsString,
		},
		{ history: "push" },
	);
	const openWizard = () => void setUrlState({ create: true });
	useActionParam(
		"create",
		() => {
			// Consume the shortcut on the list entry before pushing the wizard.
			// Otherwise Back can replay the shortcut after the wizard is closed.
			void setUrlState({ action: null }, { history: "replace" }).then(() => {
				if (!urlState.create) openWizard();
			});
		},
		{ isOpen: urlState.create, enabled: canCreate },
	);

	if (urlState.create && canCreate) {
		return (
			<RouterWizard
				onCancel={() => void setUrlState({ create: false }, { history: "replace" })}
				onCreated={(id) => void setUrlState({ router: id, ...LEAVE_ROUTER_PAGE, create: false }, { history: "replace" })}
			/>
		);
	}

	// The list and a router's page sit in the full-height container the
	// projects page uses, so their spacing and the gap left below them match.
	return (
		<div className="no-padding-parent mx-auto flex h-[calc(var(--app-content-viewport)_-_var(--app-bottom-padding))] min-h-0 w-full flex-col overflow-hidden p-4">
			{urlState.router ? (
				<RouterDetailView
					key={urlState.router}
					routerId={urlState.router}
					onBack={() => void setUrlState({ router: null, ...LEAVE_ROUTER_PAGE })}
				/>
			) : (
				<RoutersTable onOpenRouter={(id) => void setUrlState({ router: id, ...LEAVE_ROUTER_PAGE })} onCreate={openWizard} />
			)}
		</div>
	);
}