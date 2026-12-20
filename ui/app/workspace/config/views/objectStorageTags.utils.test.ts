import { describe, expect, it } from "vitest";
import {
	hasTagErrors,
	normalizeTags,
	rowIdsAfterRemove,
	rowIdsForTable,
	syncRowIds,
	tablesWithErrors,
	tagRowErrors,
	withTable,
} from "./objectStorageTags.utils";

const plain = (value: string) => ({ value, type: "plain_text" as const });

describe("tagRowErrors", () => {
	it("accepts fields, literals and env refs", () => {
		expect(
			tagRowErrors([
				{ key: "provider", field: "provider" },
				{ key: "team", value: plain("platform") },
				{ key: "env", value: { value: "", ref: "env.DEPLOY_ENV", type: "env" } },
			]),
		).toEqual([undefined, undefined, undefined]);
	});

	it("flags the same problems the server rejects", () => {
		expect(
			tagRowErrors([
				{ key: "", field: "provider" },
				{ key: "cost#center", value: plain("x") },
				{ key: "aws:team", value: plain("x") },
				{ key: "dup", field: "provider" },
				{ key: "dup", field: "model" },
				{ key: "empty", value: plain("") },
				{ key: "comma", value: plain("a,b") },
				{ key: "long", value: plain("x".repeat(257)) },
				{ key: "k".repeat(129), value: plain("x") },
				{ key: "secret", value: { value: "", ref: "vault.path/x", type: "vault" } },
			]),
		).toEqual([
			"keyRequired",
			"keyInvalid",
			"keyReserved",
			"keyDuplicate",
			"keyDuplicate",
			"valueRequired",
			"valueInvalid",
			"valueTooLong",
			"keyTooLong",
			"valueVault",
		]);
	});

	it("allows unicode letters", () => {
		expect(tagRowErrors([{ key: "équipe", value: plain("plateforme") }])).toEqual([undefined]);
	});

	it("accepts a value of spaces, as the server does", () => {
		expect(tagRowErrors([{ key: "blank", value: plain("   ") }])).toEqual([undefined]);
	});

	it("accepts decimal digits only, as the server does", () => {
		expect(tagRowErrors([{ key: "cost٣", value: plain("x") }])).toEqual([undefined]);
		expect(
			tagRowErrors([
				{ key: "cost²", value: plain("x") },
				{ key: "ok", value: plain("Ⅻ") },
			]),
		).toEqual(["keyInvalid", "valueInvalid"]);
	});

	it("counts lengths in UTF-16 positions, as S3 does", () => {
		const wide = "\u{10400}";
		expect(
			tagRowErrors([
				{ key: wide.repeat(64), value: plain(wide.repeat(128)) },
				{ key: wide.repeat(65), value: plain("x") },
				{ key: "wide", value: plain(wide.repeat(129)) },
			]),
		).toEqual([undefined, "keyTooLong", "valueTooLong"]);
	});

	it("flags keys that differ but share an Azure metadata name", () => {
		expect(
			tagRowErrors([
				{ key: "a.b", value: plain("x") },
				{ key: "a_b", value: plain("y") },
				{ key: "Team", value: plain("x") },
				{ key: "team", value: plain("y") },
				{ key: "2nd", value: plain("x") },
				{ key: "_2nd", value: plain("y") },
				{ key: "solo", value: plain("z") },
			]),
		).toEqual(["keyCollides", "keyCollides", "keyCollides", "keyCollides", "keyCollides", "keyCollides", undefined]);
	});
});

describe("hasTagErrors", () => {
	it("ignores tables left on defaults and counts the limit", () => {
		expect(hasTagErrors(undefined)).toBe(false);
		expect(hasTagErrors({ logs: [] })).toBe(false);
		const eleven = Array.from({ length: 11 }, (_, i) => ({ key: `k${i}`, value: plain("x") }));
		expect(hasTagErrors({ logs: eleven })).toBe(true);
	});
});

describe("normalizeTags", () => {
	it("treats no config and an empty object alike, and compares env refs not values", () => {
		expect(normalizeTags(undefined)).toBe(normalizeTags({}));
		const a = normalizeTags({ logs: [{ key: "env", value: { value: "<REDACTED>", ref: "env.X", type: "env" } }] });
		const b = normalizeTags({ logs: [{ key: "env", value: { value: "", ref: "env.X", type: "env" } }] });
		expect(a).toBe(b);
	});
});

describe("withTable", () => {
	it("sets and resets a table without dropping the object", () => {
		const set = withTable(undefined, "logs", [{ key: "team", value: plain("x") }]);
		expect(set.logs).toHaveLength(1);
		expect(withTable(set, "logs", undefined)).toEqual({});
	});
});

describe("tablesWithErrors", () => {
	it("names every configured table with a row error or too many tags, in tab order", () => {
		const tooMany = Array.from({ length: 11 }, (_, i) => ({ key: `k${i}`, value: plain("x") }));
		const tags = {
			relay_logs: [{ key: "cost#center", value: plain("x") }],
			logs: [{ key: "team", value: plain("platform") }],
			mcp_logs: tooMany,
		};
		expect(tablesWithErrors(tags)).toEqual(["mcp_logs", "relay_logs"]);
	});

	it("is empty for defaults and valid tables", () => {
		expect(tablesWithErrors(undefined)).toEqual([]);
		expect(tablesWithErrors({ agent_logs: [] })).toEqual([]);
	});
});

describe("normalizeTags value kinds", () => {
	it("tells a literal env.X apart from an env reference with the same text", () => {
		const literal = { logs: [{ key: "env", value: { value: "env.X", type: "plain_text" as const } }] };
		const reference = { logs: [{ key: "env", value: { value: "resolved", ref: "env.X", type: "env" as const } }] };
		expect(normalizeTags(literal)).not.toEqual(normalizeTags(reference));
	});

	it("ignores the resolved value of a reference", () => {
		const a = { logs: [{ key: "env", value: { value: "one", ref: "env.X", type: "env" as const } }] };
		const b = { logs: [{ key: "env", value: { value: "two", ref: "env.X", type: "env" as const } }] };
		expect(normalizeTags(a)).toEqual(normalizeTags(b));
	});
});

describe("row ids", () => {
	const counter = () => {
		let n = 0;
		return () => `id-${n++}`;
	};

	it("keeps ids while the row count holds, and makes new ones when it changes", () => {
		const make = counter();
		const ids = syncRowIds([], 2, make);
		expect(ids).toEqual(["id-0", "id-1"]);
		expect(syncRowIds(ids, 2, make)).toBe(ids);
		expect(syncRowIds(ids, 3, make)).toEqual(["id-2", "id-3", "id-4"]);
	});

	it("moves each later row's id up when an earlier row is removed", () => {
		expect(rowIdsAfterRemove(["a", "b", "c"], 0)).toEqual(["b", "c"]);
		expect(rowIdsAfterRemove(["a", "b", "c"], 1)).toEqual(["a", "c"]);
	});
});

describe("rowIdsForTable", () => {
	it("keeps the ids when the first edit turns the defaults into a custom table", () => {
		const ids = ["a", "b"];
		expect(rowIdsForTable(ids, false, true, 2, () => "new")).toBe(ids);
	});

	it("makes new ids when a reset brings the defaults back", () => {
		let n = 0;
		expect(rowIdsForTable(["a", "b"], true, false, 2, () => `new-${n++}`)).toEqual(["new-0", "new-1"]);
	});
});