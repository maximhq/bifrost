import {
	TokenExchangeFields,
	tokenExchangeProfileFormValues,
	tokenExchangeUpdatePayload,
} from "@/components/tokenExchange/tokenExchangeFields";
import { Form } from "@/components/ui/form";
import { HeadersTable } from "@/components/ui/headersTable";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { SecretVarInput } from "@/components/ui/secretVarInput";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import type { AgentAuthType, AgentOAuthConfig, AgentTLSConfig, AgentUpstreamAuth } from "@/lib/types/agents";
import type { TokenExchangeConfig } from "@/lib/types/mcp";
import { type AgentTokenExchangeForm, type SecretVar } from "@/lib/types/schemas";
import { parseArrayFromText } from "@/lib/utils/array";
import type { ParseKeys, TFunction } from "i18next";
import { Info } from "lucide-react";
import { type UseFormReturn, useWatch } from "react-hook-form";
import { useTranslation } from "react-i18next";

export const emptySecret = (): SecretVar => ({ value: "", ref: "" });
export const emptyAuth = (): AgentUpstreamAuth => ({ type: "none", headers: {} });

const AUTH_TYPE_LABEL_KEYS: Record<AgentAuthType, ParseKeys<"observability">> = {
	none: "agentGateway.authFields.typeNone",
	headers: "agentGateway.authFields.typeHeaders",
	oauth: "agentGateway.authFields.typeOauth",
	token_exchange: "agentGateway.authFields.typeTokenExchange",
};

export function hasTLS(tls?: AgentTLSConfig): boolean {
	return !!(
		tls?.insecure_skip_verify ||
		tls?.ca_cert_pem?.value ||
		tls?.ca_cert_pem?.ref ||
		tls?.client_cert_pem?.value ||
		tls?.client_cert_pem?.ref ||
		tls?.client_key_pem?.value ||
		tls?.client_key_pem?.ref
	);
}

export function normalizeAuth(auth: AgentUpstreamAuth): AgentUpstreamAuth | undefined {
	const tls = hasTLS(auth.tls) ? auth.tls : undefined;
	if (auth.type === "none" && !tls) return undefined;
	return {
		type: auth.type,
		headers: Object.keys(auth.headers ?? {}).length ? auth.headers : undefined,
		oauth: auth.type === "oauth" ? auth.oauth : undefined,
		token_exchange: auth.type === "token_exchange" ? auth.token_exchange : undefined,
		security_schemes: auth.security_schemes?.length ? auth.security_schemes : undefined,
		advanced: auth.advanced || undefined,
		tls,
	};
}

// One-line summary for collapsed auth sections, e.g. "Headers · custom TLS".
export function authSummary(auth: AgentUpstreamAuth, t: TFunction<"observability">): string {
	const parts: string[] = [t(AUTH_TYPE_LABEL_KEYS[auth.type])];
	if (auth.tls?.insecure_skip_verify) parts.push(t("agentGateway.authFields.tlsVerificationOff"));
	else if (hasTLS(auth.tls)) parts.push(t("agentGateway.authFields.customTls"));
	return parts.join(" · ");
}

export function TLSFields({ value, onChange }: { value: AgentTLSConfig; onChange: (next: AgentTLSConfig) => void }) {
	const { t } = useTranslation("observability");
	return (
		<div className="space-y-4">
			<div className="flex items-center justify-between gap-4">
				<div className="space-y-0.5">
					<Label>{t("agentGateway.authFields.skipTls")}</Label>
					<p className="text-muted-foreground text-xs">{t("agentGateway.authFields.skipTlsHelp")}</p>
				</div>
				<Switch
					checked={value.insecure_skip_verify ?? false}
					onCheckedChange={(insecure_skip_verify) => onChange({ ...value, insecure_skip_verify })}
				/>
			</div>
			<div className="flex flex-col gap-2">
				<Label>{t("agentGateway.authFields.caCert")}</Label>
				<SecretVarInput
					variant="textarea"
					rows={3}
					placeholder="-----BEGIN CERTIFICATE-----"
					value={value.ca_cert_pem}
					onChange={(ca_cert_pem) => onChange({ ...value, ca_cert_pem })}
				/>
			</div>
			<div className="grid grid-cols-1 gap-3 md:grid-cols-2">
				<div className="flex flex-col gap-2">
					<Label>{t("agentGateway.authFields.clientCert")}</Label>
					<SecretVarInput
						variant="textarea"
						rows={3}
						placeholder="-----BEGIN CERTIFICATE-----"
						value={value.client_cert_pem}
						onChange={(client_cert_pem) => onChange({ ...value, client_cert_pem })}
					/>
				</div>
				<div className="flex flex-col gap-2">
					<Label>{t("agentGateway.authFields.clientKey")}</Label>
					<SecretVarInput
						variant="textarea"
						rows={3}
						// i18n-ignore: PEM header literal
						placeholder="-----BEGIN PRIVATE KEY-----"
						value={value.client_key_pem}
						onChange={(client_key_pem) => onChange({ ...value, client_key_pem })}
					/>
				</div>
			</div>
		</div>
	);
}

function OAuthFields({ value, onChange }: { value: AgentOAuthConfig; onChange: (next: AgentOAuthConfig) => void }) {
	const { t } = useTranslation("observability");
	return (
		<div className="space-y-4">
			<div className="flex flex-col gap-2">
				<Label>{t("agentGateway.authFields.tokenUrl")}</Label>
				<Input
					value={value.token_url ?? ""}
					placeholder="https://auth.example.com/oauth/token"
					onChange={(event) => onChange({ ...value, token_url: event.target.value })}
				/>
			</div>
			<div className="grid grid-cols-1 gap-3 md:grid-cols-2">
				<div className="flex flex-col gap-2">
					<Label>{t("agentGateway.authFields.clientId")}</Label>
					<SecretVarInput
						value={value.client_id}
						placeholder={t("agentGateway.authFields.clientIdPlaceholder")}
						onChange={(client_id) => onChange({ ...value, client_id })}
					/>
				</div>
				<div className="flex flex-col gap-2">
					<Label>{t("agentGateway.authFields.clientSecret")}</Label>
					<SecretVarInput
						value={value.client_secret}
						placeholder={t("agentGateway.authFields.clientSecretPlaceholder")}
						onChange={(client_secret) => onChange({ ...value, client_secret })}
					/>
				</div>
			</div>
			<div className="grid grid-cols-1 gap-3 md:grid-cols-2">
				<div className="flex flex-col gap-2">
					<Label>{t("agentGateway.authFields.scopes")}</Label>
					<Input
						value={value.scopes?.join(" ") ?? ""}
						placeholder={t("agentGateway.authFields.scopesPlaceholder")}
						onChange={(event) => onChange({ ...value, scopes: event.target.value.split(/\s+/).filter(Boolean) })}
					/>
				</div>
				<div className="flex flex-col gap-2">
					<Label>{t("agentGateway.authFields.resource")}</Label>
					<Input
						value={value.resource ?? ""}
						placeholder="https://agent.example.com"
						onChange={(event) => onChange({ ...value, resource: event.target.value })}
					/>
				</div>
			</div>
			<div className="grid grid-cols-1 gap-3 md:grid-cols-2">
				<div className="flex flex-col gap-2">
					<Label className="text-muted-foreground">{t("agentGateway.authFields.providerUrl")}</Label>
					<Input
						value={value.provider_url ?? ""}
						placeholder="https://auth.example.com"
						onChange={(event) => onChange({ ...value, provider_url: event.target.value })}
					/>
				</div>
				<div className="flex flex-col gap-2">
					<Label className="text-muted-foreground">{t("agentGateway.authFields.discoveryUrl")}</Label>
					<Input
						value={value.discovery_url ?? ""}
						placeholder="https://auth.example.com/.well-known/openid-configuration"
						onChange={(event) => onChange({ ...value, discovery_url: event.target.value })}
					/>
				</div>
			</div>
		</div>
	);
}

/** agentTokenExchangeFormValues seeds the token-exchange form from a stored config, whose secrets arrive masked. */
export function agentTokenExchangeFormValues(te?: TokenExchangeConfig): AgentTokenExchangeForm {
	return {
		token_exchange: {
			audience: te?.audience ?? "",
			use_idp_credentials: te?.use_idp_credentials,
			client_id: te?.client_id,
			client_secret: te?.client_secret,
			authorization_server_url: te?.authorization_server_url,
			...tokenExchangeProfileFormValues(te),
		},
	};
}

/**
 * agentTokenExchangePayload returns the token_exchange block of runtime_auth.
 * The server replaces runtime_auth whole, so every field is sent; masked secrets
 * sent back as received keep their stored values.
 */
export function agentTokenExchangePayload(values: AgentTokenExchangeForm, scopesText: string): TokenExchangeConfig {
	return tokenExchangeUpdatePayload(values.token_exchange, parseArrayFromText(scopesText));
}

/**
 * offersTokenExchange reports whether runtime auth offers the token_exchange type:
 * only Bifrost Enterprise with a configured identity provider performs the
 * exchange, and an auth already on token_exchange keeps it so its type still shows.
 */
export function offersTokenExchange(auth: AgentUpstreamAuth, isEnterprise: boolean, idpConfigured: boolean): boolean {
	return (isEnterprise && idpConfigured) || auth.type === "token_exchange";
}

/** canForwardedCredentialOverrideAuth is false for token exchange: the caller's identity-provider token must never reach the agent. */
export function canForwardedCredentialOverrideAuth(auth: AgentUpstreamAuth): boolean {
	return auth.type !== "token_exchange";
}

export function AgentTokenExchangeFields({
	form,
	scopesText,
	onScopesTextChange,
	isEntraIdp,
	showEvictWarning = false,
	disabled,
}: {
	form: UseFormReturn<AgentTokenExchangeForm>;
	scopesText: string;
	onScopesTextChange: (value: string) => void;
	isEntraIdp: boolean;
	showEvictWarning?: boolean;
	disabled?: boolean;
}) {
	const { t } = useTranslation("observability");
	const { t: tMcp } = useTranslation("mcp");
	const testIdPrefix = "agent-runtime-token-exchange";
	// With id_jag, Audience names the upstream authorization server, not a resource at the identity provider.
	const isIDJAG = useWatch({ control: form.control, name: "token_exchange.profile" }) === "id_jag";
	return (
		<Form {...form}>
			<TokenExchangeFields
				control={form.control}
				testIdPrefix={testIdPrefix}
				idPrefix={testIdPrefix}
				disabled={disabled}
				beforeFields={
					showEvictWarning && (
						<div className="flex items-start gap-2 rounded-lg border border-amber-200 bg-amber-50 p-3 text-sm text-amber-800">
							<Info className="mt-0.5 h-4 w-4 shrink-0 text-amber-600" />
							<p>{t("agentGateway.authFields.tokenExchangeEvictWarning")}</p>
						</div>
					)
				}
				audienceLabel={tMcp("registry.form.audience")}
				audienceTooltip={
					isIDJAG
						? undefined
						: isEntraIdp
							? tMcp("registry.form.audienceTooltipEntra")
							: t("agentGateway.authFields.tokenExchangeAudienceTooltip")
				}
				audienceTestId={`${testIdPrefix}-audience-input`}
				audiencePlaceholder="api://my-agent" // i18n-ignore: example identifier
				useIdPCredentialsLabel={tMcp("registry.form.exchangeApplication")}
				useIdPCredentialsDedicatedDescription={t("agentGateway.authFields.tokenExchangeDedicatedAppDesc")}
				useIdPCredentialsIdPDescription={tMcp("registry.form.idpAppDesc")}
				useIdPCredentialsRequiredWarning={isEntraIdp && tMcp("registry.sheet.entraDedicatedWarningEdit")}
				clientIdLabel={tMcp("registry.form.exchangeClientId")}
				clientIdPlaceholder={tMcp("registry.form.exchangeClientIdPlaceholder")}
				clientIdTestId={`${testIdPrefix}-client-id-input`}
				clientIdRedactNonEnvValue={false}
				clientSecretLabel={tMcp("registry.sheet.exchangeClientSecret")}
				clientSecretPlaceholder="env.EXCHANGE_CLIENT_SECRET" // i18n-ignore: environment variable reference
				clientSecretHelperText={tMcp("registry.form.omitPublicClients")}
				clientSecretTestId={`${testIdPrefix}-client-secret-input`}
				clientSecretMaskNonEnvValue={true}
				clientSecretRedactNonEnvValue={false}
				authServerUrlLabel={tMcp("registry.sheet.authServerUrl")}
				authServerUrlHelperText={tMcp("registry.sheet.authServerUrlBlankSso")}
				authServerUrlTestId={`${testIdPrefix}-authorization-server-url-input`}
				resourceClientIdPlaceholder={t("agentGateway.authFields.tokenExchangeResourceClientIdPlaceholder")}
				scopes={{
					variant: "input",
					value: scopesText,
					onChange: onScopesTextChange,
					label: t("agentGateway.authFields.scopes"),
					helperText: isEntraIdp ? tMcp("registry.sheet.scopesOfflineAccess") : tMcp("registry.oauthFields.commaSeparated"),
					testId: `${testIdPrefix}-scopes-input`,
				}}
			/>
		</Form>
	);
}

export function AuthFields({
	value,
	onChange,
	readOnlyAuth = false,
	disabled = false,
	requiredHeaderKeys = [],
	tokenExchangeFields,
	testIdPrefix,
}: {
	value: AgentUpstreamAuth;
	onChange: (next: AgentUpstreamAuth) => void;
	readOnlyAuth?: boolean;
	disabled?: boolean;
	requiredHeaderKeys?: string[];
	/** Fields of the token_exchange type; the type is offered only when they are given. */
	tokenExchangeFields?: React.ReactNode;
	testIdPrefix?: string;
}) {
	const { t } = useTranslation("observability");
	const changeKind = (type: AgentAuthType) =>
		onChange({
			...emptyAuth(),
			type,
			oauth: type === "oauth" ? (value.oauth ?? { client_id: emptySecret(), client_secret: emptySecret() }) : undefined,
			tls: value.tls,
			advanced: value.advanced,
		});

	return (
		<fieldset disabled={disabled} className="space-y-4 disabled:opacity-70">
			<div className="flex flex-col gap-2">
				<Label>{t("agentGateway.authFields.type")}</Label>
				<Select value={value.type} onValueChange={changeKind} disabled={readOnlyAuth}>
					<SelectTrigger className="w-full" data-testid={testIdPrefix && `${testIdPrefix}-type-select`}>
						<SelectValue placeholder={t("agentGateway.authFields.typePlaceholder")} />
					</SelectTrigger>
					<SelectContent>
						<SelectItem value="none" data-testid={testIdPrefix && `${testIdPrefix}-type-option-none`}>
							{t(AUTH_TYPE_LABEL_KEYS.none)}
						</SelectItem>
						<SelectItem value="headers" data-testid={testIdPrefix && `${testIdPrefix}-type-option-headers`}>
							{t(AUTH_TYPE_LABEL_KEYS.headers)}
						</SelectItem>
						<SelectItem value="oauth" data-testid={testIdPrefix && `${testIdPrefix}-type-option-oauth`}>
							{t("agentGateway.authFields.typeOauthClientCredentials")}
						</SelectItem>
						{tokenExchangeFields && (
							<SelectItem value="token_exchange" data-testid={testIdPrefix && `${testIdPrefix}-type-option-token_exchange`}>
								{t(AUTH_TYPE_LABEL_KEYS.token_exchange)}
							</SelectItem>
						)}
					</SelectContent>
				</Select>
			</div>
			{value.type === "headers" && (
				<div className="space-y-4">
					{requiredHeaderKeys.length > 0 && (
						<HeadersTable
							value={value.headers ?? {}}
							onChange={(headers) => onChange({ ...value, headers })}
							fixedKeys={requiredHeaderKeys}
							useSecretVarInput
							label={t("agentGateway.authFields.requiredByCard")}
						/>
					)}
					<HeadersTable
						value={Object.fromEntries(Object.entries(value.headers ?? {}).filter(([name]) => !requiredHeaderKeys.includes(name)))}
						onChange={(headers) =>
							onChange({
								...value,
								headers: {
									...Object.fromEntries(Object.entries(value.headers ?? {}).filter(([name]) => requiredHeaderKeys.includes(name))),
									...headers,
								},
							})
						}
						useSecretVarInput
						label={t("agentGateway.authFields.extraHeaders")}
					/>
				</div>
			)}
			{value.type === "oauth" && (
				<div className="space-y-4">
					<OAuthFields value={value.oauth ?? {}} onChange={(oauth) => onChange({ ...value, oauth })} />
					<HeadersTable
						value={value.headers ?? {}}
						onChange={(headers) => onChange({ ...value, headers })}
						useSecretVarInput
						label={t("agentGateway.authFields.extraHeaders")}
					/>
				</div>
			)}
			{value.type === "token_exchange" && tokenExchangeFields}
		</fieldset>
	);
}