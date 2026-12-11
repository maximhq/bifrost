// The scope fields routing rules and model routers share: which scope a rule applies at, and the
// record it points at. Any entity type is a scope, besides global, virtual key and user.

import { CustomerSelector } from "@/components/entitySelectors/customerSelector";
import { EntityRecordSelector } from "@/components/entitySelectors/entityRecordSelector";
import { TeamSelector } from "@/components/entitySelectors/teamSelector";
import { VirtualKeySelector } from "@/components/entitySelectors/virtualKeySelector";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { isEntityTypeScope, useEntityTypeScopes, useScopeLabel } from "@/lib/hooks/useRoutingScopes";
import { getUserPicker } from "@/lib/registries/userPicker";
import { ROUTING_RULE_SCOPES } from "@/lib/types/routingRules";
import type { TFunction } from "i18next";
import { useTranslation } from "react-i18next";
// Side-effect import: registers the enterprise user picker (no-op in OSS builds).
import "@enterprise/lib/registrations/userPicker";

/** The name of the entity a scope points at, for its field label and error. typeName names an entity type scope. */
export function scopeNoun(scope: string, t: TFunction<"models">, typeName?: string) {
	if (scope === "team") return t("routing.team");
	if (scope === "customer") return t("routing.customer");
	if (scope === "user") return t("routing.user");
	if (isEntityTypeScope(scope)) return typeName ?? scope;
	return t("routing.scopeVirtualKey");
}

interface ScopeSelectProps {
	id: string;
	value: string;
	onChange: (scope: string) => void;
	testId?: string;
}

/** The scope a router takes requests at. User is offered only when a user picker is registered, or the router already uses it. */
export function ScopeSelect({ id, value, onChange, testId }: ScopeSelectProps) {
	const { t } = useTranslation("models");
	const UserPicker = getUserPicker();
	const entityTypes = useEntityTypeScopes();
	return (
		<div className="space-y-3">
			<Label htmlFor={id}>{t("routing.scope")}</Label>
			<Select value={value} onValueChange={onChange}>
				<SelectTrigger id={id} className="w-full" data-testid={testId}>
					<SelectValue placeholder={t("routing.selectScope")} />
				</SelectTrigger>
				<SelectContent>
					{ROUTING_RULE_SCOPES.map((scopeOption) => (
						<SelectItem key={scopeOption.value} value={scopeOption.value}>
							{scopeOption.label}
						</SelectItem>
					))}
					{entityTypes.map((type) => (
						<SelectItem key={type.slug} value={type.slug}>
							{type.name}
						</SelectItem>
					))}
					{(UserPicker || value === "user") && <SelectItem value="user">{t("routing.user")}</SelectItem>}
				</SelectContent>
			</Select>
		</div>
	);
}

interface ScopeEntityFieldProps {
	scope: string;
	value: string;
	onChange: (scopeId: string) => void;
	error?: string;
	userInputTestId: string;
}

/** The entity a non-global scope points at, picked with the shared entity selectors. */
export function ScopeEntityField({ scope, value, onChange, error, userInputTestId }: ScopeEntityFieldProps) {
	const { t } = useTranslation("models");
	const UserPicker = getUserPicker();
	const scopeLabel = useScopeLabel();
	return (
		<div className="space-y-2">
			<Label htmlFor="scope_id">
				{scopeNoun(scope, t, scopeLabel(scope))} <span className="text-red-500">*</span>
			</Label>
			{/* Routing stores only its scope_id, so there is no name to seed
			    these with — each selector resolves its own selection. */}
			{scope === "team" && <TeamSelector value={value} onChange={onChange} />}
			{scope === "customer" && <CustomerSelector value={value} onChange={onChange} />}
			{scope === "virtual_key" && <VirtualKeySelector value={value} onChange={onChange} />}
			{isEntityTypeScope(scope) && <EntityRecordSelector entityType={scope} value={value} onChange={onChange} />}
			{scope === "user" &&
				(UserPicker ? (
					<UserPicker value={value} onChange={onChange} />
				) : (
					// No user directory in this build: keep a plain input so
					// existing user-scoped routing remains editable.
					<Input
						id="scope_id"
						data-testid={userInputTestId}
						placeholder={t("routing.governanceUserId")}
						value={value}
						onChange={(e) => onChange(e.target.value)}
					/>
				))}
			{/* Teams, customers and virtual keys are all searched lazily inside their
			    selectors, each of which surfaces its own empty state. */}
			{error && <p className="text-destructive text-sm">{error}</p>}
		</div>
	);
}