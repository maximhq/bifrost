import { describe, expect, it } from "vitest";
import { reformatJson } from "./datasetJsonText";

// A cell as log curation stores it: the captured {{input}} is written {{input}}.
const captured = '[{"name":"search","arguments":{"q":"{\\u007binput}}","n":1}}]';

describe("reformatJson", () => {
	it("keeps a captured literal {{input}} escaped after an edit to another argument", () => {
		const edited = JSON.parse(JSON.stringify(JSON.parse(captured))); // sanity: plain round trip decodes it
		expect(edited[0].arguments.q).toBe("{{input}}");
		const editedText = reformatJson(captured, 2).replace('"n": 1', '"n": 2');
		expect(editedText).toContain("{\\u007binput}}");
		expect(editedText).not.toContain("{{");
		expect(reformatJson(editedText, 2)).toBe(editedText);
	});

	it("leaves a placeholder the user typed as a placeholder", () => {
		const typed = '{"q":"{{input}}"}';
		expect(reformatJson(typed, 2)).toBe('{\n  "q": "{{input}}"\n}');
	});

	it("keeps both kinds apart in one cell", () => {
		const out = reformatJson('{"a":"{\\u007bx}}","b":"{{y}}"}');
		expect(out).toBe('{"a":"{\\u007bx}}","b":"{{y}}"}');
	});

	it("does not touch an escaped backslash followed by u007b", () => {
		const text = '{"a":"\\\\u007b"}';
		expect(reformatJson(text)).toBe(text);
	});

	it("returns text that is not JSON as it is", () => {
		expect(reformatJson("{\\u007b not json")).toBe("{\\u007b not json");
	});

	it("keeps an integer beyond the safe range byte for byte when another field is edited", () => {
		const text = '{"id":9007199254740993,"n":1.0,"big":12345678901234567890123,"e":1E400}';
		const out = reformatJson(text, 2);
		expect(out).toBe('{\n  "id": 9007199254740993,\n  "n": 1.0,\n  "big": 12345678901234567890123,\n  "e": 1E400\n}');
		expect(reformatJson(out.replace('"n": 1.0', '"n": 2'), 2)).toContain("9007199254740993");
	});

	it("keeps a \\u007b escape in another field when the first holds a private-use escape", () => {
		const text = '{"a":"\\ue000","b":"{\\u007bx}}"}';
		expect(reformatJson(text, 2)).toBe('{\n  "a": "\\ue000",\n  "b": "{\\u007bx}}"\n}');
	});

	it("is not affected by a literal U+E000 in the input", () => {
		const text = '{"a":"\ue000","b":"{\\u007bx}}","c":"{{y}}"}';
		expect(reformatJson(text, 2)).toBe('{\n  "a": "\ue000",\n  "b": "{\\u007bx}}",\n  "c": "{{y}}"\n}');
	});

	it("formats nested arrays, objects and empty containers like JSON.stringify", () => {
		const values = [
			{ a: [1, [2, 3], [], {}], b: { c: { d: [] }, e: "x" }, f: null, g: true },
			[],
			{},
			[{}, [[]]],
			"s",
			12,
			{ 'k"q': "a\nb" },
		];
		for (const v of values) {
			const compact = JSON.stringify(v);
			expect(reformatJson(compact, 2)).toBe(JSON.stringify(v, null, 2));
			expect(reformatJson(JSON.stringify(v, null, 4), 2)).toBe(JSON.stringify(v, null, 2));
			expect(reformatJson(JSON.stringify(v, null, 2))).toBe(compact);
		}
	});

	it("keeps whitespace inside strings and escapes verbatim", () => {
		const text = '{ "a" : " x  y\\t\\"z\\/ " , "b":[ ] }';
		expect(reformatJson(text, 2)).toBe('{\n  "a": " x  y\\t\\"z\\/ ",\n  "b": []\n}');
	});
});