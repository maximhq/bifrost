import type { ComponentProps } from "react";
import { useTranslation } from "react-i18next";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import type { MCPLastUserCredential } from "@/lib/types/mcp";

// id and aria-* come from FormControl so FormLabel targets the trigger.
interface LastUserCredentialSelectProps extends Pick<ComponentProps<typeof SelectTrigger>, "id" | "aria-describedby" | "aria-invalid"> {
	value: MCPLastUserCredential | undefined;
	onChange: (value: MCPLastUserCredential) => void;
	globalOn: boolean; // the global setting "inherit" follows
	disabled?: boolean;
	"data-testid": string;
}

/** Picks whether one MCP server refreshes its tool list with the last signed-in user's credential: the global setting, on, or off. */
export function LastUserCredentialSelect({
	value,
	onChange,
	globalOn,
	disabled,
	"data-testid": testId,
	...triggerProps
}: LastUserCredentialSelectProps) {
	const { t } = useTranslation("mcp");
	const options = [
		{
			value: "inherit",
			label: t("registry.form.lastUserCredentialInherit", { value: globalOn ? t("registry.view.on") : t("registry.view.off") }),
		},
		{ value: "enabled", label: t("common.enabled") },
		{ value: "disabled", label: t("common.disabled") },
	] as const satisfies ReadonlyArray<{ value: MCPLastUserCredential; label: string }>;
	return (
		<Select value={value ?? "inherit"} onValueChange={(v) => onChange(v as MCPLastUserCredential)} disabled={disabled}>
			<SelectTrigger {...triggerProps} className="w-56 shrink-0" data-testid={testId}>
				<SelectValue />
			</SelectTrigger>
			<SelectContent>
				{options.map((option) => (
					<SelectItem key={option.value} value={option.value} data-testid={`mcp-client-last-user-credential-${option.value}`}>
						{option.label}
					</SelectItem>
				))}
			</SelectContent>
		</Select>
	);
}