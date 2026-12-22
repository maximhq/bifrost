import { Badge } from "@/components/ui/badge";
import { useRelayNames } from "@/hooks/useRelayNames";
import { useGetRelayQuery } from "@/lib/store/apis/relaysApi";
import type { RelayGrant } from "@/lib/types/relays";
import { isAllRoutes, relayGrantRoutesLabel } from "@/lib/utils/relayGrants";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { useTranslation } from "react-i18next";

/** Read-only relay grants: one badge per relay, naming the relay (its ID when the relay list lacks it) and its routes or "All routes". */
export function RelayGrantBadges({ grants, testIdPrefix }: { grants: RelayGrant[]; testIdPrefix: string }) {
	// The relays list needs Relays view access; without it the badges name each relay by its ID.
	const canViewRelays = useRbac(RbacResource.Relays, RbacOperation.View);
	const names = useRelayNames({ skip: !canViewRelays });
	return (
		<div className="flex flex-wrap gap-1">
			{grants.map((grant) => {
				const name = names.get(grant.relay_id) ?? grant.relay_id;
				return <RelayGrantBadge key={grant.relay_id} grant={grant} name={name} testId={`${testIdPrefix}-${name}`} />;
			})}
		</div>
	);
}

/** One relay's badge; a route list is resolved to method and path through the relay, or counted when it cannot be read. */
function RelayGrantBadge({ grant, name, testId }: { grant: RelayGrant; name: string; testId: string }) {
	const { t } = useTranslation("observability");
	const all = isAllRoutes(grant.routes);
	const { data: relay } = useGetRelayQuery(grant.relay_id, { skip: all });
	const routes = relayGrantRoutesLabel(grant, relay ? (relay.routes ?? []) : undefined, t);
	return (
		<Badge variant="secondary" className="max-w-full truncate text-xs" title={routes} data-testid={testId}>
			{name} · {routes}
		</Badge>
	);
}