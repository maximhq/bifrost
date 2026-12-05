import ConfirmDeletePluginDialog from "@/app/workspace/plugins/dialogs/confirmDeletePluginDialog";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { CodeEditor } from "@/components/ui/codeEditor";
import { Form, FormControl, FormDescription, FormField, FormItem, FormLabel, FormMessage } from "@/components/ui/form";
import { Input } from "@/components/ui/input";
import { Switch } from "@/components/ui/switch";
import { getErrorMessage, setPluginFormDirtyState, useAppDispatch, useAppSelector, useUpdatePluginMutation } from "@/lib/store";
import type { Plugin, PluginType, StarlarkPluginLimits } from "@/lib/types/plugins";
import { cn } from "@/lib/utils";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { zodResolver } from "@hookform/resolvers/zod";
import { PlusIcon, SaveIcon, Trash2Icon } from "lucide-react";
import { useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { useForm } from "react-hook-form";
import { toast } from "sonner";
import * as z from "zod";
import { StarlarkSourceFragment, type StarlarkSourceFormFields } from "../fragments/starlarkSourceFragment";
import {
	buildStarlarkUpdateFields,
	isScriptRejection,
	MAX_STARLARK_SOURCE_BYTES,
	pluginKind,
	validatePluginSource,
	validateStarlarkLimits,
} from "../fragments/starlarkSourceFragment.utils";

interface Props {
	onDelete: () => void;
	onCreate: (pluginName: string) => void;
}

interface PluginFormValues extends StarlarkSourceFormFields {
	name: string;
	enabled: boolean;
	config?: string;
	hasConfig: boolean;
}

function formValuesFor(plugin: Plugin | null | undefined): PluginFormValues {
	const hasConfig = Boolean(plugin?.config && Object.keys(plugin.config).length > 0);
	return {
		name: plugin?.name || "",
		enabled: plugin?.enabled || false,
		sourceMode: plugin?.source !== undefined && plugin?.source !== null ? "inline" : "path",
		path: plugin?.path || "",
		source: plugin?.source ?? "",
		sha256: plugin?.sha256 ?? "",
		starlarkLimits: plugin?.starlark_limits,
		config: hasConfig ? JSON.stringify(plugin?.config, null, 2) : undefined,
		hasConfig,
	};
}

const getPluginTypeColor = (type: PluginType) => {
	switch (type) {
		case "llm":
			return "bg-blue-100 text-blue-800 dark:bg-blue-900/30 dark:text-blue-300";
		case "mcp":
			return "bg-purple-100 text-purple-800 dark:bg-purple-900/30 dark:text-purple-300";
		case "http":
			return "bg-orange-100 text-orange-800 dark:bg-orange-900/30 dark:text-orange-300";
		default:
			return "bg-gray-100 text-gray-800 dark:bg-gray-900/30 dark:text-gray-300";
	}
};

export default function PluginsView(props: Props) {
	const { t } = useTranslation("governance");
	const { t: tCommon } = useTranslation("common");
	const dispatch = useAppDispatch();
	const hasUpdatePluginAccess = useRbac(RbacResource.Plugins, RbacOperation.Update);
	const hasDeletePluginAccess = useRbac(RbacResource.Plugins, RbacOperation.Delete);
	const [updatePlugin, { isLoading }] = useUpdatePluginMutation();
	const selectedPlugin = useAppSelector((state) => state.plugin.selectedPlugin);
	const [showConfig, setShowConfig] = useState(false);
	const [showDeleteDialog, setShowDeleteDialog] = useState(false);
	const kind = selectedPlugin ? pluginKind(selectedPlugin) : "go";

	const pluginFormSchema = useMemo(
		() =>
			z
				.object({
					name: z.string().min(1, t("plugins.nameRequired")),
					enabled: z.boolean(),
					sourceMode: z.enum(["inline", "path"]),
					path: z.string(),
					source: z.string(),
					sha256: z.string(),
					starlarkLimits: z.custom<StarlarkPluginLimits>().optional(),
					sourceUploading: z.boolean().optional(),
					config: z.string().optional(),
					hasConfig: z.boolean(),
				})
				.superRefine((values, ctx) => {
					if (kind !== "starlark") return;
					const problem = validatePluginSource({ ...values, type: "starlark" });
					if (problem) {
						ctx.addIssue({
							code: "custom",
							path: [problem.field],
							message: t(`plugins.${problem.error}`, { max: MAX_STARLARK_SOURCE_BYTES / 1024 }),
						});
					}
					const limitsError = validateStarlarkLimits(values.starlarkLimits);
					if (limitsError) ctx.addIssue({ code: "custom", path: ["starlarkLimits"], message: limitsError });
				}),
		[t, kind],
	);

	const form = useForm<PluginFormValues>({
		resolver: zodResolver(pluginFormSchema),
		defaultValues: formValuesFor(selectedPlugin),
	});

	// Update form when selectedPlugin changes
	useEffect(() => {
		if (selectedPlugin) {
			const values = formValuesFor(selectedPlugin);
			setShowConfig(values.hasConfig);
			form.reset(values);
		}
	}, [selectedPlugin]);

	// Track form dirty state
	useEffect(() => {
		const isDirty = form.formState.isDirty;
		dispatch(setPluginFormDirtyState(isDirty));
	}, [form.formState.isDirty, dispatch]);

	const onSubmit = async (values: PluginFormValues) => {
		if (!selectedPlugin) return;

		try {
			let config;
			if (values.hasConfig && values.config) {
				try {
					config = JSON.parse(values.config);
				} catch {
					toast.error(t("plugins.invalidJson"));
					return;
				}
			}

			// A Go plugin sends its path as before; a Starlark plugin sends only the code fields that were
			// edited, and the gateway keeps the rest.
			const sourceFields =
				kind === "starlark"
					? buildStarlarkUpdateFields({ ...values, type: "starlark" }, form.formState.dirtyFields)
					: { path: values.path || undefined };
			await updatePlugin({
				name: selectedPlugin.name,
				data: {
					enabled: values.enabled,
					...sourceFields,
					...(config !== undefined && { config }),
				},
			}).unwrap();
			toast.success(t("plugins.updated"));
			form.reset(values);
		} catch (error) {
			if (kind === "starlark" && values.sourceMode === "inline" && isScriptRejection(error, getErrorMessage(error))) {
				form.setError("source", { message: getErrorMessage(error) });
				return;
			}
			toast.error(t("plugins.updateFailed"));
		}
	};

	const onError = () => {
		toast.error(t("plugins.formErrors"));
	};

	const handleDeleteClick = () => {
		setShowDeleteDialog(true);
	};

	const handleDeleteCancel = () => {
		setShowDeleteDialog(false);
	};

	const handleDeleteSuccess = () => {
		setShowDeleteDialog(false);
		toast.success(t("plugins.deleted"));
		props.onDelete();
	};

	if (!selectedPlugin) {
		return (
			<div className="ml-4 flex w-full items-center justify-center">
				<p className="text-muted-foreground">{t("plugins.noPluginSelected")}</p>
			</div>
		);
	}

	const isErrorLog = (log: string) => {
		const errorKeywords = ["error", "failed", "exception", "panic", "fatal", "ERR"];
		return errorKeywords.some((keyword) => log.toLowerCase().includes(keyword.toLowerCase()));
	};

	return (
		<div className="ml-4 w-full">
			<Form {...form}>
				<form onSubmit={form.handleSubmit(onSubmit, onError)} className="space-y-6">
					<div className="">
						<h3 className="mb-4 text-lg font-semibold">{t("plugins.configuration")}</h3>
						<div className="space-y-6">
							<FormField
								control={form.control}
								name="name"
								render={({ field }) => (
									<FormItem>
										<FormLabel>{t("plugins.name")}</FormLabel>
										<FormControl>
											<Input placeholder={t("plugins.nameLabel")} {...field} readOnly disabled className="cursor-not-allowed" />
										</FormControl>
										<FormDescription>{t("plugins.nameHelp")}</FormDescription>
										<FormMessage />
									</FormItem>
								)}
							/>

							<FormItem>
								<FormLabel>{t("plugins.type")}</FormLabel>
								<FormControl>
									<div>
										<Badge variant="outline" className="h-5 px-2 text-xs font-medium" data-testid="plugin-kind-badge">
											{kind === "starlark" ? t("plugins.typeStarlark") : t("plugins.typeGo")}
										</Badge>
									</div>
								</FormControl>
							</FormItem>

							{selectedPlugin.status?.types && selectedPlugin.status.types.length > 0 && (
								<FormItem>
									<FormLabel>{t("plugins.types")}</FormLabel>
									<FormControl>
										<div className="flex flex-wrap gap-1">
											{selectedPlugin.status.types.map((type) => (
												<Badge
													key={type}
													variant="outline"
													className={cn("h-5 px-2 text-xs font-medium uppercase", getPluginTypeColor(type))}
												>
													{type}
												</Badge>
											))}
										</div>
									</FormControl>
								</FormItem>
							)}

							<FormField
								control={form.control}
								name="enabled"
								render={({ field }) => (
									<FormItem className="flex flex-row items-center justify-between">
										<div className="space-y-0.5">
											<FormLabel>{t("plugins.enabled")}</FormLabel>
											<FormDescription>{t("plugins.enabledHelp")}</FormDescription>
										</div>
										<FormControl>
											<Switch checked={field.value} onCheckedChange={field.onChange} />
										</FormControl>
									</FormItem>
								)}
							/>

							{kind === "starlark" ? (
								<StarlarkSourceFragment key={selectedPlugin?.name} disabled={!hasUpdatePluginAccess || isLoading} />
							) : (
								<FormField
									control={form.control}
									name="path"
									render={({ field }) => (
										<FormItem>
											<FormLabel>{t("plugins.path")}</FormLabel>
											<FormControl>
												<Input placeholder={t("plugins.pathLabel")} {...field} value={field.value || ""} />
											</FormControl>
											<FormDescription>{t("plugins.pathHelp")}</FormDescription>
											<FormMessage />
										</FormItem>
									)}
								/>
							)}

							{!showConfig ? (
								<Button
									type="button"
									variant="outline"
									size="sm"
									onClick={() => {
										setShowConfig(true);
										form.setValue("hasConfig", true);
										if (!form.getValues("config")) {
											form.setValue("config", "{}");
										}
									}}
									className="w-full"
								>
									<PlusIcon className="mr-2 h-4 w-4" />
									{t("plugins.addConfiguration")}
								</Button>
							) : (
								<FormField
									control={form.control}
									name="config"
									render={({ field }) => (
										<FormItem>
											<div className="flex items-center justify-between">
												<FormLabel>{t("plugins.configJson")}</FormLabel>
												<Button
													type="button"
													variant="ghost"
													size="sm"
													onClick={() => {
														setShowConfig(false);
														form.setValue("hasConfig", false);
														form.setValue("config", undefined);
													}}
													className="h-auto p-1 text-xs"
												>
													{t("plugins.remove")}
												</Button>
											</div>
											<FormControl>
												<div className="rounded-sm border">
													<CodeEditor
														className="z-0 w-full"
														minHeight={200}
														maxHeight={400}
														wrap={true}
														code={field.value || "{}"}
														lang="json"
														onChange={field.onChange}
														options={{
															scrollBeyondLastLine: false,
															collapsibleBlocks: true,
															lineNumbers: "on",
															alwaysConsumeMouseWheel: false,
														}}
													/>
												</div>
											</FormControl>
											<FormDescription>{t("plugins.configJsonHelp")}</FormDescription>
											<FormMessage />
										</FormItem>
									)}
								/>
							)}
						</div>

						{selectedPlugin.status?.status !== "active" && (
							<div className="mt-4">
								<div className="space-y-4">
									{selectedPlugin.status?.logs && selectedPlugin.status.logs.length > 0 && (
										<div className="grid gap-2">
											<span className="text-sm font-medium">{t("plugins.logs")}</span>
											<div className="rounded-md border px-4 py-2 font-mono text-xs">
												<div className="flex flex-row items-center gap-2">
													{selectedPlugin.status.logs.map((log, index) => (
														<div key={index} className={isErrorLog(log) ? "text-red-400" : "text-green-600"}>
															{log}
														</div>
													))}
												</div>
											</div>
										</div>
									)}
								</div>
							</div>
						)}
					</div>

					<div className="flex flex-wrap justify-end gap-2">
						<Button
							className="border-destructive text-destructive hover:bg-destructive/10 hover:text-destructive"
							type="button"
							variant="outline"
							onClick={handleDeleteClick}
							disabled={!hasDeletePluginAccess}
						>
							<Trash2Icon className="h-4 w-4" />
							{t("plugins.deletePlugin")}
						</Button>
						<Button
							type="button"
							variant="outline"
							onClick={() => form.reset()}
							disabled={!form.formState.isDirty || !hasUpdatePluginAccess}
						>
							{t("plugins.reset")}
						</Button>
						<Button
							type="submit"
							disabled={isLoading || !form.formState.isDirty || !hasUpdatePluginAccess || form.watch("sourceUploading") === true}
						>
							<SaveIcon className="h-4 w-4" />
							{isLoading ? t("plugins.saving") : t("plugins.saveChanges")}
						</Button>
					</div>
				</form>
			</Form>

			{selectedPlugin && (
				<ConfirmDeletePluginDialog
					show={showDeleteDialog}
					onCancel={handleDeleteCancel}
					onDelete={handleDeleteSuccess}
					plugin={selectedPlugin}
				/>
			)}
		</div>
	);
}