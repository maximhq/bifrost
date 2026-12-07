export const parseArrayFromText = (text?: string): string[] => {
	if (!text) return [];
	return text
		.split(",")
		.map((item) => item.trim())
		.filter((item) => item.length > 0);
};

export const isArrayEqual = <T>(array1: T[], array2: T[]): boolean => {
	return array1?.length === array2?.length && array1?.every((value, index) => value === array2[index]);
};

export const isArrayOverlapping = <T>(array1: T[], array2: T[]): boolean => {
	return array1?.some((value) => array2.includes(value));
};
// parseListWithRegexEntriesFromText splits a comma-separated list whose entries may be
// `regex:<pattern>`. A comma inside an open (), [] or {} of a regex entry belongs to the
// pattern (as in `regex:x-[a,b]` or `regex:x-a{1,3}`), so it does not end the entry. Inside
// a character class every character up to the closing ] is literal, except that a POSIX
// class such as [:alpha:] inside it ends at its own :].
export const parseListWithRegexEntriesFromText = (text?: string): string[] => {
	if (!text) return [];
	const entries: string[] = [];
	let current = "";
	let depth = 0;
	let inClass = false;
	let escaped = false;
	for (let i = 0; i < text.length; i++) {
		const char = text[i];
		const inRegex = current.trimStart().startsWith("regex:");
		if (char === "," && depth === 0 && !inClass) {
			entries.push(current);
			current = "";
			continue;
		}
		current += char;
		if (!inRegex) continue;
		if (escaped) {
			escaped = false;
		} else if (char === "\\") {
			escaped = true;
		} else if (inClass) {
			const posixEnd = char === "[" && text[i + 1] === ":" ? text.indexOf(":]", i + 2) : -1;
			if (posixEnd !== -1) {
				current += text.slice(i + 1, posixEnd + 2);
				i = posixEnd + 1;
			} else {
				inClass = char !== "]";
			}
		} else if (char === "[") {
			inClass = true;
		} else if (char === "(" || char === "{") {
			depth++;
		} else if ((char === ")" || char === "}") && depth > 0) {
			depth--;
		}
	}
	entries.push(current);
	return entries.map((item) => item.trim()).filter((item) => item.length > 0);
};