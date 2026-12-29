import { Button } from "@/components/ui/button";
import { Form, FormControl, FormField, FormItem, FormLabel, FormMessage } from "@/components/ui/form";
import { Switch } from "@/components/ui/switch";
import { getErrorMessage, setProviderFormDirtyState, useAppDispatch } from "@/lib/store";
import { useUpdateProviderMutation } from "@/lib/store/apis/providersApi";
import type { ModelProvider } from "@/lib/types/config";
import { openaiConfigFormSchema, type OpenAIConfigFormSchema } from "@/lib/types/schemas";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { zodResolver } from "@hookform/resolvers/zod";
import { useEffect } from "react";
import { useForm, type Resolver } from "react-hook-form";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import { buildOpenAIConfigPayload, buildProviderUpdatePayload, supportsExcludeChatGPTPassthroughFromLimits } from "../views/utils";

interface OpenAIConfigFormFragmentProps {
	provider: ModelProvider;
}

export function OpenAIConfigFormFragment({ provider }: OpenAIConfigFormFragmentProps) {
	const { t } = useTranslation("models");
	const dispatch = useAppDispatch();
	const hasUpdateProviderAccess = useRbac(RbacResource.ModelProvider, RbacOperation.Update);
	const [updateProvider, { isLoading: isUpdatingProvider }] = useUpdateProviderMutation();
	const isOpenAI = provider.name === "openai";
	const isBedrock = provider.name === "bedrock" || provider.name === "bedrock_mantle";
	const isVertex = provider.name === "vertex";
	const showExcludeChatGPTPassthrough = supportsExcludeChatGPTPassthroughFromLimits(provider.name);
	const form = useForm<OpenAIConfigFormSchema, any, OpenAIConfigFormSchema>({
		resolver: zodResolver(openaiConfigFormSchema) as Resolver<OpenAIConfigFormSchema, any, OpenAIConfigFormSchema>,
		mode: "onChange",
		reValidateMode: "onChange",
		defaultValues: {
			disable_store: provider.openai_config?.disable_store ?? false,
			exclude_chatgpt_passthrough_from_limits: provider.openai_config?.exclude_chatgpt_passthrough_from_limits ?? false,
		},
	});

	useEffect(() => {
		dispatch(setProviderFormDirtyState(form.formState.isDirty));
	}, [form.formState.isDirty, dispatch]);

	useEffect(() => {
		form.reset({
			disable_store: provider.openai_config?.disable_store ?? false,
			exclude_chatgpt_passthrough_from_limits: provider.openai_config?.exclude_chatgpt_passthrough_from_limits ?? false,
		});
	}, [form, provider.name, provider.openai_config?.disable_store, provider.openai_config?.exclude_chatgpt_passthrough_from_limits]);

	const onSubmit = (data: OpenAIConfigFormSchema) => {
		updateProvider(
			buildProviderUpdatePayload(provider, {
				openai_config: buildOpenAIConfigPayload(provider.name, data),
			}),
		)
			.unwrap()
			.then(() => {
				toast.success(isOpenAI ? t("providers.openaiUpdated") : t("providers.configUpdated"));
				form.reset(data);
			})
			.catch((err) => {
				toast.error(isOpenAI ? t("providers.failedUpdateOpenai") : t("providers.failedUpdateConfig"), {
					description: getErrorMessage(err),
				});
			});
	};

	return (
		<Form {...form}>
			<form onSubmit={form.handleSubmit(onSubmit)} className="space-y-6 px-4 md:px-6" data-testid="provider-config-openai-content">
				<div className="space-y-4">
					<FormField
						control={form.control}
						name="disable_store"
						render={({ field }) => (
							<FormItem>
								<div className="flex items-center justify-between space-x-2">
									<div className="space-y-0.5">
										<FormLabel>{t("providers.openaiForm.disableStore")}</FormLabel>
										<p className="text-muted-foreground text-xs">
											{isOpenAI
												? t("providers.openaiForm.disableStoreHelp")
												: isBedrock
													? t("providers.openaiForm.disableStoreHelpBedrock")
													: isVertex
														? t("providers.openaiForm.disableStoreHelpVertex")
														: t("providers.openaiForm.disableStoreHelpFireworks")}
										</p>
									</div>
									<FormControl>
										<Switch
											data-testid="provider-openai-disable-store-switch"
											size="md"
											checked={field.value}
											disabled={!hasUpdateProviderAccess}
											onCheckedChange={(checked) => {
												field.onChange(checked);
												form.trigger("disable_store");
											}}
										/>
									</FormControl>
								</div>
								<FormMessage />
							</FormItem>
						)}
					/>
					{showExcludeChatGPTPassthrough && (
						<FormField
							control={form.control}
							name="exclude_chatgpt_passthrough_from_limits"
							render={({ field }) => (
								<FormItem>
									<div className="flex items-center justify-between space-x-2">
										<div className="space-y-0.5">
											<FormLabel>{t("providers.openaiForm.excludeChatgptPassthroughFromLimits")}</FormLabel>
											<p className="text-muted-foreground text-xs">{t("providers.openaiForm.excludeChatgptPassthroughFromLimitsHelp")}</p>
										</div>
										<FormControl>
											<Switch
												data-testid="provider-openai-exclude-chatgpt-passthrough-switch"
												size="md"
												checked={field.value}
												disabled={!hasUpdateProviderAccess}
												onCheckedChange={(checked) => {
													field.onChange(checked);
													form.trigger("exclude_chatgpt_passthrough_from_limits");
												}}
											/>
										</FormControl>
									</div>
									<FormMessage />
								</FormItem>
							)}
						/>
					)}
				</div>

				<div className="flex justify-end space-x-2 pb-6">
					<Button
						type="submit"
						data-testid="provider-openai-config-save-btn"
						disabled={!form.formState.isDirty || !form.formState.isValid || !hasUpdateProviderAccess || isUpdatingProvider}
						isLoading={isUpdatingProvider}
					>
						{isOpenAI ? t("providers.saveOpenaiConfig") : t("providers.saveConfig")}
					</Button>
				</div>
			</form>
		</Form>
	);
}