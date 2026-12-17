import { CodeEditor } from "@/components/ui/codeEditor";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { usePromptContext } from "../context";
import { outputType, schemaDraft, validateSchema, withOutputFormat, type OutputType } from "../utils/structuredOutput";

export function OutputFormat() {
	const { t } = useTranslation("config");
	const { modelParams, setModelParams } = usePromptContext();
	const type = outputType(modelParams);
	return (
		<div className="flex min-w-0 flex-col gap-2">
			<Label htmlFor="output-format" className="text-muted-foreground text-xs font-medium uppercase">
				{t("promptRepo.structuredOutput.label")}
			</Label>
			<Select value={type} onValueChange={(value: OutputType) => setModelParams((prev) => withOutputFormat(prev, value))}>
				<SelectTrigger id="output-format" data-testid="settings-output-format" className="w-full">
					<SelectValue />
				</SelectTrigger>
				<SelectContent>
					{(["text", "json_object", "json_schema"] as const).map((option) => (
						<SelectItem key={option} data-testid={`output-format-${option}`} value={option}>
							{t(`promptRepo.structuredOutput.${option}`)}
						</SelectItem>
					))}
				</SelectContent>
			</Select>
			{type === "json_schema" && <SchemaEditor />}
		</div>
	);
}

function SchemaEditor() {
	const { t } = useTranslation("config");
	const { modelParams, setModelParams } = usePromptContext();
	// Keep invalid edits and whitespace local until another format is loaded.
	const [local, setLocal] = useState(() => ({ source: modelParams.response_format, draft: schemaDraft(modelParams) }));
	const draft = local.source === modelParams.response_format ? local.draft : schemaDraft(modelParams);
	const { invalidName, error } = validateSchema(draft);
	function update(change: Partial<typeof draft>) {
		const next = { ...draft, ...change };
		const params = withOutputFormat(modelParams, "json_schema", next);
		setLocal({ source: params.response_format, draft: next });
		setModelParams(params);
	}
	return (
		<>
			<Label htmlFor="schema-name">{t("promptRepo.name")}</Label>
			<Input
				id="schema-name"
				data-testid="schema-name"
				required
				aria-invalid={invalidName}
				value={draft.name}
				onChange={(e) => update({ name: e.target.value })}
			/>
			{invalidName && (
				<p role="alert" className="text-destructive text-xs">
					{t("promptRepo.structuredOutput.invalidName")}
				</p>
			)}
			<Label htmlFor="schema-description">{t("promptRepo.descriptionOptional")}</Label>
			<Input
				id="schema-description"
				data-testid="schema-description"
				value={draft.description}
				onChange={(e) => update({ description: e.target.value })}
			/>
			<div data-testid="schema-editor" role="group" aria-label={t("promptRepo.structuredOutput.json_schema")}>
				<CodeEditor
					lang="json"
					wrap
					height={200}
					className="w-full rounded-md border py-1"
					code={draft.schema}
					onChange={(schema) => update({ schema })}
					options={{ scrollBeyondLastLine: false, lineNumbers: "off" }}
				/>
			</div>
			{error && (
				<p role="alert" className="text-destructive text-xs">
					{t(`promptRepo.structuredOutput.${error}`)}
				</p>
			)}
			<div className="flex items-center justify-between">
				<Label htmlFor="schema-strict">{t("promptRepo.structuredOutput.strict")}</Label>
				<Switch id="schema-strict" data-testid="schema-strict" checked={draft.strict} onCheckedChange={(strict) => update({ strict })} />
			</div>
		</>
	);
}