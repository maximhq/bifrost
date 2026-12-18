import FullPageLoader from "@/components/fullPageLoader";
import { LoadErrorView } from "@/components/loadErrorView";
import PageTitle from "@/components/pageTitle";
import { Button } from "@/components/ui/button";
import { Form } from "@/components/ui/form";
import { WizardLayout, type WizardStep } from "@/components/wizardLayout";
import { useCreateModelRouterMutation, useGetModelRouterDefaultsQuery } from "@/lib/store/apis/governanceApi";
import { ModelRouter, type ModelRouterMode } from "@/lib/types/modelRouters";
import { normalizeRuleGroupQuery } from "@/lib/utils/ruleGroupQuery";
import { validateRateLimitAndBudgetRules, validateRoutingRegexes } from "@/lib/utils/celConverterRouting";
import { getErrorMessage } from "@/lib/store";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { zodResolver } from "@hookform/resolvers/zod";
import { useBlocker } from "@tanstack/react-router";
import { ArrowLeft, ArrowRight, LoaderCircle } from "lucide-react";
import { useMemo, useState } from "react";
import { useForm } from "react-hook-form";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import {
	RouterConfigurationActions,
	RouterConfigurationEditor,
	RouterConfigurationRestoreButton,
	RouterConfigurationSheets,
} from "./routerConfigurationEditor";
import { modelRouterIdentitySchema, type ModelRouterIdentityFormSchema } from "@/lib/types/schemas";
import { RouterIdentityFields } from "./routerIdentityFields";
import { ClassifierChoice, ModeChoice } from "./sections";
import { useRouterConfigForm } from "./useRouterConfigForm";
import {
	type ConditionalRouterCondition,
	type ConditionalRouterForm,
	conditionalRouterForm,
	conditionalRouterRouting,
	conditionalRouterTargets,
	validateConditionalRouter,
} from "./conditionalRouter";
import { ConditionalRouterFields } from "./conditionalRouterForm";

// The steps each mode takes: a conditional router is set up in one form, a
// classifier router picks its classifier on the mode step, beside the mode,
// and then configures it.
const STEPS_BY_MODE = {
	conditional: ["general", "mode", "routing"],
	classifier: ["general", "mode", "configuration"],
} as const satisfies Record<ModelRouterMode, readonly string[]>;
type StepKey = (typeof STEPS_BY_MODE)[ModelRouterMode][number];

const NEW_CONDITION: ConditionalRouterCondition = { mode: "builder", celExpression: "", query: normalizeRuleGroupQuery(undefined) };

interface RouterWizardProps {
	onCancel: () => void;
	// Called with the new router's id once it is created.
	onCreated: (id: string) => void;
}

// RouterWizard creates a model router: its name, then its mode. A conditional
// router is set up in one form (condition, scope, priority, targets and their
// fallbacks) and created with all of it in one call. A classifier router picks its
// classifier and what it works from; its models and routing are set on its page
// once it exists. Nothing is saved until the last step, so leaving part-way
// leaves nothing behind.
export default function RouterWizard({ onCancel, onCreated }: RouterWizardProps) {
	const { t } = useTranslation("models", { keyPrefix: "routing.modelRouters" });
	const { t: tc } = useTranslation("common");
	const { t: tm } = useTranslation("models");
	const canCreate = useRbac(RbacResource.Routers, RbacOperation.Create);
	const { data: defaults, isLoading, error, refetch } = useGetModelRouterDefaultsQuery();
	const [createRouter] = useCreateModelRouterMutation();
	const [stepIndex, setStepIndex] = useState(0);
	const [mode, setMode] = useState<ModelRouterMode>("conditional");
	const [conditional, setConditional] = useState<ConditionalRouterForm>(() => conditionalRouterForm());
	const [condition, setCondition] = useState<ConditionalRouterCondition>(NEW_CONDITION);
	const [conditionalErrors, setConditionalErrors] = useState<ReturnType<typeof validateConditionalRouter>>({});
	const [celError, setCelError] = useState<string | null>(null);
	const [creatingConditional, setCreatingConditional] = useState(false);

	const identity = useForm<ModelRouterIdentityFormSchema>({
		resolver: zodResolver(modelRouterIdentitySchema),
		defaultValues: { name: "", description: "" },
	});
	const createDefaults = useMemo(
		() => (defaults ? { decision: defaults.decision_defaults, llmPrompt: defaults.llm_default_prompt } : undefined),
		[defaults],
	);
	const config = useRouterConfigForm({
		saved: defaults?.config,
		canUpdate: canCreate,
		createDefaults,
		save: async (payload) => {
			const { name, description } = identity.getValues();
			const created = await createRouter({ ...payload, name, description } as ModelRouter).unwrap();
			toast.success(t("created"), { position: "top-right" });
			onCreated(created.id);
			return created;
		},
	});

	const stepKeys: readonly StepKey[] = STEPS_BY_MODE[mode];
	const steps: WizardStep[] = stepKeys.map((key) => ({
		key,
		title: t(`wizard.${key}`),
		description: t(`wizard.${key}Description`),
	}));
	const stepKey = stepKeys[stepIndex];
	const lastStep = stepIndex === stepKeys.length - 1;

	// The configuration step opens on the phrases; a semantic classifier's
	// embedding model is set from the status card at its top.
	const next = async () => {
		if (stepKey === "general" && !(await identity.trigger())) return;
		setStepIndex(Math.min(stepKeys.length - 1, stepIndex + 1));
	};

	// createConditional creates a conditional router with its routing and its
	// targets, each with its fallbacks, in one call.
	const createConditional = async () => {
		// One create at a time: a classifier save still pending would make a second router.
		if (config.isSaving || creatingConditional) return;
		const checked = validateConditionalRouter(conditional, tm);
		setConditionalErrors(checked);
		setCelError(null);
		if (Object.keys(checked).length > 0) return;
		if (condition.mode === "builder") {
			const regexErrors = validateRoutingRegexes(condition.query);
			if (regexErrors.length > 0) return void toast.error(tm("routing.invalidRegex", { errors: regexErrors.join("\n") }));
			const ruleErrors = validateRateLimitAndBudgetRules(condition.query);
			if (ruleErrors.length > 0) return void toast.error(tm("routing.invalidRuleConfig", { errors: ruleErrors.join("\n") }));
		}
		const { name, description } = identity.getValues();
		setCreatingConditional(true);
		try {
			const created = await createRouter({
				name,
				description,
				mode: "conditional",
				routing: conditionalRouterRouting(conditional, condition),
				targets: conditionalRouterTargets(conditional, "", true),
			} as ModelRouter).unwrap();
			toast.success(t("created"), { position: "top-right" });
			onCreated(created.id);
		} catch (err) {
			const message = getErrorMessage(err);
			if (condition.mode === "cel" && /cel expression/i.test(message)) setCelError(message);
			else if (/priority/i.test(message)) setConditionalErrors({ priority: message });
			else toast.error(message);
		} finally {
			setCreatingConditional(false);
		}
	};
	const isSaving = config.isSaving || creatingConditional;

	const back = () => {
		if (stepIndex === 0) onCancel();
		else setStepIndex(stepIndex - 1);
	};

	// Keep the draft on one history entry. Back walks the wizard until the
	// first step, where the browser can return to the routers list normally.
	useBlocker({
		disabled: stepIndex === 0 && !isSaving,
		enableBeforeUnload: false,
		shouldBlockFn: ({ action }) => {
			if (action !== "BACK") return false;
			if (!isSaving) back();
			return true;
		},
	});

	const pageTitle = <PageTitle breadcrumbs={[{ label: t("title"), to: "/workspace/model-routers" }, { label: t("newRouter") }]} />;

	if (isLoading) {
		return (
			<>
				{pageTitle}
				<FullPageLoader />
			</>
		);
	}
	if (!defaults) {
		return (
			<>
				{pageTitle}
				<LoadErrorView
					entity="model router defaults"
					error={error}
					onRetry={() => void refetch()}
					testId="model-router-defaults-load-error"
				/>
			</>
		);
	}

	return (
		<div className="no-padding-parent flex h-full min-h-0 w-full flex-col p-4" data-testid="model-router-wizard">
			{pageTitle}
			<WizardLayout
				steps={steps}
				currentIndex={stepIndex}
				onSelect={(index: number) => {
					if (!isSaving) setStepIndex(index);
				}}
				testIdPrefix="model-router-wizard"
				actions={stepKey === "configuration" ? <RouterConfigurationActions config={config} /> : undefined}
				footer={
					<>
						<Button type="button" variant="ghost" onClick={back} disabled={isSaving} data-testid="model-router-wizard-back">
							<ArrowLeft className="h-4 w-4" />
							{stepIndex === 0 ? t("title") : tc("back")}
						</Button>
						<div className="flex items-center gap-2">
							{stepKey === "configuration" && <RouterConfigurationRestoreButton config={config} />}
							{lastStep ? (
								<Button
									type="button"
									onClick={() => void (mode === "conditional" ? createConditional() : config.submit())}
									disabled={isSaving || (mode !== "conditional" && !config.canSave)}
									data-testid="model-router-wizard-create"
								>
									{isSaving && <LoaderCircle className="h-4 w-4 animate-spin" />}
									{t("createRouter")}
								</Button>
							) : (
								<Button type="button" onClick={() => void next()} data-testid="model-router-wizard-next">
									{tc("next")}
									<ArrowRight className="h-4 w-4" />
								</Button>
							)}
						</div>
					</>
				}
			>
				{stepKey === "general" && (
					<Form {...identity}>
						<form
							className="max-w-3xl space-y-4"
							onSubmit={(event) => {
								event.preventDefault();
								void next();
							}}
							noValidate
						>
							<RouterIdentityFields control={identity.control} />
						</form>
					</Form>
				)}
				{stepKey === "mode" && (
					<div className="max-w-3xl space-y-6">
						<ModeChoice value={mode} onChange={setMode} />
						{mode === "classifier" && (
							<div className="space-y-3" data-testid="model-router-wizard-classifier-choice">
								<p className="text-sm font-medium">{t("mode.classifierQuestion")}</p>
								<ClassifierChoice value={config.live.classifier} onChange={config.selectClassifier} />
							</div>
						)}
					</div>
				)}
				{stepKey === "routing" && (
					<div className="max-w-3xl">
						<ConditionalRouterFields
							form={conditional}
							onChange={setConditional}
							condition={condition}
							onConditionChange={setCondition}
							initialCondition={condition}
							errors={conditionalErrors}
							celError={celError}
							disabled={creatingConditional}
						/>
					</div>
				)}
				{stepKey === "configuration" && <RouterConfigurationEditor config={config} />}
			</WizardLayout>
			<RouterConfigurationSheets config={config} />
		</div>
	);
}