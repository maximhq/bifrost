import { Suspense, type ReactNode, useState } from "react";

/**
 * Latches true on the first render where `open` is true and stays true
 * thereafter so a lazy Sheet or Dialog remains mounted for its Radix close
 * animation once opened.
 */
export function useHasOpened(open: boolean): boolean {
	const [hasOpened, setHasOpened] = useState(open);
	if (open && !hasOpened) {
		setHasOpened(true);
	}
	return hasOpened;
}

interface LazyMountProps {
	/** Whether the lazy overlay or panel is currently open. */
	open: boolean;
	/** Keep children mounted after first open so close animations finish cleanly. Defaults to true. */
	keepMounted?: boolean;
	fallback?: ReactNode;
	children: ReactNode;
}

/**
 * Defers mounting lazy children until `open` is first true, then wraps them in
 * a Suspense boundary. Keeps children mounted after first open by default so
 * Radix Sheet/Dialog close animations work without flicker.
 */
export function LazyMount({ open, keepMounted = true, fallback = null, children }: LazyMountProps) {
	const hasOpened = useHasOpened(open);
	if (keepMounted ? !hasOpened : !open) {
		return null;
	}
	return <Suspense fallback={fallback}>{children}</Suspense>;
}