import { createFileRoute, Outlet, redirect } from "@tanstack/react-router";
import { IS_ENTERPRISE } from "@/lib/constants/config";
import { configApi } from "@/lib/store/apis/configApi";
import { store } from "@/lib/store/store";
import { ClientLayout } from "../clientLayout";

function WorkspaceLayout({ children }: { children: React.ReactNode }) {
	return <ClientLayout>{children}</ClientLayout>;
}

function RouteComponent() {
	return (
		<WorkspaceLayout>
			<Outlet />
		</WorkspaceLayout>
	);
}

export const Route = createFileRoute("/workspace")({
	beforeLoad: ({ location, matches, cause }) => {
		if (location.pathname === "/workspace" || location.pathname === "/workspace/") {
			// Enterprise lands on the personal Home page; OSS keeps the dashboard.
			throw redirect({ to: IS_ENTERPRISE ? "/workspace/home" : "/workspace/dashboard", replace: true });
		}
		if (cause === "preload") return;
		const skipsCoreConfig = matches.some((m) => {
			const data = m.staticData as { publicShell?: boolean; tempTokenScoped?: boolean } | undefined;
			return data?.publicShell === true || data?.tempTokenScoped === true;
		});
		if (!skipsCoreConfig) {
			// Start fetching core config in parallel with child chunk loading so
			// ClientLayout's config gate reuses the in-flight/cached RTK entry.
			void store.dispatch(configApi.endpoints.getCoreConfig.initiate({}, { subscribe: false }));
		}
	},
	component: RouteComponent,
});