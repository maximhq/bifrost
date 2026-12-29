import tailwindcss from "@tailwindcss/vite";
import { tanstackRouter } from "@tanstack/router-plugin/vite";
import react from "@vitejs/plugin-react";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { defineConfig } from "vite";
import { hoistBuiltUrlBasePath, renderBuiltUrl } from "./lib/utils/builtUrl";
import { chunkGroupOf, type GetModule } from "./viteChunkGroups";
import { devServerProxy } from "./viteDevProxy";
import { i18nCatalogs } from "./viteI18nCatalogs";
import { precompress } from "./vitePrecompress";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const isEnterpriseBuild = fs.existsSync(path.join(__dirname, "app", "enterprise"));

// Same rule as uiDevServerAddr in handlers/ui.go: digits only, 1-65535, otherwise 3000.
function uiDevPort(raw: string | undefined): number {
	const value = raw?.trim() ?? "";
	const port = /^\d+$/.test(value) ? Number(value) : 0;
	return port >= 1 && port <= 65535 ? port : 3000;
}

// Built on the first module the bundler asks about, when the module graph is complete. Each build starts
// without one, so a rebuild under --watch reads the new graph.
let sharedChunkGroup: ReturnType<typeof chunkGroupOf> | undefined;
function sharedChunkName(id: string, context: { getModuleInfo: GetModule }) {
	sharedChunkGroup ??= chunkGroupOf(path.resolve(__dirname, "app/main.tsx"), (moduleId) => context.getModuleInfo(moduleId));
	return sharedChunkGroup(id);
}

export default defineConfig({
	plugins: [
		tanstackRouter({
			target: "react",
			routesDirectory: "./app",
			generatedRouteTree: "./app/routeTree.gen.ts",
			// All routes live in layout.tsx files. page.tsx files are pure view
			// components imported by their sibling layout.tsx (Next-style mental
			// model preserved for content, but routing config lives in one place).
			routeToken: "layout",
			// Treat ONLY layout.tsx / __root.tsx as routes; everything else under app/
			// (page.tsx, views, components, helpers) is ignored.
			// Directory entries have no extension and are not matched, so recursion still works.
			routeFileIgnorePattern: "^(?!layout\\.tsx$|__root\\.tsx$).+\\.(tsx|ts|jsx|js)$",
			autoCodeSplitting: true,
		}),
		react(),
		i18nCatalogs(__dirname),
		tailwindcss(),
		{
			name: "reset-shared-chunk-groups",
			buildStart() {
				sharedChunkGroup = undefined;
			},
		},
		{
			name: "hoist-built-url-base-path",
			enforce: "post",
			generateBundle: {
				order: "post",
				handler(_options, bundle) {
					for (const item of Object.values(bundle)) {
						if (item.type === "chunk") {
							item.code = hoistBuiltUrlBasePath(item.code);
						}
					}
				},
			},
		},
		// Brotli and gzip copies of each text asset; the Go server sends one when the browser accepts it.
		precompress(),
	],
	resolve: {
		// Enterprise UI source is symlinked into ./app/enterprise; preserving symlinks
		// keeps module resolution rooted here so deps like zod / @phosphor-icons/react
		// resolve against this ui/node_modules rather than the symlink target's tree.
		preserveSymlinks: true,
		alias: {
			"@": path.resolve(__dirname),
			"@enterprise": isEnterpriseBuild
				? path.resolve(__dirname, "app", "enterprise")
				: path.resolve(__dirname, "app", "_fallbacks", "enterprise"),
			"@schemas": isEnterpriseBuild
				? path.resolve(__dirname, "app", "enterprise", "lib", "schemas")
				: path.resolve(__dirname, "app", "_fallbacks", "enterprise", "lib", "schemas"),
		},
	},
	define: {
		"process.env.NODE_ENV": JSON.stringify(process.env.NODE_ENV ?? "production"),
		"process.env.BIFROST_IS_ENTERPRISE": JSON.stringify(isEnterpriseBuild ? "true" : "false"),
		"process.env.BIFROST_DISABLE_PROFILER": JSON.stringify(process.env.BIFROST_DISABLE_PROFILER ?? ""),
		"process.env.BIFROST_ENTERPRISE_TRIAL_EXPIRY": JSON.stringify(process.env.ENTERPRISE_TRIAL_EXPIRY ?? ""),
		"process.env.BIFROST_PORT": JSON.stringify(process.env.BIFROST_PORT ?? ""),
	},
	server: {
		port: uiDevPort(process.env.BIFROST_UI_PORT),
		// Fail on a busy port instead of drifting to another one the Go proxy does not know about.
		strictPort: true,
		proxy: devServerProxy(process.env.BIFROST_PORT || "8080"),
	},
	build: {
		outDir: "out",
		emptyOutDir: true,
		rolldownOptions: {
			output: {
				codeSplitting: {
					minSize: 20_000,
					groups: [
						{
							name: "react-vendor",
							test: /[\\/]node_modules[\\/](react|react-dom|scheduler)[\\/]/,
							priority: 30,
						},
						{ name: sharedChunkName, priority: 20 },
					],
				},
			},
		},
	},
	experimental: {
		// Resolve chunk and asset URLs against the runtime base path; see lib/utils/builtUrl.ts.
		renderBuiltUrl,
	},
});