import { Button } from "@/components/ui/button";
import { Form, FormControl, FormField, FormItem, FormLabel, FormMessage } from "@/components/ui/form";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { getErrorMessage, setProviderFormDirtyState, useAppDispatch } from "@/lib/store";
import { useUpdateProviderMutation } from "@/lib/store/apis/providersApi";
import { ModelProvider } from "@/lib/types/config";
import { pricingFormSchema, type PricingFormSchema } from "@/lib/types/schemas";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { zodResolver } from "@hookform/resolvers/zod";
import { useEffect } from "react";
import { useForm, type Resolver } from "react-hook-form";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import { buildProviderUpdatePayload, toClientDisconnectPolicy } from "../views/utils";

const CLIENT_DISCONNECT_OPTIONS = [
	{ value: "cancel", labelKey: "providers.pricing.clientDisconnectCancel" },
	{ value: "complete", labelKey: "providers.pricing.clientDisconnectComplete" },
	{ value: "complete_if_billed", labelKey: "providers.pricing.clientDisconnectCompleteIfBilled" },
] as const;

const CLIENT_DISCONNECT_FIELDS = [
	{ name: "on_client_disconnect_unary", key: "unary", labelKey: "providers.pricing.clientDisconnectUnary" },
	{ name: "on_client_disconnect_stream", key: "stream", labelKey: "providers.pricing.clientDisconnectStream" },
] as const;

function pricingDefaults(provider: ModelProvider): PricingFormSchema {
	return {
		ignore_provider_cost: provider.ignore_provider_cost ?? false,
		on_client_disconnect_unary: provider.on_client_disconnect?.unary || "cancel",
		on_client_disconnect_stream: provider.on_client_disconnect?.stream || "cancel",
	};
}

interface PricingFormFragmentProps {
	provider: ModelProvider;
}

export function PricingFormFragment({ provider }: PricingFormFragmentProps) {
	const { t } = useTranslation("models");
	const dispatch = useAppDispatch();
	const hasUpdateProviderAccess = useRbac(RbacResource.ModelProvider, RbacOperation.Update);
	const [updateProvider, { isLoading: isUpdatingProvider }] = useUpdateProviderMutation();
	const form = useForm<PricingFormSchema, any, PricingFormSchema>({
		resolver: zodResolver(pricingFormSchema) as Resolver<PricingFormSchema, any, PricingFormSchema>,
		mode: "onChange",
		reValidateMode: "onChange",
		defaultValues: pricingDefaults(provider),
	});

	useEffect(() => {
		dispatch(setProviderFormDirtyState(form.formState.isDirty));
	}, [form.formState.isDirty, dispatch]);

	useEffect(() => {
		form.reset(pricingDefaults(provider));
		// eslint-disable-next-line react-hooks/exhaustive-deps
	}, [provider.name, provider.ignore_provider_cost, provider.on_client_disconnect?.unary, provider.on_client_disconnect?.stream]);

	const onSubmit = (data: PricingFormSchema) => {
		const updatedProvider = buildProviderUpdatePayload(provider, {
			ignore_provider_cost: data.ignore_provider_cost,
			on_client_disconnect: toClientDisconnectPolicy(data.on_client_disconnect_unary, data.on_client_disconnect_stream),
		});
		updateProvider(updatedProvider)
			.unwrap()
			.then(() => {
				toast.success(t("providers.pricing.updated"));
				form.reset(data);
			})
			.catch((err) => {
				toast.error(t("providers.pricing.updateFailed"), {
					description: getErrorMessage(err),
				});
			});
	};

	return (
		<Form {...form}>
			<form onSubmit={form.handleSubmit(onSubmit)} className="space-y-6 p-6" data-testid="provider-config-pricing-content">
				<div className="space-y-4">
					<FormField
						control={form.control}
						name="ignore_provider_cost"
						render={({ field }) => (
							<FormItem>
								<div className="flex items-center justify-between space-x-2">
									<div className="space-y-0.5">
										<FormLabel>{t("providers.pricing.ignoreProviderCost")}</FormLabel>
										<p className="text-muted-foreground text-xs">{t("providers.pricing.ignoreProviderCostHelp")}</p>
									</div>
									<FormControl>
										<Switch
											data-testid="provider-pricing-ignore-provider-cost-switch"
											size="md"
											checked={field.value}
											disabled={!hasUpdateProviderAccess || isUpdatingProvider}
											onCheckedChange={(checked) => {
												field.onChange(checked);
												form.trigger("ignore_provider_cost");
											}}
										/>
									</FormControl>
								</div>
								<FormMessage />
							</FormItem>
						)}
					/>
					<div className="space-y-0.5">
						<p className="text-sm font-medium">{t("providers.pricing.clientDisconnect")}</p>
						<p className="text-muted-foreground text-xs">{t("providers.pricing.clientDisconnectHelp")}</p>
					</div>
					{CLIENT_DISCONNECT_FIELDS.map((item) => (
						<FormField
							key={item.name}
							control={form.control}
							name={item.name}
							render={({ field }) => (
								<FormItem>
									<div className="flex items-center justify-between space-x-2">
										<FormLabel>{t(item.labelKey)}</FormLabel>
										<Select value={field.value} onValueChange={field.onChange} disabled={!hasUpdateProviderAccess || isUpdatingProvider}>
											<FormControl>
												<SelectTrigger className="w-56" data-testid={`provider-pricing-client-disconnect-${item.key}-select`}>
													<SelectValue />
												</SelectTrigger>
											</FormControl>
											<SelectContent>
												{CLIENT_DISCONNECT_OPTIONS.map((option) => (
													<SelectItem
														key={option.value}
														value={option.value}
														data-testid={`provider-pricing-client-disconnect-${item.key}-option-${option.value}`}
													>
														{t(option.labelKey)}
													</SelectItem>
												))}
											</SelectContent>
										</Select>
									</div>
									<FormMessage />
								</FormItem>
							)}
						/>
					))}
				</div>

				<div className="flex justify-end space-x-2">
					<Button
						type="submit"
						disabled={!form.formState.isDirty || !hasUpdateProviderAccess || isUpdatingProvider}
						isLoading={isUpdatingProvider}
					>
						{t("providers.pricing.save")}
					</Button>
				</div>
			</form>
		</Form>
	);
}