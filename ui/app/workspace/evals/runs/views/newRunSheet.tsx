import { Button } from "@/components/ui/button";
import { DatasetSelector } from "@/components/entitySelectors/datasetSelector";
import { EvaluatorSelector } from "@/components/entitySelectors/evaluatorSelector";
import { ComboboxSelect } from "@/components/ui/combobox";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { ModelSelector } from "@/components/ui/modelSelector";
import { ProviderSelector } from "@/components/ui/providerSelector";
import { Sheet, SheetContent, SheetDescription, SheetFooter, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Textarea } from "@/components/ui/textarea";
import { useToast } from "@/hooks/use-toast";
import { useDebouncedValue } from "@/hooks/useDebounce";
import {
	getErrorMessage,
	useCreateEvalRunMutation,
	useGetEvalDatasetQuery,
	useGetEvalDatasetVersionsQuery,
	useGetEvalKeysQuery,
	useGetPromptsQuery,
	useGetVersionsQuery,
	useValidateEvalRunMutation,
} from "@/lib/store";
import { baseApi } from "@/lib/store/apis/baseApi";
import { RUN_TARGET_TYPES, type Run, type RunInput, type RunTargetType } from "@/lib/types/evalRuns";
import { cn } from "@/lib/utils";
import { Link } from "@tanstack/react-router";
import { Database, FileText, Globe, Sparkles, type LucideIcon } from "lucide-react";
import { useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { useDispatch } from "react-redux";
import { SectionCard } from "../../evaluators/views/evaluatorConfigFields";
import { canStartRun, type CheckedRun } from "./runUtils";

const CURRENT = "0";
const ALL_ROWS = "__all__";
const METHOD_OPTIONS = ["POST", "GET", "PUT"].map((method) => ({ value: method, label: method }));
const TARGET_ICONS: Record<RunTargetType, LucideIcon> = { prompt: FileText, model: Sparkles, http: Globe, dataset: Database };

interface NewRunSheetProps {
	open: boolean;
	onOpenChange: (open: boolean) => void;
	onCreated: (run: Run) => void;
	// Start with this dataset picked, when the sheet is opened from a dataset.
	datasetId?: string;
}

// NewRunSheet starts a test run: what to test, the dataset to test it on, and the
// evaluators to score it with. It checks the settings with the server as they change
// and lists what would stop the run, so "Start run" is only offered when it can start.
export function NewRunSheet({ open, onOpenChange, onCreated, datasetId: initialDataset }: NewRunSheetProps) {
	const { t } = useTranslation("config");
	const { t: tCommon } = useTranslation("common");
	const { toast } = useToast();

	const [name, setName] = useState("");
	const [targetType, setTargetType] = useState<RunTargetType>("prompt");
	const [promptId, setPromptId] = useState("");
	const [promptVersion, setPromptVersion] = useState(CURRENT);
	const [provider, setProvider] = useState("");
	const [model, setModel] = useState("");
	const [system, setSystem] = useState("");
	const [method, setMethod] = useState("POST");
	const [url, setUrl] = useState("");
	const [payload, setPayload] = useState('{"input": "{{input}}"}');
	const [outputPath, setOutputPath] = useState("");
	const [headerName, setHeaderName] = useState("");
	const [headerValue, setHeaderValue] = useState("");
	const [datasetId, setDatasetId] = useState("");
	const [datasetVersion, setDatasetVersion] = useState(CURRENT);
	const [splitId, setSplitId] = useState(ALL_ROWS);
	const [evaluatorIds, setEvaluatorIds] = useState<string[]>([]);
	// The server's answer for the settings it was asked about, and a failure to get one.
	const [checked, setChecked] = useState<CheckedRun | null>(null);
	const [checkError, setCheckError] = useState<{ input: RunInput; message: string } | null>(null);
	const [checkAttempt, setCheckAttempt] = useState(0);
	const dispatch = useDispatch();

	const { data: promptsData, refetch: refetchPrompts } = useGetPromptsQuery(undefined, { skip: !open });
	const { data: versionsData } = useGetVersionsQuery(promptId, { skip: !open || !promptId });
	const { data: keysData } = useGetEvalKeysQuery(undefined, { skip: !open });
	const { data: datasetData } = useGetEvalDatasetQuery(datasetId, { skip: !open || !datasetId });
	const { data: datasetVersionsData } = useGetEvalDatasetVersionsQuery(datasetId, { skip: !open || !datasetId });
	const [validate] = useValidateEvalRunMutation();
	const [createRun, { isLoading: creating }] = useCreateEvalRunMutation();

	const providers = useMemo(() => [...new Set((keysData?.keys ?? []).map((key) => key.provider))].sort(), [keysData]);
	const promptOptions = (promptsData?.prompts ?? []).map((prompt) => ({ value: prompt.id, label: prompt.name }));
	const promptVersionOptions = [
		{ value: CURRENT, label: t("evals.runs.form.latest") },
		...(versionsData?.versions ?? []).map((version) => ({
			value: String(version.version_number),
			label: `v${version.version_number} · ${version.provider} / ${version.model}`,
		})),
	];
	const datasetVersionOptions = [
		{ value: CURRENT, label: t("evals.runs.form.currentVersion") },
		...(datasetVersionsData?.versions ?? []).map((version) => ({ value: String(version.number), label: `v${version.number}` })),
	];
	const splitOptions = [
		{ value: ALL_ROWS, label: t("evals.datasets.splits.all") },
		...(datasetData?.dataset.splits ?? []).map((split) => ({ value: split.id, label: split.name })),
	];

	// A prompt, dataset or evaluator made in another tab shows up on coming back.
	useEffect(() => {
		if (!open) return;
		const refresh = () => {
			void refetchPrompts();
			// The dataset and evaluator pickers read again the next time they open.
			dispatch(baseApi.util.invalidateTags(["EvalDatasets", "Evaluators"]));
		};
		window.addEventListener("focus", refresh);
		return () => window.removeEventListener("focus", refresh);
	}, [open, refetchPrompts, dispatch]);

	useEffect(() => {
		if (!open) return;
		setName("");
		setChecked(null);
		setCheckError(null);
		setEvaluatorIds([]);
		setDatasetId(initialDataset ?? "");
		setDatasetVersion(CURRENT);
		setSplitId(ALL_ROWS);
	}, [open, initialDataset]);
	useEffect(() => setPromptVersion(CURRENT), [promptId]);
	useEffect(() => {
		setDatasetVersion(CURRENT);
		setSplitId(ALL_ROWS);
	}, [datasetId]);

	const input: RunInput = useMemo(() => {
		const target: RunInput["target"] = { type: targetType };
		if (targetType === "prompt") {
			target.prompt_id = promptId;
			target.prompt_version = Number(promptVersion);
		}
		if (targetType === "model") {
			target.provider = provider;
			target.model = model.trim();
			if (system.trim()) target.system = system;
		}
		if (targetType === "http") {
			target.http = {
				method,
				url: url.trim(),
				payload: method === "GET" ? undefined : payload,
				output_mapping: { score: outputPath.trim() },
				headers: headerName.trim() ? [{ key: headerName.trim(), value: headerValue }] : undefined,
			};
		}
		return {
			name: name.trim(),
			target,
			dataset_id: datasetId,
			dataset_version: Number(datasetVersion),
			split_id: splitId === ALL_ROWS ? undefined : splitId,
			evaluators: evaluatorIds.map((id) => ({ id })),
		};
	}, [
		name,
		targetType,
		promptId,
		promptVersion,
		provider,
		model,
		system,
		method,
		url,
		payload,
		outputPath,
		headerName,
		headerValue,
		datasetId,
		datasetVersion,
		splitId,
		evaluatorIds,
	]);

	// The server says what would stop the run. It is asked once the form has settled.
	const settled = useDebouncedValue(input, 400);
	const ready = open && settled.dataset_id !== "" && settled.evaluators.length > 0;
	useEffect(() => {
		if (!ready) {
			setChecked(null);
			setCheckError(null);
			return;
		}
		let stale = false;
		setCheckError(null);
		validate(settled)
			.unwrap()
			.then((result) => !stale && setChecked({ input: settled, result }))
			.catch((error) => {
				if (stale) return;
				setChecked(null);
				setCheckError({ input: settled, message: getErrorMessage(error) });
			});
		return () => {
			stale = true;
		};
		// checkAttempt re-asks the server for the same settings after a failure.
	}, [ready, settled, validate, checkAttempt]);

	// The approval counts only for the settings it was made for, so editing the form during the
	// pause before the next check, or while it runs, turns "Start run" off until it answers.
	const startable = canStartRun(checked, input);
	const failure = checkError && checkError.input === input ? checkError.message : null;
	const check = checked?.result;

	const submit = async () => {
		try {
			const created = await createRun(input).unwrap();
			toast({ title: t("evals.runs.form.started", { name: created.run.name }) });
			onOpenChange(false);
			onCreated(created.run);
		} catch (error) {
			toast({ title: tCommon("error"), description: getErrorMessage(error), variant: "destructive" });
		}
	};

	const field = "flex flex-col gap-2";
	// A link beside a label, to make the thing the field picks. It opens in a new tab,
	// so what is already filled in here is kept.
	const createLink = "text-primary text-xs hover:underline";
	return (
		<Sheet open={open} onOpenChange={onOpenChange}>
			<SheetContent className="p-0 pt-4 sm:max-w-2xl" data-testid="run-form-sheet">
				<SheetHeader className="flex flex-col items-start px-0 py-4" headerClassName="mb-0 sticky -top-4 bg-card z-10 px-4 md:px-8">
					<SheetTitle>{t("evals.runs.form.title")}</SheetTitle>
					<SheetDescription>{t("evals.runs.form.description")}</SheetDescription>
				</SheetHeader>
				{/* The sheet itself scrolls. A second scroller here would let hidden, absolutely placed
				    elements spill past it and leave blank space below the footer. */}
				<div className="@container relative flex flex-1 flex-col gap-4 px-4 py-4 md:px-8">
					<div className={field}>
						<Label htmlFor="run-name">{t("evals.datasets.form.name")}</Label>
						<Input id="run-name" value={name} onChange={(event) => setName(event.target.value)} data-testid="run-form-name-input" />
					</div>

					<SectionCard title={t("evals.runs.form.sections.target")} hint={t(`evals.runs.targetHints.${targetType}`)}>
						<fieldset className="bg-muted grid grid-cols-2 gap-1 rounded-sm p-1 @md:grid-cols-4">
							<legend className="sr-only">{t("evals.runs.form.target")}</legend>
							{RUN_TARGET_TYPES.map((type) => {
								const Icon = TARGET_ICONS[type];
								return (
									<label
										key={type}
										className={cn(
											"group relative flex h-8 cursor-pointer items-center justify-center gap-2 rounded-sm text-sm",
											targetType === type ? "bg-card font-medium shadow-sm" : "text-muted-foreground hover:text-foreground",
										)}
									>
										<input
											type="radio"
											name="run-target"
											className="absolute inset-0 cursor-pointer appearance-none opacity-0"
											checked={targetType === type}
											onChange={() => setTargetType(type)}
											data-testid={`run-form-target-${type}`}
										/>
										<Icon className="h-4 w-4 shrink-0" />
										<span className="truncate group-has-[:focus-visible]:underline">{t(`evals.runs.targets.${type}`)}</span>
									</label>
								);
							})}
						</fieldset>

						<div className="flex flex-col gap-4" data-testid="run-form-target-settings">
							{targetType === "prompt" && (
								<div className="grid grid-cols-1 gap-4 @md:grid-cols-2">
									<div className={field}>
										<div className="flex h-4 items-center justify-between gap-2">
											<Label htmlFor="run-prompt">{t("evals.runs.form.prompt")}</Label>
											<Link to="/workspace/prompt-repo" target="_blank" className={createLink} data-testid="run-form-create-prompt-link">
												{t("promptRepo.createPrompt")}
											</Link>
										</div>
										<ComboboxSelect
											id="run-prompt"
											options={promptOptions}
											value={promptId}
											onValueChange={(next) => setPromptId(next ?? "")}
											placeholder={t("evals.runs.form.pickPrompt")}
											hideClear
											noPortal
											className="h-9"
											data-testid="run-form-prompt-select"
										/>
									</div>
									<div className={field}>
										<Label htmlFor="run-prompt-version" className="h-4">
											{t("evals.runs.form.version")}
										</Label>
										<ComboboxSelect
											id="run-prompt-version"
											options={promptVersionOptions}
											value={promptVersion}
											onValueChange={(next) => setPromptVersion(next ?? "")}
											disabled={!promptId}
											hideClear
											noPortal
											className="h-9"
											data-testid="run-form-prompt-version-select"
										/>
									</div>
								</div>
							)}

							{targetType === "model" && (
								<>
									<div className="grid grid-cols-1 gap-4 @md:grid-cols-2">
										<div className={field}>
											<Label id="run-provider-label">{t("evals.runs.form.provider")}</Label>
											{/* Only providers with an eval key are offered: a run's model calls use no other key. */}
											<ProviderSelector
												source="configured"
												filter={(candidate) => providers.includes(candidate.name)}
												value={provider}
												onChange={(next: string) => {
													if (next !== provider) setModel("");
													setProvider(next);
												}}
												placeholder={t("evals.runs.form.pickProvider")}
												noPortal
												ariaLabelledBy="run-provider-label"
												data-testid="run-form-provider-select"
											/>
										</div>
										<div className={field}>
											<Label id="run-model-label">{t("evals.runs.form.model")}</Label>
											<ModelSelector
												provider={provider || undefined}
												value={model}
												onChange={setModel}
												disabled={!provider}
												allowCustomModel
												ariaLabelledBy="run-model-label"
												data-testid="run-form-model-select"
											/>
										</div>
									</div>
									<div className={field}>
										<Label htmlFor="run-system">{t("evals.runs.form.system")}</Label>
										<Textarea
											id="run-system"
											rows={2}
											value={system}
											onChange={(event) => setSystem(event.target.value)}
											data-testid="run-form-system-input"
										/>
									</div>
								</>
							)}

							{targetType === "http" && (
								<>
									<div className="grid grid-cols-[7rem_1fr] gap-4">
										<div className={field}>
											<Label htmlFor="run-method">{t("evals.runs.form.method")}</Label>
											<ComboboxSelect
												id="run-method"
												options={METHOD_OPTIONS}
												value={method}
												onValueChange={(next) => setMethod(next ?? "")}
												hideClear
												noPortal
												className="h-9"
												data-testid="run-form-method-select"
											/>
										</div>
										<div className={field}>
											<Label htmlFor="run-url">{t("evals.runs.form.url")}</Label>
											<Input
												id="run-url"
												value={url}
												placeholder="https://"
												onChange={(event) => setUrl(event.target.value)}
												data-testid="run-form-url-input"
											/>
										</div>
									</div>
									{method !== "GET" && (
										<div className={field}>
											<Label htmlFor="run-payload">{t("evals.runs.form.body")}</Label>
											<Textarea
												id="run-payload"
												rows={3}
												value={payload}
												onChange={(event) => setPayload(event.target.value)}
												data-testid="run-form-payload-input"
											/>
										</div>
									)}
									<div className="grid grid-cols-1 gap-4 @md:grid-cols-2">
										<div className={cn(field, "@md:col-span-2")}>
											<Label htmlFor="run-output-path">{t("evals.runs.form.outputPath")}</Label>
											<Input
												id="run-output-path"
												value={outputPath}
												placeholder="choices.0.message.content"
												onChange={(event) => setOutputPath(event.target.value)}
												data-testid="run-form-output-path-input"
											/>
										</div>
										<div className={field}>
											<Label htmlFor="run-header-name">{t("evals.runs.form.headerName")}</Label>
											<Input
												id="run-header-name"
												value={headerName}
												onChange={(event) => setHeaderName(event.target.value)}
												data-testid="run-form-header-name-input"
											/>
										</div>
										<div className={field}>
											<Label htmlFor="run-header-value">{t("evals.runs.form.headerValue")}</Label>
											<Input
												id="run-header-value"
												type="password"
												autoComplete="off"
												value={headerValue}
												onChange={(event) => setHeaderValue(event.target.value)}
												data-testid="run-form-header-value-input"
											/>
										</div>
									</div>
								</>
							)}
							<p className="text-muted-foreground text-xs">{t(`evals.runs.targetNotes.${targetType}`)}</p>
						</div>
					</SectionCard>

					<SectionCard title={t("evals.runs.form.sections.data")}>
						<div className="grid grid-cols-1 gap-4 @md:grid-cols-[2fr_1fr_1fr]">
							<div className={field}>
								<div className="flex h-4 items-center justify-between gap-2">
									<Label htmlFor="run-dataset">{t("evals.runs.list.columns.dataset")}</Label>
									<Link to="/workspace/evals/datasets" target="_blank" className={createLink} data-testid="run-form-create-dataset-link">
										{t("evals.datasets.form.create")}
									</Link>
								</div>
								<div data-testid="run-form-dataset-select">
									<DatasetSelector
										id="run-dataset"
										value={datasetId}
										onChange={setDatasetId}
										placeholder={t("evals.datasets.addTo.pickDataset")}
										triggerClassName="h-9"
									/>
								</div>
							</div>
							<div className={field}>
								<Label htmlFor="run-dataset-version" className="h-4">
									{t("evals.runs.form.version")}
								</Label>
								<ComboboxSelect
									id="run-dataset-version"
									options={datasetVersionOptions}
									value={datasetVersion}
									onValueChange={(next) => setDatasetVersion(next ?? "")}
									disabled={!datasetId}
									hideClear
									noPortal
									className="h-9"
									data-testid="run-form-dataset-version-select"
								/>
							</div>
							<div className={field}>
								<Label htmlFor="run-split" className="h-4">
									{t("evals.datasets.addTo.split")}
								</Label>
								<ComboboxSelect
									id="run-split"
									options={splitOptions}
									value={splitId}
									onValueChange={(next) => setSplitId(next ?? "")}
									disabled={!datasetId}
									hideClear
									noPortal
									className="h-9"
									data-testid="run-form-split-select"
								/>
							</div>
						</div>
					</SectionCard>

					<SectionCard title={t("evals.runs.form.sections.scoring")}>
						<div className={field}>
							<div className="flex h-4 items-center justify-between gap-2">
								<Label htmlFor="run-evaluators">{t("evals.runs.form.evaluators")}</Label>
								<Link to="/workspace/evals/evaluators" target="_blank" className={createLink} data-testid="run-form-create-evaluator-link">
									{t("evals.editor.create")}
								</Link>
							</div>
							<EvaluatorSelector
								multiple
								id="run-evaluators"
								data-testid="run-form-evaluators-select"
								value={evaluatorIds}
								onChange={setEvaluatorIds}
								placeholder={t("evals.runs.form.pickEvaluators")}
								triggerClassName="!min-h-9"
							/>
						</div>
					</SectionCard>
				</div>
				<SheetFooter className="bg-card sticky bottom-0 gap-3 border-t px-4 py-4 md:px-8">
					{failure !== null && (
						<div
							className="bg-muted/40 flex flex-wrap items-center justify-between gap-2 rounded-sm border px-3 py-2 text-xs"
							role="alert"
							data-testid="run-form-check-error"
						>
							<span className="text-destructive">{t("evals.runs.form.checkFailed", { message: failure })}</span>
							<Button
								variant="outline"
								size="sm"
								onClick={() => setCheckAttempt((attempt) => attempt + 1)}
								data-testid="run-form-check-retry-btn"
							>
								{tCommon("retry")}
							</Button>
						</div>
					)}
					{check && !check.valid && (
						<div
							className="bg-muted/40 max-h-32 overflow-y-auto rounded-sm border px-3 py-2 text-xs"
							role="alert"
							data-testid="run-form-problems"
						>
							<p className="text-destructive font-medium">{t("evals.runs.form.problems", { count: check.problems.length })}</p>
							<ul className="mt-1 list-disc pl-4">
								{check.problems.map((problem) => (
									<li key={problem}>{problem}</li>
								))}
							</ul>
							{check.variables.length > 0 && (
								<p className="text-muted-foreground mt-1">{t("evals.runs.form.provides", { variables: check.variables.join(", ") })}</p>
							)}
						</div>
					)}
					<div className="flex flex-wrap items-center justify-between gap-2">
						<span className="text-muted-foreground text-xs">{ready ? t("evals.runs.form.keysNote") : t("evals.runs.form.needs")}</span>
						<span className="flex gap-2">
							<Button variant="outline" onClick={() => onOpenChange(false)} data-testid="run-form-cancel-btn">
								{tCommon("cancel")}
							</Button>
							<Button onClick={() => void submit()} disabled={!startable || creating} data-testid="run-form-submit-btn">
								{t("evals.runs.form.start")}
							</Button>
						</span>
					</div>
				</SheetFooter>
			</SheetContent>
		</Sheet>
	);
}