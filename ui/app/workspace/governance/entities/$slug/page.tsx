import { EntityListView } from "@/app/workspace/governance/views/entityListView";
import { useParams } from "@tanstack/react-router";

export default function GovernanceEntitiesPage() {
	const { slug } = useParams({ from: "/workspace/governance/entities/$slug" });
	return (
		<div
			className="no-padding-parent mx-auto flex h-[calc(var(--app-content-viewport)_-_var(--app-bottom-padding))] w-full flex-col p-4"
			data-testid={`entities-view-${slug}`}
		>
			{/* Keyed by type so switching types starts from a clean list. */}
			<EntityListView key={slug} entityType={slug} />
		</div>
	);
}