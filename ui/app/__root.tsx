import { ensureNamespaces } from "@/lib/i18n";
import { routeNamespaces } from "@/lib/i18n/routeNamespaces";
import { Outlet, createRootRoute, redirect } from "@tanstack/react-router";

/**
 * Root route. Intentionally minimal — does NOT wrap children in providers,
 * because the existing nested layouts (app/workspace/layout.tsx →
 * ClientLayout, app/login/layout.tsx, app/pprof/layout.tsx) each set up
 * their own ThemeProvider / ReduxProvider / NuqsAdapter / etc.
 *
 * If/when we consolidate provider setup, the providers can move here.
 */
export const Route = createRootRoute({
	beforeLoad: ({ location }) => {
		// Root index "/" → /login. The old app/page.tsx redirect lived here.
		if (location.pathname === "/" || location.pathname === "") {
			throw redirect({ to: "/login" });
		}
	},
	// Loaders run alongside the matched routes' code chunks, so the page's translation catalogs
	// download in parallel with its code instead of before it, as they would in beforeLoad.
	// The root match stays the same across in-app navigations, so it reloads on every one, and
	// blocks it, so the destination never renders before its catalogs are in.
	shouldReload: true,
	loader: {
		handler: ({ location }) => ensureNamespaces(routeNamespaces(location.pathname)),
		staleReloadMode: "blocking",
	},
	component: RootComponent,
});

function RootComponent() {
	return <Outlet />;
}