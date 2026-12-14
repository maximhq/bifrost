import { FormControl, FormField, FormItem, FormLabel, FormMessage } from "@/components/ui/form";
import { Input } from "@/components/ui/input";
import { SecretVarInput } from "@/components/ui/secretVarInput";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { MCPClient, MCPConnectionType } from "@/lib/types/mcp";
import { MCPClientUpdateSchema } from "@/lib/types/schemas";
import { parseArrayFromText } from "@/lib/utils/array";
import { useEffect, useState } from "react";
import { Control } from "react-hook-form";
import { useTranslation } from "react-i18next";

type EditableConnectionType = "http" | "sse" | "stdio";

// editableConnectionType is the connection type the edit sheet starts from: the stored one, or
// undefined for a client whose connection is not edited in the sheet (openapi, inprocess).
export function editableConnectionType(client: MCPClient): EditableConnectionType | undefined {
	const type = client.config.connection_type;
	return type === "http" || type === "sse" || type === "stdio" ? type : undefined;
}

interface MCPClientConnectionFieldsProps {
	control: Control<MCPClientUpdateSchema>;
	connectionType: MCPConnectionType | undefined;
}

// MCPClientConnectionFields edits where an existing client connects: its transport, and the URL or
// stdio command that goes with it. Saving a change reconnects the client and drops its tools.
export function MCPClientConnectionFields({ control, connectionType }: MCPClientConnectionFieldsProps) {
	const { t } = useTranslation("mcp");
	return (
		<div className="space-y-4" data-testid="mcp-client-sheet-connection-section">
			<FormField
				control={control}
				name="connection_type"
				render={({ field }) => (
					<FormItem className="flex flex-col gap-2">
						<FormLabel>{t("registry.columns.connectionType")}</FormLabel>
						<Select value={field.value} onValueChange={field.onChange}>
							<FormControl>
								<SelectTrigger className="w-full" data-testid="mcp-client-connection-type-select">
									<SelectValue placeholder={t("registry.form.selectConnectionType")} />
								</SelectTrigger>
							</FormControl>
							<SelectContent>
								<SelectItem value="http" data-testid="mcp-client-connection-type-http">
									{t("registry.form.httpStreamable")}
								</SelectItem>
								<SelectItem value="sse" data-testid="mcp-client-connection-type-sse">
									{t("registry.form.sseLabel")}
								</SelectItem>
								<SelectItem value="stdio" data-testid="mcp-client-connection-type-stdio">
									{t("registry.form.stdioLabel")}
								</SelectItem>
							</SelectContent>
						</Select>
						<p className="text-muted-foreground text-xs">{t("registry.sheet.connectionEditHelp")}</p>
						<FormMessage />
					</FormItem>
				)}
			/>
			{connectionType === "stdio" ? (
				<>
					<FormField
						control={control}
						name="stdio_config.command"
						render={({ field }) => (
							<FormItem className="flex flex-col gap-2">
								<FormLabel>{t("common.command")}</FormLabel>
								<FormControl>
									<Input
										{...field}
										value={field.value ?? ""}
										placeholder={t("registry.form.commandPlaceholder")}
										data-testid="mcp-client-stdio-command-input"
									/>
								</FormControl>
								<FormMessage />
							</FormItem>
						)}
					/>
					<FormField
						control={control}
						name="stdio_config.args"
						render={({ field }) => (
							<FormItem className="flex flex-col gap-2">
								<FormLabel>{t("registry.form.argsComma")}</FormLabel>
								<FormControl>
									<CommaListInput
										value={field.value}
										onChange={field.onChange}
										placeholder={t("registry.form.argsPlaceholder")}
										data-testid="mcp-client-stdio-args-input"
									/>
								</FormControl>
							</FormItem>
						)}
					/>
					<FormField
						control={control}
						name="stdio_config.envs"
						render={({ field }) => (
							<FormItem className="flex flex-col gap-2">
								<FormLabel>{t("registry.form.envVars")}</FormLabel>
								<FormControl>
									<CommaListInput
										value={field.value}
										onChange={field.onChange}
										placeholder={"API_KEY, REGION=us-east-1"}
										data-testid="mcp-client-stdio-envs-input"
									/>
								</FormControl>
							</FormItem>
						)}
					/>
				</>
			) : (
				<FormField
					control={control}
					name="connection_string"
					render={({ field }) => (
						<FormItem className="flex flex-col gap-2">
							<FormLabel>{t("registry.form.connectionUrl")}</FormLabel>
							<SecretVarInput
								value={field.value}
								onChange={field.onChange}
								placeholder={t("registry.form.connectionUrlPlaceholder")}
								data-testid="mcp-client-connection-url-input"
							/>
							<FormMessage />
						</FormItem>
					)}
				/>
			)}
		</div>
	);
}

interface CommaListInputProps {
	value: string[] | undefined;
	onChange: (value: string[]) => void;
	placeholder?: string;
	"data-testid"?: string;
}

// CommaListInput edits a list as comma-separated text. The text is kept as typed and parsed on
// blur, so a comma being typed is not dropped before the next item follows it.
function CommaListInput({ value, onChange, placeholder, "data-testid": testId }: CommaListInputProps) {
	const joined = (value ?? []).join(", ");
	const [text, setText] = useState(joined);
	useEffect(() => setText(joined), [joined]);
	return (
		<Input
			value={text}
			onChange={(e) => setText(e.target.value)}
			onBlur={() => onChange(parseArrayFromText(text))}
			placeholder={placeholder}
			data-testid={testId}
		/>
	);
}