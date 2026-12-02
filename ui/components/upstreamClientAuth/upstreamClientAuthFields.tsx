import { FormControl, FormField, FormItem, FormLabel, FormMessage } from "@/components/ui/form";
import { Input } from "@/components/ui/input";
import { SecretVarInput } from "@/components/ui/secretVarInput";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { OAuthSigningAlgorithms } from "@/lib/types/config";
import type { UpstreamClientAuthMode } from "@/lib/types/mcp";
import { isSecretVarSet, type SecretVar } from "@/lib/types/schemas";
import type { Control } from "react-hook-form";
import { useFormContext, useWatch } from "react-hook-form";
import { useTranslation } from "react-i18next";

// Radix Select can't hold an empty value; this stands in for "" (follow discovery,
// or for the signing algorithm, choose from the key).
const AUTO = "auto";

/** The form field names one upstream client authentication is stored under. */
export interface UpstreamClientAuthNames {
	mode: string;
	secret: string;
	method: string;
	key: string;
	keyId: string;
	alg: string;
	audience: string;
}

/** Labels that differ between surfaces; each defaults to the id_jag wording. */
export interface UpstreamClientAuthLabels {
	mode?: string;
	secretOption?: string;
	secret?: string;
	secretPlaceholder?: string;
	privateKeyHelp?: string;
}

interface UpstreamClientAuthFieldsProps {
	control: Control<any>;
	names: UpstreamClientAuthNames;
	testIdPrefix: string;
	labels?: UpstreamClientAuthLabels;
	/** Offers "Automatic" for the signing algorithm, sent as "" so the server picks it from the key. */
	autoAlgorithm?: boolean;
	disabled?: boolean;
	hideValueWhenEnv?: boolean;
	maskNonEnvValue?: boolean;
	redactNonEnvValue?: boolean;
}

/**
 * UpstreamClientAuthFields picks how Bifrost authenticates at an upstream token
 * endpoint: a client secret, or a client assertion signed with a private key
 * (private_key_jwt). Switching clears the other method's settings, since the
 * backend refuses both together. Shared by the id_jag profile of token exchange
 * and by client_credentials.
 */
export function UpstreamClientAuthFields({
	control,
	names,
	testIdPrefix,
	labels,
	autoAlgorithm,
	disabled,
	hideValueWhenEnv,
	maskNonEnvValue,
	redactNonEnvValue,
}: UpstreamClientAuthFieldsProps) {
	const { t } = useTranslation("common");
	const { setValue } = useFormContext();
	const key = useWatch({ control, name: names.key }) as SecretVar | undefined;
	const mode = useWatch({ control, name: names.mode }) as UpstreamClientAuthMode | undefined;
	// The choice lives in the form so validation can require a key for it; a
	// form seeded without one goes by whether a key is stored.
	const method: UpstreamClientAuthMode = mode ?? (isSecretVarSet(key) ? "private_key" : "secret");

	const choose = (next: UpstreamClientAuthMode) => {
		setValue(names.mode, next, { shouldDirty: true });
		const clear = (name: string) => setValue(name, undefined, { shouldDirty: true });
		if (next === "private_key") {
			[names.secret, names.method].forEach(clear);
		} else {
			[names.key, names.keyId, names.alg, names.audience].forEach(clear);
		}
	};

	return (
		<>
			<FormItem className="flex flex-col gap-2">
				<FormLabel>{labels?.mode ?? t("upstreamClientAuth.resourceAuth")}</FormLabel>
				<Select value={method} onValueChange={(v) => choose(v as UpstreamClientAuthMode)} disabled={disabled}>
					<SelectTrigger className="w-full" data-testid={`${testIdPrefix}-auth-method-select`}>
						<SelectValue />
					</SelectTrigger>
					<SelectContent>
						<SelectItem value="secret">{labels?.secretOption ?? t("upstreamClientAuth.resourceAuthSecret")}</SelectItem>
						<SelectItem value="private_key">{t("upstreamClientAuth.resourceAuthPrivateKey")}</SelectItem>
					</SelectContent>
				</Select>
			</FormItem>
			{method === "secret" ? (
				<>
					<FormField
						control={control}
						name={names.secret}
						render={({ field }) => (
							<FormItem className="flex flex-col gap-2">
								<FormLabel>{labels?.secret ?? t("upstreamClientAuth.resourceClientSecret")}</FormLabel>
								<FormControl>
									<SecretVarInput
										data-testid={`${testIdPrefix}-client-secret-input`}
										placeholder={labels?.secretPlaceholder ?? t("upstreamClientAuth.resourceClientSecretPlaceholder")}
										disabled={disabled}
										hideValueWhenEnv={hideValueWhenEnv}
										maskNonEnvValue={maskNonEnvValue}
										redactNonEnvValue={redactNonEnvValue}
										value={field.value}
										onChange={field.onChange}
									/>
								</FormControl>
								<FormMessage />
							</FormItem>
						)}
					/>
					<FormField
						control={control}
						name={names.method}
						render={({ field }) => (
							<FormItem className="flex flex-col gap-2">
								<FormLabel>{t("upstreamClientAuth.sendSecret")}</FormLabel>
								<Select value={field.value || AUTO} onValueChange={(v) => field.onChange(v === AUTO ? "" : v)} disabled={disabled}>
									<FormControl>
										<SelectTrigger className="w-full" data-testid={`${testIdPrefix}-client-auth-method-select`}>
											<SelectValue />
										</SelectTrigger>
									</FormControl>
									<SelectContent>
										<SelectItem value={AUTO}>{t("upstreamClientAuth.authMethodAutomatic")}</SelectItem>
										<SelectItem value="client_secret_basic">{t("upstreamClientAuth.authMethodBasic")}</SelectItem>
										<SelectItem value="client_secret_post">{t("upstreamClientAuth.authMethodPost")}</SelectItem>
									</SelectContent>
								</Select>
								<p className="text-muted-foreground text-xs">{t("upstreamClientAuth.authMethodHelp")}</p>
								<FormMessage />
							</FormItem>
						)}
					/>
				</>
			) : (
				<>
					<FormField
						control={control}
						name={names.key}
						render={({ field }) => (
							<FormItem className="flex flex-col gap-2">
								<FormLabel>{t("upstreamClientAuth.privateKey")}</FormLabel>
								<FormControl>
									<SecretVarInput
										data-testid={`${testIdPrefix}-private-key-input`}
										variant="textarea"
										rows={4}
										placeholder={t("upstreamClientAuth.privateKeyPlaceholder")}
										disabled={disabled}
										hideValueWhenEnv={hideValueWhenEnv}
										maskNonEnvValue={maskNonEnvValue}
										redactNonEnvValue={redactNonEnvValue}
										value={field.value}
										onChange={field.onChange}
									/>
								</FormControl>
								<p className="text-muted-foreground text-xs">{labels?.privateKeyHelp ?? t("upstreamClientAuth.privateKeyHelp")}</p>
								<FormMessage />
							</FormItem>
						)}
					/>
					<FormField
						control={control}
						name={names.keyId}
						render={({ field }) => (
							<FormItem className="flex flex-col gap-2">
								<FormLabel>{t("upstreamClientAuth.keyIdOptional")}</FormLabel>
								<FormControl>
									<Input
										{...field}
										value={field.value ?? ""}
										disabled={disabled}
										placeholder={t("upstreamClientAuth.keyIdPlaceholder")}
										data-testid={`${testIdPrefix}-key-id-input`}
									/>
								</FormControl>
								<FormMessage />
							</FormItem>
						)}
					/>
					<FormField
						control={control}
						name={names.alg}
						render={({ field }) => (
							<FormItem className="flex flex-col gap-2">
								<FormLabel>{t("upstreamClientAuth.signingAlgorithm")}</FormLabel>
								<Select
									value={field.value || (autoAlgorithm ? AUTO : "RS256")}
									onValueChange={(v) => field.onChange(v === AUTO ? "" : v)}
									disabled={disabled}
								>
									<FormControl>
										<SelectTrigger className="w-full" data-testid={`${testIdPrefix}-signing-algorithm-select`}>
											<SelectValue />
										</SelectTrigger>
									</FormControl>
									<SelectContent>
										{autoAlgorithm && <SelectItem value={AUTO}>{t("upstreamClientAuth.algorithmFromKey")}</SelectItem>}
										{OAuthSigningAlgorithms.map((alg) => (
											<SelectItem key={alg} value={alg}>
												{alg}
											</SelectItem>
										))}
									</SelectContent>
								</Select>
								<FormMessage />
							</FormItem>
						)}
					/>
					<FormField
						control={control}
						name={names.audience}
						render={({ field }) => (
							<FormItem className="flex flex-col gap-2">
								<FormLabel>{t("upstreamClientAuth.assertionAudience")}</FormLabel>
								<FormControl>
									<Input
										{...field}
										value={field.value ?? ""}
										disabled={disabled}
										placeholder={t("upstreamClientAuth.assertionAudiencePlaceholder")}
										data-testid={`${testIdPrefix}-assertion-audience-input`}
									/>
								</FormControl>
								<p className="text-muted-foreground text-xs">{t("upstreamClientAuth.assertionAudienceHelp")}</p>
								<FormMessage />
							</FormItem>
						)}
					/>
				</>
			)}
		</>
	);
}