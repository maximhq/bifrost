import { AWSSigV4Fields } from "@/components/awsSigV4Fields";
import { AWS_SIGV4_SERVICES } from "@/lib/constants/awsSigV4";
import type { AWSSigV4Config } from "@/lib/types/awsSigV4";
import { isSecretVarSet } from "@/lib/types/schemas";
import { type Control, useController, useFormContext } from "react-hook-form";
import { useTranslation } from "react-i18next";

/** awsSigV4FormValues seeds the edit sheet from a stored block. */
export function awsSigV4FormValues(cfg?: AWSSigV4Config): Partial<AWSSigV4Config> {
	return {
		region: cfg?.region,
		service: cfg?.service || AWS_SIGV4_SERVICES[0],
		role_arn: cfg?.role_arn,
		external_id: cfg?.external_id,
		session_name: cfg?.session_name,
	};
}

interface MCPAWSSigV4FieldsProps {
	// Shared by the create form and the edit sheet, whose form types differ but
	// both store the block under aws_sigv4.*.
	control: Control<any>;
	disabled?: boolean;
}

/** AWSSigV4Fields bound to the aws_sigv4.* fields of an MCP client form. */
export function MCPAWSSigV4Fields({ control, disabled }: MCPAWSSigV4FieldsProps) {
	const { t } = useTranslation("mcp");
	const { clearErrors } = useFormContext();
	const fields = {
		region: useController({ control, name: "aws_sigv4.region" }),
		service: useController({ control, name: "aws_sigv4.service" }),
		role_arn: useController({ control, name: "aws_sigv4.role_arn" }),
		external_id: useController({ control, name: "aws_sigv4.external_id" }),
		session_name: useController({ control, name: "aws_sigv4.session_name" }),
	};
	const names = Object.keys(fields) as (keyof typeof fields)[];
	const value: Partial<AWSSigV4Config> = Object.fromEntries(names.map((name) => [name, fields[name].field.value]));

	return (
		<AWSSigV4Fields
			value={value}
			onChange={(next) => {
				for (const name of names) {
					if (next[name] !== value[name]) fields[name].field.onChange(next[name]);
				}
				if (!isSecretVarSet(next.role_arn)) clearErrors(["aws_sigv4.external_id", "aws_sigv4.session_name"]);
			}}
			errors={Object.fromEntries(names.map((name) => [name, fields[name].fieldState.error?.message]))}
			disabled={disabled}
			serviceHelp={t("registry.awsSigV4.serviceHelp")}
		/>
	);
}