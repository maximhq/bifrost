import { LazyMount, usePrefetchWhenIdle } from "@/components/ui/lazyMount";
import { useActionParam } from "@/hooks/useActionParam";
import { lazy } from "react";
import { usePromptContext } from "../context";

const loadFolderSheet = () => import("../sheets/folderSheet");
const loadPromptSheet = () => import("../sheets/promptSheet");
const loadCommitVersionSheet = () => import("../sheets/commitVersionSheet");

export const prefetchFolderSheet = () => {
	void loadFolderSheet();
};
export const prefetchPromptSheet = () => {
	void loadPromptSheet();
};
export const prefetchCommitVersionSheet = () => {
	void loadCommitVersionSheet();
};

const FolderSheet = lazy(() => loadFolderSheet().then((mod) => ({ default: mod.FolderSheet })));
const PromptSheet = lazy(() => loadPromptSheet().then((mod) => ({ default: mod.PromptSheet })));
const CommitVersionSheet = lazy(() => loadCommitVersionSheet().then((mod) => ({ default: mod.CommitVersionSheet })));

export function PromptSheets() {
	const { folderSheet, setFolderSheet, promptSheet, setPromptSheet, commitSheet, setCommitSheet, setUrlState, canCreate } =
		usePromptContext();
	usePrefetchWhenIdle(loadFolderSheet, loadPromptSheet, loadCommitVersionSheet);
	useActionParam("create", () => setPromptSheet({ open: true }), { isOpen: promptSheet.open, enabled: canCreate });
	useActionParam("create-folder", () => setFolderSheet({ open: true }), { isOpen: folderSheet.open, enabled: canCreate });

	return (
		<>
			<LazyMount open={folderSheet.open}>
				<FolderSheet
					open={folderSheet.open}
					onOpenChange={(open) => setFolderSheet({ ...folderSheet, open })}
					folder={folderSheet.folder}
					onSaved={() => {}}
				/>
			</LazyMount>

			<LazyMount open={promptSheet.open}>
				<PromptSheet
					open={promptSheet.open}
					onOpenChange={(open) => setPromptSheet({ ...promptSheet, open })}
					prompt={promptSheet.prompt}
					folderId={promptSheet.folderId}
					onSaved={(newPromptId) => {
						if (newPromptId) {
							setUrlState({ promptId: newPromptId, sessionId: null, versionId: null });
						}
					}}
				/>
			</LazyMount>

			{commitSheet.session && (
				<LazyMount open={commitSheet.open}>
					<CommitVersionSheet
						open={commitSheet.open}
						onOpenChange={(open) => setCommitSheet({ ...commitSheet, open })}
						session={commitSheet.session}
						onCommitted={(versionId) => {
							setUrlState({ versionId, sessionId: null });
						}}
					/>
				</LazyMount>
			)}
		</>
	);
}