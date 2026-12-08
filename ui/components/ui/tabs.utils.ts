/**
 * Splits a tab strip into the triggers that fit on one row and the ones that
 * have to move into the trailing overflow dropdown.
 *
 * A horizontally scrolling strip hides tabs behind an affordance most people
 * never find - especially inside a sheet, where a trackpad's horizontal gesture
 * fights the sheet's own scroll. Collapsing the remainder into a dropdown keeps
 * every tab reachable with a normal click.
 */
export interface TabsOverflowInput {
	/** Measured width of each trigger, in DOM order. */
	itemWidths: number[];
	/** Width available to the row, or null before the row has been measured. */
	containerWidth: number | null;
	/** Width the "more" dropdown trigger occupies once it is shown. */
	moreButtonWidth: number;
	/** Index of the active trigger, or -1 when nothing is selected. */
	activeIndex: number;
}

export interface TabsOverflowResult {
	/** Indices rendered inline, in DOM order. */
	visible: number[];
	/** Indices rendered inside the dropdown, in DOM order. */
	overflow: number[];
}

export function partitionTabs({ itemWidths, containerWidth, moreButtonWidth, activeIndex }: TabsOverflowInput): TabsOverflowResult {
	const allVisible = () => ({ visible: itemWidths.map((_, index) => index), overflow: [] as number[] });

	if (itemWidths.length === 0) return { visible: [], overflow: [] };
	// No width until the first layout pass. Collapsing then would flash a
	// dropdown that vanishes a frame later. A measured 0 is a real reading (the
	// row's other controls took all of it) and collapses like any narrow row.
	if (containerWidth === null) return allVisible();

	const total = itemWidths.reduce((sum, width) => sum + width, 0);
	// offsetWidth is a rounded integer, so a strip that divides the row exactly -
	// `grid-cols-2` and friends - can measure up to half a pixel wider per trigger
	// than the space it was given, and would collapse a tab that does fit. Allow
	// that much slack; a strip that genuinely overflows does so by far more.
	if (total <= containerWidth + itemWidths.length * 0.5) return allVisible();

	// Overflowing, so the dropdown trigger is on screen and takes its own room.
	const available = containerWidth - moreButtonWidth;
	const hasActive = activeIndex >= 0 && activeIndex < itemWidths.length;

	// The selected tab is the one being read, so it claims its width before
	// anything else and never hides in the dropdown.
	const activeFits = hasActive && itemWidths[activeIndex] <= available;
	let used = activeFits ? itemWidths[activeIndex] : 0;

	const visible: number[] = [];
	for (let index = 0; index < itemWidths.length; index++) {
		if (hasActive && index === activeIndex) continue;
		// `continue`, not `break`: one unusually wide tab must not strand the row.
		// Stopping at it pushes every narrower tab behind it into the dropdown and
		// leaves the freed space visibly empty. Skipping it keeps the remaining
		// tabs inline, still in DOM order - only the tab that genuinely cannot fit
		// moves into the menu.
		if (used + itemWidths[index] > available) continue;
		visible.push(index);
		used += itemWidths[index];
	}

	if (activeFits) {
		visible.push(activeIndex);
		visible.sort((a, b) => a - b);
	} else if (hasActive && visible.length === 0) {
		// Nothing fits at all - show the selected tab rather than an empty row.
		visible.push(activeIndex);
	}

	const inVisible = new Set(visible);
	const overflow = itemWidths.map((_, index) => index).filter((index) => !inVisible.has(index));
	return { visible, overflow };
}

/** The text a node renders, as far as it can be read from its element tree. */
function textOf(node: unknown): string {
	if (typeof node === "string" || typeof node === "number") return String(node);
	if (Array.isArray(node)) return node.map(textOf).join("");
	if (typeof node === "object" && node !== null && "props" in node) {
		return textOf((node as { props?: { children?: unknown } }).props?.children);
	}
	return "";
}

/**
 * Identifies what a strip's widths were measured from: its tabs and their labels.
 * A change in either makes the measurement stale.
 */
export function tabsSignature(items: { props: { value?: string; children?: unknown } }[]): string {
	return JSON.stringify(items.map((item) => [item.props.value ?? "", textOf(item.props.children)]));
}