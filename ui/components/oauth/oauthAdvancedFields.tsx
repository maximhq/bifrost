import { FormControl, FormField, FormItem, FormLabel, FormMessage } from "@/components/ui/form";
import { Input } from "@/components/ui/input";
import { SecretVarInput } from "@/components/ui/secretVarInput";
import { Switch } from "@/components/ui/switch";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import { Info } from "lucide-react";
import { type Control, useWatch } from "react-hook-form";
import { useTranslation } from "react-i18next";

interface OAuthAdvancedFieldsProps {
	// Loosely typed on purpose: shared by the MCP create form and edit sheet and the
	// agent per-user OAuth form, which use the same field names under fieldPrefix but
	// different surrounding form types.
	control: Control<any>;
	/** Path of the OAuth object in the form; "oauth_config" by default. */
	fieldPrefix?: string;
	disabled?: boolean;
	/** Prose / dirty-state warning banners rendered above the field grid. */
	beforeFields?: React.ReactNode;

	scopesRaw: string;
	onScopesRawChange: (value: string) => void;
	scopesLabel: React.ReactNode;
	scopesTestId: string;

	// The Resource field is a real RHF field in the edit sheet (control has a
	// <fieldPrefix>.resource entry) but raw local state in the create form
	// (resolved only at submit time, alongside its own URI validation).
	resource: { mode: "field" } | { mode: "raw"; value: string; onChange: (value: string) => void };
	resourceLabel: React.ReactNode;
	resourceTestId?: string;

	clientIdLabel: React.ReactNode;
	clientIdPlaceholder: string;
	clientIdHelperText?: React.ReactNode;
	clientIdTooltip?: React.ReactNode;
	clientIdTestId: string;

	clientSecretLabel: React.ReactNode;
	clientSecretPlaceholder: string;
	clientSecretHelperText?: React.ReactNode;
	clientSecretTestId: string;

	authorizeUrlLabel: React.ReactNode;
	authorizeUrlTestId: string;
	tokenUrlLabel: React.ReactNode;
	tokenUrlTestId: string;
	registrationUrlLabel: React.ReactNode;
	registrationUrlTestId: string;

	/** Shows the "Use Bifrost's client metadata document" toggle (create form only); it disables the client ID and secret. */
	clientMetadataDocumentTestId?: string;

	/** Called after a URL/client-id field changes, e.g. so the create form can clear a submit-time error for that field. */
	onFieldTouched?: (field: "authorize_url" | "token_url" | "registration_url") => void;
}

/** OAuth Client ID/Secret/Authorize URL/Token URL/Registration URL/Scopes/Resource fields, shared by the MCP client forms and the agent per-user OAuth form. */
export function OAuthAdvancedFields({
	control,
	fieldPrefix = "oauth_config",
	disabled,
	beforeFields,
	scopesRaw,
	onScopesRawChange,
	scopesLabel,
	scopesTestId,
	resource,
	resourceLabel,
	resourceTestId,
	clientIdLabel,
	clientIdPlaceholder,
	clientIdHelperText,
	clientIdTooltip,
	clientIdTestId,
	clientSecretLabel,
	clientSecretPlaceholder,
	clientSecretHelperText,
	clientSecretTestId,
	authorizeUrlLabel,
	authorizeUrlTestId,
	tokenUrlLabel,
	tokenUrlTestId,
	registrationUrlLabel,
	registrationUrlTestId,
	clientMetadataDocumentTestId,
	onFieldTouched,
}: OAuthAdvancedFieldsProps) {
	const { t } = useTranslation("mcp");
	const useClientMetadataDocument = useWatch({ control, name: `${fieldPrefix}.use_client_metadata_document` }) === true;
	const credentialsDisabled = disabled || (clientMetadataDocumentTestId !== undefined && useClientMetadataDocument);
	return (
		<>
			{beforeFields}
			{clientMetadataDocumentTestId && (
				<FormField
					control={control}
					name={`${fieldPrefix}.use_client_metadata_document`}
					render={({ field }) => (
						<FormItem className="flex flex-row items-center justify-between gap-4 rounded-md border px-4 py-3">
							<div className="flex flex-col gap-1">
								<FormLabel htmlFor="use-client-metadata-document">{t("registry.oauthFields.clientMetadataDocumentLabel")}</FormLabel>
								<p className="text-muted-foreground text-xs">{t("registry.oauthFields.clientMetadataDocumentDesc")}</p>
							</div>
							<FormControl>
								<Switch
									id="use-client-metadata-document"
									data-testid={clientMetadataDocumentTestId}
									checked={field.value === true}
									onCheckedChange={field.onChange}
									disabled={disabled}
								/>
							</FormControl>
						</FormItem>
					)}
				/>
			)}
			<div className="grid grid-cols-1 gap-4 md:grid-cols-2">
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
									disabled={credentialsDisabled}
									maskNonEnvValue
									value={field.value}
									onChange={field.onChange}
								/>
							</FormControl>
							{clientIdHelperText && <p className="text-muted-foreground text-xs">{clientIdHelperText}</p>}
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
									disabled={credentialsDisabled}
									hideValueWhenEnv
									maskNonEnvValue
									value={field.value}
									onChange={field.onChange}
								/>
							</FormControl>
							{clientSecretHelperText && <p className="text-muted-foreground text-xs">{clientSecretHelperText}</p>}
							<FormMessage />
						</FormItem>
					)}
				/>
				<FormField
					control={control}
					name={`${fieldPrefix}.authorize_url`}
					render={({ field }) => (
						<FormItem className="flex flex-col gap-2">
							<FormLabel>{authorizeUrlLabel}</FormLabel>
							<FormControl>
								<Input
									{...field}
									value={field.value ?? ""}
									disabled={disabled}
									onChange={(e) => {
										field.onChange(e);
										onFieldTouched?.("authorize_url");
									}}
									placeholder={t("registry.oauthFields.authorizeUrlPlaceholder")}
									data-testid={authorizeUrlTestId}
								/>
							</FormControl>
							<FormMessage />
						</FormItem>
					)}
				/>
				<FormField
					control={control}
					name={`${fieldPrefix}.token_url`}
					render={({ field }) => (
						<FormItem className="flex flex-col gap-2">
							<FormLabel>{tokenUrlLabel}</FormLabel>
							<FormControl>
								<Input
									{...field}
									value={field.value ?? ""}
									disabled={disabled}
									onChange={(e) => {
										field.onChange(e);
										onFieldTouched?.("token_url");
									}}
									placeholder={t("registry.oauthFields.tokenUrlPlaceholder")}
									data-testid={tokenUrlTestId}
								/>
							</FormControl>
							<FormMessage />
						</FormItem>
					)}
				/>
				<FormField
					control={control}
					name={`${fieldPrefix}.registration_url`}
					render={({ field }) => (
						<FormItem className="flex flex-col gap-2">
							<FormLabel>{registrationUrlLabel}</FormLabel>
							<FormControl>
								<Input
									{...field}
									value={field.value ?? ""}
									disabled={disabled}
									onChange={(e) => {
										field.onChange(e);
										onFieldTouched?.("registration_url");
									}}
									placeholder={t("registry.oauthFields.registrationUrlPlaceholder")}
									data-testid={registrationUrlTestId}
								/>
							</FormControl>
							<FormMessage />
						</FormItem>
					)}
				/>
				<FormItem className="flex flex-col gap-2">
					<FormLabel htmlFor="mcp-oauth-scopes-field">{scopesLabel}</FormLabel>
					<FormControl>
						<Input
							id="mcp-oauth-scopes-field"
							value={scopesRaw}
							disabled={disabled}
							onChange={(e) => onScopesRawChange(e.target.value)}
							placeholder={t("registry.oauthFields.scopesPlaceholder")}
							data-testid={scopesTestId}
						/>
					</FormControl>
					<p className="text-muted-foreground text-xs">{t("registry.oauthFields.commaSeparated")}</p>
				</FormItem>
				{resource.mode === "field" ? (
					<FormField
						control={control}
						name={`${fieldPrefix}.resource`}
						render={({ field }) => (
							<FormItem className="flex flex-col gap-2">
								<FormLabel>{resourceLabel}</FormLabel>
								<FormControl>
									<Input
										{...field}
										value={field.value ?? ""}
										disabled={disabled}
										placeholder={t("registry.oauthFields.resourcePlaceholder")}
										data-testid={resourceTestId}
									/>
								</FormControl>
								<FormMessage />
							</FormItem>
						)}
					/>
				) : (
					<FormItem className="flex flex-col gap-2">
						<FormLabel htmlFor="mcp-oauth-resource-field">{resourceLabel}</FormLabel>
						<FormControl>
							<Input
								id="mcp-oauth-resource-field"
								value={resource.value}
								disabled={disabled}
								onChange={(e) => resource.onChange(e.target.value)}
								placeholder={t("registry.oauthFields.resourcePlaceholder")}
								data-testid={resourceTestId}
							/>
						</FormControl>
					</FormItem>
				)}
			</div>
		</>
	);
}