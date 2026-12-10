import fs from "fs";
import path from "path";
import { describe, expect, it } from "vitest";

import { deepEqual } from "./deepEqual";

// Expected values match lodash.isequal 4.5.0 for every shape the governance sheets compare.
describe("deepEqual", () => {
	const cases: Array<{ id: string; a: unknown; b: unknown; want: boolean }> = [
		{ id: "DEEPEQ-01 equal numbers", a: 1, b: 1, want: true },
		{ id: "DEEPEQ-02 different numbers", a: 1, b: 2, want: false },
		{ id: "DEEPEQ-03 number versus numeric string", a: 1, b: "1", want: false },
		{ id: "DEEPEQ-04 NaN equals NaN", a: Number.NaN, b: Number.NaN, want: true },
		{ id: "DEEPEQ-05 zero equals negative zero", a: 0, b: -0, want: true },
		{ id: "DEEPEQ-06 undefined versus null", a: undefined, b: null, want: false },
		{ id: "DEEPEQ-07 null equals null", a: null, b: null, want: true },
		{ id: "DEEPEQ-08 undefined equals undefined", a: undefined, b: undefined, want: true },
		{ id: "DEEPEQ-09 booleans differ", a: true, b: false, want: false },
		{ id: "DEEPEQ-10 missing key versus undefined value", a: { a: 1 }, b: { a: 1, b: undefined }, want: false },
		{ id: "DEEPEQ-11 undefined value versus missing key", a: { a: 1, b: undefined }, b: { a: 1 }, want: false },
		{ id: "DEEPEQ-12 undefined value on both sides", a: { b: undefined }, b: { b: undefined }, want: true },
		{ id: "DEEPEQ-13 key order ignored", a: { a: 1, b: 2 }, b: { b: 2, a: 1 }, want: true },
		{ id: "DEEPEQ-14 equal arrays", a: [1, 2], b: [1, 2], want: true },
		{ id: "DEEPEQ-15 array order matters", a: [1, 2], b: [2, 1], want: false },
		{ id: "DEEPEQ-16 array length matters", a: [1], b: [1, undefined], want: false },
		{ id: "DEEPEQ-17 array versus array-like object", a: [1], b: { 0: 1 }, want: false },
		{ id: "DEEPEQ-18 empty array versus empty object", a: [], b: {}, want: false },
		{ id: "DEEPEQ-19 object versus null", a: {}, b: null, want: false },
		{ id: "DEEPEQ-20 equal nested objects", a: { a: { b: [{ c: 1 }] } }, b: { a: { b: [{ c: 1 }] } }, want: true },
		{ id: "DEEPEQ-21 nested leaf differs", a: { a: { b: [{ c: 1 }] } }, b: { a: { b: [{ c: 2 }] } }, want: false },
		{ id: "DEEPEQ-22 sparse array versus a value at the hole", a: new Array(1), b: [7], want: false },
		{
			id: "DEEPEQ-23 sparse arrays with the same holes",
			a: Object.assign(new Array(3), { 0: 1, 2: 3 }),
			b: Object.assign(new Array(3), { 0: 1, 2: 3 }),
			want: true,
		},
		{ id: "DEEPEQ-24 hole versus an undefined element", a: Object.assign(new Array(3), { 0: 1, 2: 3 }), b: [1, undefined, 3], want: true },
	];

	for (const tc of cases) {
		it(tc.id, () => {
			expect(deepEqual(tc.a, tc.b)).toBe(tc.want);
			expect(deepEqual(tc.b, tc.a)).toBe(tc.want);
		});
	}
});

// The customer sheet compares its initial state with the current form values to decide isDirty.
describe("deepEqual on the customer sheet state", () => {
	const customerState = () => ({
		name: "acme",
		budgets: [
			{ id: "b1", max_limit: 100, reset_duration: "1M", reset_config: undefined },
			{ id: "b2", max_limit: 50, reset_duration: "3M", reset_config: { quarter_start_month: 2 } },
		],
		tokenMaxLimit: undefined as number | undefined,
		tokenResetDuration: "1h",
		requestMaxLimit: 10 as number | undefined,
		requestResetDuration: "1h",
		calendarAligned: false,
	});

	it("DEEPEQ-CUST-01 untouched form is clean", () => {
		expect(deepEqual(customerState(), customerState())).toBe(true);
	});
	it("DEEPEQ-CUST-02 edited name is dirty", () => {
		expect(deepEqual(customerState(), { ...customerState(), name: "acme2" })).toBe(false);
	});
	it("DEEPEQ-CUST-03 cleared rate limit is dirty", () => {
		expect(deepEqual(customerState(), { ...customerState(), requestMaxLimit: undefined })).toBe(false);
	});
	it("DEEPEQ-CUST-04 added budget row is dirty", () => {
		const current = customerState();
		current.budgets.push({ id: "", max_limit: 1, reset_duration: "1d", reset_config: undefined });
		expect(deepEqual(customerState(), current)).toBe(false);
	});
	it("DEEPEQ-CUST-05 budget row without its reset_config key is dirty", () => {
		const current = customerState();
		const { reset_config: _dropped, ...rest } = current.budgets[0];
		current.budgets[0] = rest as (typeof current.budgets)[0];
		expect(deepEqual(customerState(), current)).toBe(false);
	});
	it("DEEPEQ-CUST-06 nested reset_config change is dirty", () => {
		const current = customerState();
		current.budgets[1] = { ...current.budgets[1], reset_config: { quarter_start_month: 3 } };
		expect(deepEqual(customerState(), current)).toBe(false);
	});
	it("DEEPEQ-CUST-07 reordered budget rows are dirty", () => {
		const current = customerState();
		current.budgets.reverse();
		expect(deepEqual(customerState(), current)).toBe(false);
	});
	it("DEEPEQ-CUST-08 toggling calendar alignment and back is clean", () => {
		const current = { ...customerState(), calendarAligned: true };
		expect(deepEqual(customerState(), current)).toBe(false);
		expect(deepEqual(customerState(), { ...current, calendarAligned: false })).toBe(true);
	});
});

// The team sheet compares its initial state with the current form values to decide isDirty.
describe("deepEqual on the team sheet state", () => {
	const teamState = () => ({
		name: "platform",
		customerId: "",
		budgets: [
			{
				id: "b1",
				maxLimit: 100 as number | undefined,
				resetDuration: "1M",
				resetConfig: undefined as { quarter_start_month?: number } | undefined,
			},
			{ id: "b2", maxLimit: 20 as number | undefined, resetDuration: "3M", resetConfig: { quarter_start_month: 1 } },
		],
		tokenMaxLimit: undefined as number | undefined,
		tokenResetDuration: "1h",
		requestMaxLimit: undefined as number | undefined,
		requestResetDuration: "1h",
		calendarAligned: true,
		contentLogging: "inherit",
	});

	it("DEEPEQ-TEAM-01 untouched form is clean", () => {
		expect(deepEqual(teamState(), teamState())).toBe(true);
	});
	it("DEEPEQ-TEAM-02 changed customer is dirty", () => {
		expect(deepEqual(teamState(), { ...teamState(), customerId: "c1" })).toBe(false);
	});
	it("DEEPEQ-TEAM-03 changed content logging is dirty", () => {
		expect(deepEqual(teamState(), { ...teamState(), contentLogging: "disabled" })).toBe(false);
	});
	it("DEEPEQ-TEAM-04 removed budget row is dirty", () => {
		const current = teamState();
		current.budgets.pop();
		expect(deepEqual(teamState(), current)).toBe(false);
	});
	it("DEEPEQ-TEAM-05 budget row without its resetConfig key is dirty", () => {
		const current = teamState();
		const { resetConfig: _dropped, ...rest } = current.budgets[0];
		current.budgets[0] = rest as (typeof current.budgets)[0];
		expect(deepEqual(teamState(), current)).toBe(false);
	});
	it("DEEPEQ-TEAM-06 budget limit typed then cleared back to undefined is clean", () => {
		const current = teamState();
		current.budgets[0] = { ...current.budgets[0], maxLimit: 5 };
		expect(deepEqual(teamState(), current)).toBe(false);
		current.budgets[0] = { ...current.budgets[0], maxLimit: 100 };
		expect(deepEqual(teamState(), current)).toBe(true);
	});
	it("DEEPEQ-TEAM-07 rate limit set where none was is dirty", () => {
		expect(deepEqual(teamState(), { ...teamState(), tokenMaxLimit: 1000 })).toBe(false);
	});
});

// The UI itself no longer depends on or imports the deprecated lodash.isequal package
// or its types. Another package may still bring it in as its own dependency.
describe("lodash.isequal removal", () => {
	const uiRoot = path.resolve(__dirname, "..", "..");
	const banned = ["lodash.isequal", "@types/lodash.isequal"];

	it("DEEPEQ-PKG-01 package.json does not list lodash.isequal", () => {
		const pkg = JSON.parse(fs.readFileSync(path.join(uiRoot, "package.json"), "utf8"));
		const all = { ...pkg.dependencies, ...pkg.devDependencies, ...pkg.peerDependencies, ...pkg.optionalDependencies };
		for (const name of banned) expect(all, `package.json lists ${name}`).not.toHaveProperty([name]);
	});

	it("DEEPEQ-PKG-03 no UI source or build script loads lodash.isequal", () => {
		// A quoted lodash.isequal or @types/lodash.isequal module name after `from` (import and
		// export ... from), `import(` (dynamic import), `import ` (side-effect import) or `require(`.
		const loadsPackage = /(?:\bfrom\s*|\bimport\s*\(\s*|\bimport\s+|\brequire\s*\(\s*)["'`](?:@types\/)?lodash\.isequal["'`]/;
		const sourceFile = /\.(?:ts|tsx|mts|cts|js|jsx|mjs|cjs)$/;
		const offenders: string[] = [];
		// app/enterprise links to the Enterprise UI, which this repository does not own.
		const enterpriseLink = path.join(uiRoot, "app", "enterprise");
		const check = (full: string) => {
			if (full !== __filename && loadsPackage.test(fs.readFileSync(full, "utf8"))) {
				offenders.push(path.relative(uiRoot, full));
			}
		};
		const walk = (dir: string, recurse: boolean) => {
			for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
				const full = path.join(dir, entry.name);
				if (entry.name === "node_modules" || entry.name.startsWith(".") || full === enterpriseLink) continue;
				if (entry.isDirectory()) {
					if (recurse) walk(full, true);
				} else if (sourceFile.test(entry.name)) {
					check(full);
				}
			}
		};
		for (const top of ["app", "components", "hooks", "lib", "scripts"]) walk(path.join(uiRoot, top), true);
		// Build configuration at the ui/ root (vite and vitest configs).
		walk(uiRoot, false);
		expect(offenders).toEqual([]);
		// The walk reads every UI source file, which can outlast the default timeout on a busy runner.
	}, 30000);
});