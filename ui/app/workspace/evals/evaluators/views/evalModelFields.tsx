import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { ModelSelector } from "@/components/ui/modelSelector";
import { ProviderSelector } from "@/components/ui/providerSelector";
import { useGetEvalKeysQuery } from "@/lib/store";
import type { EvalKey } from "@/lib/types/evals";
import { Link } from "@tanstack/react-router";
import { KeyRound, TriangleAlert } from "lucide-react";
import { useTranslation } from "react-i18next";
import { evalKeyFor } from "./evaluatorUtils";

interface EvalModelFieldsProps {
	// "judge" grades with a chat model, "embedding" embeds the texts it compares.
	kind: "judge" | "embedding";
	provider: string;
	model: string;
	onChange: (next: { provider: string; model: string }) => void;
	evalKeys: EvalKey[];
	// False until the eval keys have loaded, so no warning shows on a guess.
	evalKeysKnown: boolean;
	disabled?: boolean;
	// Renders the dropdowns in place, for use inside a sheet.
	noPortal?: boolean;
	testIdPrefix: string;
}

/**
 * Provider and model for an evaluator that calls a model, with a line that says which
 * key the calls run on. Evaluations only ever use keys marked for them.
 */
export function EvalModelFields({
	kind,
	provider,
	model,
	onChange,
	evalKeys,
	evalKeysKnown,
	disabled,
	noPortal,
	testIdPrefix,
}: EvalModelFieldsProps) {
	const { t } = useTranslation("config");
	const { t: tCommon } = useTranslation("common");
	// The same request the callers read the keys from: a failure that left no keys is shown here,
	// with a retry, instead of a model picker that is only disabled.
	const { isError: evalKeysFailed, refetch: refetchEvalKeys } = useGetEvalKeysQuery(undefined);
	const key = evalKeyFor(evalKeys, provider);
	// Evaluations run only on eval keys, so the model list is what those keys serve.
	const providerKeyIds = evalKeys.filter((evalKey) => evalKey.provider === provider).map((evalKey) => evalKey.key_id);
	const providerLabelId = `${testIdPrefix}-provider-label`;
	const modelLabelId = `${testIdPrefix}-model-label`;

	return (
		<div className="flex flex-col gap-2">
			<div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
				<div className="flex flex-col gap-1.5">
					<Label id={providerLabelId}>{t(kind === "judge" ? "evals.model.judgeProvider" : "evals.model.embeddingProvider")}</Label>
					<ProviderSelector
						source="configured"
						value={provider}
						onChange={(next: string) => onChange({ provider: next, model: next === provider ? model : "" })}
						disabled={disabled}
						noPortal={noPortal}
						ariaLabelledBy={providerLabelId}
						data-testid={`${testIdPrefix}-provider-select`}
					/>
				</div>
				<div className="flex flex-col gap-1.5">
					<Label id={modelLabelId}>{t(kind === "judge" ? "evals.model.judgeModel" : "evals.model.embeddingModel")}</Label>
					<ModelSelector
						provider={provider || undefined}
						keys={providerKeyIds}
						value={model}
						onChange={(next) => onChange({ provider, model: next })}
						// With no eval key for the provider (or none loaded yet) the catalog would not be
						// limited to eval keys, so there is nothing to pick from.
						disabled={disabled || !provider || providerKeyIds.length === 0}
						allowCustomModel
						ariaLabelledBy={modelLabelId}
						data-testid={`${testIdPrefix}-model-select`}
					/>
				</div>
			</div>
			{provider && key && (
				<p className="text-muted-foreground flex items-center gap-1.5 text-xs" data-testid={`${testIdPrefix}-eval-key-note`}>
					<KeyRound className="size-3 shrink-0" />
					{t("evals.model.runsOnKey", { provider, name: key.name, limit: key.concurrency })}
				</p>
			)}
			{provider && !key && evalKeysKnown && (
				<p
					className="flex flex-wrap items-center gap-1.5 text-xs text-amber-700 dark:text-amber-300"
					data-testid={`${testIdPrefix}-no-eval-key-note`}
				>
					<TriangleAlert className="size-3 shrink-0" />
					{t("evals.model.noEvalKey", { provider })}
					<Link to="/workspace/providers" search={{ provider }} className="underline underline-offset-2">
						{t("evals.list.markKey")}
					</Link>
				</p>
			)}
			{evalKeysFailed && !evalKeysKnown && (
				<p
					className="text-destructive flex flex-wrap items-center gap-1.5 text-xs"
					role="alert"
					data-testid={`${testIdPrefix}-eval-keys-error`}
				>
					<TriangleAlert className="size-3 shrink-0" />
					{t("evals.model.evalKeysFailed")}
					<Button
						type="button"
						variant="outline"
						size="sm"
						className="h-6 px-2 text-xs"
						onClick={() => void refetchEvalKeys()}
						data-testid={`${testIdPrefix}-eval-keys-retry`}
					>
						{tCommon("retry")}
					</Button>
				</p>
			)}
			{!provider && !(evalKeysFailed && !evalKeysKnown) && <p className="text-muted-foreground text-xs">{t("evals.model.onlyEvalKeys")}</p>}
		</div>
	);
}