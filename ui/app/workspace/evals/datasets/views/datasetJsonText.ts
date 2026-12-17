// reformatJson rewrites only the whitespace between the tokens of JSON text and copies every
// token as it was: strings with all their escapes (a { escape that curation stores for a
// literal {{ stays escaped, a {{ the user typed stays a placeholder), numbers and literals
// verbatim (an integer beyond 2^53 is not rounded). indent is the number of spaces per level;
// without it the output has no whitespace between tokens, like JSON.stringify. Text that is
// not valid JSON comes back as it is. JSON.parse only validates; its result is never used.
export function reformatJson(text: string, indent?: number): string {
	try {
		JSON.parse(text);
	} catch {
		return text;
	}
	const unit = indent && indent > 0 ? " ".repeat(Math.min(indent, 10)) : "";
	const newline = (depth: number) => (unit ? "\n" + unit.repeat(depth) : "");
	let out = "";
	let depth = 0;
	let i = 0;
	// afterOpen is true right after an opening bracket: its line break is written only once a
	// value follows, so an empty {} or [] stays on one line.
	let afterOpen = false;
	while (i < text.length) {
		const ch = text[i];
		if (ch === " " || ch === "\t" || ch === "\n" || ch === "\r") {
			i++;
			continue;
		}
		if (ch === "}" || ch === "]") {
			depth--;
			out += (afterOpen ? "" : newline(depth)) + ch;
			afterOpen = false;
			i++;
			continue;
		}
		if (afterOpen) out += newline(depth);
		afterOpen = false;
		if (ch === '"') {
			let j = i + 1;
			while (text[j] !== '"') j += text[j] === "\\" ? 2 : 1;
			out += text.slice(i, j + 1);
			i = j + 1;
		} else if (ch === "{" || ch === "[") {
			out += ch;
			depth++;
			afterOpen = true;
			i++;
		} else if (ch === ",") {
			out += "," + newline(depth);
			i++;
		} else if (ch === ":") {
			out += unit ? ": " : ":";
			i++;
		} else {
			let j = i;
			while (j < text.length && !/[\s,:\]}]/.test(text[j])) j++;
			out += text.slice(i, j);
			i = j;
		}
	}
	return out;
}