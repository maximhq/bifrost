import type { ResponsesOutputItem } from "@/lib/message";
import type { Root, Element, RootContent } from "hast";

// Reindexing preserves the output array. Saving and loading creates a fresh one.
export const droppedWebSearch = new WeakSet<ResponsesOutputItem[]>();

export interface WebSource {
	title: string;
	url?: string;
	domain?: string;
}

function webSource(url?: string, title?: string): WebSource | undefined {
	if (!url) return;
	try {
		const parsed = new URL(url);
		if (parsed.protocol !== "http:" && parsed.protocol !== "https:") return;
		// Untitled sources often share a host, so the path tells them apart.
		const path = parsed.pathname.replace(/\/+$/, "");
		return { url: parsed.href, domain: parsed.hostname, title: title?.trim() || parsed.hostname + path };
	} catch {
		return;
	}
}

interface SearchSource {
	type: string;
	url?: string;
	title?: string;
	name?: string;
}

export function searchSources(item: ResponsesOutputItem): WebSource[] {
	const sources: SearchSource[] = item.action?.sources;
	if (!Array.isArray(sources)) return [];
	return sources.flatMap((source) => {
		if (source?.type === "api" && source.name) return [{ title: source.name }];
		const link = webSource(source?.url, source?.title);
		return link ? [link] : [];
	});
}

interface Marker {
	offset: number;
	number: number;
}

export function webCitations(items: ResponsesOutputItem[]) {
	const sources: WebSource[] = [];
	const markers: Marker[] = [];
	const numbers = new Map<string, number>();
	let offset = 0;
	for (const item of items) {
		if (item.type !== "message" && item.type !== "refusal" && (item.type || item.role !== "assistant")) continue;
		if (typeof item.content === "string") {
			offset += item.content.length;
			continue;
		}
		if (item.type === "refusal" && !item.content?.length) offset += item.refusal?.length ?? 0;
		for (const part of item.content ?? []) {
			if (part?.type === "refusal") offset += part.refusal?.length ?? 0;
			if (part?.type !== "output_text") continue;
			const text = part.text ?? "";
			for (const annotation of part.annotations ?? []) {
				if (annotation.type !== "url_citation") continue;
				const source = webSource(annotation.url, annotation.title);
				if (!source?.url) continue;
				let number = numbers.get(source.url);
				if (!number) {
					number = sources.push(source);
					numbers.set(source.url, number);
				}
				const end = annotation.end_index;
				const position = end != null && Number.isInteger(end) && end >= 0 && end <= text.length ? end : text.length;
				markers.push({ offset: offset + position, number });
			}
			offset += text.length;
		}
	}
	markers.sort((a, b) => a.offset - b.offset);
	return { sources, markers };
}

function superscript(number: number): Element {
	return {
		type: "element",
		tagName: "sup",
		properties: { className: ["text-primary", "font-medium"] },
		children: [{ type: "text", value: `[${number}]` }],
	};
}

// Work on rendered nodes so Markdown delimiters, link destinations and code stay intact.
export function citationPlugin(markers: Marker[]) {
	return () => (tree: Root) => {
		let index = 0;
		function visit(parent: Root | Element) {
			const children: RootContent[] = [];
			for (const child of parent.children) {
				const end = child.position?.end.offset;
				if (end == null || index === markers.length) {
					children.push(child);
					continue;
				}
				if (child.type === "element" && !["a", "pre", "code"].includes(child.tagName)) visit(child);
				if (child.type !== "text") children.push(child);
				let cursor = 0;
				while (index < markers.length && markers[index].offset <= end) {
					const { offset, number } = markers[index++];
					if (child.type === "text") {
						const start = child.position?.start.offset ?? end;
						const split = end - start === child.value.length ? Math.max(cursor, offset - start) : child.value.length;
						if (split > cursor) children.push({ type: "text", value: child.value.slice(cursor, split) });
						cursor = split;
					}
					children.push(superscript(number));
				}
				if (child.type === "text" && cursor < child.value.length) children.push({ ...child, value: child.value.slice(cursor) });
			}
			parent.children = children;
		}
		visit(tree);
		// The parser omits trailing whitespace from the last block's source range.
		for (; index < markers.length; index++) tree.children.push(superscript(markers[index].number));
	};
}