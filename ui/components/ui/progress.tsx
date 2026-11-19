import * as React from "react";
import * as ProgressPrimitive from "@radix-ui/react-progress";

import { cn } from "@/lib/utils";

// Progress is a bar filled to value out of max (100 by default). Its value
// is passed to the progressbar role, held within 0 and max so a value shown
// past its end (a budget overspent) still reads as a full bar; with no value
// the bar is indeterminate.
function Progress({ className, value, max = 100, ...props }: React.ComponentProps<typeof ProgressPrimitive.Root>) {
	const exposed = value == null || Number.isNaN(value) ? null : Math.min(Math.max(value, 0), max);
	return (
		<ProgressPrimitive.Root
			data-slot="progress"
			className={cn("bg-primary/20 relative h-2 w-full overflow-hidden rounded-full", className)}
			value={exposed}
			max={max}
			{...props}
		>
			<ProgressPrimitive.Indicator
				data-slot="progress-indicator"
				className="bg-primary h-full w-full flex-1 transition-all"
				style={{ transform: `translateX(-${100 - (value || 0)}%)` }}
			/>
		</ProgressPrimitive.Root>
	);
}

export { Progress };