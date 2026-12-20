import { OAuthAdvancedFields } from "@/app/workspace/mcp-registry/views/oauthAdvancedFields";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { FormControl, FormField, FormItem, FormLabel, FormMessage } from "@/components/ui/form";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { SecretVarInput } from "@/components/ui/secretVarInput";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Textarea } from "@/components/ui/textarea";
import { isPerUserRelayAuth, RelayAuthTypes, relayAuthTypeLabel } from "@/lib/types/relays";
import type { RelayFormValues } from "@/lib/types/schemas";
import { relayOAuthClientEdited } from "@/lib/utils/relayForm";
import { AlertTriangle } from "lucide-react";
import { useEffect, useState } from "react";
import type { UseFormReturn } from "react-hook-form";
import { InfoLabel } from "../fragments/infoLabel";
import { useTranslation } from "react-i18next";

/**
 * How the endpoint signs in to the upstream: the auth type and its one credential, or for a per-user type
 * the OAuth client or header names each user or virtual key connects with. Laid out like the provider key
 * form; the AWS fields follow the Bedrock key's authentication tabs and the OAuth fields are the MCP
 * client form's.
 */
export function CredentialFields({
	form,
	disabled,
	editing,
}: {
	form: UseFormReturn<RelayFormValues>;
	disabled?: boolean;
	editing?: boolean;
}) {
	const { t } = useTranslation("config");
	const { t: tMcp } = useTranslation("mcp");

	const authType = form.watch("auth.type");
	const hasExplicitAWS = !!(form.getValues("aws.access_key")?.value || form.getValues("aws.access_key")?.ref);
	const [awsMode, setAwsMode] = useState<"iam_role" | "explicit">(hasExplicitAWS ? "explicit" : "iam_role");
	useEffect(() => {
		if (hasExplicitAWS) setAwsMode("explicit");
	}, [hasExplicitAWS]);

	return (
		<div className="space-y-4">
			<FormField
				control={form.control}
				name="auth.type"
				render={({ field }) => (
					<FormItem>
						<InfoLabel label={t("relays.credentials.authLabel")} info={t("relays.credentials.authInfo")} />
						<Select onValueChange={field.onChange} value={field.value} disabled={disabled}>
							<FormControl>
								<SelectTrigger className="w-60" data-testid="relay-auth-type">
									<SelectValue />
								</SelectTrigger>
							</FormControl>
							<SelectContent>
								{RelayAuthTypes.map((authKind) => (
									<SelectItem key={authKind} value={authKind}>
										{relayAuthTypeLabel(authKind)}
									</SelectItem>
								))}
							</SelectContent>
						</Select>
						<FormMessage />
					</FormItem>
				)}
			/>

			{authType === "header" && (
				<div className="grid grid-cols-1 gap-4 md:grid-cols-2">
					<FormField
						control={form.control}
						name="auth.header_name"
						render={({ field }) => (
							<FormItem>
								<InfoLabel label={t("relays.credentials.headerNameLabel")} info={t("relays.credentials.headerNameInfo")} />
								<FormControl>
									<Input placeholder="x-api-key" data-testid="relay-header-name" disabled={disabled} {...field} value={field.value ?? ""} />
								</FormControl>
								<FormMessage />
							</FormItem>
						)}
					/>
					<FormField
						control={form.control}
						name="auth.value_prefix"
						render={({ field }) => (
							<FormItem>
								<InfoLabel label={t("relays.credentials.valuePrefixLabel")} info={t("relays.credentials.valuePrefixInfo")} />
								<FormControl>
									{/* i18n-ignore: sample prefix */}
									<Input placeholder="Token " disabled={disabled} {...field} value={field.value ?? ""} />
								</FormControl>
								<FormMessage />
							</FormItem>
						)}
					/>
				</div>
			)}
			{authType === "query" && (
				<FormField
					control={form.control}
					name="auth.query_param"
					render={({ field }) => (
						<FormItem>
							<InfoLabel label={t("relays.credentials.queryParamLabel")} info={t("relays.credentials.queryParamInfo")} />
							<FormControl>
								<Input placeholder="api_key" data-testid="relay-query-param" disabled={disabled} {...field} value={field.value ?? ""} />
							</FormControl>
							<FormMessage />
						</FormItem>
					)}
				/>
			)}

			{authType === "per_user_oauth" && <PerUserOAuthFields form={form} disabled={disabled} />}
			{authType === "per_user_headers" && (
				<>
					<p className="text-muted-foreground text-sm">{t("relays.credentials.perUserHeadersInfo")}</p>
					<FormField
						control={form.control}
						name="auth.per_user_header_keys"
						render={({ field }) => (
							<FormItem>
								<InfoLabel label={t("relays.credentials.perUserHeaderKeysLabel")} info={t("relays.credentials.perUserHeaderKeysInfo")} />
								<FormControl>
									<Textarea
										className="h-20"
										placeholder={tMcp("registry.form.headerKeysPlaceholder")}
										data-testid="relay-per-user-header-keys"
										disabled={disabled}
										{...field}
										value={field.value ?? ""}
									/>
								</FormControl>
								<FormMessage />
							</FormItem>
						)}
					/>
					{editing && (
						<Alert variant="warning" data-testid="relay-per-user-header-keys-warning">
							<AlertTriangle className="h-4 w-4" />
							<AlertDescription>{t("relays.credentials.perUserHeaderKeysChangeWarning")}</AlertDescription>
						</Alert>
					)}
				</>
			)}

			{authType !== "none" && authType !== "aws_sigv4" && !isPerUserRelayAuth(authType) && (
				<FormField
					control={form.control}
					name="credential_value"
					render={({ field }) => (
						<FormItem>
							<InfoLabel
								label={authType === "basic" ? t("relays.credentials.credentialsLabel") : t("relays.credentials.apiKeyLabel")}
								info={t("relays.credentials.credentialInfo")}
							/>
							<FormControl>
								<SecretVarInput
									placeholder={authType === "basic" ? t("relays.credentials.basicPlaceholder") : t("relays.credentials.apiKeyPlaceholder")}
									data-testid="relay-credential"
									disabled={disabled}
									{...field}
									value={field.value}
								/>
							</FormControl>
							<FormMessage />
						</FormItem>
					)}
				/>
			)}

			{authType === "aws_sigv4" && (
				<>
					<FormField
						control={form.control}
						name="auth.aws.service"
						render={({ field }) => (
							<FormItem>
								<InfoLabel label={t("relays.credentials.awsServiceLabel")} info={t("relays.credentials.awsServiceInfo")} />
								<FormControl>
									<Input placeholder="textract" data-testid="relay-aws-service" disabled={disabled} {...field} value={field.value ?? ""} />
								</FormControl>
								<FormMessage />
							</FormItem>
						)}
					/>
					<div className="space-y-2">
						<InfoLabel label={t("relays.credentials.awsMethodLabel")} info={t("relays.credentials.awsMethodInfo")} />
						<Tabs
							value={awsMode}
							onValueChange={(v) => {
								setAwsMode(v as "iam_role" | "explicit");
								if (v === "iam_role") {
									form.setValue("aws.access_key", undefined, { shouldDirty: true });
									form.setValue("aws.secret_key", undefined, { shouldDirty: true });
									form.setValue("aws.session_token", undefined, { shouldDirty: true });
								}
							}}
						>
							<TabsList className="flex w-full justify-start">
								<TabsTrigger value="iam_role" data-testid="relay-aws-iam-role-tab">
									{t("relays.credentials.iamRoleTab")}
								</TabsTrigger>
								<TabsTrigger value="explicit" data-testid="relay-aws-explicit-tab">
									{t("relays.credentials.explicitTab")}
								</TabsTrigger>
							</TabsList>
						</Tabs>
						{awsMode === "iam_role" && <p className="text-muted-foreground text-sm">{t("relays.credentials.iamRoleInfo")}</p>}
					</div>
					{awsMode === "explicit" &&
						(
							[
								["access_key", t("relays.credentials.accessKeyLabel"), t("relays.credentials.accessKeyPlaceholder")],
								["secret_key", t("relays.credentials.secretKeyLabel"), t("relays.credentials.secretKeyPlaceholder")],
								["session_token", t("relays.credentials.sessionTokenLabel"), t("relays.credentials.sessionTokenPlaceholder")],
							] as const
						).map(([key, label, placeholder]) => (
							<FormField
								key={key}
								control={form.control}
								name={`aws.${key}`}
								render={({ field }) => (
									<FormItem>
										<FormLabel>{label}</FormLabel>
										<FormControl>
											<SecretVarInput
												placeholder={placeholder}
												data-testid={`relay-aws-${key}`}
												disabled={disabled}
												{...field}
												value={field.value}
											/>
										</FormControl>
										<FormMessage />
									</FormItem>
								)}
							/>
						))}
					<FormField
						control={form.control}
						name="aws.region"
						render={({ field }) => (
							<FormItem>
								<InfoLabel label={t("relays.credentials.regionLabel")} info={t("relays.credentials.regionInfo")} />
								<FormControl>
									<SecretVarInput
										placeholder={t("relays.credentials.regionPlaceholder")}
										data-testid="relay-aws-region"
										disabled={disabled}
										{...field}
										value={field.value}
									/>
								</FormControl>
								<FormMessage />
							</FormItem>
						)}
					/>
					<FormField
						control={form.control}
						name="aws.role_arn"
						render={({ field }) => (
							<FormItem>
								<InfoLabel label={t("relays.credentials.roleArnLabel")} info={t("relays.credentials.roleArnInfo")} />
								<FormControl>
									<SecretVarInput
										placeholder={t("relays.credentials.roleArnPlaceholder")}
										disabled={disabled}
										{...field}
										value={field.value}
									/>
								</FormControl>
								<FormMessage />
							</FormItem>
						)}
					/>
					<FormField
						control={form.control}
						name="aws.external_id"
						render={({ field }) => (
							<FormItem>
								<InfoLabel label={t("relays.credentials.externalIdLabel")} info={t("relays.credentials.externalIdInfo")} />
								<FormControl>
									<SecretVarInput
										placeholder={t("relays.credentials.externalIdPlaceholder")}
										disabled={disabled}
										{...field}
										value={field.value}
									/>
								</FormControl>
								<FormMessage />
							</FormItem>
						)}
					/>
				</>
			)}
		</div>
	);
}

/**
 * The OAuth client a per_user_oauth relay registers on save, with the MCP client form's fields. The block
 * is write-only: a relay that holds a client keeps it while every field stays empty.
 */
function PerUserOAuthFields({ form, disabled }: { form: UseFormReturn<RelayFormValues>; disabled?: boolean }) {
	const { t } = useTranslation("config");
	const { t: tMcp } = useTranslation("mcp");
	const registered = !!form.watch("auth.oauth_config_id");
	const edited = relayOAuthClientEdited(form.watch("oauth_config"));
	return (
		<div className="space-y-4" data-testid="relay-per-user-oauth-fields">
			<p className="text-muted-foreground text-sm">{t("relays.credentials.perUserOauthInfo")}</p>
			<div className="space-y-1">
				<div className="text-sm font-medium">{t("relays.credentials.oauthClientTitle")}</div>
				<p className="text-muted-foreground text-sm">
					{registered ? t("relays.credentials.oauthClientRegistered") : t("relays.credentials.oauthClientNew")}
				</p>
			</div>
			<div className="space-y-4 rounded-md border p-4">
				<OAuthAdvancedFields
					control={form.control}
					disabled={disabled}
					beforeFields={
						registered && edited ? (
							<Alert variant="warning" data-testid="relay-oauth-client-replace-warning">
								<AlertTriangle className="h-4 w-4" />
								<AlertDescription>{t("relays.credentials.oauthClientReplaceWarning")}</AlertDescription>
							</Alert>
						) : null
					}
					scopesRaw={form.watch("oauth_config.scopes_text") ?? ""}
					onScopesRawChange={(value) => form.setValue("oauth_config.scopes_text", value, { shouldDirty: true })}
					scopesLabel={tMcp("registry.form.scopesOptionalComma")}
					scopesTestId="relay-oauth-scopes"
					resource={{ mode: "field" }}
					resourceLabel={tMcp("registry.form.resource")}
					resourceTestId="relay-oauth-resource"
					clientIdLabel={tMcp("registry.form.oauthClientIdOptional")}
					clientIdPlaceholder={tMcp("registry.form.oauthClientIdPlaceholder")}
					clientIdHelperText={tMcp("registry.form.oauthClientIdHelper")}
					clientIdTooltip={tMcp("registry.form.oauthClientIdTooltip")}
					clientIdTestId="relay-oauth-client-id"
					clientMetadataDocumentTestId="relay-oauth-use-client-metadata-document"
					clientSecretLabel={tMcp("registry.form.oauthClientSecretPkce")}
					clientSecretPlaceholder={tMcp("registry.form.oauthClientSecretPlaceholder")}
					clientSecretHelperText={tMcp("registry.form.oauthClientSecretHelper")}
					clientSecretTestId="relay-oauth-client-secret"
					authorizeUrlLabel={tMcp("registry.form.authorizeUrlOptional")}
					authorizeUrlTestId="relay-oauth-authorize-url"
					tokenUrlLabel={tMcp("registry.form.tokenUrlOptional")}
					tokenUrlTestId="relay-oauth-token-url"
					registrationUrlLabel={tMcp("registry.form.registrationUrlOptional")}
					registrationUrlTestId="relay-oauth-registration-url"
				/>
			</div>
		</div>
	);
}