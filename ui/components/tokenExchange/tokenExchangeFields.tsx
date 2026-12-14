import { Button } from "@/components/ui/button";
import { FormControl, FormField, FormItem, FormLabel, FormMessage } from "@/components/ui/form";
import { Input } from "@/components/ui/input";
import { SecretVarInput } from "@/components/ui/secretVarInput";
import { Textarea } from "@/components/ui/textarea";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import { UpstreamClientAuthFields } from "@/components/upstreamClientAuth/upstreamClientAuthFields";
import { IS_ENTERPRISE } from "@/lib/constants/config";
import type { TokenExchangeConfig } from "@/lib/types/mcp";
import { isSecretVarSet } from "@/lib/types/schemas";
import { Info, TriangleAlert } from "lucide-react";
import type { Control } from "react-hook-form";
import { useWatch } from "react-hook-form";
import { useTranslation } from "react-i18next";

/**
 * tokenExchangeProfilePayload returns the Cross App Access (id_jag) fields of a
 * token_exchange create/update payload. The backend replaces the block
 * wholesale, so every form that submits token_exchange must spread this in or
 * an id_jag client would silently fall back to the direct profile.
 */
export function tokenExchangeProfilePayload(te?: Partial<TokenExchangeConfig>): Partial<TokenExchangeConfig> {
	if (te?.profile !== "id_jag") return {};
	const usesKey = isSecretVarSet(te.resource_private_key);
	const usesSecret = !usesKey && isSecretVarSet(te.resource_client_secret);
	return {
		profile: "id_jag",
		resource: te.resource?.trim() || undefined,
		resource_token_endpoint: te.resource_token_endpoint?.trim() || undefined,
		resource_client_id: te.resource_client_id,
		resource_client_secret: usesSecret ? te.resource_client_secret : undefined,
		resource_client_auth_method: usesSecret ? te.resource_client_auth_method || undefined : undefined,
		resource_private_key: usesKey ? te.resource_private_key : undefined,
		resource_key_id: usesKey ? te.resource_key_id?.trim() || undefined : undefined,
		resource_signing_algorithm: usesKey ? te.resource_signing_algorithm || undefined : undefined,
		resource_assertion_audience: usesKey ? te.resource_assertion_audience?.trim() || undefined : undefined,
	};
}

/**
 * tokenExchangeUpdatePayload returns the token_exchange block an edit sends.
 * The backend replaces the block wholesale, so it carries every field, the
 * untouched ones included.
 */
export function tokenExchangeUpdatePayload(te: Partial<TokenExchangeConfig> | undefined, scopes: string[]): TokenExchangeConfig {
	return {
		audience: te?.audience?.trim() || "",
		use_idp_credentials: exchangesAsSSOApplication(te),
		client_id: exchangesAsSSOApplication(te) ? undefined : (te?.client_id ?? { value: "", ref: "" }),
		client_secret: exchangesAsSSOApplication(te) ? undefined : te?.client_secret,
		authorization_server_url: te?.authorization_server_url?.trim() || undefined,
		scopes,
		...tokenExchangeProfilePayload(te),
	};
}

/**
 * exchangesAsSSOApplication mirrors TokenExchangeConfig.ExchangesAsSSOApplication:
 * id_jag always exchanges as the SSO login application, so no exchange app is sent.
 */
export function exchangesAsSSOApplication(te?: Partial<TokenExchangeConfig>): boolean {
	return !!te?.use_idp_credentials || te?.profile === "id_jag";
}

/** tokenExchangeProfileFormValues seeds the id_jag fields of a form from a stored config. */
export function tokenExchangeProfileFormValues(te?: Partial<TokenExchangeConfig>): Partial<TokenExchangeConfig> {
	return {
		profile: te?.profile ?? "",
		resource: te?.resource,
		resource_token_endpoint: te?.resource_token_endpoint,
		resource_client_id: te?.resource_client_id,
		resource_client_secret: te?.resource_client_secret,
		resource_client_auth_method: te?.resource_client_auth_method ?? "",
		resource_private_key: te?.resource_private_key,
		resource_key_id: te?.resource_key_id,
		resource_signing_algorithm: te?.resource_signing_algorithm,
		resource_assertion_audience: te?.resource_assertion_audience,
		resource_auth_mode: isSecretVarSet(te?.resource_private_key) ? "private_key" : "secret",
	};
}

interface TokenExchangeScopesFieldProps {
	variant: "input" | "textarea";
	value: string;
	onChange: (value: string) => void;
	label: React.ReactNode;
	helperText?: React.ReactNode;
	testId: string;
	disabled?: boolean;
}

interface TokenExchangeFieldsProps {
	// Loosely typed on purpose: shared between forms whose surrounding types
	// differ but which keep the block under the same field names.
	control: Control<any>;
	/** Form path the token exchange block is stored under. */
	fieldPrefix?: string;
	/** Prefix of the test IDs the component sets itself. */
	testIdPrefix?: string;
	/** Prefix of the DOM ids linking the scopes label to its field. */
	idPrefix?: string;
	disabled?: boolean;
	/** Prose / dirty-state warning banners rendered above the field grid. */
	beforeFields?: React.ReactNode;

	audienceLabel: React.ReactNode;
	audienceTooltip?: React.ReactNode;
	audienceTestId: string;
	/** Defaults to the MCP server example. */
	audiencePlaceholder?: string;
	onAudienceTouched?: () => void;

	/** Dedicated-app vs. identity-provider-app exchange source picker. Omit useIdPCredentialsLabel to hide it entirely (dedicated app is then the only option). */
	useIdPCredentialsLabel?: React.ReactNode;
	/** Short one-liner shown below the picker for the currently selected option — swaps as the user toggles, so the consequence of each choice is visible without both descriptions competing for attention at once. */
	useIdPCredentialsDedicatedDescription?: React.ReactNode;
	useIdPCredentialsIdPDescription?: React.ReactNode;
	/** Shown as a warning under the picker when "Dedicated application" is selected but the connected identity provider requires "Identity provider application" (currently Microsoft Entra ID). Omit when the provider has no such requirement. */
	useIdPCredentialsRequiredWarning?: React.ReactNode;
	useIdPCredentialsTestId?: string;
	onUseIdPCredentialsToggled?: (checked: boolean) => void;

	clientIdLabel: React.ReactNode;
	clientIdTooltip?: React.ReactNode;
	clientIdPlaceholder: string;
	clientIdTestId: string;
	onClientIdTouched?: () => void;
	/** SecretVarInput masking mode for the exchange client ID; create and edit differ here. */
	clientIdRedactNonEnvValue?: boolean;

	clientSecretLabel: React.ReactNode;
	clientSecretPlaceholder: string;
	clientSecretHelperText?: React.ReactNode;
	clientSecretTestId: string;
	/** SecretVarInput masking mode for the exchange client secret; create and edit differ here. */
	clientSecretHideValueWhenEnv?: boolean;
	clientSecretMaskNonEnvValue?: boolean;
	clientSecretRedactNonEnvValue?: boolean;

	authServerUrlLabel: React.ReactNode;
	authServerUrlTooltip?: React.ReactNode;
	authServerUrlHelperText?: React.ReactNode;
	authServerUrlTestId: string;

	/** Placeholder of the id_jag client ID at the upstream server; defaults to the MCP wording. */
	resourceClientIdPlaceholder?: string;

	scopes: TokenExchangeScopesFieldProps;

	/** Wrap the whole field set (e.g. in a grid) — defaults to a 2-column grid like the edit sheet. */
	gridClassName?: string;
}

/** Audience/Exchange Client ID/Exchange Client Secret/Authorization Server URL/Scopes fields, shared by the MCP create form and edit sheet and the agent sheet. */
export function TokenExchangeFields({
	control,
	fieldPrefix = "token_exchange",
	testIdPrefix = "token-exchange",
	idPrefix = "mcp-token-exchange",
	disabled,
	beforeFields,
	audienceLabel,
	audienceTooltip,
	audienceTestId,
	audiencePlaceholder,
	onAudienceTouched,
	useIdPCredentialsLabel,
	useIdPCredentialsDedicatedDescription,
	useIdPCredentialsIdPDescription,
	useIdPCredentialsRequiredWarning,
	useIdPCredentialsTestId,
	onUseIdPCredentialsToggled,
	clientIdLabel,
	clientIdTooltip,
	clientIdPlaceholder,
	clientIdTestId,
	onClientIdTouched,
	clientIdRedactNonEnvValue = true,
	clientSecretLabel,
	clientSecretPlaceholder,
	clientSecretHelperText,
	clientSecretTestId,
	clientSecretHideValueWhenEnv = true,
	clientSecretMaskNonEnvValue = false,
	clientSecretRedactNonEnvValue = true,
	authServerUrlLabel,
	authServerUrlTooltip,
	authServerUrlHelperText,
	authServerUrlTestId,
	resourceClientIdPlaceholder,
	scopes,
	gridClassName = "grid grid-cols-1 gap-4 md:grid-cols-2",
}: TokenExchangeFieldsProps) {
	const { t } = useTranslation("mcp");
	const { t: tc } = useTranslation("common");
	const useIdPCredentials = useWatch({ control, name: `${fieldPrefix}.use_idp_credentials` });
	const profile = useWatch({ control, name: `${fieldPrefix}.profile` });
	const isIDJAG = profile === "id_jag";
	// id_jag always exchanges as the SSO login application, so it has no exchange app to pick.
	const credentialFieldsDisabled = disabled || !!useIdPCredentials || isIDJAG;
	const fullRow = gridClassName.includes("grid-cols") ? "md:col-span-2" : "";
	const idPickerTestId = useIdPCredentialsTestId ?? `${testIdPrefix}-use-idp-credentials-picker`;
	const scopesFieldId = `${idPrefix}-scopes-field`;
	const scopesLabelId = `${idPrefix}-scopes-label`;

	return (
		<>
			{beforeFields}
			<div className={gridClassName}>
				{/* Cross App Access is performed by Bifrost Enterprise; other builds refuse the profile. */}
				{(IS_ENTERPRISE || isIDJAG) && (
					<FormField
						control={control}
						name={`${fieldPrefix}.profile`}
						render={({ field }) => (
							<FormItem className={`flex flex-col gap-2 ${fullRow}`}>
								<FormLabel>{tc("tokenExchange.profileLabel")}</FormLabel>
								<FormControl>
									<div
										className="bg-muted inline-flex w-fit gap-0.5 rounded-md p-0.5"
										role="radiogroup"
										aria-label={tc("tokenExchange.profileAria")}
									>
										{(
											[
												["", tc("tokenExchange.profileDirect")],
												["id_jag", tc("tokenExchange.profileIdJag")],
											] as const
										).map(([value, label]) => {
											const selected = (field.value ?? "") === value;
											return (
												<Button
													key={value || "direct"}
													type="button"
													size="sm"
													variant="ghost"
													className={
														selected
															? "bg-background dark:bg-input/30 text-foreground hover:bg-background dark:hover:bg-input/30 shadow-sm"
															: "text-muted-foreground hover:text-foreground"
													}
													disabled={disabled}
													onClick={() => field.onChange(value)}
													role="radio"
													aria-checked={selected}
													data-testid={`${testIdPrefix}-profile-${value || "direct"}`}
												>
													{label}
												</Button>
											);
										})}
									</div>
								</FormControl>
								<p className="text-muted-foreground text-xs">
									{isIDJAG ? tc("tokenExchange.profileIdJagDesc") : tc("tokenExchange.profileDirectDesc")}
								</p>
							</FormItem>
						)}
					/>
				)}
				{useIdPCredentialsLabel && !isIDJAG && (
					<FormField
						control={control}
						name={`${fieldPrefix}.use_idp_credentials`}
						render={({ field }) => {
							const checked = !!field.value;
							const select = (value: boolean) => {
								field.onChange(value);
								onUseIdPCredentialsToggled?.(value);
							};
							return (
								<FormItem className={`flex flex-col gap-2 ${gridClassName.includes("grid-cols") ? "md:col-span-2" : ""}`}>
									<FormLabel>{useIdPCredentialsLabel}</FormLabel>
									<FormControl>
										<div
											className="bg-muted inline-flex w-fit gap-0.5 rounded-md p-0.5"
											role="radiogroup"
											aria-label={String(useIdPCredentialsLabel)}
										>
											<Button
												type="button"
												size="sm"
												variant="ghost"
												className={
													checked
														? "text-muted-foreground hover:text-foreground"
														: "bg-background dark:bg-input/30 text-foreground hover:bg-background dark:hover:bg-input/30 shadow-sm"
												}
												disabled={disabled}
												onClick={() => select(false)}
												role="radio"
												aria-checked={!checked}
												data-testid={`${idPickerTestId}-dedicated`}
											>
												{tc("tokenExchange.dedicatedApplication")}
											</Button>
											<Button
												type="button"
												size="sm"
												variant="ghost"
												className={
													checked
														? "bg-background dark:bg-input/30 text-foreground hover:bg-background dark:hover:bg-input/30 shadow-sm"
														: "text-muted-foreground hover:text-foreground"
												}
												disabled={disabled}
												onClick={() => select(true)}
												role="radio"
												aria-checked={checked}
												data-testid={`${idPickerTestId}-idp`}
											>
												{tc("tokenExchange.idpApplication")}
											</Button>
										</div>
									</FormControl>
									{(checked ? useIdPCredentialsIdPDescription : useIdPCredentialsDedicatedDescription) && (
										<p className="text-muted-foreground text-xs">
											{checked ? useIdPCredentialsIdPDescription : useIdPCredentialsDedicatedDescription}
										</p>
									)}
									{!checked && useIdPCredentialsRequiredWarning && (
										<p className="flex items-start gap-1.5 text-xs text-amber-700 dark:text-amber-400">
											<TriangleAlert className="mt-0.5 size-3.5 shrink-0" />
											<span>{useIdPCredentialsRequiredWarning}</span>
										</p>
									)}
								</FormItem>
							);
						}}
					/>
				)}
				{!credentialFieldsDisabled && (
					<>
						<FormField
							control={control}
							name={`${fieldPrefix}.client_id`}
							render={({ field }) => (
								<FormItem className="flex flex-col gap-2">
									<div className="flex items-center gap-2">
										<FormLabel>{clientIdLabel}</FormLabel>
										{clientIdTooltip && (
											<TooltipProvider>
												<Tooltip>
													<TooltipTrigger asChild>
														<Info className="text-muted-foreground h-4 w-4 cursor-help" />
													</TooltipTrigger>
													<TooltipContent className="max-w-xs">{clientIdTooltip}</TooltipContent>
												</Tooltip>
											</TooltipProvider>
										)}
									</div>
									<FormControl>
										<SecretVarInput
											data-testid={clientIdTestId}
											placeholder={clientIdPlaceholder}
											disabled={disabled}
											redactNonEnvValue={clientIdRedactNonEnvValue}
											value={field.value}
											onChange={(value) => {
												field.onChange(value);
												onClientIdTouched?.();
											}}
										/>
									</FormControl>
									<FormMessage />
								</FormItem>
							)}
						/>
						<FormField
							control={control}
							name={`${fieldPrefix}.client_secret`}
							render={({ field }) => (
								<FormItem className="flex flex-col gap-2">
									<FormLabel>{clientSecretLabel}</FormLabel>
									<FormControl>
										<SecretVarInput
											data-testid={clientSecretTestId}
											placeholder={clientSecretPlaceholder}
											disabled={disabled}
											hideValueWhenEnv={clientSecretHideValueWhenEnv}
											maskNonEnvValue={clientSecretMaskNonEnvValue}
											redactNonEnvValue={clientSecretRedactNonEnvValue}
											value={field.value}
											onChange={field.onChange}
										/>
									</FormControl>
									{clientSecretHelperText && <p className="text-muted-foreground text-xs">{clientSecretHelperText}</p>}
									<FormMessage />
								</FormItem>
							)}
						/>
					</>
				)}
				<FormField
					control={control}
					name={`${fieldPrefix}.audience`}
					render={({ field }) => (
						<FormItem className="flex flex-col gap-2">
							<div className="flex items-center gap-2">
								<FormLabel>{audienceLabel}</FormLabel>
								{audienceTooltip && (
									<TooltipProvider>
										<Tooltip>
											<TooltipTrigger asChild>
												<Info className="text-muted-foreground h-4 w-4 cursor-help" />
											</TooltipTrigger>
											<TooltipContent className="max-w-xs">{audienceTooltip}</TooltipContent>
										</Tooltip>
									</TooltipProvider>
								)}
							</div>
							<FormControl>
								<Input
									{...field}
									value={field.value ?? ""}
									disabled={disabled}
									onChange={(e) => {
										field.onChange(e);
										onAudienceTouched?.();
									}}
									placeholder={audiencePlaceholder ?? t("registry.tokenExchange.audiencePlaceholder")}
									data-testid={audienceTestId}
								/>
							</FormControl>
							<FormMessage />
						</FormItem>
					)}
				/>
				<FormField
					control={control}
					name={`${fieldPrefix}.authorization_server_url`}
					render={({ field }) => (
						<FormItem className="flex flex-col gap-2">
							<div className="flex items-center gap-2">
								<FormLabel>{authServerUrlLabel}</FormLabel>
								{authServerUrlTooltip && (
									<TooltipProvider>
										<Tooltip>
											<TooltipTrigger asChild>
												<Info className="text-muted-foreground h-4 w-4 cursor-help" />
											</TooltipTrigger>
											<TooltipContent className="max-w-xs">{authServerUrlTooltip}</TooltipContent>
										</Tooltip>
									</TooltipProvider>
								)}
							</div>
							<FormControl>
								<Input
									{...field}
									value={field.value ?? ""}
									disabled={disabled}
									placeholder={tc("tokenExchange.authServerUrlPlaceholder")}
									data-testid={authServerUrlTestId}
								/>
							</FormControl>
							{authServerUrlHelperText && <p className="text-muted-foreground text-xs">{authServerUrlHelperText}</p>}
							<FormMessage />
						</FormItem>
					)}
				/>
				{isIDJAG && (
					<>
						<FormField
							control={control}
							name={`${fieldPrefix}.resource_client_id`}
							render={({ field }) => (
								<FormItem className="flex flex-col gap-2">
									<FormLabel>{tc("tokenExchange.resourceClientId")}</FormLabel>
									<FormControl>
										<SecretVarInput
											data-testid={`${testIdPrefix}-resource-client-id-input`}
											placeholder={resourceClientIdPlaceholder ?? t("registry.tokenExchange.resourceClientIdPlaceholder")}
											disabled={disabled}
											redactNonEnvValue={clientIdRedactNonEnvValue}
											value={field.value}
											onChange={field.onChange}
										/>
									</FormControl>
									<FormMessage />
								</FormItem>
							)}
						/>
						<UpstreamClientAuthFields
							control={control}
							names={{
								mode: `${fieldPrefix}.resource_auth_mode`,
								secret: `${fieldPrefix}.resource_client_secret`,
								method: `${fieldPrefix}.resource_client_auth_method`,
								key: `${fieldPrefix}.resource_private_key`,
								keyId: `${fieldPrefix}.resource_key_id`,
								alg: `${fieldPrefix}.resource_signing_algorithm`,
								audience: `${fieldPrefix}.resource_assertion_audience`,
							}}
							testIdPrefix={`${testIdPrefix}-resource`}
							disabled={disabled}
							hideValueWhenEnv={clientSecretHideValueWhenEnv}
							maskNonEnvValue={clientSecretMaskNonEnvValue}
							redactNonEnvValue={clientSecretRedactNonEnvValue}
						/>
						<FormField
							control={control}
							name={`${fieldPrefix}.resource_token_endpoint`}
							render={({ field }) => (
								<FormItem className="flex flex-col gap-2">
									<FormLabel>{tc("tokenExchange.resourceTokenEndpoint")}</FormLabel>
									<FormControl>
										<Input
											{...field}
											value={field.value ?? ""}
											disabled={disabled}
											placeholder={tc("tokenExchange.resourceTokenEndpointPlaceholder")}
											data-testid={`${testIdPrefix}-resource-token-endpoint-input`}
										/>
									</FormControl>
									<p className="text-muted-foreground text-xs">{tc("tokenExchange.resourceTokenEndpointHelp")}</p>
									<FormMessage />
								</FormItem>
							)}
						/>
						<FormField
							control={control}
							name={`${fieldPrefix}.resource`}
							render={({ field }) => (
								<FormItem className="flex flex-col gap-2">
									<FormLabel>{tc("tokenExchange.resourceOptional")}</FormLabel>
									<FormControl>
										<Input
											{...field}
											value={field.value ?? ""}
											disabled={disabled}
											placeholder={tc("tokenExchange.resourcePlaceholder")}
											data-testid={`${testIdPrefix}-resource-input`}
										/>
									</FormControl>
									<FormMessage />
								</FormItem>
							)}
						/>
					</>
				)}
				{scopes.variant === "input" ? (
					<FormItem className="flex flex-col gap-2">
						<FormLabel htmlFor={scopesFieldId}>{scopes.label}</FormLabel>
						<FormControl>
							<Input
								id={scopesFieldId}
								value={scopes.value}
								disabled={scopes.disabled ?? disabled}
								onChange={(e) => scopes.onChange(e.target.value)}
								placeholder={tc("tokenExchange.scopesPlaceholder")}
								data-testid={scopes.testId}
							/>
						</FormControl>
						{scopes.helperText && <p className="text-muted-foreground text-xs">{scopes.helperText}</p>}
					</FormItem>
				) : (
					<div className="space-y-1 md:col-span-2">
						<div className="space-y-0.5">
							<div className="text-sm font-medium" id={scopesLabelId}>
								{scopes.label}
							</div>
							{scopes.helperText && <p className="text-muted-foreground text-sm">{scopes.helperText}</p>}
						</div>
						<Textarea
							aria-labelledby={scopesLabelId}
							className="h-20"
							placeholder={tc("tokenExchange.scopesPlaceholder")}
							value={scopes.value}
							disabled={scopes.disabled ?? disabled}
							onChange={(e) => scopes.onChange(e.target.value)}
							data-testid={scopes.testId}
						/>
					</div>
				)}
			</div>
		</>
	);
}