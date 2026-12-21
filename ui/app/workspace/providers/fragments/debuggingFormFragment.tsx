import { Button } from "@/components/ui/button";
import { Form, FormControl, FormField, FormItem, FormLabel, FormMessage } from "@/components/ui/form";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import { getErrorMessage, setProviderFormDirtyState, useAppDispatch } from "@/lib/store";
import { useUpdateProviderMutation } from "@/lib/store/apis/providersApi";
import { ModelProvider, type RawRequestResponseMode } from "@/lib/types/config";
import { debuggingFormSchema, type DebuggingFormSchema } from "@/lib/types/schemas";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { zodResolver } from "@hookform/resolvers/zod";
import { Info } from "lucide-react";
import { useEffect } from "react";
import { useForm, type Resolver } from "react-hook-form";
import { Trans, useTranslation } from "react-i18next";
import { toast } from "sonner";
import { buildProviderUpdatePayload } from "../views/utils";

const RAW_MODE_OPTIONS: {
	value: RawRequestResponseMode;
	labelKey: "providers.debugging.rawModeAll" | "providers.debugging.rawModeErrorsOnly";
}[] = [
	{ value: "all", labelKey: "providers.debugging.rawModeAll" },
	{ value: "errors_only", labelKey: "providers.debugging.rawModeErrorsOnly" },
];

interface DebuggingFormFragmentProps {
	provider: ModelProvider;
}

export function DebuggingFormFragment({ provider }: DebuggingFormFragmentProps) {
	const { t } = useTranslation("models");
	const dispatch = useAppDispatch();
	const hasUpdateProviderAccess = useRbac(RbacResource.ModelProvider, RbacOperation.Update);
	const [updateProvider, { isLoading: isUpdatingProvider }] = useUpdateProviderMutation();
	const form = useForm<DebuggingFormSchema, any, DebuggingFormSchema>({
		resolver: zodResolver(debuggingFormSchema) as Resolver<DebuggingFormSchema, any, DebuggingFormSchema>,
		mode: "onChange",
		reValidateMode: "onChange",
		defaultValues: {
			send_back_raw_request: provider.send_back_raw_request ?? false,
			send_back_raw_response: provider.send_back_raw_response ?? false,
			store_raw_request_response: provider.store_raw_request_response ?? false,
			raw_request_response_mode: provider.raw_request_response_mode ?? "all",
		},
	});
	const sendBackRawRequest = form.watch("send_back_raw_request");
	const sendBackRawResponse = form.watch("send_back_raw_response");
	const storeRawRequestResponse = form.watch("store_raw_request_response");
	const anyRawToggleOn = sendBackRawRequest || sendBackRawResponse || storeRawRequestResponse;

	useEffect(() => {
		dispatch(setProviderFormDirtyState(form.formState.isDirty));
	}, [form.formState.isDirty, dispatch]);

	useEffect(() => {
		form.reset({
			send_back_raw_request: provider.send_back_raw_request ?? false,
			send_back_raw_response: provider.send_back_raw_response ?? false,
			store_raw_request_response: provider.store_raw_request_response ?? false,
			raw_request_response_mode: provider.raw_request_response_mode ?? "all",
		});
		// eslint-disable-next-line react-hooks/exhaustive-deps
	}, [
		provider.name,
		provider.send_back_raw_request,
		provider.send_back_raw_response,
		provider.store_raw_request_response,
		provider.raw_request_response_mode,
	]);

	const onSubmit = (data: DebuggingFormSchema) => {
		const updatedProvider = buildProviderUpdatePayload(provider, {
			send_back_raw_request: data.send_back_raw_request,
			send_back_raw_response: data.send_back_raw_response,
			store_raw_request_response: data.store_raw_request_response,
			raw_request_response_mode: data.raw_request_response_mode,
		});
		updateProvider(updatedProvider)
			.unwrap()
			.then(() => {
				toast.success(t("providers.debuggingUpdated"));
				form.reset(data);
			})
			.catch((err) => {
				toast.error(t("providers.failedUpdateDebugging"), {
					description: getErrorMessage(err),
				});
			});
	};

	return (
		<Form {...form}>
			<form onSubmit={form.handleSubmit(onSubmit)} className="space-y-6 p-6" data-testid="provider-config-debugging-content">
				<div className="space-y-4">
					{/* Send Back Raw Request */}
					<FormField
						control={form.control}
						name="send_back_raw_request"
						render={({ field }) => (
							<FormItem>
								<div className="flex items-center justify-between space-x-2">
									<div className="space-y-0.5">
										<div className="flex items-center gap-1.5">
											<FormLabel>{t("providers.debugging.sendBackRawRequest")}</FormLabel>
											<TooltipProvider>
												<Tooltip>
													<TooltipTrigger asChild data-testid="provider-debugging-send-back-raw-request-tooltip-trigger">
														<Info className="text-muted-foreground h-3 w-3 cursor-pointer" />
													</TooltipTrigger>
													<TooltipContent>
														<Trans
															t={t}
															i18nKey="providers.debugging.sendBackRawRequestHint"
															values={{ value: String(!sendBackRawRequest) }}
															components={{ code: <code /> }}
														/>
													</TooltipContent>
												</Tooltip>
											</TooltipProvider>
										</div>
										<p className="text-muted-foreground text-xs">{t("providers.debugging.sendBackRawRequestHelp")}</p>
									</div>
									<FormControl>
										<Switch
											size="md"
											checked={field.value}
											disabled={!hasUpdateProviderAccess}
											onCheckedChange={(checked) => {
												field.onChange(checked);
												form.trigger("send_back_raw_request");
											}}
										/>
									</FormControl>
								</div>
								<FormMessage />
							</FormItem>
						)}
					/>

					{/* Send Back Raw Response */}
					<FormField
						control={form.control}
						name="send_back_raw_response"
						render={({ field }) => (
							<FormItem>
								<div className="flex items-center justify-between space-x-2">
									<div className="space-y-0.5">
										<div className="flex items-center gap-1.5">
											<FormLabel>{t("providers.debugging.sendBackRawResponse")}</FormLabel>
											<TooltipProvider>
												<Tooltip>
													<TooltipTrigger asChild data-testid="provider-debugging-send-back-raw-response-tooltip-trigger">
														<Info className="text-muted-foreground h-3 w-3 cursor-pointer" />
													</TooltipTrigger>
													<TooltipContent>
														<Trans
															t={t}
															i18nKey="providers.debugging.sendBackRawResponseHint"
															values={{ value: String(!sendBackRawResponse) }}
															components={{ code: <code /> }}
														/>
													</TooltipContent>
												</Tooltip>
											</TooltipProvider>
										</div>
										<p className="text-muted-foreground text-xs">{t("providers.debugging.sendBackRawResponseHelp")}</p>
									</div>
									<FormControl>
										<Switch
											size="md"
											checked={field.value}
											disabled={!hasUpdateProviderAccess}
											onCheckedChange={(checked) => {
												field.onChange(checked);
												form.trigger("send_back_raw_response");
											}}
										/>
									</FormControl>
								</div>
								<FormMessage />
							</FormItem>
						)}
					/>

					{/* Store Raw Request/Response */}
					<FormField
						control={form.control}
						name="store_raw_request_response"
						render={({ field }) => (
							<FormItem>
								<div className="flex items-center justify-between space-x-2">
									<div className="space-y-0.5">
										<div className="flex items-center gap-1.5">
											<FormLabel>{t("providers.debugging.storeRaw")}</FormLabel>
											<TooltipProvider>
												<Tooltip>
													<TooltipTrigger asChild data-testid="provider-debugging-store-raw-request-response-tooltip-trigger">
														<Info className="text-muted-foreground h-3 w-3 cursor-pointer" />
													</TooltipTrigger>
													<TooltipContent>
														<Trans
															t={t}
															i18nKey="providers.debugging.storeRawHint"
															values={{ value: String(!storeRawRequestResponse) }}
															components={{ code: <code /> }}
														/>
													</TooltipContent>
												</Tooltip>
											</TooltipProvider>
										</div>
										<p className="text-muted-foreground text-xs">{t("providers.debugging.storeRawHelp")}</p>
									</div>
									<FormControl>
										<Switch
											data-testid="provider-debugging-store-raw-request-response-switch"
											size="md"
											checked={field.value}
											disabled={!hasUpdateProviderAccess}
											onCheckedChange={(checked) => {
												field.onChange(checked);
												form.trigger("store_raw_request_response");
											}}
										/>
									</FormControl>
								</div>
								<FormMessage />
							</FormItem>
						)}
					/>

					{/* Raw Request/Response Mode */}
					{anyRawToggleOn && (
						<FormField
							control={form.control}
							name="raw_request_response_mode"
							render={({ field }) => (
								<FormItem>
									<div className="flex items-center justify-between space-x-2">
										<div className="space-y-0.5">
											<FormLabel>{t("providers.debugging.rawMode")}</FormLabel>
											<p className="text-muted-foreground text-xs">{t("providers.debugging.rawModeHelp")}</p>
										</div>
										<Select value={field.value} onValueChange={field.onChange} disabled={!hasUpdateProviderAccess}>
											<FormControl>
												<SelectTrigger className="w-56" data-testid="provider-debugging-raw-mode-select">
													<SelectValue />
												</SelectTrigger>
											</FormControl>
											<SelectContent>
												{RAW_MODE_OPTIONS.map((option) => (
													<SelectItem
														key={option.value}
														value={option.value}
														data-testid={`provider-debugging-raw-mode-option-${option.value}`}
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
					)}
				</div>

				<div className="flex justify-end space-x-2">
					<Button
						type="submit"
						disabled={!form.formState.isDirty || !hasUpdateProviderAccess || isUpdatingProvider}
						isLoading={isUpdatingProvider}
					>
						{t("providers.saveDebuggingConfig")}
					</Button>
				</div>
			</form>
		</Form>
	);
}