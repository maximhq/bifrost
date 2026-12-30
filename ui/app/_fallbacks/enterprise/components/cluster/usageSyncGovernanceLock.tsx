import type { ReactNode } from "react";

/** UsageSyncGovernanceLock is the enterprise usage sync lock; the open-source build has no sync, so it renders its children as they are. */
export default function UsageSyncGovernanceLock({ children }: { children: ReactNode }) {
	return <>{children}</>;
}
