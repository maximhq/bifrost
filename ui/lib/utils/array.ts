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
// class such as [:alpha:] (letters only between the colons, after an optional ^) inside it ends at its own :].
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
			const posix = char === "[" ? /^:\^?[A-Za-z]+:\]/.exec(text.slice(i + 1)) : null;
			if (posix) {
				current += posix[0];
				i += posix[0].length;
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