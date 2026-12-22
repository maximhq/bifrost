import { Label } from "@/components/ui/label";
import { SecretVarInput } from "@/components/ui/secretVarInput";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { AWS_SIGV4_SERVICES } from "@/lib/constants/awsSigV4";
import type { AWSSigV4Config, AWSSigV4Service } from "@/lib/types/awsSigV4";
import { isSecretVarSet, type SecretVar } from "@/lib/types/schemas";
import type { ParseKeys } from "i18next";
import { useId } from "react";
import { useTranslation } from "react-i18next";

const setOrUndefined = (v?: SecretVar) => (isSecretVarSet(v) ? v : undefined);

/**
 * awsSigV4Payload returns the aws_sigv4 block to send. The external ID and
 * session name only apply to an assumed role, so they are dropped without one.
 * The backend replaces the block whole, so it is always sent in full.
 */
export function awsSigV4Payload(cfg?: Partial<AWSSigV4Config>): AWSSigV4Config {
	const roleArn = setOrUndefined(cfg?.role_arn);
	return {
		region: cfg?.region ?? { value: "", ref: "" },
		service: cfg?.service || AWS_SIGV4_SERVICES[0],
		role_arn: roleArn,
		external_id: roleArn ? setOrUndefined(cfg?.external_id) : undefined,
		session_name: roleArn ? setOrUndefined(cfg?.session_name) : undefined,
	};
}

type SecretField = "region" | "role_arn" | "external_id" | "session_name";

const SECRET_FIELDS: Record<
	SecretField,
	{ labelKey: ParseKeys<"mcp">; placeholderKey: ParseKeys<"mcp">; helpKey?: ParseKeys<"mcp">; testId: string }
> = {
	region: { labelKey: "registry.awsSigV4.region", placeholderKey: "registry.awsSigV4.regionPlaceholder", testId: "region-input" },
	role_arn: {
		labelKey: "registry.awsSigV4.roleArn",
		placeholderKey: "registry.awsSigV4.roleArnPlaceholder",
		helpKey: "registry.awsSigV4.roleArnHelp",
		testId: "role-arn-input",
	},
	external_id: {
		labelKey: "registry.awsSigV4.externalId",
		placeholderKey: "registry.awsSigV4.externalIdPlaceholder",
		testId: "external-id-input",
	},
	session_name: {
		labelKey: "registry.awsSigV4.sessionName",
		placeholderKey: "registry.awsSigV4.sessionNamePlaceholder",
		testId: "session-name-input",
	},
};

interface AWSSigV4FieldsProps {
	value: Partial<AWSSigV4Config>;
	onChange: (next: Partial<AWSSigV4Config>) => void;
	errors?: Partial<Record<keyof AWSSigV4Config, string>>;
	disabled?: boolean;
	// Signing names to offer, with the help text that explains them.
	services?: readonly AWSSigV4Service[];
	serviceHelp: string;
	// Set where a page shows the fields more than once.
	testIdPrefix?: string;
}

/** Region, signing service and optional role of an upstream that uses aws_sigv4. */
export function AWSSigV4Fields({
	value,
	onChange,
	errors = {},
	disabled,
	services = AWS_SIGV4_SERVICES,
	serviceHelp,
	testIdPrefix = "aws-sigv4",
}: AWSSigV4FieldsProps) {
	const { t } = useTranslation("mcp");
	const id = useId();
	const service = value.service || AWS_SIGV4_SERVICES[0];

	const changeSecret = (field: SecretField, next: SecretVar) => {
		const updated = { ...value, [field]: next };
		if (field === "role_arn" && !isSecretVarSet(next)) {
			// Both belong to the role; hidden values left behind would fail validation.
			// Cleared to an empty value, not undefined, which a form would replace with the stored default.
			if (isSecretVarSet(value.external_id)) updated.external_id = { value: "", ref: "" };
			if (isSecretVarSet(value.session_name)) updated.session_name = { value: "", ref: "" };
		}
		onChange(updated);
	};

	const secretField = (field: SecretField, required = false) => {
		const { labelKey, placeholderKey, helpKey, testId } = SECRET_FIELDS[field];
		const inputId = `${id}-${field}`;
		const error = errors[field];
		return (
			<div className="flex flex-col gap-2">
				<Label htmlFor={inputId} data-error={!!error} className="data-[error=true]:text-destructive">
					{t(labelKey)} {required && <span className="text-destructive">*</span>}
				</Label>
				<SecretVarInput
					id={inputId}
					data-testid={`${testIdPrefix}-${testId}`}
					hideValueWhenEnv
					aria-required={required}
					aria-invalid={!!error}
					aria-describedby={error ? `${inputId}-error` : undefined}
					placeholder={t(placeholderKey)}
					disabled={disabled}
					value={value[field]}
					onChange={(next) => changeSecret(field, next)}
				/>
				{helpKey && <p className="text-muted-foreground text-xs">{t(helpKey)}</p>}
				{error && (
					<p id={`${inputId}-error`} className="text-destructive text-sm">
						{error}
					</p>
				)}
			</div>
		);
	};

	return (
		<>
			{secretField("region", true)}
			<div className="flex flex-col gap-2">
				<Label htmlFor={`${id}-service`}>{t("registry.awsSigV4.service")}</Label>
				<Select value={service} onValueChange={(next: AWSSigV4Service) => onChange({ ...value, service: next })} disabled={disabled}>
					<SelectTrigger
						id={`${id}-service`}
						className="w-full"
						data-testid={`${testIdPrefix}-service-select`}
						aria-invalid={!!errors.service}
						aria-describedby={errors.service ? `${id}-service-error` : undefined}
					>
						<SelectValue />
					</SelectTrigger>
					<SelectContent>
						{/* A stored service outside the offered list stays selectable. */}
						{AWS_SIGV4_SERVICES.filter((name) => services.includes(name) || name === service).map((name) => (
							<SelectItem key={name} value={name} data-testid={`${testIdPrefix}-service-${name}`}>
								{name}
							</SelectItem>
						))}
					</SelectContent>
				</Select>
				<p className="text-muted-foreground text-xs">{serviceHelp}</p>
				{errors.service && (
					<p id={`${id}-service-error`} className="text-destructive text-sm">
						{errors.service}
					</p>
				)}
			</div>
			{secretField("role_arn")}
			{isSecretVarSet(value.role_arn) && (
				<>
					{secretField("external_id")}
					{secretField("session_name")}
				</>
			)}
		</>
	);
}