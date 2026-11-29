import { Input } from "@/components/ui/input";
import type { MCPCodeModeLimits } from "@/lib/types/config";
import { useTranslation } from "react-i18next";
import { CODE_MODE_LIMIT_FIELDS, parseCodeModeLimitInput } from "./codeModeLimits.utils";

interface CodeModeLimitsSectionProps<T extends Partial<Record<keyof MCPCodeModeLimits, number>>> {
	value: T | undefined;
	onChange: (value: T) => void;
	disabled?: boolean;
	fields?: typeof CODE_MODE_LIMIT_FIELDS; // which limits to show; defaults to every code mode limit
	idPrefix?: string; // prefix of each input's id and data-testid
	title?: string;
	description?: string;
	testId?: string;
}

// Inputs are controlled by the numeric limits: an empty input is 0, which the
// server treats as the default, so the placeholder shows that default.
export function CodeModeLimitsSection<T extends Partial<Record<keyof MCPCodeModeLimits, number>>>({
	value,
	onChange,
	disabled,
	fields = CODE_MODE_LIMIT_FIELDS,
	idPrefix = "mcp-code-mode",
	title,
	description,
	testId = "mcp-code-mode-limits",
}: CodeModeLimitsSectionProps<T>) {
	const { t } = useTranslation("config");
	return (
		<div className="space-y-4 border-t pt-6" data-testid={testId}>
			<div className="space-y-0.5">
				<p className="text-sm font-medium">{title ?? t("mcpSettings.codeModeLimitsTitle")}</p>
				<p className="text-muted-foreground text-sm">{description ?? t("mcpSettings.codeModeLimitsDescription")}</p>
			</div>
			<div className="grid gap-4 sm:grid-cols-2">
				{fields.map((field) => {
					const id = `${idPrefix}-${field.key.replaceAll("_", "-")}`;
					const current = value?.[field.key];
					return (
						<div key={field.key} className="space-y-1">
							<label htmlFor={id} className="text-sm font-medium">
								{field.label}
							</label>
							<p className="text-muted-foreground text-xs">{field.description}</p>
							<Input
								id={id}
								data-testid={`${id}-input`}
								type="number"
								min="0"
								className="w-40"
								placeholder={field.defaultValue.toString()}
								value={current ? current.toString() : ""}
								onChange={(e) => {
									const parsed = parseCodeModeLimitInput(e.target.value);
									if (parsed !== undefined) {
										onChange({ ...value, [field.key]: parsed } as T);
									}
								}}
								disabled={disabled}
							/>
						</div>
					);
				})}
			</div>
		</div>
	);
}