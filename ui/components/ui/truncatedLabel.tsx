import * as React from "react";
import { useCallback, useEffect, useRef, useState } from "react";

import { cn } from "@/lib/utils";

import { Tooltip, TooltipContent, TooltipTrigger } from "./tooltip";

type TruncatedLabelProps = {
	children: React.ReactNode;
	className?: string;
	tooltip?: React.ReactNode;
	tooltipSide?: React.ComponentProps<typeof TooltipContent>["side"];
	/**
	 * Which end of the string loses characters. `"start"` puts the ellipsis on
	 * the left so the distinctive tail survives. See {@link StartTruncatedLabel}.
	 */
	truncateFrom?: "start" | "end";
} & Omit<React.ComponentProps<"span">, "children">;

function assignRef<T>(ref: React.Ref<T> | undefined, value: T | null) {
	if (typeof ref === "function") {
		ref(value);
	} else if (ref && typeof ref === "object") {
		(ref as React.MutableRefObject<T | null>).current = value;
	}
}

function TruncatedLabel({
	children,
	className,
	tooltip,
	tooltipSide = "right",
	truncateFrom = "end",
	onPointerEnter,
	onPointerLeave,
	onFocus,
	onBlur,
	ref: externalRef,
	...props
}: TruncatedLabelProps) {
	const elRef = useRef<HTMLSpanElement | null>(null);
	const restoreFocusRef = useRef(false);
	const ignoreNextFocusRef = useRef(false);
	const [hasTooltip, setHasTooltip] = useState(false);
	const [open, setOpen] = useState(false);

	const setRef = useCallback(
		(node: HTMLSpanElement | null) => {
			elRef.current = node;
			assignRef(externalRef, node);
		},
		[externalRef],
	);

	const tooltipContent = tooltip ?? (typeof children === "string" ? children : undefined);

	// When a focusable label upgrades from a bare <span> to a <TooltipTrigger>,
	// the underlying DOM node remounts; restore focus once so keyboard navigation stays intact.
	useEffect(() => {
		if (hasTooltip && restoreFocusRef.current) {
			restoreFocusRef.current = false;
			ignoreNextFocusRef.current = true;
			elRef.current?.focus({ preventScroll: true });
		}
	}, [hasTooltip]);

	const measureAndOpen = useCallback(
		(el: HTMLSpanElement, fromFocus: boolean) => {
			if (tooltipContent == null) return;
			const truncated = el.scrollWidth > el.clientWidth;
			if (truncated) {
				if (!hasTooltip && fromFocus && typeof document !== "undefined" && document.activeElement === el) {
					restoreFocusRef.current = true;
				}
				setHasTooltip(true);
				setOpen(true);
			} else if (open) {
				setOpen(false);
			}
		},
		[tooltipContent, hasTooltip, open],
	);

	const handlePointerEnter = useCallback(
		(e: React.PointerEvent<HTMLSpanElement>) => {
			onPointerEnter?.(e);
			measureAndOpen(e.currentTarget, false);
		},
		[onPointerEnter, measureAndOpen],
	);

	// Leaving the label does not close the tooltip here: Radix keeps it open while the pointer
	// crosses into the content and closes it (through onOpenChange) once the pointer leaves both.
	const handlePointerLeave = useCallback(
		(e: React.PointerEvent<HTMLSpanElement>) => {
			onPointerLeave?.(e);
		},
		[onPointerLeave],
	);

	const handleFocus = useCallback(
		(e: React.FocusEvent<HTMLSpanElement>) => {
			if (ignoreNextFocusRef.current) {
				ignoreNextFocusRef.current = false;
				return;
			}
			onFocus?.(e);
			measureAndOpen(e.currentTarget, true);
		},
		[onFocus, measureAndOpen],
	);

	const handleBlur = useCallback(
		(e: React.FocusEvent<HTMLSpanElement>) => {
			onBlur?.(e);
			if (open) setOpen(false);
		},
		[onBlur, open],
	);

	const handleOpenChange = useCallback((nextOpen: boolean) => {
		if (!nextOpen) {
			setOpen(false);
			return;
		}
		const el = elRef.current;
		if (el && el.scrollWidth > el.clientWidth) {
			setOpen(true);
		}
	}, []);

	const fromStart = truncateFrom === "start";
	const inner = (
		<span
			ref={setRef}
			onPointerEnter={handlePointerEnter}
			onPointerLeave={handlePointerLeave}
			onFocus={handleFocus}
			onBlur={handleBlur}
			className={cn("min-w-0", fromStart ? "truncate-start text-left" : "truncate", className)}
			{...props}
		>
			{fromStart ? <bdi>{children}</bdi> : children}
		</span>
	);

	if (!hasTooltip || tooltipContent == null) return inner;

	return (
		<Tooltip open={open} onOpenChange={handleOpenChange}>
			<TooltipTrigger asChild>{inner}</TooltipTrigger>
			<TooltipContent side={tooltipSide}>{tooltipContent}</TooltipContent>
		</Tooltip>
	);
}

type StartTruncatedLabelProps = {
	children: React.ReactNode;
	className?: string;
} & Omit<React.ComponentProps<"span">, "children">;

/**
 * Like `truncate`, but the ellipsis lands at the start of the string so the
 * distinctive tail stays readable. Model ids share long prefixes
 * (`us.anthropic.claude-…`, `workers-ai/@cf/…`) and the end is what tells them
 * apart. `<bdi>` keeps the characters in left-to-right order inside the
 * right-to-left box that moves the ellipsis.
 *
 * Give it a width or `max-w-*`; without one there is nothing to truncate to.
 */
function StartTruncatedLabel({ children, className, ...props }: StartTruncatedLabelProps) {
	return (
		<span className={cn("truncate-start min-w-0 text-left", className)} {...props}>
			<bdi>{children}</bdi>
		</span>
	);
}

export { StartTruncatedLabel, TruncatedLabel };