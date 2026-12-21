import { getErrorMessage, isSavedNotApplied } from "@/lib/store/apis/baseApi";
import { toast } from "sonner";

/** Shows `failure` for a write that failed, or a warning when the server saved it but has not applied it yet. */
export function toastWriteError(error: unknown, failure: string) {
	if (isSavedNotApplied(error)) toast.warning(getErrorMessage(error));
	else toast.error(failure);
}