import type { SVGProps } from "react";

// WarpIcon is the mark for Warp, the dashboard's data agent: three stroked
// circles on lucide's 24-unit grid, nested toward the right edge. It is stroked
// in currentColor with no fill, so strokeWidth means what it means on any other
// icon here.
//
// No <title>: every consumer supplies its own aria-label, and a nested <title>
// would be announced on top of it.
export function WarpIcon({ strokeWidth = 1.5, ...props }: SVGProps<SVGSVGElement>) {
	return (
		<svg
			fill="none"
			strokeWidth={strokeWidth}
			stroke="currentColor"
			style={{ flex: "none", lineHeight: 1 }}
			viewBox="0 0 24 24"
			xmlns="http://www.w3.org/2000/svg"
			aria-hidden="true"
			{...props}
		>
			<circle cx="12" cy="12" r="10" />
			<circle cx="15" cy="12" r="6" />
			<circle cx="18" cy="12" r="2" />
		</svg>
	);
}