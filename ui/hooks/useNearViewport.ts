import { useEffect, useState, type RefObject } from "react";

/**
 * True from the first time the element comes within `margin` of the visible area, and true for good
 * after that. Browsers without IntersectionObserver get true at once.
 */
export function useNearViewport(ref: RefObject<HTMLElement | null>, margin = "400px 0px"): boolean {
	const [near, setNear] = useState(() => typeof IntersectionObserver === "undefined");

	useEffect(() => {
		const element = ref.current;
		if (near || !element) return;
		const observer = new IntersectionObserver(
			(entries) => {
				if (!entries.some((entry) => entry.isIntersecting)) return;
				setNear(true);
				observer.disconnect();
			},
			// The margin only extends the root's own box, so the root has to be the box that scrolls.
			{ root: element.closest("[data-radix-scroll-area-viewport]"), rootMargin: margin },
		);
		observer.observe(element);
		return () => observer.disconnect();
	}, [ref, near, margin]);

	return near;
}